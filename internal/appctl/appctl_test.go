package appctl

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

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

// --- exitCode ---

func TestExitCode(t *testing.T) {
	if code, ok := exitCode(nil); !ok || code != 0 {
		t.Fatalf("nil error: got (%d, %v), want (0, true)", code, ok)
	}
	if code, ok := exitCode(&CodedError{Code: 1}); !ok || code != 1 {
		t.Fatalf("CodedError{1}: got (%d, %v), want (1, true)", code, ok)
	}
	if _, ok := exitCode(fmt.Errorf("exec: \"pgrep\": executable file not found in $PATH")); ok {
		t.Fatalf("plain error should be undetermined, got ok=true")
	}
}

// --- darwin ---

func TestStopDarwin_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("pgrep", nil, &CodedError{Code: 1})

	h, err := stopDarwin(f.run, noSleep, "Claude")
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
	f.queue("pgrep", []byte("123\n"), nil)      // initial check: running
	f.queue("osascript", nil, nil)              // quit
	f.queue("pgrep", nil, &CodedError{Code: 1}) // poll: exited

	h, err := stopDarwin(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true (Desktop was running before Stop)")
	}
	if f.countCalls("pkill") != 0 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
}

func TestStopDarwin_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("pgrep", []byte("123\n"), nil)      // initial check: running
	f.queue("osascript", nil, nil)              // quit (ignored by app)
	f.queue("pgrep", []byte("123\n"), nil)      // poll: still running -> grace period expires
	f.queue("pkill", nil, nil)                  // force kill
	f.queue("pgrep", nil, &CodedError{Code: 1}) // verify: gone

	h, err := stopDarwin(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("pkill") != 1 {
		t.Fatalf("expected exactly one force-kill attempt, got %d", f.countCalls("pkill"))
	}
}

func TestStopDarwin_StillRunningAfterForceKill(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("pgrep", []byte("123\n"), nil) // initial: running
	f.queue("osascript", nil, nil)
	f.queue("pgrep", []byte("123\n"), nil) // poll: still running
	f.queue("pkill", nil, nil)
	f.queue("pgrep", []byte("123\n"), nil) // verify: still running

	_, err := stopDarwin(f.run, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected an error when Desktop survives a force-kill")
	}
}

func TestStopDarwin_PgrepRealErrorPropagates(t *testing.T) {
	f := newFakeRunner()
	f.queue("pgrep", nil, &CodedError{Code: 2}) // fatal pgrep error, not "not found"

	_, err := stopDarwin(f.run, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected an error to propagate for a non-1 pgrep exit code")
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

func TestStopWindows_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(""), nil)

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false")
	}
	if f.countCalls("taskkill") != 0 {
		t.Fatalf("should not attempt taskkill when Desktop isn't running")
	}
}

func TestStopWindows_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(`C:\Program Files\Claude\Claude.exe`), nil) // initial check
	f.queue("taskkill", nil, nil)                                            // graceful
	f.queue("powershell", []byte(""), nil)                                   // poll: exited

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running || h.exePath == "" {
		t.Fatalf("expected running=true with a captured exe path, got %+v", h)
	}
	if f.countCalls("taskkill") != 1 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
}

func TestStopWindows_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	exe := `C:\Program Files\Claude\Claude.exe`
	f.queue("powershell", []byte(exe), nil) // initial
	f.queue("taskkill", nil, nil)           // graceful
	f.queue("powershell", []byte(exe), nil) // poll: still running
	f.queue("taskkill", nil, nil)           // force
	f.queue("powershell", []byte(""), nil)  // verify: gone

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
	if !strings.Contains(strings.Join(lastArgs, " "), "/F") {
		t.Fatalf("second taskkill should be forceful, got args %v", lastArgs)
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
	joined := strings.Join(f.calls[0].args, " ")
	if !strings.Contains(joined, "Start-Process") || !strings.Contains(joined, h.exePath) {
		t.Fatalf("unexpected powershell args: %q", joined)
	}
}

// --- linux ---

func TestStopLinux_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("pgrep", nil, &CodedError{Code: 1})

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false")
	}
	if f.countCalls("pkill") != 0 {
		t.Fatalf("should not attempt pkill when Desktop isn't running")
	}
}

func TestStopLinux_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	f.queue("pgrep", []byte("456\n"), nil) // initial
	f.queue("readlink", []byte("/usr/bin/claude-desktop\n"), nil)
	f.queue("pkill", nil, nil)                  // SIGTERM
	f.queue("pgrep", nil, &CodedError{Code: 1}) // poll: exited

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running || h.exePath != "/usr/bin/claude-desktop" {
		t.Fatalf("unexpected handle: %+v", h)
	}
	if f.countCalls("pkill") != 1 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
}

func TestStopLinux_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("pgrep", []byte("456\n"), nil)
	f.queue("readlink", []byte("/usr/bin/claude-desktop\n"), nil)
	f.queue("pkill", nil, nil)                  // SIGTERM
	f.queue("pgrep", []byte("456\n"), nil)      // poll: still running
	f.queue("pkill", nil, nil)                  // SIGKILL
	f.queue("pgrep", nil, &CodedError{Code: 1}) // verify: gone

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("pkill") != 2 {
		t.Fatalf("expected SIGTERM then SIGKILL, got %d pkill calls", f.countCalls("pkill"))
	}
}

func TestStartLinux_NoExePath(t *testing.T) {
	h := &Handle{running: true, processName: "claude-desktop"}
	if err := startLinux(nil, h); err == nil {
		t.Fatalf("expected an error when no exe path was captured")
	}
}

func TestStartLinux(t *testing.T) {
	h := &Handle{running: true, processName: "claude-desktop", exePath: "/usr/bin/claude-desktop"}
	var launched string
	launch := func(name string, args ...string) error {
		launched = name
		if len(args) != 0 {
			t.Fatalf("expected no args, got %v", args)
		}
		return nil
	}

	if err := startLinux(launch, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if launched != h.exePath {
		t.Fatalf("launched %q, want %q", launched, h.exePath)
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
