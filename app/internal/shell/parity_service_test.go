package shell

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/htmlpreview"
	"apex/app/internal/prwatch"
	"apex/app/internal/scheduler"
)

type mockPRFetcher struct {
	mu           sync.Mutex
	states       map[string]prwatch.PRState
	logsOutput   string
	logsErr      error
	rerunErr     error
	lastLogsCall struct {
		ownerRepo string
		runID     string
		maxBytes  int
	}
	lastRerunCall struct {
		ownerRepo  string
		runID      string
		failedOnly bool
	}
}

func (m *mockPRFetcher) setState(prURL string, st prwatch.PRState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states == nil {
		m.states = make(map[string]prwatch.PRState)
	}
	m.states[prURL] = st
}

func (m *mockPRFetcher) ViewPR(_ context.Context, prURL string) (prwatch.PRState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[prURL]
	if !ok {
		return prwatch.PRState{}, errors.New("mock PR not found")
	}
	return st, nil
}

func (m *mockPRFetcher) CILogs(_ context.Context, ownerRepo, runID string, maxBytes int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastLogsCall.ownerRepo = ownerRepo
	m.lastLogsCall.runID = runID
	m.lastLogsCall.maxBytes = maxBytes
	return m.logsOutput, m.logsErr
}

func (m *mockPRFetcher) CIRerun(_ context.Context, ownerRepo, runID string, failedOnly bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastRerunCall.ownerRepo = ownerRepo
	m.lastRerunCall.runID = runID
	m.lastRerunCall.failedOnly = failedOnly
	return m.rerunErr
}

func (e *fakeEmitter) count(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, ev := range e.events {
		if ev.name == name {
			n++
		}
	}
	return n
}

func (e *fakeEmitter) allJSON() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, _ := json.Marshal(e.events)
	return string(b)
}

func TestParityServicePRLinkWatchAndCI(t *testing.T) {
	stateDir := t.TempDir()
	em := &fakeEmitter{}
	svc := NewParityService(stateDir, em, nil)
	t.Cleanup(svc.Shutdown)

	const (
		pr1 = "https://github.com/octocat/hello-world/pull/42"
		pr2 = "https://github.com/octocat/hello-world/pull/43"
	)

	fetcher := &mockPRFetcher{
		logsOutput: "FAIL: TestBoom\n",
	}
	fetcher.setState(pr1, prwatch.PRState{
		Number:         42,
		Title:          "Add parity service",
		URL:            pr1,
		State:          "OPEN",
		HeadSHA:        "aaa111",
		ReviewDecision: "REVIEW_REQUIRED",
		Checks:         prwatch.ChecksSummary{Status: prwatch.ChecksPassing, Total: 1, Passing: 1},
	})
	svc.SetFetcher(fetcher)

	var (
		cbMu   sync.Mutex
		events []prwatch.ChangeEvent
	)
	svc.SetOnPRChange(func(ev prwatch.ChangeEvent) {
		cbMu.Lock()
		events = append(events, ev)
		cbMu.Unlock()
	})

	// Link single PR and batch.
	link1, err := svc.LinkPR("t1", pr1+"?utm=test")
	if err != nil {
		t.Fatalf("LinkPR: %v", err)
	}
	if link1.URL != pr1 || link1.Watched {
		t.Fatalf("unexpected link1: %+v", link1)
	}

	batch, err := svc.LinkPRs("t1", []string{pr1, pr2})
	if err != nil {
		t.Fatalf("LinkPRs: %v", err)
	}
	if len(batch) != 2 {
		t.Fatalf("expected 2 links in batch, got %d", len(batch))
	}

	if got := svc.ListPRs("t1"); len(got) != 2 {
		t.Fatalf("expected 2 PRs for t1, got %d", len(got))
	}
	if got := svc.ListPRs("other"); len(got) != 0 {
		t.Fatalf("expected 0 PRs for other thread, got %d", len(got))
	}

	// Watch PR1 and poll baseline (no transition emitted).
	watched, err := svc.WatchPR("t1", pr1, true)
	if err != nil {
		t.Fatalf("WatchPR(true): %v", err)
	}
	if !watched.Watched {
		t.Fatal("expected Watched == true")
	}
	if _, err := svc.prWatcher.PollOnce(context.Background()); err != nil {
		t.Fatalf("baseline PollOnce: %v", err)
	}
	cbMu.Lock()
	if len(events) != 0 {
		cbMu.Unlock()
		t.Fatalf("expected 0 events on baseline poll, got %d", len(events))
	}
	cbMu.Unlock()

	// Transition PR1 checks and review decision; verify callback + event emission.
	prevEventCount := em.count(EventPRLinksChanged)
	fetcher.setState(pr1, prwatch.PRState{
		Number:         42,
		Title:          "Add parity service",
		URL:            pr1,
		State:          "OPEN",
		HeadSHA:        "bbb222",
		ReviewDecision: "CHANGES_REQUESTED",
		Checks:         prwatch.ChecksSummary{Status: prwatch.ChecksFailing, Total: 1, Failing: 1},
	})
	if _, err := svc.prWatcher.PollOnce(context.Background()); err != nil {
		t.Fatalf("transition PollOnce: %v", err)
	}

	cbMu.Lock()
	if len(events) != 1 {
		cbMu.Unlock()
		t.Fatalf("expected 1 transition event, got %d", len(events))
	}
	ev := events[0]
	cbMu.Unlock()

	if ev.ThreadID != "t1" || ev.Current.HeadSHA != "bbb222" {
		t.Fatalf("unexpected change event: %+v", ev)
	}
	if len(ev.Reasons) != 3 {
		t.Fatalf("expected 3 change reasons (head_sha, review_decision, checks_state), got %v", ev.Reasons)
	}
	if em.count(EventPRLinksChanged) <= prevEventCount {
		t.Fatalf("expected %s to be emitted on PR transition", EventPRLinksChanged)
	}

	// Unwatch and unlink.
	unwatched, err := svc.WatchPR("t1", pr1, false)
	if err != nil {
		t.Fatalf("WatchPR(false): %v", err)
	}
	if unwatched.Watched {
		t.Fatal("expected Watched == false")
	}
	if err := svc.UnlinkPR("t1", pr2); err != nil {
		t.Fatalf("UnlinkPR: %v", err)
	}
	if got := svc.ListPRs("t1"); len(got) != 1 {
		t.Fatalf("expected 1 PR after unlink, got %d", len(got))
	}

	// CI logs and rerun forwarding.
	logs, err := svc.CILogs(nil, "octocat/hello-world", "12345", 4096)
	if err != nil {
		t.Fatalf("CILogs: %v", err)
	}
	if logs != "FAIL: TestBoom\n" {
		t.Fatalf("unexpected CI logs: %q", logs)
	}
	if fetcher.lastLogsCall.ownerRepo != "octocat/hello-world" || fetcher.lastLogsCall.runID != "12345" || fetcher.lastLogsCall.maxBytes != 4096 {
		t.Fatalf("unexpected CILogs call args: %+v", fetcher.lastLogsCall)
	}

	if err := svc.CIRerun(nil, "octocat/hello-world", "12345", true); err != nil {
		t.Fatalf("CIRerun: %v", err)
	}
	if fetcher.lastRerunCall.ownerRepo != "octocat/hello-world" || fetcher.lastRerunCall.runID != "12345" || !fetcher.lastRerunCall.failedOnly {
		t.Fatalf("unexpected CIRerun call args: %+v", fetcher.lastRerunCall)
	}
}

func TestParityServiceSchedulesCRUDAndTrigger(t *testing.T) {
	stateDir := t.TempDir()
	em := &fakeEmitter{}
	svc := NewParityService(stateDir, em, nil)
	svc.tickInterval = 15 * time.Millisecond
	t.Cleanup(svc.Shutdown)

	triggered := make(chan scheduler.Task, 2)
	svc.SetOnScheduleTrigger(func(task scheduler.Task) error {
		triggered <- task
		return nil
	})

	// Create a cron task and manage pause/resume.
	cronTask, err := svc.CreateSchedule(scheduler.CreateRequest{
		ThreadID:       "t1",
		Title:          "Check PRs",
		Prompt:         "Check status",
		CronExpression: "*/5 * * * *",
	})
	if err != nil {
		t.Fatalf("CreateSchedule cron: %v", err)
	}
	if err := svc.PauseSchedule(cronTask.ID); err != nil {
		t.Fatalf("PauseSchedule: %v", err)
	}
	list := svc.ListSchedules("t1")
	if len(list) != 1 || !list[0].Paused {
		t.Fatalf("expected 1 paused schedule, got %+v", list)
	}
	if err := svc.ResumeSchedule(cronTask.ID); err != nil {
		t.Fatalf("ResumeSchedule: %v", err)
	}
	if list := svc.ListSchedules("t1"); len(list) != 1 || list[0].Paused {
		t.Fatalf("expected 1 active schedule after resume, got %+v", list)
	}

	// Create an already-due one-shot task and verify background Start triggers it.
	oneShot, err := svc.CreateSchedule(scheduler.CreateRequest{
		ThreadID: "t2",
		Title:    "One shot",
		Prompt:   "Run now",
		RunAt:    time.Now().Add(-time.Second).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateSchedule one-shot: %v", err)
	}
	if got := svc.ListSchedules(""); len(got) != 2 {
		t.Fatalf("expected 2 schedules total, got %d", len(got))
	}
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case task := <-triggered:
		if task.ID != oneShot.ID || task.Prompt != "Run now" {
			t.Fatalf("unexpected triggered task: %+v", task)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scheduled task trigger")
	}

	if err := svc.DeleteSchedule(cronTask.ID); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	if em.count(EventSchedulesChanged) < 5 {
		t.Fatalf("expected multiple %s events, got %d", EventSchedulesChanged, em.count(EventSchedulesChanged))
	}
}

func TestParityServiceHTMLPreviewWorkspaceSecurity(t *testing.T) {
	stateDir := t.TempDir()
	base := t.TempDir()
	wsDir := filepath.Join(base, "workspace")
	siblingEvilDir := filepath.Join(base, "workspace-evil")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{wsDir, siblingEvilDir, outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	insideFile := filepath.Join(wsDir, "chart.html")
	siblingFile := filepath.Join(siblingEvilDir, "steal.html")
	outsideFile := filepath.Join(outsideDir, "secret.html")
	for path, body := range map[string]string{
		insideFile:  "<h1>Inside OK</h1>",
		siblingFile: "<h1>Sibling Evil</h1>",
		outsideFile: "<h1>Outside Secret</h1>",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	em := &fakeEmitter{}
	ws := NewWorkspaceRegistry(em)
	if _, err := ws.Add(AddWorkspaceRequest{Name: "proj", Roots: []string{wsDir}}); err != nil {
		t.Fatalf("ws.Add: %v", err)
	}

	svc := NewParityService(stateDir, em, ws)
	t.Cleanup(svc.Shutdown)

	// Inline preview CRUD + sandboxed render.
	inline, err := svc.CreateHTMLPreview(htmlpreview.CreateRequest{
		ThreadID: "t1",
		Title:    "Inline",
		HTML:     "<p>Hello</p>",
	})
	if err != nil {
		t.Fatalf("CreateHTMLPreview inline: %v", err)
	}
	got, err := svc.GetHTMLPreview(inline.ID)
	if err != nil || got.ID != inline.ID {
		t.Fatalf("GetHTMLPreview: %+v err=%v", got, err)
	}
	rendered, err := svc.RenderHTMLPreview(inline.ID)
	if err != nil {
		t.Fatalf("RenderHTMLPreview: %v", err)
	}
	if !strings.Contains(rendered, `sandbox="allow-scripts"`) || !strings.Contains(rendered, "Hello") {
		t.Fatalf("unexpected rendered HTML: %s", rendered)
	}

	// File preview inside registered workspace succeeds.
	filePrev, err := svc.CreateHTMLPreview(htmlpreview.CreateRequest{
		ThreadID: "t1",
		Title:    "Workspace File",
		FilePath: insideFile,
	})
	if err != nil {
		t.Fatalf("CreateHTMLPreview inside workspace: %v", err)
	}
	fileHTML, err := svc.RenderHTMLPreview(filePrev.ID)
	if err != nil || !strings.Contains(fileHTML, "Inside OK") {
		t.Fatalf("RenderHTMLPreview inside file: err=%v html=%s", err, fileHTML)
	}

	// Reject files outside registered workspaces (including sibling prefix collision and relative path).
	previewEventsBefore := em.count(EventHTMLPreviewChanged)
	for _, tc := range []struct {
		name string
		path string
	}{
		{"outside directory", outsideFile},
		{"sibling prefix collision", siblingFile},
		{"relative path", "chart.html"},
	} {
		if _, err := svc.CreateHTMLPreview(htmlpreview.CreateRequest{
			ThreadID: "t1",
			Title:    tc.name,
			FilePath: tc.path,
		}); err == nil {
			t.Fatalf("expected rejection for %s (%s)", tc.name, tc.path)
		}
	}

	// Reject symlink inside workspace pointing outside.
	linkPath := filepath.Join(wsDir, "escape.html")
	if err := os.Symlink(outsideFile, linkPath); err == nil {
		if _, err := svc.CreateHTMLPreview(htmlpreview.CreateRequest{
			ThreadID: "t1",
			Title:    "symlink escape",
			FilePath: linkPath,
		}); err == nil {
			t.Fatal("expected rejection for symlink escaping workspace")
		}
	} else {
		t.Logf("skipping symlink escape assertion (os.Symlink unavailable: %v)", err)
	}

	// Reject when no WorkspaceRegistry is provided (fail closed).
	noWSSvc := NewParityService(stateDir, em, nil)
	t.Cleanup(noWSSvc.Shutdown)
	if _, err := noWSSvc.CreateHTMLPreview(htmlpreview.CreateRequest{
		ThreadID: "t1",
		Title:    "no workspace registry",
		FilePath: insideFile,
	}); err == nil {
		t.Fatal("expected rejection when WorkspaceRegistry is nil")
	}

	if em.count(EventHTMLPreviewChanged) != previewEventsBefore {
		t.Fatalf("rejected preview creations must not emit %s", EventHTMLPreviewChanged)
	}

	// List and delete.
	if list := svc.ListHTMLPreviews("t1"); len(list) != 2 {
		t.Fatalf("expected 2 previews, got %d", len(list))
	}
	if err := svc.DeleteHTMLPreview(inline.ID); err != nil {
		t.Fatalf("DeleteHTMLPreview: %v", err)
	}
	if list := svc.ListHTMLPreviews("t1"); len(list) != 1 {
		t.Fatalf("expected 1 preview after delete, got %d", len(list))
	}
}

func waitForPendingSecret(t *testing.T, svc *ParityService, wantCount int) []SecretRequest {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		list := svc.ListPendingSecrets()
		if len(list) == wantCount {
			return list
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d pending secret(s), got %d", wantCount, len(svc.ListPendingSecrets()))
	return nil
}

func TestParityServiceRequestSecretFlows(t *testing.T) {
	stateDir := t.TempDir()
	em := &fakeEmitter{}
	svc := NewParityService(stateDir, em, nil)
	t.Cleanup(svc.Shutdown)

	// 1. File delivery: returns 0600 file path under ephemeral-secrets, never plaintext in result or events.
	const fileSecret = "super-secret-sudo-password-123!"
	fileResCh := make(chan struct {
		res SecretDeliveryResult
		err error
	}, 1)
	go func() {
		res, err := svc.RequestSecret(context.Background(), SecretRequest{
			ThreadID: "t1",
			Label:    "Sudo password",
			Prompt:   "Enter sudo password",
			Delivery: SecretDeliveryFile,
		})
		fileResCh <- struct {
			res SecretDeliveryResult
			err error
		}{res, err}
	}()

	pending := waitForPendingSecret(t, svc, 1)
	if pending[0].Status != SecretStatusPending || pending[0].Delivery != SecretDeliveryFile {
		t.Fatalf("unexpected pending secret: %+v", pending[0])
	}
	if err := svc.SubmitSecret(pending[0].ID, fileSecret); err != nil {
		t.Fatalf("SubmitSecret file: %v", err)
	}
	fileOut := <-fileResCh
	if fileOut.err != nil {
		t.Fatalf("RequestSecret file error: %v", fileOut.err)
	}
	if !fileOut.res.Approved || fileOut.res.Delivery != SecretDeliveryFile || fileOut.res.Value != "" {
		t.Fatalf("unexpected file secret result: %+v", fileOut.res)
	}
	ephemeralDir := filepath.Join(stateDir, ephemeralSecretsDirName)
	if !isPathStrictlyInside(ephemeralDir, fileOut.res.FilePath) {
		t.Fatalf("expected secret file inside %s, got %s", ephemeralDir, fileOut.res.FilePath)
	}
	info, err := os.Stat(fileOut.res.FilePath)
	if err != nil {
		t.Fatalf("stat secret file: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %#o", info.Mode().Perm())
	}
	data, err := os.ReadFile(fileOut.res.FilePath)
	if err != nil {
		t.Fatalf("read secret file: %v", err)
	}
	if string(data) != fileSecret {
		t.Fatalf("secret file content mismatch")
	}

	// Untracked file must never be removed by CleanupSecretFile.
	decoy := filepath.Join(stateDir, "decoy.txt")
	if err := os.WriteFile(decoy, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	if err := svc.CleanupSecretFile(decoy); err == nil {
		t.Fatal("expected CleanupSecretFile to refuse untracked file")
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Fatalf("decoy file should still exist: %v", err)
	}

	// Explicit cleanup removes the tracked ephemeral secret file.
	if err := svc.CleanupSecretFile(fileOut.res.FilePath); err != nil {
		t.Fatalf("CleanupSecretFile: %v", err)
	}
	if _, err := os.Stat(fileOut.res.FilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected secret file removed after cleanup, got err=%v", err)
	}

	// 2. Env delivery: returns value in memory only, never emitted in events.
	const envSecret = "ghp_ephemeral_test_token_98765"
	envResCh := make(chan struct {
		res SecretDeliveryResult
		err error
	}, 1)
	go func() {
		res, err := svc.RequestSecret(context.Background(), SecretRequest{
			ThreadID: "t1",
			Label:    "API Token",
			Prompt:   "Paste token",
			Delivery: SecretDeliveryEnv,
			EnvVar:   "MY_API_TOKEN",
		})
		envResCh <- struct {
			res SecretDeliveryResult
			err error
		}{res, err}
	}()

	pending = waitForPendingSecret(t, svc, 1)
	if err := svc.SubmitSecret(pending[0].ID, envSecret); err != nil {
		t.Fatalf("SubmitSecret env: %v", err)
	}
	// Duplicate submit must fail.
	if err := svc.SubmitSecret(pending[0].ID, "other"); err == nil {
		t.Fatal("expected duplicate SubmitSecret to fail")
	}
	envOut := <-envResCh
	if envOut.err != nil {
		t.Fatalf("RequestSecret env error: %v", envOut.err)
	}
	if !envOut.res.Approved || envOut.res.Delivery != SecretDeliveryEnv || envOut.res.EnvVar != "MY_API_TOKEN" || envOut.res.Value != envSecret {
		t.Fatalf("unexpected env secret result: %+v", envOut.res)
	}

	// Confirm neither secret ever leaked into emitted events.
	emitted := em.allJSON()
	if strings.Contains(emitted, fileSecret) || strings.Contains(emitted, envSecret) {
		t.Fatal("plaintext secret leaked into emitted events")
	}

	// 3. DenySecret flow.
	denyResCh := make(chan struct {
		res SecretDeliveryResult
		err error
	}, 1)
	go func() {
		res, err := svc.RequestSecret(context.Background(), SecretRequest{
			ThreadID: "t1",
			Label:    "PIN",
			Prompt:   "Enter PIN",
			Delivery: SecretDeliveryEnv,
			EnvVar:   "PIN",
		})
		denyResCh <- struct {
			res SecretDeliveryResult
			err error
		}{res, err}
	}()
	pending = waitForPendingSecret(t, svc, 1)
	if err := svc.DenySecret(pending[0].ID, "operator declined"); err != nil {
		t.Fatalf("DenySecret: %v", err)
	}
	denyOut := <-denyResCh
	if denyOut.err != nil {
		t.Fatalf("RequestSecret deny error: %v", denyOut.err)
	}
	if denyOut.res.Approved || denyOut.res.Reason != "operator declined" {
		t.Fatalf("unexpected deny result: %+v", denyOut.res)
	}

	// 4. Timeout expiry clears pending queue.
	svc.secretTimeout = 40 * time.Millisecond
	if _, err := svc.RequestSecret(context.Background(), SecretRequest{
		ThreadID: "t1",
		Label:    "Timeout test",
		Delivery: SecretDeliveryEnv,
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if got := svc.ListPendingSecrets(); len(got) != 0 {
		t.Fatalf("expected empty pending list after timeout, got %d", len(got))
	}

	// 5. Caller context cancellation clears pending queue.
	svc.secretTimeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	if _, err := svc.RequestSecret(ctx, SecretRequest{
		ThreadID: "t1",
		Label:    "Cancel test",
		Delivery: SecretDeliveryEnv,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected Canceled, got %v", err)
	}
	if got := svc.ListPendingSecrets(); len(got) != 0 {
		t.Fatalf("expected empty pending list after cancel, got %d", len(got))
	}

	// 6. Shutdown auto-wipes remaining tracked ephemeral secret file and cancels pending request.
	wipeResCh := make(chan SecretDeliveryResult, 1)
	go func() {
		res, _ := svc.RequestSecret(context.Background(), SecretRequest{
			ThreadID: "t1",
			Label:    "Auto wipe",
			Delivery: SecretDeliveryFile,
		})
		wipeResCh <- res
	}()
	pending = waitForPendingSecret(t, svc, 1)
	if err := svc.SubmitSecret(pending[0].ID, "wipe-me-on-shutdown"); err != nil {
		t.Fatalf("SubmitSecret auto-wipe: %v", err)
	}
	wipeRes := <-wipeResCh
	if _, err := os.Stat(wipeRes.FilePath); err != nil {
		t.Fatalf("expected ephemeral file before shutdown: %v", err)
	}

	blockedErrCh := make(chan error, 1)
	go func() {
		_, err := svc.RequestSecret(context.Background(), SecretRequest{
			ThreadID: "t1",
			Label:    "Pending during shutdown",
			Delivery: SecretDeliveryEnv,
		})
		blockedErrCh <- err
	}()
	waitForPendingSecret(t, svc, 1)

	svc.Shutdown()

	if err := <-blockedErrCh; !errors.Is(err, errParityClosed) {
		t.Fatalf("expected errParityClosed on shutdown, got %v", err)
	}
	if _, err := os.Stat(wipeRes.FilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ephemeral file wiped and removed on shutdown, got err=%v", err)
	}
}
