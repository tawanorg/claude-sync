// Package appctl stops and restarts the Claude Desktop application around
// a sync, so Desktop isn't holding a session file open (or writing one) at
// the same moment claude-sync pushes or pulls it.
package appctl

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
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
// than handing off to an OS "open this app" helper.
type Launcher func(name string, args ...string) error

func realRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

func realLauncher(name string, args ...string) error {
	return exec.Command(name, args...).Start()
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
// running makes Start a no-op.
type Handle struct {
	running     bool
	processName string
	exePath     string // resolved relaunch path; used on windows/linux, not darwin
}

// Stop shuts down any running Claude Desktop process: gracefully first,
// then forcefully if it hasn't exited within a few seconds. processName
// overrides the per-OS default when non-empty (set via
// config's desktop_process_name). If Desktop was not running, Stop is a
// no-op, not an error.
func Stop(processName string) (*Handle, error) {
	return stop(realRunner, sleepReal, processName)
}

// Start relaunches Claude Desktop using what Stop captured. Calling Start
// on a nil Handle, or one for which Desktop wasn't running, does nothing.
func (h *Handle) Start() error {
	if h == nil || !h.running {
		return nil
	}
	return start(realRunner, realLauncher, h)
}

func sleepReal(d time.Duration) { time.Sleep(d) }

func stop(run CommandRunner, sleep func(time.Duration), processName string) (*Handle, error) {
	if processName == "" {
		processName = defaultProcessName(runtime.GOOS)
	}

	switch runtime.GOOS {
	case "darwin":
		return stopDarwin(run, sleep, processName)
	case "windows":
		return stopWindows(run, sleep, processName)
	default:
		return stopLinux(run, sleep, processName)
	}
}

func start(run CommandRunner, launch Launcher, h *Handle) error {
	switch runtime.GOOS {
	case "darwin":
		return startDarwin(run, h)
	case "windows":
		return startWindows(run, h)
	default:
		return startLinux(launch, h)
	}
}

// CodedError lets a stub CommandRunner report a process exit code in tests
// without spawning a real process. Production code only ever produces a
// real *exec.ExitError, which exitCode also understands.
type CodedError struct{ Code int }

func (e *CodedError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// exitCode returns the process exit code from a CommandRunner error, and
// whether one could be determined at all (it can't for errors that never
// got as far as running the command, e.g. "binary not found").
func exitCode(err error) (int, bool) {
	if err == nil {
		return 0, true
	}
	var coded *CodedError
	if errors.As(err, &coded) {
		return coded.Code, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return 0, false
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

func stopDarwin(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	running, err := pgrepRunning(run, name)
	if err != nil {
		return nil, err
	}
	if !running {
		return &Handle{running: false}, nil
	}

	// Graceful quit first, so Desktop closes its session files cleanly
	// rather than being cut off mid-write.
	_, _ = run("osascript", "-e", fmt.Sprintf(`tell application "%s" to quit`, name))

	exited := waitForExit(sleep, func() (bool, error) {
		r, err := pgrepRunning(run, name)
		return !r, err
	})
	if !exited {
		_, _ = run("pkill", "-9", "-x", name)
		stillRunning, err := pgrepRunning(run, name)
		if err != nil {
			return nil, err
		}
		if stillRunning {
			return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
		}
	}

	return &Handle{running: true, processName: name}, nil
}

func startDarwin(run CommandRunner, h *Handle) error {
	_, err := run("open", "-a", h.processName)
	return err
}

func pgrepRunning(run CommandRunner, name string) (bool, error) {
	_, err := run("pgrep", "-x", name)
	code, determined := exitCode(err)
	if !determined {
		return false, fmt.Errorf("checking for running %s: %w", name, err)
	}
	switch code {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, fmt.Errorf("checking for running %s: pgrep exited %d", name, code)
	}
}

// --- windows ---

func stopWindows(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	exePath, err := windowsProcessPath(run, name)
	if err != nil {
		return nil, err
	}
	if exePath == "" {
		return &Handle{running: false}, nil
	}

	_, _ = run("taskkill", "/IM", name+".exe")

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := windowsProcessPath(run, name)
		return p == "", err
	})
	if !exited {
		_, _ = run("taskkill", "/IM", name+".exe", "/F", "/T")
		stillPath, err := windowsProcessPath(run, name)
		if err != nil {
			return nil, err
		}
		if stillPath != "" {
			return nil, fmt.Errorf("%s.exe is still running after a force-kill attempt", name)
		}
	}

	return &Handle{running: true, processName: name, exePath: exePath}, nil
}

func startWindows(run CommandRunner, h *Handle) error {
	if h.exePath == "" {
		return fmt.Errorf("no executable path captured for %s, cannot relaunch", h.processName)
	}
	psCmd := fmt.Sprintf("Start-Process -FilePath '%s'", strings.ReplaceAll(h.exePath, "'", "''"))
	_, err := run("powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd)
	return err
}

// windowsProcessPath returns the executable path of the first running
// process named name (no ".exe" suffix), or "" if none is running.
func windowsProcessPath(run CommandRunner, name string) (string, error) {
	psCmd := fmt.Sprintf(
		"(Get-Process -Name '%s' -ErrorAction SilentlyContinue | Select-Object -First 1 -ExpandProperty Path)",
		strings.ReplaceAll(name, "'", "''"),
	)
	out, err := run("powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd)
	if err != nil {
		return "", fmt.Errorf("checking for running %s: %w", name, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// --- linux ---

func stopLinux(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	pid, err := pgrepPID(run, name)
	if err != nil {
		return nil, err
	}
	if pid == "" {
		return &Handle{running: false}, nil
	}
	exePath := readlinkExe(run, pid)

	_, _ = run("pkill", "-TERM", "-x", name)

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := pgrepPID(run, name)
		return p == "", err
	})
	if !exited {
		_, _ = run("pkill", "-9", "-x", name)
		stillPID, err := pgrepPID(run, name)
		if err != nil {
			return nil, err
		}
		if stillPID != "" {
			return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
		}
	}

	return &Handle{running: true, processName: name, exePath: exePath}, nil
}

func startLinux(launch Launcher, h *Handle) error {
	if h.exePath == "" {
		return fmt.Errorf("no executable path captured for %s, cannot relaunch", h.processName)
	}
	return launch(h.exePath)
}

// pgrepPID returns the first PID of a process exactly named name, or "" if
// none is running.
func pgrepPID(run CommandRunner, name string) (string, error) {
	out, err := run("pgrep", "-x", name)
	code, determined := exitCode(err)
	if !determined {
		return "", fmt.Errorf("checking for running %s: %w", name, err)
	}
	switch code {
	case 0:
		lines := strings.Fields(strings.TrimSpace(string(out)))
		if len(lines) == 0 {
			return "", nil
		}
		return lines[0], nil
	case 1:
		return "", nil
	default:
		return "", fmt.Errorf("checking for running %s: pgrep exited %d", name, code)
	}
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
