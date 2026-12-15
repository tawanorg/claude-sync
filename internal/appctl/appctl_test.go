package appctl

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// decodedPowerShellScript reverses encodePowerShellCommand on the
// -EncodedCommand argument of a powershell call, so tests can assert on the
// actual script content instead of a base64 blob.
func decodedPowerShellScript(t *testing.T, args []string) string {
	t.Helper()
	for i, a := range args {
		if a == "-EncodedCommand" && i+1 < len(args) {
			raw, err := base64.StdEncoding.DecodeString(args[i+1])
			if err != nil {
				t.Fatalf("-EncodedCommand argument is not valid base64: %v", err)
			}
			u16 := make([]uint16, len(raw)/2)
			for j := range u16 {
				u16[j] = uint16(raw[j*2]) | uint16(raw[j*2+1])<<8
			}
			return string(utf16.Decode(u16))
		}
	}
	t.Fatalf("no -EncodedCommand argument found in %v", args)
	return ""
}

// psLine formats one row the way `ps -eo pid,stat,comm -ww` would.
// psLine formats one row the way `ps -eo pid,stat,uid,comm -ww` would, for
// a process owned by the current user (livePIDs filters on UID, so tests
// must use the real one to be seen at all).
func psLine(pid, stat, comm string) string {
	return fmt.Sprintf("%s %s %d %s", pid, stat, os.Getuid(), comm)
}

// psLineOtherUser is psLine for a process owned by a different user -
// livePIDs must never match these.
func psLineOtherUser(pid, stat, comm string) string {
	return fmt.Sprintf("%s %s %d %s", pid, stat, os.Getuid()+1, comm)
}

type call struct {
	name string
	args []string
}

// fakeRunner replays pre-programmed outputs/errors per command name, in
// call order, so tests can simulate a process disappearing after a few
// polls without spawning anything real.
type fakeRunner struct {
	calls     []call
	responses map[string][][]byte
	errs      map[string][]error
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{responses: map[string][][]byte{}, errs: map[string][]error{}}
}

func (f *fakeRunner) queue(name string, out []byte, err error) {
	f.responses[name] = append(f.responses[name], out)
	f.errs[name] = append(f.errs[name], err)
}

func (f *fakeRunner) run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{name, args})
	var out []byte
	if q := f.responses[name]; len(q) > 0 {
		out = q[0]
		f.responses[name] = q[1:]
	}
	var err error
	if q := f.errs[name]; len(q) > 0 {
		err = q[0]
		f.errs[name] = q[1:]
	}
	return out, err
}

// runBounded adapts fakeRunner to TimeoutRunner. Tests are synchronous and
// instant, so the timeout itself is never meaningful here - only that the
// right command/args were sent.
func (f *fakeRunner) runBounded(_ time.Duration, name string, args ...string) ([]byte, error) {
	return f.run(name, args...)
}

func (f *fakeRunner) countCalls(name string) int {
	n := 0
	for _, c := range f.calls {
		if c.name == name {
			n++
		}
	}
	return n
}

func noSleep(time.Duration) {}

// withSinglePoll shrinks maxPolls to 1 for the duration of a test, so a
// "still running" response given to waitForExit causes it to give up
// (and move on to a force-kill) after exactly one check, instead of the
// ~32 checks production waits through.
func withSinglePoll(t *testing.T) {
	old := maxPolls
	maxPolls = 1
	t.Cleanup(func() { maxPolls = old })
}

// --- darwin ---

func TestStopDarwin_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(""), nil)

	h, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false")
	}
	if f.countCalls("osascript") != 0 {
		t.Fatalf("should not attempt quit when Desktop isn't running")
	}
}

func TestStopDarwin_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // initial check: running
	f.queue("osascript", nil, nil)                            // quit
	f.queue("ps", []byte(""), nil)                            // poll: exited

	h, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true (Desktop was running before Stop)")
	}
	if f.countCalls("kill") != 0 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
}

// The graceful quit must go through the bounded runner, sharing gracePeriod
// as its own deadline - an Apple Event to an unresponsive app can otherwise
// itself block far longer than that.
func TestStopDarwin_GracefulQuitIsBounded(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil)
	f.queue("osascript", nil, nil)
	f.queue("ps", []byte(""), nil)

	if _, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, c := range f.calls {
		if c.name == "osascript" {
			return
		}
	}
	t.Fatalf("expected an osascript call via the bounded runner")
}

func TestStopDarwin_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // initial check: running
	f.queue("osascript", nil, nil)                            // quit (ignored by app)
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // poll: still running -> grace period expires
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // re-check to get the PIDs to signal
	f.queue("kill", nil, nil)                                 // force kill
	f.queue("ps", []byte(""), nil)                            // verify: gone

	h, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("kill") != 1 {
		t.Fatalf("expected exactly one force-kill attempt, got %d", f.countCalls("kill"))
	}
	// Signaled by PID, never by name - pkill/pgrep's own name matching
	// doesn't escape regex metacharacters in a configured override.
	for _, c := range f.calls {
		if c.name == "kill" {
			joined := strings.Join(c.args, " ")
			if !strings.Contains(joined, "-9") || !strings.Contains(joined, "123") {
				t.Fatalf("expected `kill -9 123`, got args %v", c.args)
			}
			if strings.Contains(joined, "Claude") {
				t.Fatalf("kill should signal PIDs, not the process name: %v", c.args)
			}
		}
	}
}

func TestStopDarwin_StillRunningAfterForceKill(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // initial: running
	f.queue("osascript", nil, nil)
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // poll: still running
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // re-check to get the PIDs to signal
	f.queue("kill", nil, nil)
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // post-force-kill poll: still running
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // verify: still running

	_, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected an error when Desktop survives a force-kill")
	}
}

func TestStopDarwin_PsErrorPropagates(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", nil, fmt.Errorf("ps: command not found"))

	_, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected an error to propagate when ps itself fails")
	}
}

// If the exit-check after the graceful quit fails transiently (not because
// Desktop is still running, but because the check itself errored), the
// quit signal was already sent and Desktop may well have exited. Stop must
// still return a usable handle alongside the error, so the caller can
// attempt a relaunch instead of being left with neither a confirmed-stopped
// Desktop nor any way to bring it back.
func TestStopDarwin_PreservesHandleWhenVerificationFails(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // initial: running
	f.queue("osascript", nil, nil)
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // poll: still running -> grace period expires
	f.queue("ps", nil, fmt.Errorf("ps: transient failure"))   // re-check to get the PIDs to signal fails

	h, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected the verification error to propagate")
	}
	if h == nil || !h.running {
		t.Fatalf("expected a usable handle despite the verification error, got %+v", h)
	}
}

// TestStopDarwin_IgnoresZombiesAfterForceKill reproduces the real bug found
// testing on jumpbox: a zombie (state Z) keeps matching by name forever
// since nothing reaps it, so after the live process is genuinely
// force-killed, a naive name match still finds the zombie and wrongly
// reports Desktop as still running.
func TestStopDarwin_IgnoresZombiesAfterForceKill(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	live := psLine("1", "Sl", "Claude")
	zombie := psLine("2", "Z", "Claude")
	f.queue("ps", []byte(live+"\n"+zombie), nil) // initial: live + a stray zombie
	f.queue("osascript", nil, nil)
	f.queue("ps", []byte(live+"\n"+zombie), nil) // poll: live one hasn't exited yet
	f.queue("ps", []byte(live+"\n"+zombie), nil) // re-check to get the PIDs to signal
	f.queue("kill", nil, nil)                    // force kill
	f.queue("ps", []byte(zombie), nil)           // verify: live one is gone, zombie lingers forever

	h, err := stopDarwin(f.run, f.runBounded, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: a lingering zombie should not count as still running: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("kill") != 1 {
		t.Fatalf("expected a force-kill attempt, got %d", f.countCalls("kill"))
	}
}

// On macOS, ps reports comm as the full executable path for many apps
// (e.g. "/Applications/Claude.app/Contents/MacOS/Claude"), not the bare
// name - livePIDs must compare basenames, or it would wrongly conclude
// Desktop is never running at all.
func TestLivePIDs_MatchesDarwinFullPathComm(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "/Applications/Claude.app/Contents/MacOS/Claude")), nil)

	pids, err := livePIDs(f.run, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pids) != 1 || pids[0] != "123" {
		t.Fatalf("pids = %v, want [123]", pids)
	}
}

// A macOS install path containing spaces (e.g. a per-user home directory
// like "/Users/Alice Smith/...") must survive intact: a naive
// strings.Fields split on the whole ps line would misalign the
// fixed-position pid/stat/uid columns, or truncate comm at the first space.
func TestLivePIDs_PreservesSpacesInComm(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "/Users/Alice Smith/Applications/Claude.app/Contents/MacOS/Claude")), nil)

	pids, err := livePIDs(f.run, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pids) != 1 || pids[0] != "123" {
		t.Fatalf("pids = %v, want [123]", pids)
	}
}

// An unrelated app whose own path happens to contain "Claude" as a path
// segment, not as its basename, must never match.
func TestLivePIDs_DoesNotMatchUnrelatedAppWithClaudeInPath(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "/Applications/Claude Tools/Contents/MacOS/Helper")), nil)

	pids, err := livePIDs(f.run, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pids) != 0 {
		t.Fatalf("pids = %v, want none (basename is Helper, not Claude)", pids)
	}
}

// ps -e lists every user's processes; a Desktop instance running as a
// different user is neither this invocation's to stop nor safe to signal.
func TestLivePIDs_ExcludesOtherUsersProcesses(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLineOtherUser("123", "Sl", "Claude")), nil)

	pids, err := livePIDs(f.run, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pids) != 0 {
		t.Fatalf("pids = %v, want none (process belongs to a different user)", pids)
	}
}

// Linux's kernel comm field is hard-limited to 15 bytes, so a configured
// override longer than that (the README's own example, "my-claude-binary",
// is 16 chars) can never match comm exactly even for the right process.
// livePIDs must confirm via the untruncated /proc/<pid>/exe instead of
// treating Desktop as not running.
func TestLivePIDs_ResolvesExeForLongOverrideName(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "my-claude-binar")), nil) // kernel-truncated to 15 bytes
	f.queue("readlink", []byte("/usr/bin/my-claude-binary\n"), nil)

	pids, err := livePIDs(f.run, "my-claude-binary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pids) != 1 || pids[0] != "123" {
		t.Fatalf("pids = %v, want [123]", pids)
	}
}

// A different long-named process that happens to share the same truncated
// 15-byte comm prefix must not be mistaken for the configured override.
func TestLivePIDs_RejectsDifferentLongNameSharingTruncatedPrefix(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "my-claude-binar")), nil)
	f.queue("readlink", []byte("/usr/bin/my-claude-binary-unrelated\n"), nil)

	pids, err := livePIDs(f.run, "my-claude-binary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pids) != 0 {
		t.Fatalf("pids = %v, want none (exe basename doesn't actually match)", pids)
	}
}

func TestStartDarwin(t *testing.T) {
	f := newFakeRunner()
	h := &Handle{running: true, processName: "Claude"}

	if err := startDarwin(f.run, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0].name != "open" {
		t.Fatalf("expected a single 'open' call, got %v", f.calls)
	}
	if got := strings.Join(f.calls[0].args, " "); got != "-a Claude" {
		t.Fatalf("unexpected args: %q", got)
	}
}

// --- windows ---

// windowsProcLine formats one line the way windowsDesktopProcesses expects
// from its PowerShell probe: "<pid>\t<path>".
func windowsProcLine(pid, path string) string {
	return pid + "\t" + path
}

func TestStopWindows_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(""), nil)         // windowsDesktopProcesses: nothing running
	f.queue("powershell", nil, fmt.Errorf("none")) // discoverWindowsInstallPath: no package found either

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false when nothing was running and no install path could be discovered")
	}
	if f.countCalls("taskkill") != 0 {
		t.Fatalf("should not attempt taskkill when Desktop isn't running")
	}
}

// TestStopWindows_NotRunningDiscoversInstallPath guards the actual fix: a
// user confirmed live that when nothing was running before
// --restart-desktop, nothing started afterward either. That's Start's
// documented no-op for a Handle with running=false - by design, since
// there's no live process to capture a relaunch path from - but
// --restart-desktop is meant to guarantee Desktop is running once the sync
// finishes regardless of whether it was before. When nothing's running,
// Stop must still look up a launch target (the installed exe path, from
// the app's own Appx package registration) instead of giving up.
func TestStopWindows_NotRunningDiscoversInstallPath(t *testing.T) {
	f := newFakeRunner()
	exe := `C:\Program Files\WindowsApps\Claude_19.9903.1.0_x64__pzs8sxrjxfjjc\app\claude.exe`
	f.queue("powershell", []byte(""), nil)       // windowsDesktopProcesses: nothing running
	f.queue("powershell", []byte(exe+"\n"), nil) // discoverWindowsInstallPath

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true so Start actually launches Desktop")
	}
	if h.exePath != exe {
		t.Fatalf("exePath = %q, want the discovered install path %q", h.exePath, exe)
	}
	if f.countCalls("taskkill") != 0 {
		t.Fatalf("should not attempt taskkill when Desktop isn't running")
	}
}

func TestStopWindows_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	exe := `C:\Program Files\Claude\Claude.exe`
	f.queue("powershell", []byte(windowsProcLine("1234", exe)), nil) // initial check
	f.queue("taskkill", nil, nil)                                    // graceful
	f.queue("powershell", []byte(""), nil)                           // poll: exited

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running || h.exePath != exe {
		t.Fatalf("expected running=true with a captured exe path, got %+v", h)
	}
	if f.countCalls("taskkill") != 1 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
	// Killed by verified PID, never /IM - taskkill /IM matches by name
	// case-insensitively on Windows, which would also hit the Claude Code
	// CLI (claude.exe) if it happened to be running.
	joined := strings.Join(f.calls[len(f.calls)-2].args, " ")
	if !strings.Contains(joined, "/PID 1234") {
		t.Fatalf("expected `taskkill /PID 1234`, got args %q", joined)
	}
	if strings.Contains(joined, "/IM") {
		t.Fatalf("taskkill should never use /IM: %q", joined)
	}
}

func TestStopWindows_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	exe := `C:\Program Files\Claude\Claude.exe`
	f.queue("powershell", []byte(windowsProcLine("1234", exe)), nil) // initial
	f.queue("taskkill", nil, nil)                                    // graceful
	f.queue("powershell", []byte(windowsProcLine("1234", exe)), nil) // poll: still running
	f.queue("powershell", []byte(windowsProcLine("1234", exe)), nil) // re-check to get the PIDs to signal
	f.queue("taskkill", nil, nil)                                    // force
	f.queue("powershell", []byte(""), nil)                           // verify: gone

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.exePath != exe {
		t.Fatalf("exePath = %q, want %q", h.exePath, exe)
	}
	if f.countCalls("taskkill") != 2 {
		t.Fatalf("expected a graceful then a forced taskkill, got %d calls", f.countCalls("taskkill"))
	}
	lastArgs := f.calls[len(f.calls)-2].args // last taskkill call (verify poll is last overall)
	joined := strings.Join(lastArgs, " ")
	if !strings.Contains(joined, "/F") || !strings.Contains(joined, "/PID 1234") {
		t.Fatalf("second taskkill should force-kill the verified PID, got args %v", lastArgs)
	}
	// /T recursively terminates every descendant of the verified PIDs too,
	// bypassing the ProductName filtering those PIDs were selected with -
	// a CLI session (or claude-sync itself) running beneath Desktop could
	// be killed even though it was never one of the verified processes.
	if strings.Contains(joined, "/T") {
		t.Fatalf("taskkill must never use /T, got args %v", lastArgs)
	}
}

// Desktop and the Claude Code CLI can share the same process name on
// Windows (Get-Process/taskkill both match case-insensitively), but a CLI
// session in a terminal has no top-level window of its own. If the probe
// ever returns a process with no path (which windowsDesktopProcesses
// shouldn't for a real GUI process, but guards the contract anyway), Stop
// must refuse to proceed rather than relaunch nothing.
func TestStopWindows_RefusesWithoutExePath(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(windowsProcLine("1234", "")), nil)

	_, err := stopWindows(f.run, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected an error when no relaunch path was captured")
	}
	if f.countCalls("taskkill") != 0 {
		t.Fatalf("should not terminate Desktop without a captured relaunch path")
	}
}

func TestStartWindows_NoExePath(t *testing.T) {
	h := &Handle{running: true, processName: "Claude"}
	if err := startWindows(nil, h); err == nil {
		t.Fatalf("expected an error when no exe path was captured")
	}
}

func TestStartWindows(t *testing.T) {
	f := newFakeRunner()
	h := &Handle{running: true, processName: "Claude", exePath: `C:\Program Files\Claude\Claude.exe`}

	if err := startWindows(f.run, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0].name != "powershell" {
		t.Fatalf("expected a single 'powershell' call, got %v", f.calls)
	}
	script := decodedPowerShellScript(t, f.calls[0].args)
	if !strings.Contains(script, "Start-Process") || !strings.Contains(script, h.exePath) {
		t.Fatalf("unexpected powershell script: %q", script)
	}
}

// TestDiscoverWindowsInstallPath_SearchesInstallLocationForExe guards the
// discovery logic's actual PowerShell script: it must resolve the package
// by exact name via Get-AppxPackage (verified live: unlike Get-StartApps,
// -Name 'Cl' alone matched nothing, so no extra exact-match filtering is
// needed here) and then search its InstallLocation for name.exe rather
// than assuming a fixed subdirectory, since that internal layout could
// change between versions.
func TestDiscoverWindowsInstallPath_SearchesInstallLocationForExe(t *testing.T) {
	f := newFakeRunner()
	exe := `C:\Program Files\WindowsApps\Claude_19.9903.1.0_x64__pzs8sxrjxfjjc\app\claude.exe`
	f.queue("powershell", []byte(exe+"\n"), nil)

	got, err := discoverWindowsInstallPath(f.run, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != exe {
		t.Fatalf("got %q, want %q", got, exe)
	}
	script := decodedPowerShellScript(t, f.calls[0].args)
	if !strings.Contains(script, "Get-AppxPackage") || !strings.Contains(script, "InstallLocation") || !strings.Contains(script, "Claude.exe") {
		t.Fatalf("script must resolve the package then search its InstallLocation for the exe: %q", script)
	}
}

// windowsDesktopProcesses' own PowerShell probe must filter on the
// executable's ProductName metadata - this guards the command text itself,
// since the fake runner can't exercise real PowerShell/Get-Process/Get-Item
// semantics.
//
// MainWindowHandle looked like the right way to exclude the Claude Code
// CLI, but doesn't actually work: verified live against a real
// Store-installed Claude Desktop, every one of its processes reports
// MainWindowHandle 0. This guards against reintroducing it; the probe must
// filter on the executable's own ProductName metadata instead.
func TestWindowsDesktopProcesses_ExcludesCLIByProductName(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(windowsProcLine("1234", `C:\Program Files\Claude\Claude.exe`)), nil)

	if _, err := windowsDesktopProcesses(f.run, "Claude"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	script := decodedPowerShellScript(t, f.calls[0].args)
	if !strings.Contains(script, "ProductName") || !strings.Contains(script, "Claude Code") {
		t.Fatalf("expected the probe to filter on ProductName != 'Claude Code', got %q", script)
	}
	if strings.Contains(script, "MainWindowHandle") {
		t.Fatalf("MainWindowHandle doesn't reliably distinguish Desktop from the CLI (verified against a real MSIX install) and must not be used: %q", script)
	}
}

func TestWindowsDesktopProcesses_ParsesMultipleLines(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(
		windowsProcLine("1234", `C:\Program Files\Claude\Claude.exe`)+"\n"+
			windowsProcLine("5678", `C:\Program Files\Claude\Claude.exe`),
	), nil)

	procs, err := windowsDesktopProcesses(f.run, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(procs) != 2 || procs[0].pid != "1234" || procs[1].pid != "5678" {
		t.Fatalf("procs = %+v, want pids [1234 5678]", procs)
	}
}

// Get-Process -Name and Get-Item both treat their argument as a wildcard
// pattern even when single-quoted - quoting only prevents PowerShell
// variable interpolation, not this. The probe must use -eq against
// ProcessName and -LiteralPath against the executable path, neither of
// which this guards directly (the fake runner can't exercise real
// PowerShell wildcard semantics), but it does guard the script text itself
// against reintroducing -Name/bare Get-Item.
func TestWindowsDesktopProcesses_UsesLiteralMatchingNotWildcards(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(windowsProcLine("1234", `C:\Program Files\Claude\Claude.exe`)), nil)

	if _, err := windowsDesktopProcesses(f.run, "Claude[1]"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	script := decodedPowerShellScript(t, f.calls[0].args)
	if strings.Contains(script, "Get-Process -Name") {
		t.Fatalf("Get-Process -Name treats its argument as a wildcard even when quoted; must filter via ProcessName -eq instead: %q", script)
	}
	if !strings.Contains(script, "ProcessName -eq") {
		t.Fatalf("expected an exact ProcessName -eq comparison, got %q", script)
	}
	if !strings.Contains(script, "-LiteralPath") {
		t.Fatalf("expected Get-Item -LiteralPath (plain Get-Item also treats its argument as a wildcard), got %q", script)
	}
	// The configured name must still reach the script as a literal value,
	// brackets and all - substituting it into the -eq comparison is safe
	// regardless, since -eq never does wildcard matching.
	if !strings.Contains(script, "Claude[1]") {
		t.Fatalf("expected the literal configured name in the script, got %q", script)
	}
}

// A matching process whose Path or ProductName can't be read at all (e.g.
// an elevated Desktop instance this invocation can't inspect) must fail
// the whole probe, not be silently dropped - otherwise stopWindows sees an
// empty result and concludes Desktop isn't running while it still is.
func TestWindowsDesktopProcesses_FailsClosedOnUnreadableProcess(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", nil, fmt.Errorf("exit status 1")) // the script's own `throw` surfaces as a nonzero exit

	if _, err := windowsDesktopProcesses(f.run, "Claude"); err == nil {
		t.Fatalf("expected an error instead of silently returning an empty/partial result")
	}
}

// Get-Process with no -IncludeUserName lists every login session on a
// multi-user machine, not just the caller's - another logged-in user's
// Desktop must never be inspected or signaled from here. The fake runner
// can't exercise real multi-session semantics, so this guards the script
// text itself against reintroducing an unrestricted Get-Process call.
func TestWindowsDesktopProcesses_RestrictsToCallersSession(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(windowsProcLine("1234", `C:\Program Files\Claude\Claude.exe`)), nil)

	if _, err := windowsDesktopProcesses(f.run, "Claude"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	script := decodedPowerShellScript(t, f.calls[0].args)
	if !strings.Contains(script, "SessionId") {
		t.Fatalf("expected the probe to restrict matches to the caller's own SessionId, got %q", script)
	}
}

// --- linux ---

func TestStopLinux_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(""), nil)

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false")
	}
	if f.countCalls("kill") != 0 {
		t.Fatalf("should not attempt kill when Desktop isn't running")
	}
}

func TestStopLinux_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil) // initial
	f.queue("readlink", []byte("/usr/bin/claude-desktop\n"), nil)
	f.queue("cat", []byte("claude-desktop\x00--no-sandbox\x00"), nil) // cmdline
	f.queue("cat", []byte("DISPLAY=:1\x00HOME=/home/user\x00"), nil)  // environ
	f.queue("kill", nil, nil)                                         // SIGTERM
	f.queue("ps", []byte(""), nil)                                    // poll: exited

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running || h.exePath != "/usr/bin/claude-desktop" {
		t.Fatalf("unexpected handle: %+v", h)
	}
	if got := strings.Join(h.args, ","); got != "--no-sandbox" {
		t.Fatalf("args = %q, want [--no-sandbox]", got)
	}
	if got := strings.Join(h.env, ","); got != "DISPLAY=:1,HOME=/home/user" {
		t.Fatalf("env = %q, want [DISPLAY=:1 HOME=/home/user]", got)
	}
	if f.countCalls("kill") != 1 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
	joined := strings.Join(f.calls[len(f.calls)-2].args, " ")
	if !strings.Contains(joined, "-TERM") || !strings.Contains(joined, "456") {
		t.Fatalf("expected `kill -TERM 456`, got args %q", joined)
	}
	if strings.Contains(joined, "claude-desktop") {
		t.Fatalf("kill should signal PIDs, not the process name: %q", joined)
	}
}

// A literal newline embedded in a captured argument or environment value
// (e.g. a multi-line exported value, or a Bash function definition carried
// in the environment) must survive intact - splitting on NUL only, never on
// newline, is what readProcNulList switched to for exactly this.
func TestReadProcNulList_PreservesEmbeddedNewlines(t *testing.T) {
	f := newFakeRunner()
	f.queue("cat", []byte("DESKTOP_VALUE=first\nsecond\x00OTHER=x\x00"), nil)

	got := readProcNulList(f.run, "123", "environ")
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %q", len(got), got)
	}
	if got[0] != "DESKTOP_VALUE=first\nsecond" {
		t.Fatalf("embedded newline was not preserved: %q", got[0])
	}
	if got[1] != "OTHER=x" {
		t.Fatalf("got[1] = %q, want %q", got[1], "OTHER=x")
	}
}

// TestStopLinux_FallsBackToParentEnvWhenScrubbed reproduces the second bug
// found live on jumpbox, after the args/env capture was added: Chromium
// (which claude-desktop-unofficial is built on) scrubs its own envp after
// startup for security, so /proc/<pid>/environ for the live Electron
// process reads back as all-NUL. Capturing that gave Start an "environment"
// with no real variables, so DISPLAY was still missing on relaunch even
// with the fix in place. The parent process (the wrapper script that
// launched it) doesn't scrub its own environment, so procEnviron must fall
// back to it.
func TestStopLinux_FallsBackToParentEnvWhenScrubbed(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("8450", "Sl", "claude-desktop")), nil) // initial
	f.queue("readlink", []byte("/usr/lib/claude-desktop-unofficial/claude-desktop\n"), nil)
	f.queue("cat", []byte("claude-desktop\x00--no-sandbox\x00"), nil)                                 // cmdline
	f.queue("cat", []byte("\x00\x00\x00"), nil)                                                       // environ: scrubbed, all blank
	f.queue("ps", []byte("8351\n"), nil)                                                              // ppid lookup
	f.queue("cat", []byte("DISPLAY=:1.0\x00DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/dbus-x\x00"), nil) // parent's environ
	f.queue("kill", nil, nil)                                                                         // SIGTERM
	f.queue("ps", []byte(""), nil)                                                                    // poll: exited

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := strings.Join(h.env, ","); got != "DISPLAY=:1.0,DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/dbus-x" {
		t.Fatalf("env = %q, want the parent's environment since the live process's own was scrubbed", got)
	}
}

func TestStopLinux_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil)
	f.queue("readlink", []byte("/usr/bin/claude-desktop\n"), nil)
	f.queue("cat", []byte("claude-desktop\x00"), nil)                 // cmdline
	f.queue("cat", []byte("DISPLAY=:1\x00"), nil)                     // environ
	f.queue("kill", nil, nil)                                         // SIGTERM
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil) // poll: still running
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil) // re-check to get the PIDs to signal
	f.queue("kill", nil, nil)                                         // SIGKILL
	f.queue("ps", []byte(""), nil)                                    // verify: gone

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("kill") != 2 {
		t.Fatalf("expected SIGTERM then SIGKILL, got %d kill calls", f.countCalls("kill"))
	}
	lastKillArgs := f.calls[len(f.calls)-2].args
	if !strings.Contains(strings.Join(lastKillArgs, " "), "-9") {
		t.Fatalf("second kill should be -9, got args %v", lastKillArgs)
	}
}

// TestStopLinux_IgnoresZombiesAfterForceKill reproduces the exact scenario
// hit testing on jumpbox: claude-desktop-unofficial (an Electron app) left
// several zombie helper processes behind from earlier runs. A naive
// `pgrep -x claude-desktop` matches those zombies forever, so even after
// the real, live instance was successfully SIGKILLed, the old code
// reported "still running after a force-kill attempt" - a false positive
// that left Stop returning an error and Start never relaunching Desktop.
func TestStopLinux_IgnoresZombiesAfterForceKill(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	live := psLine("5525", "Sl", "claude-desktop")
	zombie := psLine("1811", "Z", "claude-desktop")
	f.queue("ps", []byte(live+"\n"+zombie), nil) // initial: live + stray zombies from earlier runs
	f.queue("readlink", []byte("/usr/lib/claude-desktop-unofficial/claude-desktop\n"), nil)
	f.queue("cat", []byte("claude-desktop\x00"), nil) // cmdline
	f.queue("cat", []byte("DISPLAY=:1\x00"), nil)     // environ
	f.queue("kill", nil, nil)                         // SIGTERM
	f.queue("ps", []byte(live+"\n"+zombie), nil)      // poll: live one hasn't exited yet
	f.queue("ps", []byte(live+"\n"+zombie), nil)      // re-check to get the PIDs to signal
	f.queue("kill", nil, nil)                         // SIGKILL
	f.queue("ps", []byte(zombie), nil)                // verify: live one is dead, zombie lingers forever

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: a lingering zombie should not count as still running: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("kill") != 2 {
		t.Fatalf("expected SIGTERM then SIGKILL, got %d kill calls", f.countCalls("kill"))
	}
}

// TestStopLinux_PicksLivePIDNotZombieForExePath guards the other half of
// the same bug: the PID used to resolve /proc/<pid>/exe for relaunching
// must be a live process, not a zombie that happens to sort first (a
// zombie's /proc/<pid>/exe is gone, so readlink on it would silently
// return "" and break Start).
func TestStopLinux_PicksLivePIDNotZombieForExePath(t *testing.T) {
	zombie := psLine("1", "Z", "claude-desktop") // listed before the live one
	live := psLine("5525", "Sl", "claude-desktop")
	f := newFakeRunner()
	f.queue("ps", []byte(zombie+"\n"+live), nil)
	f.queue("readlink", []byte("/usr/lib/claude-desktop-unofficial/claude-desktop\n"), nil)
	f.queue("cat", []byte("claude-desktop\x00"), nil)
	f.queue("cat", []byte("DISPLAY=:1\x00"), nil)
	f.queue("kill", nil, nil)
	f.queue("ps", []byte(""), nil)

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	readlinkArgs := strings.Join(f.calls[1].args, " ")
	if !strings.Contains(readlinkArgs, "/5525/") {
		t.Fatalf("expected readlink to target the live PID 5525, got args %q", readlinkArgs)
	}
	if h.exePath == "" {
		t.Fatalf("expected a resolved exe path")
	}
}

// If the relaunch path can't be resolved at all, Stop must refuse to
// terminate Desktop - doing so anyway would leave the user without their
// app even after a successful sync, since Start would always fail.
func TestStopLinux_RefusesWithoutExePath(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil)
	f.queue("readlink", nil, fmt.Errorf("permission denied"))

	_, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err == nil {
		t.Fatalf("expected an error when no relaunch path was captured")
	}
	if f.countCalls("kill") != 0 {
		t.Fatalf("should not terminate Desktop without a captured relaunch path")
	}
}

// Same as the Darwin case: a verification failure after the TERM signal
// was already sent must not discard the captured relaunch handle.
func TestStopLinux_PreservesHandleWhenVerificationFails(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil)
	f.queue("readlink", []byte("/usr/bin/claude-desktop\n"), nil)
	f.queue("cat", []byte("claude-desktop\x00"), nil)
	f.queue("cat", []byte("DISPLAY=:1\x00"), nil)
	f.queue("kill", nil, nil)                                         // SIGTERM
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil) // poll: still running
	f.queue("ps", nil, fmt.Errorf("ps: transient failure"))           // re-check fails

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err == nil {
		t.Fatalf("expected the verification error to propagate")
	}
	if h == nil || !h.running || h.exePath == "" {
		t.Fatalf("expected a usable handle despite the verification error, got %+v", h)
	}
}

func TestStartLinux_NoExePath(t *testing.T) {
	h := &Handle{running: true, processName: "claude-desktop"}
	if err := startLinux(nil, nil, nil, h); err == nil {
		t.Fatalf("expected an error when no exe path was captured")
	}
}

func TestStartLinux(t *testing.T) {
	h := &Handle{running: true, processName: "claude-desktop", exePath: "/usr/bin/claude-desktop"}
	var launched string
	launch := func(path string, args []string, env []string) error {
		launched = path
		if len(args) != 0 {
			t.Fatalf("expected no args, got %v", args)
		}
		return nil
	}
	noDesktopFile := func(string) (string, error) { return "", fmt.Errorf("not found") }

	if err := startLinux(nil, launch, noDesktopFile, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if launched != h.exePath {
		t.Fatalf("launched %q, want %q", launched, h.exePath)
	}
}

// TestStartLinux_ReplaysCapturedArgsAndEnv guards the fix for the bug found
// live on jumpbox: relaunching with the bare resolved exe path and
// claude-sync's own environment failed instantly (missing DISPLAY, missing
// the sandbox flags the app's launcher script builds dynamically), even
// though the kill itself succeeded. Start must replay what Stop captured
// from the live process, not launch bare - this is the fallback used when
// no .desktop entry is found for processName.
func TestStartLinux_ReplaysCapturedArgsAndEnv(t *testing.T) {
	h := &Handle{
		running:     true,
		processName: "claude-desktop",
		exePath:     "/usr/lib/claude-desktop-unofficial/claude-desktop",
		args:        []string{"--no-sandbox", "--disable-gpu"},
		env:         []string{"DISPLAY=:1", "HOME=/home/user"},
	}
	var gotPath string
	var gotArgs, gotEnv []string
	launch := func(path string, args []string, env []string) error {
		gotPath, gotArgs, gotEnv = path, args, env
		return nil
	}
	noDesktopFile := func(string) (string, error) { return "", fmt.Errorf("not found") }

	if err := startLinux(nil, launch, noDesktopFile, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotPath != h.exePath {
		t.Fatalf("path = %q, want %q", gotPath, h.exePath)
	}
	if strings.Join(gotArgs, ",") != "--no-sandbox,--disable-gpu" {
		t.Fatalf("args = %v, want the captured args replayed exactly", gotArgs)
	}
	if strings.Join(gotEnv, ",") != "DISPLAY=:1,HOME=/home/user" {
		t.Fatalf("env = %v, want the captured env replayed exactly", gotEnv)
	}
}

// TestStartLinux_PrefersDesktopFileOverBareBinary guards the actual fix:
// on a real jumpbox, replaying the captured args/env above still wasn't
// enough - claude-desktop-unofficial's installed launcher wrapper does a
// display check, env setup, logging, AND clears a stale single-instance
// lock file before finally exec'ing the bare binary Stop's readlink
// captures, and none of that survives being replayed as plain args/env (a
// fresh process can find the not-yet-cleared lock and exit immediately,
// assuming another instance is already running). A .desktop entry whose
// Exec= command matches processName is the signal that a proper launcher
// exists; gio launch must be preferred over replaying the bare binary.
func TestStartLinux_PrefersDesktopFileOverBareBinary(t *testing.T) {
	h := &Handle{
		running:     true,
		processName: "claude-desktop",
		exePath:     "/usr/lib/claude-desktop-unofficial/claude-desktop",
		args:        []string{"--no-sandbox"},
		env:         []string{"DISPLAY=:1"},
	}
	desktopFile := "/home/user/.local/share/applications/claude-desktop-safe.desktop"
	lookup := func(name string) (string, error) {
		if name != h.processName {
			t.Fatalf("looked up %q, want %q", name, h.processName)
		}
		return desktopFile, nil
	}
	var gotFile string
	var gotEnv []string
	gioLaunch := func(file string, env []string) error {
		gotFile, gotEnv = file, env
		return nil
	}
	launch := func(path string, args []string, env []string) error {
		t.Fatalf("should not fall back to the bare binary when a .desktop entry was found")
		return nil
	}

	if err := startLinux(gioLaunch, launch, lookup, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotFile != desktopFile {
		t.Fatalf("launched %q, want %q", gotFile, desktopFile)
	}
	// Review feedback (PR #103): gio launch was ignoring h.env entirely,
	// inheriting claude-sync's own environment instead - from a plain SSH
	// session (no DISPLAY/WAYLAND_DISPLAY/graphical session vars), gio (or
	// whatever it launches directly, if not D-Bus-activatable) could fail
	// silently even though gio itself reports success.
	if strings.Join(gotEnv, ",") != "DISPLAY=:1" {
		t.Fatalf("env = %v, want the captured env passed through", gotEnv)
	}
}

// TestStartLinux_FallsBackWhenGioLaunchFails guards the fallback path: if
// gio launch itself fails to even run (e.g. gio isn't installed), Start
// must still try the old bare-binary-with-captured-state path rather than
// giving up and leaving the user without their app.
func TestStartLinux_FallsBackWhenGioLaunchFails(t *testing.T) {
	h := &Handle{
		running:     true,
		processName: "claude-desktop",
		exePath:     "/usr/lib/claude-desktop-unofficial/claude-desktop",
		args:        []string{"--no-sandbox"},
	}
	lookup := func(string) (string, error) {
		return "/home/user/.local/share/applications/claude-desktop-safe.desktop", nil
	}
	gioLaunch := func(string, []string) error { return fmt.Errorf("gio: command not found") }
	var launchedPath string
	launch := func(path string, args []string, env []string) error {
		launchedPath = path
		return nil
	}

	if err := startLinux(gioLaunch, launch, lookup, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if launchedPath != h.exePath {
		t.Fatalf("launchedPath = %q, want fallback to %q", launchedPath, h.exePath)
	}
}

// TestDesktopFileExecMatches guards the matching rule discovery relies on:
// an exact identity between a .desktop entry's Exec= command and
// processName, ignoring the desktop entry spec's trailing field codes
// (%u, %U, etc.) - not a filename or substring match, since a user's own
// customized launcher (e.g. a "-safe" wrapper variant, verified live on
// jumpbox) is very often named differently from the .desktop file itself.
func TestDesktopFileExecMatches(t *testing.T) {
	cases := []struct {
		name    string
		content string
		proc    string
		want    bool
	}{
		{
			name:    "matches with trailing field code",
			content: "[Desktop Entry]\nName=Claude Desktop\nExec=/home/user/.local/bin/claude-desktop %U\n",
			proc:    "claude-desktop",
			want:    true,
		},
		{
			name:    "does not match a differently-named command",
			content: "[Desktop Entry]\nExec=/usr/bin/claude-desktop-unofficial %u\n",
			proc:    "claude-desktop",
			want:    false,
		},
		{
			name:    "no Exec line at all",
			content: "[Desktop Entry]\nName=Something Else\n",
			proc:    "claude-desktop",
			want:    false,
		},
		// Review feedback (PR #103): a quoted executable - needed by the
		// desktop entry spec whenever the path contains a space, and legal
		// even when it doesn't - must still match. strings.Fields alone
		// keeps the quote characters as part of the token, so the
		// basename becomes `claude-desktop"` and this never matched.
		{
			name:    "quoted executable with no spaces",
			content: `Exec="/usr/bin/claude-desktop" %U`,
			proc:    "claude-desktop",
			want:    true,
		},
		{
			name:    "quoted executable containing a space",
			content: `Exec="/opt/My App/claude-desktop" %U`,
			proc:    "claude-desktop",
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := desktopFileExecMatches(tc.content, tc.proc); got != tc.want {
				t.Fatalf("desktopFileExecMatches(%q, %q) = %v, want %v", tc.content, tc.proc, got, tc.want)
			}
		})
	}
}

// A script containing nested single/double quotes, a backtick, and $
// sigils - exactly what every PowerShell script in this package needs -
// must survive encodePowerShellCommand/-EncodedCommand intact. Passing the
// same text as a literal -Command argument instead left it mangled by two
// independent layers of quoting (Go's Windows argv encoding, then
// PowerShell's own -Command parsing), reproduced live against a real
// Windows install: powershell.exe exited 1 with no output at all.
func TestPowerShellEncodingRoundTrips(t *testing.T) {
	script := `Get-Process -Name 'Claude' | Where-Object { $_.Path -ne $null } | ForEach-Object { "$($_.Id)` + "`t" + `$($_.Path)" }`
	f := newFakeRunner()
	f.queue("powershell", nil, nil)

	if _, err := runPowerShell(f.run, script); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := decodedPowerShellScript(t, f.calls[0].args)
	if !strings.Contains(got, script) {
		t.Fatalf("script round-trip mismatch (runPowerShell wraps the script, but must preserve it intact):\n got:  %q\n want to contain: %q", got, script)
	}
}

// A non-terminating error suppressed by -ErrorAction SilentlyContinue (e.g.
// Get-Process finding no match - the ordinary "Desktop isn't running" case)
// sets $? to false, which makes powershell.exe itself exit nonzero even
// though nothing actually went wrong - confirmed live against a real
// machine with Desktop closed. runPowerShell's wrapper must swallow that
// via try/catch and always exit 0 unless the script actually throws.
func TestRunPowerShell_SuppressedErrorIsNotAFailure(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", nil, nil)

	if _, err := runPowerShell(f.run, "irrelevant"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	script := decodedPowerShellScript(t, f.calls[0].args)
	if !strings.Contains(script, "try {") || !strings.Contains(script, "} catch { exit 1 }; exit 0") {
		t.Fatalf("expected the script to be wrapped in try/catch with an explicit exit 0, got %q", script)
	}
}

// --- Handle.Start no-op guard ---

func TestHandleStart_NilOrNotRunningIsNoop(t *testing.T) {
	var nilHandle *Handle
	if err := nilHandle.Start(); err != nil {
		t.Fatalf("nil handle: unexpected error: %v", err)
	}

	notRunning := &Handle{running: false}
	if err := notRunning.Start(); err != nil {
		t.Fatalf("not-running handle: unexpected error: %v", err)
	}
}
