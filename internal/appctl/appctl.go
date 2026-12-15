// Package appctl stops and restarts the Claude Desktop application around
// a sync, so Desktop isn't holding a session file open (or writing one) at
// the same moment claude-sync pushes or pulls it.
package appctl

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// defaultProcessName is the exact process name claude-sync looks for on
// each OS, used when no override is configured. Matching is always exact,
// never substring/prefix, so this never touches an unrelated process whose
// name happens to start with "claude" - the claude-sync CLI itself or the
// Claude Code CLI included.
func defaultProcessName(goos string) string {
	switch goos {
	case "darwin":
		return "Claude"
	case "windows":
		return "Claude" // Get-Process takes the bare name; taskkill gets ".exe" appended where needed.
	default:
		return "claude-desktop"
	}
}

// CommandRunner runs an external command to completion and returns its
// combined stdout+stderr. It exists so tests can stub out real process
// control.
type CommandRunner func(name string, args ...string) ([]byte, error)

// Launcher starts a command without waiting for it to exit - used only for
// the Linux relaunch path, which execs the captured binary directly rather
// than handing off to an OS "open this app" helper. env replaces the
// child's environment entirely when non-empty, so a GUI app that depends
// on session state it can't rediscover on its own - DISPLAY, WAYLAND_DISPLAY,
// DBUS_SESSION_BUS_ADDRESS - gets back the environment it actually had
// instead of whatever claude-sync itself happened to be running under
// (e.g. a plain, non-graphical SSH session).
type Launcher func(path string, args []string, env []string) error

// DesktopFileLookup resolves processName to the path of an installed XDG
// .desktop entry that launches it, or an error if none was found. Tests
// stub this to make the "a desktop entry was found" branch deterministic
// instead of depending on the test machine's real filesystem.
type DesktopFileLookup func(processName string) (string, error)

// GioLauncher runs `gio launch <desktopFile>` with env as its environment
// (nil inherits claude-sync's own), waiting only for gio's own exit - never
// for output pipe closure. CommandRunner's CombinedOutput creates a pipe
// for stdout/stderr and its Wait doesn't return until that pipe sees EOF;
// a .desktop entry gio doesn't D-Bus-activate is instead launched as gio's
// direct child, which inherits those same pipes unless explicitly given
// its own - so as long as that child (the GUI app itself) keeps running,
// the write end never closes and push/pull would hang until the user
// closes Desktop. env matters for the same reason Launcher's does: from a
// plain SSH session, gio (and whatever it launches) would otherwise get
// claude-sync's own environment instead of the graphical session's.
type GioLauncher func(desktopFile string, env []string) error

// TimeoutRunner is CommandRunner's bounded counterpart: it kills the command
// if it hasn't finished within timeout instead of waiting indefinitely.
// Used for the one external call (macOS's osascript "quit" Apple Event)
// that can itself block far longer than this package's own grace period if
// the target app is unresponsive - its own default Apple Event timeout is
// much longer than ours.
type TimeoutRunner func(timeout time.Duration, name string, args ...string) ([]byte, error)

func realRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

func realTimeoutRunner(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func realLauncher(path string, args []string, env []string) error {
	cmd := exec.Command(path, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd.Start()
}

func realGioLauncher(desktopFile string, env []string) error {
	cmd := exec.Command("gio", "launch", desktopFile)
	if len(env) > 0 {
		cmd.Env = env
	}
	// Stdout/Stderr deliberately left nil: Go then discards them without
	// creating a pipe, so Wait blocks only on gio's own exit - never on a
	// descendant (the launched GUI app, for as long as it stays open)
	// holding an inherited pipe's write end open.
	return cmd.Run()
}

// realDesktopFileLookup searches standard XDG application directories -
// $HOME/.local/share/applications before the system-wide
// /usr/share/applications, so a user's own customized entry is found
// ahead of an unrelated system one - for a .desktop file whose Exec=
// command is literally named processName. That's how a desktop
// environment itself would resolve "the launcher for this app": by exact
// identity with the command name, not a filename guess, which is what
// correctly finds a user's differently-named wrapper variant (e.g. a
// "-safe" launcher some installs add for a sandboxed/container
// environment) instead of a similarly-but-differently-named unrelated
// package's entry.
func realDesktopFileLookup(processName string) (string, error) {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "applications"))
	}
	dirs = append(dirs, "/usr/share/applications")

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".desktop") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			content, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if desktopFileExecMatches(string(content), processName) {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("no .desktop entry found whose Exec= command is named %s", processName)
}

// desktopFileExecMatches reports whether a .desktop file's Exec= line
// names processName as its command, ignoring any trailing field codes
// (%u, %U, %f, %F, etc.) the desktop entry spec adds for the caller to
// substitute. Only the first Exec= line is considered - a .desktop file
// has at most one in its [Desktop Entry] group, which is always the
// group a well-formed file starts with.
func desktopFileExecMatches(content, processName string) bool {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "Exec=")
		if !ok {
			continue
		}
		cmd := parseExecToken(rest)
		if cmd == "" {
			return false
		}
		return filepath.Base(cmd) == processName
	}
	return false
}

// parseExecToken returns the first (command) token of a .desktop entry's
// Exec= value, applying enough of the desktop entry specification's
// quoting rules to handle it correctly: split on whitespace only outside
// double quotes, and within quotes, un-escape \", \\, \` and \$ - the
// escapes the spec defines there. A plain strings.Fields split instead
// keeps the quote characters as part of the token (so Exec="/path" %U
// basenames as `path"`, never matching) and splits a quoted path
// containing spaces into multiple wrong tokens.
func parseExecToken(execValue string) string {
	execValue = strings.TrimSpace(execValue)
	var token strings.Builder
	inQuotes := false
	for i := 0; i < len(execValue); i++ {
		c := execValue[i]
		switch {
		case inQuotes && c == '\\' && i+1 < len(execValue) && strings.ContainsAny(string(execValue[i+1]), `"\`+"`"+`$`):
			token.WriteByte(execValue[i+1])
			i++
		case c == '"':
			inQuotes = !inQuotes
		case !inQuotes && (c == ' ' || c == '\t'):
			if token.Len() > 0 {
				return token.String()
			}
		default:
			token.WriteByte(c)
		}
	}
	return token.String()
}

// runPowerShell runs script via powershell's -EncodedCommand instead of
// -Command with the script text as a literal argument. -Command requires
// the script to survive two independent layers of quoting/escaping intact
// - Go's own Windows command-line argument encoding, then PowerShell's own
// -Command argument parsing - and a script with nested quotes, backticks
// or $ sigils (all of which these scripts need) can come out mangled, or
// make powershell.exe exit nonzero with no output at all. Base64-encoding
// the script as -EncodedCommand sidesteps both layers entirely: the actual
// command-line argument is just [A-Za-z0-9+/=], immune to any shell or
// argv escaping rule.
func runPowerShell(run CommandRunner, script string) ([]byte, error) {
	// powershell.exe -Command/-EncodedCommand exits nonzero whenever $? is
	// false at the end, and a non-terminating error sets $? to false even
	// when -ErrorAction SilentlyContinue suppressed it from being shown -
	// so Get-Process finding no match (the ordinary, expected "Desktop
	// isn't running" case) by itself makes powershell.exe report failure,
	// confirmed live against a real machine with Desktop closed. The
	// try/catch distinguishes that from an actual terminating error (a
	// genuine failure), which still exits 1.
	//
	// $ProgressPreference: under -NonInteractive there's no host to render
	// a progress bar, and on at least one real machine a module needing
	// one for "Preparing modules for first use" (triggered by
	// Get-Item/Get-Process, every run, not just the first) wrote a
	// progress record anyway - serialized to the error stream as CLIXML
	// with no interactive host to receive it, which also manifested as
	// powershell.exe exiting 1. Silencing progress output avoids that
	// entirely, on top of (not instead of) the try/catch above.
	script = fmt.Sprintf(`$ProgressPreference = 'SilentlyContinue'; try { %s } catch { exit 1 }; exit 0`, script)
	return run("powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShellCommand(script))
}

func encodePowerShellCommand(script string) string {
	u16 := utf16.Encode([]rune(script))
	buf := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

const (
	gracePeriod  = 8 * time.Second
	pollInterval = 250 * time.Millisecond
)

// maxPolls bounds waitForExit by iteration count rather than wall clock, so
// it behaves identically in production (roughly gracePeriod worth of
// polling) while tests can shrink it to make the "gave up waiting" path
// deterministic and instant.
var maxPolls = int(gracePeriod / pollInterval)

// Handle identifies a Claude Desktop instance Stop just shut down, so Start
// can bring back the same instance. A Handle for which Desktop was never
// running, and for which Stop couldn't discover an install path any other
// way, makes Start a no-op.
type Handle struct {
	running     bool
	processName string
	exePath     string   // resolved relaunch path; used on windows/linux, not darwin
	args        []string // linux only: the live process's own argv[1:], captured so Start replays it faithfully
	env         []string // linux only: the live process's own environment, captured for the same reason
}

// Stop shuts down any running Claude Desktop process: gracefully first,
// then forcefully if it hasn't exited within a few seconds. processName
// overrides the per-OS default when non-empty (set via
// config's desktop_process_name). If Desktop was not running, Stop is a
// no-op, not an error.
func Stop(processName string) (*Handle, error) {
	return stop(realRunner, realTimeoutRunner, sleepReal, processName)
}

// Start relaunches Claude Desktop using what Stop captured. Calling Start
// on a nil Handle, or one for which Desktop wasn't running, does nothing.
func (h *Handle) Start() error {
	if h == nil || !h.running {
		return nil
	}
	return start(realRunner, realLauncher, realGioLauncher, realDesktopFileLookup, h)
}

func sleepReal(d time.Duration) { time.Sleep(d) }

func stop(run CommandRunner, runBounded TimeoutRunner, sleep func(time.Duration), processName string) (*Handle, error) {
	if processName == "" {
		processName = defaultProcessName(runtime.GOOS)
	}

	switch runtime.GOOS {
	case "darwin":
		return stopDarwin(run, runBounded, sleep, processName)
	case "windows":
		return stopWindows(run, sleep, processName)
	default:
		return stopLinux(run, sleep, processName)
	}
}

func start(run CommandRunner, launch Launcher, gioLaunch GioLauncher, lookupDesktopFile DesktopFileLookup, h *Handle) error {
	switch runtime.GOOS {
	case "darwin":
		return startDarwin(run, h)
	case "windows":
		return startWindows(run, h)
	default:
		return startLinux(gioLaunch, launch, lookupDesktopFile, h)
	}
}

// waitForExit polls isGone (which should return true once the process is
// no longer found) up to maxPolls times, sleeping pollInterval between
// attempts. Returns true if the process exited within the window.
func waitForExit(sleep func(time.Duration), isGone func() (bool, error)) bool {
	for i := 0; i < maxPolls; i++ {
		gone, err := isGone()
		if err == nil && gone {
			return true
		}
		if i < maxPolls-1 {
			sleep(pollInterval)
		}
	}
	return false
}

// --- darwin ---

func stopDarwin(run CommandRunner, runBounded TimeoutRunner, sleep func(time.Duration), name string) (*Handle, error) {
	pids, err := livePIDs(run, name)
	if err != nil {
		return nil, err
	}
	if len(pids) == 0 {
		return &Handle{running: false}, nil
	}
	handle := &Handle{running: true, processName: name}

	// Graceful quit first, so Desktop closes its session files cleanly
	// rather than being cut off mid-write. Bounded by gracePeriod: an Apple
	// Event to an unresponsive app can itself block far longer than that
	// (its own default timeout is much longer than ours), which would
	// otherwise starve the polling/force-kill fallback below of the
	// ~gracePeriod it's promised to run within.
	_, _ = runBounded(gracePeriod, "osascript", "-e", fmt.Sprintf(`tell application "%s" to quit`, name))

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := livePIDs(run, name)
		return len(p) == 0, err
	})
	if !exited {
		remaining, err := livePIDs(run, name)
		if err != nil {
			// The graceful-quit signal was already sent - Desktop may
			// well have exited - but this check can't confirm either way.
			// Return the handle anyway so the caller can still attempt a
			// relaunch instead of being left with neither a
			// confirmed-stopped Desktop nor any way to bring it back.
			return handle, fmt.Errorf("could not verify whether %s exited: %w", name, err)
		}
		if len(remaining) > 0 {
			// Signal the exact PIDs already identified by name+state,
			// never pkill/pgrep's own name matching: -x only requires a
			// full-string match, it doesn't escape regex metacharacters
			// in name, so a configured override like "claude.desktop"
			// would also match an unrelated "claudeXdesktop" process.
			_, _ = run("kill", append([]string{"-9"}, remaining...)...)
			// SIGKILL requests termination but doesn't wait for it, so an
			// immediate single check can still see the process before the
			// kernel finishes tearing it down - poll instead of trusting
			// one snapshot.
			killed := waitForExit(sleep, func() (bool, error) {
				p, err := livePIDs(run, name)
				return len(p) == 0, err
			})
			if !killed {
				remaining, err := livePIDs(run, name)
				if err != nil {
					return handle, fmt.Errorf("could not verify whether %s exited after a force-kill: %w", name, err)
				}
				if len(remaining) > 0 {
					// Confirmed still running: nothing to restart, it
					// never stopped.
					return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
				}
			}
		}
	}

	return handle, nil
}

func startDarwin(run CommandRunner, h *Handle) error {
	_, err := run("open", "-a", h.processName)
	return err
}

// livePIDs returns the PIDs of every process belonging to the invoking
// user and exactly named name, excluding zombies. ps -e lists every user's
// processes; a Desktop instance running as a different user (another login
// session, a service account) is neither this invocation's to stop nor
// safe to signal, so results are restricted to the current UID. A zombie
// (state Z) keeps matching by name forever - until its parent reaps it,
// which some Electron builds never get around to for short-lived helper
// processes - even though it's already dead and can't be signaled or
// relaunched. Without this filter, one stray zombie makes Stop wrongly
// conclude Desktop never exited even after a successful kill.
func livePIDs(run CommandRunner, name string) ([]string, error) {
	// -ww: don't truncate the comm column to terminal width. On Linux comm
	// is already the bare process name (and typically short), but on macOS
	// ps reports comm as the full executable path (e.g.
	// "/Applications/Claude.app/Contents/MacOS/Claude"), which -ww keeps
	// intact so the basename comparison below sees the whole thing.
	out, err := run("ps", "-eo", "pid,stat,uid,comm", "-ww")
	if err != nil {
		return nil, fmt.Errorf("checking for running %s: %w", name, err)
	}
	currentUID := strconv.Itoa(os.Getuid())
	var pids []string
	for _, line := range strings.Split(string(out), "\n") {
		// comm (the last column) can itself contain spaces - a macOS
		// install path like "/Users/Alice Smith/.../Claude", or an
		// unrelated app under "/Applications/Claude Tools/" that must
		// NOT be matched as "Claude". A plain strings.Fields split would
		// either misalign the fixed-position columns before it or
		// silently drop everything after the first space. Take exactly
		// the first 3 whitespace-separated tokens (pid, stat, uid), then
		// treat the remainder of the line, untouched, as comm.
		fields, comm := splitLeadingFields(line, 3)
		if len(fields) < 3 || comm == "" {
			continue
		}
		pid, stat, uid := fields[0], fields[1], fields[2]
		if uid != currentUID || strings.ContainsRune(stat, 'Z') {
			continue
		}
		if !commMatches(run, pid, comm, name) {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

// splitLeadingFields splits line into its first n whitespace-separated
// tokens, returning everything after them (left-trimmed, internal
// whitespace untouched) as rest - unlike strings.Fields, which would also
// split rest on its own internal spaces.
func splitLeadingFields(line string, n int) (fields []string, rest string) {
	rest = line
	for i := 0; i < n; i++ {
		rest = strings.TrimLeft(rest, " \t")
		idx := strings.IndexAny(rest, " \t")
		if idx < 0 {
			fields = append(fields, rest)
			return fields, ""
		}
		fields = append(fields, rest[:idx])
		rest = rest[idx:]
	}
	return fields, strings.TrimLeft(rest, " \t")
}

// commMatches reports whether a process's ps comm field identifies it as
// name. filepath.Base handles macOS reporting comm as a full executable
// path; it's a no-op on an already-bare name (the common Linux case), so
// applying it unconditionally is safe rather than branching on GOOS.
//
// Linux's kernel comm field is hard-limited to 15 bytes (TASK_COMM_LEN),
// so a configured override longer than that (the README documents
// "my-claude-binary", 16 chars, as a valid example) can never match
// exactly here even for the right process - ps -ww only controls output
// column width, not this kernel-level truncation, and nothing on the ps
// side can work around it. When name is that long and comm matches its
// first 15 bytes, confirm via /proc/<pid>/exe (not truncated) instead of
// silently treating Desktop as not running; this is a no-op on macOS
// (comm there is already untruncated, so the exact match above already
// succeeded, and /proc doesn't exist to confirm against anyway).
func commMatches(run CommandRunner, pid, comm, name string) bool {
	candidate := filepath.Base(comm)
	if candidate == name {
		return true
	}
	if len(name) > 15 && candidate == name[:15] {
		return filepath.Base(readlinkExe(run, pid)) == name
	}
	return false
}

// --- windows ---

func stopWindows(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	procs, err := windowsDesktopProcesses(run, name)
	if err != nil {
		return nil, err
	}
	if len(procs) == 0 {
		// Nothing to stop, but --restart-desktop must still guarantee
		// Desktop is running once the sync finishes, regardless of
		// whether it was running before - there's just no live process
		// here to capture a relaunch path from. Look up its installed exe
		// path instead, purely from the app's own package registration,
		// independent of whether anything's currently running - the exact
		// same Start-Process -FilePath mechanism below then relaunches it
		// exactly as it would a path captured from a live process.
		if exePath, err := discoverWindowsInstallPath(run, name); err == nil && exePath != "" {
			return &Handle{running: true, processName: name, exePath: exePath}, nil
		}
		return &Handle{running: false}, nil
	}
	exePath := procs[0].path
	if exePath == "" {
		// Without a relaunch path there's no way for Start to bring the
		// app back - refuse to stop it rather than leave the user without
		// their app even after a successful sync.
		return nil, fmt.Errorf("could not determine the relaunch path for %s, refusing to stop it", name)
	}
	handle := &Handle{running: true, processName: name, exePath: exePath}

	_, _ = run("taskkill", windowsKillArgs(procs)...)

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := windowsDesktopProcesses(run, name)
		return len(p) == 0, err
	})
	if !exited {
		remaining, err := windowsDesktopProcesses(run, name)
		if err != nil {
			// taskkill was already sent - Desktop may well have exited -
			// but this check can't confirm either way. Return the handle
			// anyway so the caller can still attempt a relaunch instead
			// of being left with neither a confirmed-stopped Desktop nor
			// any way to bring it back.
			return handle, fmt.Errorf("could not verify whether %s exited: %w", name, err)
		}
		if len(remaining) > 0 {
			// Never /T: it recursively terminates every descendant of the
			// verified PIDs too, bypassing the ProductName filtering those
			// PIDs were selected with in the first place. A Claude Code
			// CLI session launched beneath Desktop (or claude-sync itself,
			// in some exotic invocation) could otherwise be killed even
			// though it was never one of the verified processes.
			_, _ = run("taskkill", append(windowsKillArgs(remaining), "/F")...)
			// A forceful taskkill doesn't guarantee the process is gone by
			// the time it returns - poll instead of trusting one
			// immediate snapshot.
			killed := waitForExit(sleep, func() (bool, error) {
				p, err := windowsDesktopProcesses(run, name)
				return len(p) == 0, err
			})
			if !killed {
				remaining, err := windowsDesktopProcesses(run, name)
				if err != nil {
					return handle, fmt.Errorf("could not verify whether %s exited after a force-kill: %w", name, err)
				}
				if len(remaining) > 0 {
					// Confirmed still running: nothing to restart, it
					// never stopped.
					return nil, fmt.Errorf("%s.exe is still running after a force-kill attempt", name)
				}
			}
		}
	}

	return handle, nil
}

func startWindows(run CommandRunner, h *Handle) error {
	if h.exePath == "" {
		return fmt.Errorf("no executable path captured for %s, cannot relaunch", h.processName)
	}
	psCmd := fmt.Sprintf("Start-Process -FilePath '%s'", strings.ReplaceAll(h.exePath, "'", "''"))
	_, err := runPowerShell(run, psCmd)
	return err
}

// discoverWindowsInstallPath looks up name's installed exe path from its
// Appx/MSIX package registration, used when it isn't currently running and
// so has no live process to capture a relaunch path from. Get-AppxPackage's
// own -Name match is exact unless the caller includes a wildcard (verified
// live: -Name 'Cl' matched nothing, -Name 'Claude' matched exactly one),
// unlike Get-StartApps' substring match, so no extra exact-match filtering
// is needed here. The package's InstallLocation is searched recursively for
// name.exe rather than assuming a fixed subdirectory, since that layout is
// an internal packaging detail that could change between versions.
func discoverWindowsInstallPath(run CommandRunner, name string) (string, error) {
	escaped := strings.ReplaceAll(name, "'", "''")
	psCmd := fmt.Sprintf(`
$pkg = Get-AppxPackage -Name '%s'
if (-not $pkg) { throw "no installed Appx package found for %s" }
$exe = Get-ChildItem -Path $pkg.InstallLocation -Recurse -Filter '%s.exe' -ErrorAction SilentlyContinue | Select-Object -First 1
if (-not $exe) { throw "no %s.exe found under the installed package" }
$exe.FullName
`, escaped, escaped, escaped, escaped)
	out, err := runPowerShell(run, psCmd)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// windowsProcess identifies one running Desktop process.
type windowsProcess struct {
	pid  string
	path string
}

// windowsDesktopProcesses returns every running process named name that
// isn't the Claude Code CLI. The CLI is also named "claude" (Get-Process
// and taskkill /IM both match names case-insensitively on Windows, so the
// default "Claude" name matches it too), so matching by name alone isn't
// enough. MainWindowHandle looked like the obvious way to tell them apart
// (a CLI session in a terminal has no top-level window of its own) but
// doesn't actually work: verified live against a real Store-installed
// (MSIX) Claude Desktop, every one of its processes reports
// MainWindowHandle 0, same as the CLI - Electron and packaged-app windows
// often aren't owned the way that property expects. The executable's own
// embedded version metadata is reliable instead: Desktop's ProductName is
// "Claude", the CLI's is "Claude Code" (verified against a real install of
// each). Excluding "Claude Code" rather than requiring an exact "Claude"
// match also still works for a custom-branded Desktop build. Returning
// PIDs (rather than just a path) lets callers terminate exactly these
// verified processes via taskkill /PID, never /IM, which would still match
// by name alone and so could just as easily hit the CLI.
//
// Three more things the script is deliberately careful about:
//   - Get-Process's own -Name parameter treats its argument as a wildcard
//     pattern even when single-quoted (quoting only prevents PowerShell
//     variable interpolation, not this), so an override containing "[" or
//     "]" would silently match something else. Filtering by
//     $_.ProcessName -eq instead makes this a literal comparison.
//   - Get-Item has the identical wildcard behavior on its path argument;
//     -LiteralPath avoids it so a CLI installed under a bracketed
//     directory name is still identified correctly instead of failing to
//     resolve (which would leave ProductName null and wrongly pass the
//     "-ne 'Claude Code'" check).
//   - A matching process whose Path or ProductName can't be read at all
//     (e.g. an elevated Desktop instance this invocation can't inspect)
//     must not be silently dropped from the result - that would let
//     stopWindows see an empty set and conclude Desktop isn't running
//     while it still is. throw (caught by runPowerShell's wrapper, which
//     turns it into a real Go error) fails the whole probe instead.
//   - Get-Process with no -IncludeUserName lists every login session on
//     the machine, not just the caller's - restricted via $_.SessionId so
//     another logged-in user's Desktop is never inspected or signaled.
func windowsDesktopProcesses(run CommandRunner, name string) ([]windowsProcess, error) {
	psCmd := fmt.Sprintf(
		// $mySession restricts discovery to the caller's own login
		// session: Get-Process with no -IncludeUserName otherwise returns
		// every session's processes on a multi-user machine, so another
		// logged-in user's Desktop could fail this inspection (aborting
		// this user's sync) or, with sufficient privileges, get its PID
		// signaled - closing that user's app without anything in their
		// session able to relaunch it.
		`$mySession = (Get-Process -Id $PID).SessionId; Get-Process -ErrorAction SilentlyContinue | Where-Object { $_.ProcessName -eq '%s' -and $_.SessionId -eq $mySession } | ForEach-Object { if (-not $_.Path) { throw "cannot read executable path for PID $($_.Id)" }; $product = (Get-Item -LiteralPath $_.Path -ErrorAction Stop).VersionInfo.ProductName; if ($product -ne 'Claude Code') { "$($_.Id)`+"`t"+`$($_.Path)" } }`,
		strings.ReplaceAll(name, "'", "''"),
	)
	out, err := runPowerShell(run, psCmd)
	if err != nil {
		return nil, fmt.Errorf("checking for running %s: %w", name, err)
	}
	var procs []windowsProcess
	for _, line := range strings.Split(string(out), "\n") {
		// Trim only a trailing \r (Windows line endings) - a blanket
		// TrimSpace would also strip a legitimately empty trailing Path
		// field (rare, but possible if PowerShell can't read it for a
		// protected process), making that line indistinguishable from one
		// with no tab at all.
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		pid := strings.TrimSpace(parts[0])
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		procs = append(procs, windowsProcess{pid: pid, path: strings.TrimRight(parts[1], "\r")})
	}
	return procs, nil
}

// windowsKillArgs builds "/PID <id>" pairs for taskkill, one per process.
func windowsKillArgs(procs []windowsProcess) []string {
	args := make([]string, 0, len(procs)*2)
	for _, p := range procs {
		args = append(args, "/PID", p.pid)
	}
	return args
}

// --- linux ---

func stopLinux(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	pids, err := livePIDs(run, name)
	if err != nil {
		return nil, err
	}
	if len(pids) == 0 {
		return &Handle{running: false}, nil
	}
	exePath := readlinkExe(run, pids[0])
	if exePath == "" {
		// Without a relaunch path there's no way for Start to bring the
		// app back - refuse to stop it rather than leave the user without
		// their app even after a successful sync.
		return nil, fmt.Errorf("could not determine the relaunch path for %s, refusing to stop it", name)
	}
	args := procArgs(run, pids[0])
	env := procEnviron(run, pids[0])
	handle := &Handle{running: true, processName: name, exePath: exePath, args: args, env: env}

	// Signal the exact PIDs already identified by name+state, never
	// pkill/pgrep's own name matching: -x only requires a full-string
	// match, it doesn't escape regex metacharacters in name, so a
	// configured override like "claude.desktop" would also match an
	// unrelated "claudeXdesktop" process.
	_, _ = run("kill", append([]string{"-TERM"}, pids...)...)

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := livePIDs(run, name)
		return len(p) == 0, err
	})
	if !exited {
		remaining, err := livePIDs(run, name)
		if err != nil {
			// The TERM signal was already sent - Desktop may well have
			// exited - but this check can't confirm either way. Return
			// the handle anyway so the caller can still attempt a
			// relaunch instead of being left with neither a
			// confirmed-stopped Desktop nor any way to bring it back.
			return handle, fmt.Errorf("could not verify whether %s exited: %w", name, err)
		}
		if len(remaining) > 0 {
			_, _ = run("kill", append([]string{"-9"}, remaining...)...)
			// SIGKILL requests termination but doesn't wait for it, so an
			// immediate single check can still see the process before the
			// kernel finishes tearing it down - poll instead of trusting
			// one snapshot.
			killed := waitForExit(sleep, func() (bool, error) {
				p, err := livePIDs(run, name)
				return len(p) == 0, err
			})
			if !killed {
				remaining, err := livePIDs(run, name)
				if err != nil {
					return handle, fmt.Errorf("could not verify whether %s exited after a force-kill: %w", name, err)
				}
				if len(remaining) > 0 {
					// Confirmed still running: nothing to restart, it
					// never stopped.
					return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
				}
			}
		}
	}

	return handle, nil
}

func startLinux(gioLaunch GioLauncher, launch Launcher, lookupDesktopFile DesktopFileLookup, h *Handle) error {
	if h.exePath == "" {
		return fmt.Errorf("no executable path captured for %s, cannot relaunch", h.processName)
	}

	// h.exePath comes from readlink -f /proc/<pid>/exe, which resolves
	// through any launcher wrapper script straight to the final binary
	// actually running - skipping whatever setup that wrapper does before
	// it execs that binary (verified live: claude-desktop-unofficial's own
	// wrapper does a display check, env setup, logging, AND cleans up a
	// stale single-instance lock file before relaunching - without that
	// last step, the fresh process can find the old, not-yet-cleared lock
	// and exit immediately assuming another instance is already running,
	// silently, since nothing captures the relaunched process's output).
	// A .desktop entry whose Exec= command is exactly processName is the
	// same wrapper a user would normally launch by name or from their
	// desktop environment's own app menu; gio launch activates it exactly
	// the way that desktop environment would, redoing all of that setup
	// from scratch rather than replaying state that may already be stale.
	// h.env is passed through for the same reason Launcher's own env
	// param is below: from a plain SSH session, gio - and whatever it
	// launches, if it isn't D-Bus-activatable and so runs as gio's direct
	// child - would otherwise get claude-sync's own environment instead
	// of the graphical session's.
	if gioLaunch != nil && lookupDesktopFile != nil {
		if desktopFile, err := lookupDesktopFile(h.processName); err == nil && desktopFile != "" {
			if err := gioLaunch(desktopFile, h.env); err == nil {
				return nil
			}
		}
	}

	return launch(h.exePath, h.args, h.env)
}

// readlinkExe best-effort resolves /proc/<pid>/exe. A failure here (e.g.
// permissions) just means Start won't be able to relaunch Desktop - it
// doesn't block stopping it.
func readlinkExe(run CommandRunner, pid string) string {
	if _, err := strconv.Atoi(pid); err != nil {
		return ""
	}
	out, err := run("readlink", "-f", "/proc/"+pid+"/exe")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// procArgs best-effort returns the live process's own argv[1:] from
// /proc/<pid>/cmdline, so Start relaunches it with the same flags it was
// actually running with (e.g. the sandbox/display flags an Electron
// launcher script builds dynamically) rather than bare.
func procArgs(run CommandRunner, pid string) []string {
	cmdline := readProcNulList(run, pid, "cmdline")
	if len(cmdline) <= 1 {
		return nil
	}
	return cmdline[1:]
}

// procEnviron best-effort returns a live process's own environment, so
// Start relaunches it with the session state (e.g. DISPLAY) it actually
// had, not whatever claude-sync itself happens to be running under (e.g. a
// plain SSH session). Chromium/Electron processes scrub their own envp
// after startup for security, which makes /proc/<pid>/environ read back as
// all-NUL (a list of empty lines, not an error) - so when that happens,
// fall back to the parent process, which is normally the launcher script
// that spawned it and doesn't scrub its own environment.
func procEnviron(run CommandRunner, pid string) []string {
	if env := meaningfulLines(readProcNulList(run, pid, "environ")); env != nil {
		return env
	}
	if ppid := procPPID(run, pid); ppid != "" {
		return meaningfulLines(readProcNulList(run, ppid, "environ"))
	}
	return nil
}

// meaningfulLines drops blank entries and reports nil if nothing is left,
// so a scrubbed-environ result (all blank) is indistinguishable from "no
// data" to callers deciding whether to fall back.
func meaningfulLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// procPPID best-effort returns pid's parent PID, or "" if it can't be
// determined.
func procPPID(run CommandRunner, pid string) string {
	out, err := run("ps", "-o", "ppid=", "-p", pid)
	if err != nil {
		return ""
	}
	ppid := strings.TrimSpace(string(out))
	if _, err := strconv.Atoi(ppid); err != nil {
		return ""
	}
	return ppid
}

// readProcNulList best-effort reads a NUL-separated /proc/<pid>/<field>
// file (cmdline or environ) and splits it into its component strings. A
// failure here (e.g. permissions, or the process already gone) just means
// Start relaunches with less fidelity - it never blocks stopping Desktop.
func readProcNulList(run CommandRunner, pid, field string) []string {
	if _, err := strconv.Atoi(pid); err != nil {
		return nil
	}
	// Read the raw NUL-separated bytes and split only on NUL - translating
	// to newlines first (as this used to, via `tr '\0' '\n'`) would also
	// turn any literal newline already inside an argument or environment
	// value (e.g. a multi-line exported value, or a Bash function
	// definition carried in the environment) into a second split point,
	// truncating that entry.
	out, err := run("cat", "/proc/"+pid+"/"+field)
	if err != nil {
		return nil
	}
	raw := strings.TrimSuffix(string(out), "\x00")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\x00")
}
