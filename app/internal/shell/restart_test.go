package shell

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/mcpbroker"
)

type restartTestEvent struct {
	name string
	data any
}

type restartTestEmitter struct {
	mu        sync.Mutex
	events    []restartTestEvent
	quitCount atomic.Int32
	quitCh    chan struct{}
}

func newRestartTestEmitter() *restartTestEmitter {
	return &restartTestEmitter{
		quitCh: make(chan struct{}, 4),
	}
}

func (e *restartTestEmitter) Emit(event string, data any) {
	e.mu.Lock()
	e.events = append(e.events, restartTestEvent{name: event, data: data})
	e.mu.Unlock()
}

func (e *restartTestEmitter) queuedEvents() []RestartQueuedEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []RestartQueuedEvent
	for _, ev := range e.events {
		if ev.name == EventAppRestartQueued {
			if payload, ok := ev.data.(RestartQueuedEvent); ok {
				out = append(out, payload)
			}
		}
	}
	return out
}

func (e *restartTestEmitter) MinimizeWindow(string) error       { return nil }
func (e *restartTestEmitter) ToggleMaximizeWindow(string) error { return nil }
func (e *restartTestEmitter) Quit() {
	e.quitCount.Add(1)
	select {
	case e.quitCh <- struct{}{}:
	default:
	}
}

func TestRestartSchedulingAndDelayBeforeQuit(t *testing.T) {
	host := &fakeHost{}
	winMgr := NewWindowManager(host, "ApexCode")
	t.Cleanup(winMgr.Shutdown)

	emitter := newRestartTestEmitter()
	appSvc := NewAppService(winMgr, t.TempDir())
	appSvc.SetStateStore(nil, nil, emitter)

	var (
		launchCalls atomic.Int32
		gotExe      string
		gotArgs     []string
		gotPID      int
		gotSettle   time.Duration
	)
	coord := appSvc.restartCoordinator()
	coord.exePathFn = func() (string, error) { return `C:\Program Files\ApexCode\ApexCode.exe`, nil }
	coord.argsFn = func() []string { return []string{"--profile", "dev"} }
	coord.pidFn = func() int { return 4242 }

	appSvc.SetRestartLauncher(func(exePath string, args []string, parentPID int, delay time.Duration) error {
		launchCalls.Add(1)
		gotExe = exePath
		gotArgs = append([]string(nil), args...)
		gotPID = parentPID
		gotSettle = delay
		return nil
	})

	quitCh := make(chan time.Time, 2)
	appSvc.SetQuitFunc(func() {
		quitCh <- time.Now()
	})

	start := time.Now()
	res, err := appSvc.RequestRestart("hot-swap ApexCode.exe", 80)
	returnedAt := time.Now()
	if err != nil {
		t.Fatalf("RequestRestart: %v", err)
	}

	if !res.Scheduled || res.AlreadyScheduled {
		t.Fatalf("unexpected RestartResult flags: %+v", res)
	}
	if res.DelayMs != 80 || res.Reason != "hot-swap ApexCode.exe" || res.ExePath != `C:\Program Files\ApexCode\ApexCode.exe` {
		t.Fatalf("unexpected RestartResult fields: %+v", res)
	}

	// Quit must NOT have fired before RequestRestart returned.
	select {
	case qAt := <-quitCh:
		t.Fatalf("quit fired before RequestRestart returned (at %v, returned %v)", qAt, returnedAt)
	default:
	}

	if launchCalls.Load() != 1 {
		t.Fatalf("expected 1 launcher call, got %d", launchCalls.Load())
	}
	if gotExe != `C:\Program Files\ApexCode\ApexCode.exe` || gotPID != 4242 || gotSettle != defaultRelaunchSettleDelay {
		t.Fatalf("unexpected launcher args: exe=%q pid=%d settle=%v", gotExe, gotPID, gotSettle)
	}
	if len(gotArgs) != 2 || gotArgs[0] != "--profile" || gotArgs[1] != "dev" {
		t.Fatalf("unexpected relaunch args: %v", gotArgs)
	}

	queued := emitter.queuedEvents()
	if len(queued) != 1 {
		t.Fatalf("expected 1 %s event, got %d", EventAppRestartQueued, len(queued))
	}
	if queued[0].Reason != "hot-swap ApexCode.exe" || queued[0].DelayMs != 80 || queued[0].ExePath != gotExe {
		t.Fatalf("unexpected queued event payload: %+v", queued[0])
	}

	// Quit must fire after the delay elapses.
	select {
	case qAt := <-quitCh:
		if elapsed := qAt.Sub(start); elapsed < 50*time.Millisecond {
			t.Fatalf("quit fired too early: %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scheduled Quit callback")
	}
}

func TestRestartDuplicateIdempotency(t *testing.T) {
	host := &fakeHost{}
	winMgr := NewWindowManager(host, "ApexCode")
	t.Cleanup(winMgr.Shutdown)

	emitter := newRestartTestEmitter()
	appSvc := NewAppService(winMgr, t.TempDir())
	appSvc.SetStateStore(nil, nil, emitter)

	var launchCalls atomic.Int32
	appSvc.SetRestartLauncher(func(string, []string, int, time.Duration) error {
		launchCalls.Add(1)
		return nil
	})

	var quitCalls atomic.Int32
	quitCh := make(chan struct{}, 4)
	appSvc.SetQuitFunc(func() {
		quitCalls.Add(1)
		quitCh <- struct{}{}
	})

	first, err := appSvc.RequestRestart("first reason", 80)
	if err != nil {
		t.Fatalf("first RequestRestart: %v", err)
	}
	if !first.Scheduled || first.AlreadyScheduled {
		t.Fatalf("unexpected first result: %+v", first)
	}

	second, err := appSvc.RequestRestart("second reason", 10)
	if err != nil {
		t.Fatalf("second RequestRestart: %v", err)
	}
	if !second.Scheduled || !second.AlreadyScheduled {
		t.Fatalf("expected AlreadyScheduled=true on duplicate call, got %+v", second)
	}
	if second.Reason != "first reason" || second.DelayMs != 80 {
		t.Fatalf("duplicate call should preserve original restart metadata, got %+v", second)
	}

	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Quit")
	}
	// Give any erroneously scheduled second timer time to fire.
	time.Sleep(120 * time.Millisecond)

	if launchCalls.Load() != 1 {
		t.Fatalf("expected 1 launcher call, got %d", launchCalls.Load())
	}
	if quitCalls.Load() != 1 {
		t.Fatalf("expected 1 quit call, got %d", quitCalls.Load())
	}
	if got := len(emitter.queuedEvents()); got != 1 {
		t.Fatalf("expected 1 queued event, got %d", got)
	}
}

func TestRestartFallbackToWindowControllerQuit(t *testing.T) {
	host := &fakeHost{}
	winMgr := NewWindowManager(host, "ApexCode")
	t.Cleanup(winMgr.Shutdown)

	emitter := newRestartTestEmitter()
	appSvc := NewAppService(winMgr, t.TempDir())
	appSvc.SetStateStore(nil, nil, emitter)
	appSvc.SetRestartLauncher(func(string, []string, int, time.Duration) error { return nil })

	if _, err := appSvc.RequestRestart("window controller quit", 40); err != nil {
		t.Fatalf("RequestRestart: %v", err)
	}

	select {
	case <-emitter.quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WindowController.Quit()")
	}
	if emitter.quitCount.Load() != 1 {
		t.Fatalf("expected 1 WindowController.Quit call, got %d", emitter.quitCount.Load())
	}
}

func TestRestartLauncherErrorAllowsRetry(t *testing.T) {
	host := &fakeHost{}
	winMgr := NewWindowManager(host, "ApexCode")
	t.Cleanup(winMgr.Shutdown)

	emitter := newRestartTestEmitter()
	appSvc := NewAppService(winMgr, t.TempDir())
	appSvc.SetStateStore(nil, nil, emitter)

	var attempts atomic.Int32
	appSvc.SetRestartLauncher(func(string, []string, int, time.Duration) error {
		if attempts.Add(1) == 1 {
			return errors.New("boom")
		}
		return nil
	})
	quitCh := make(chan struct{}, 2)
	appSvc.SetQuitFunc(func() { quitCh <- struct{}{} })

	if _, err := appSvc.RequestRestart("retry test", 40); err == nil {
		t.Fatal("expected error when launcher fails")
	}
	if got := len(emitter.queuedEvents()); got != 0 {
		t.Fatalf("expected 0 queued events on failure, got %d", got)
	}

	res, err := appSvc.RequestRestart("retry test", 40)
	if err != nil {
		t.Fatalf("retry RequestRestart failed: %v", err)
	}
	if !res.Scheduled || res.AlreadyScheduled {
		t.Fatalf("unexpected retry result: %+v", res)
	}
	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Quit after retry")
	}
}

func TestRestartCommandBuilders(t *testing.T) {
	if err := ScheduleAppRestart("   ", nil, 123, 0); err == nil {
		t.Fatal("expected error for empty exePath")
	}

	winNoArgs := buildWindowsRestartCommand("pwsh", `C:\Users\O'Brien\ApexCode.exe`, nil, 9876, 350*time.Millisecond)
	scriptNoArgs := winNoArgs.Args[len(winNoArgs.Args)-1]
	if !strings.Contains(scriptNoArgs, "$pidToWait = 9876") {
		t.Fatalf("missing parent PID in windows script: %s", scriptNoArgs)
	}
	if !strings.Contains(scriptNoArgs, "Get-Process -Id $pidToWait") {
		t.Fatalf("missing Get-Process poll in windows script: %s", scriptNoArgs)
	}
	if !strings.Contains(scriptNoArgs, "Start-Sleep -Milliseconds 350") {
		t.Fatalf("missing settle delay in windows script: %s", scriptNoArgs)
	}
	if !strings.Contains(scriptNoArgs, `Start-Process -FilePath 'C:\Users\O''Brien\ApexCode.exe'`) {
		t.Fatalf("missing escaped exePath in windows script: %s", scriptNoArgs)
	}
	if strings.Contains(scriptNoArgs, "-ArgumentList") {
		t.Fatalf("unexpected -ArgumentList when args empty: %s", scriptNoArgs)
	}

	winWithArgs := buildWindowsRestartCommand("pwsh", `C:\ApexCode.exe`, []string{"--flag", "a'b"}, 111, 500*time.Millisecond)
	scriptWithArgs := winWithArgs.Args[len(winWithArgs.Args)-1]
	if !strings.Contains(scriptWithArgs, `-ArgumentList @('--flag', 'a''b')`) {
		t.Fatalf("missing escaped ArgumentList in windows script: %s", scriptWithArgs)
	}

	unixCmd := buildUnixRestartCommand("/Applications/ApexCode.app/Contents/MacOS/ApexCode", []string{"--foo", "bar baz"}, 2222, 350*time.Millisecond)
	if unixCmd.Path != "/bin/sh" && !strings.HasSuffix(unixCmd.Path, "/sh") {
		t.Fatalf("unexpected unix shell path: %q", unixCmd.Path)
	}
	if len(unixCmd.Args) < 6 || unixCmd.Args[1] != "-c" || unixCmd.Args[3] != "_" || unixCmd.Args[4] != "/Applications/ApexCode.app/Contents/MacOS/ApexCode" {
		t.Fatalf("unexpected unix args: %v", unixCmd.Args)
	}
	if !strings.Contains(unixCmd.Args[2], "pid=2222") || !strings.Contains(unixCmd.Args[2], `exec "$@"`) {
		t.Fatalf("unexpected unix script: %s", unixCmd.Args[2])
	}
}

func TestMCPAppManageAppWindowRestart(t *testing.T) {
	stateDir := t.TempDir()
	wsDir := t.TempDir()

	rec := &recorder{}
	stateStore := NewStateStore(stateDir)
	t.Cleanup(stateStore.Close)
	reg := NewWorkspaceRegistry(rec)
	if err := reg.Seed(wsDir); err != nil {
		t.Fatal(err)
	}
	wsID := reg.List()[0].ID

	host := &fakeHost{}
	winMgr := NewWindowManager(host, "ApexCode")
	t.Cleanup(winMgr.Shutdown)

	m := NewSessionManager(rec, reg)
	m.lookup = cp5Lookup
	m.AttachStore(stateStore)
	if err := m.StartMCPBroker(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	winMgr.SetThreads(m)

	emitter := newRestartTestEmitter()
	appSvc := NewAppService(winMgr, wsDir)
	appSvc.SetStateStore(stateStore, reg, emitter)
	var launchCalls atomic.Int32
	appSvc.SetRestartLauncher(func(string, []string, int, time.Duration) error {
		launchCalls.Add(1)
		return nil
	})
	quitCh := make(chan struct{}, 2)
	appSvc.SetQuitFunc(func() { quitCh <- struct{}{} })
	m.SetAppService(appSvc)

	caller, err := m.CreateThread(CreateThreadRequest{WorkspaceID: wsID, Title: "Agent", Harness: "fake", Cwd: wsDir})
	if err != nil {
		t.Fatal(err)
	}
	waitThreadIdle(t, m, caller.ThreadID, 5*time.Second)

	res, err := m.ManageAppWindow(context.Background(), caller.ThreadID, mcpbroker.ManageAppWindowArgs{
		Action:  "restart",
		Reason:  "hot-swap binary",
		DelayMs: 60,
	})
	if err != nil {
		t.Fatalf("ManageAppWindow restart: %v", err)
	}
	if !res.OK || res.Action != "restart" || !res.Scheduled || res.AlreadyScheduled || res.DelayMs != 60 || res.Reason != "hot-swap binary" || res.ExePath == "" {
		t.Fatalf("unexpected ManageAppWindow restart result: %+v", res)
	}

	// Must return BEFORE Quit() executes so the agent receives the MCP tool response cleanly.
	select {
	case <-quitCh:
		t.Fatal("Quit() fired synchronously before ManageAppWindow returned")
	default:
	}

	// Duplicate MCP restart call is idempotent.
	dup, err := m.ManageAppWindow(context.Background(), caller.ThreadID, mcpbroker.ManageAppWindowArgs{
		Action:  "restart",
		Reason:  "duplicate",
		DelayMs: 10,
	})
	if err != nil {
		t.Fatalf("duplicate ManageAppWindow restart: %v", err)
	}
	if !dup.OK || !dup.Scheduled || !dup.AlreadyScheduled {
		t.Fatalf("expected idempotent duplicate result, got %+v", dup)
	}

	select {
	case <-quitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scheduled Quit() from manage_app_window restart")
	}
	if launchCalls.Load() != 1 {
		t.Fatalf("expected 1 launcher call, got %d", launchCalls.Load())
	}
}
