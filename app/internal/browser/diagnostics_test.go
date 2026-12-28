package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestActionModeContextHelpers(t *testing.T) {
	if _, ok := ActionModeFromContext(context.Background()); ok {
		t.Fatal("expected unset mode on empty context")
	}
	if _, ok := ActionModeFromContext(nil); ok {
		t.Fatal("expected unset mode on nil context")
	}
	ctxA := WithActionMode(context.Background(), TelemetryModeAgentic)
	if m, ok := ActionModeFromContext(ctxA); !ok || m != TelemetryModeAgentic {
		t.Fatalf("got (%q, %v), want (%q, true)", m, ok, TelemetryModeAgentic)
	}
	ctxH := WithActionMode(context.Background(), TelemetryModeHuman)
	if m, ok := ActionModeFromContext(ctxH); !ok || m != TelemetryModeHuman {
		t.Fatalf("got (%q, %v), want (%q, true)", m, ok, TelemetryModeHuman)
	}
}

func TestDiagnosticsSecretScrubbingAndPermissions(t *testing.T) {
	stateDir := t.TempDir()
	store := NewDiagnosticsStore(stateDir, nil)
	defer store.Close()

	vaultSecret := "VaultUltraSecret!2026#Zx"
	taint := NewTabTaintSet()
	taint.Add("cred-1", "Example", vaultSecret, []string{"example.com"})

	sensitiveURL := "https://alice:hunter2@api.example.com/v1/login?access_token=tok_abc123&api_key=sk_live_999&safe=ok&password=pw123&sig=sigval&jwt=eyJ.abc.def&code=987654#id_token=idt_xyz"
	msg := "failed calling " + sensitiveURL +
		" with Authorization: Bearer super_bearer_tok_123" +
		" password=inline_pw_42 secret='shh_val' token=tkn_88 api_key=key_77" +
		` {"password":"json_pw_11","token":"json_tok_22"}` +
		" raw=" + vaultSecret +
		" enc=" + url.QueryEscape(vaultSecret) +
		" b64=" + base64.StdEncoding.EncodeToString([]byte(vaultSecret))

	store.RecordError(ErrorLogEntry{
		Category: ErrCatLoad,
		Severity: "error",
		Source:   "engine",
		TabID:    "tab-scrub",
		URL:      sensitiveURL,
		Message:  msg,
	}, taint)

	errs := store.Errors("tab-scrub", 10)
	if len(errs) != 1 {
		t.Fatalf("expected 1 error entry, got %d", len(errs))
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	errFile := filepath.Join(stateDir, "browser", "errors.jsonl")
	telFile := filepath.Join(stateDir, "browser", "telemetry.json")
	rawJSONL, err := os.ReadFile(errFile)
	if err != nil {
		t.Fatalf("read errors.jsonl: %v", err)
	}
	memJSON, _ := json.Marshal(errs[0])

	forbidden := []string{
		vaultSecret,
		url.QueryEscape(vaultSecret),
		base64.StdEncoding.EncodeToString([]byte(vaultSecret)),
		"hunter2",
		"tok_abc123",
		"sk_live_999",
		"pw123",
		"sigval",
		"eyJ.abc.def",
		"987654",
		"idt_xyz",
		"super_bearer_tok_123",
		"inline_pw_42",
		"shh_val",
		"tkn_88",
		"key_77",
		"json_pw_11",
		"json_tok_22",
	}
	for _, secret := range forbidden {
		if strings.Contains(string(memJSON), secret) {
			t.Errorf("in-memory error entry leaked secret %q: %s", secret, string(memJSON))
		}
		if strings.Contains(string(rawJSONL), secret) {
			t.Errorf("errors.jsonl leaked secret %q: %s", secret, string(rawJSONL))
		}
	}
	if !strings.Contains(errs[0].URL, "safe=ok") {
		t.Errorf("expected benign query param safe=ok preserved, got %q", errs[0].URL)
	}
	if !strings.Contains(errs[0].URL, "[REDACTED]@") {
		t.Errorf("expected userinfo redacted, got %q", errs[0].URL)
	}

	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(stateDir, "browser")); err == nil {
			if perm := fi.Mode().Perm(); perm != 0o700 {
				t.Errorf("browser dir perm = %o, want 0700", perm)
			}
		} else {
			t.Fatal(err)
		}
		for _, p := range []string{errFile, telFile} {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("%s perm = %o, want 0600", p, perm)
			}
		}
	}
}

func TestDiagnosticsRingBufferAndRotation(t *testing.T) {
	stateDir := t.TempDir()
	store := NewDiagnosticsStore(stateDir, nil)
	defer store.Close()

	// Insert 620 entries: ring buffer must stay capped at 500 with latest IDs (121..620).
	for i := 1; i <= 620; i++ {
		store.RecordError(ErrorLogEntry{
			Category: ErrCatConsole,
			Severity: "error",
			Source:   "page",
			TabID:    "tab-ring",
			Message:  "console error entry",
		}, nil)
	}

	errs := store.Errors("", 0)
	if len(errs) != maxErrorLogRing {
		t.Fatalf("ring buffer len = %d, want %d", len(errs), maxErrorLogRing)
	}
	if errs[0].ID != 121 || errs[len(errs)-1].ID != 620 {
		t.Fatalf("unexpected ring buffer ID range: first=%d last=%d", errs[0].ID, errs[len(errs)-1].ID)
	}

	// Verify limited query and tab filter.
	tail := store.Errors("tab-ring", 5)
	if len(tail) != 5 || tail[0].ID != 616 || tail[4].ID != 620 {
		t.Fatalf("unexpected tail query: %+v", tail)
	}

	// Insert beyond maxErrorLogLines (2000) to confirm rotation creates .1 backup and bounds active file.
	for i := 0; i < maxErrorLogLines-500; i++ {
		store.RecordError(ErrorLogEntry{
			Category: ErrCatToolError,
			Severity: "error",
			Source:   "manager",
			TabID:    "tab-rot",
			Message:  "rot",
		}, nil)
	}
	backupPath := filepath.Join(stateDir, "browser", "errors.jsonl.1")
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("expected rotated backup %s to exist: %v", backupPath, err)
	}
}

func TestDiagnosticsTelemetryModesLatencyReloadResetClearExport(t *testing.T) {
	stateDir := t.TempDir()
	store := NewDiagnosticsStore(stateDir, nil)

	store.RegisterTab("t1", TelemetryModeAgentic)
	store.RecordAction("t1", "navigate", TelemetryModeAgentic, 100*time.Millisecond, nil, "", "", "https://a.example", nil)
	store.RecordAction("t1", "navigate", TelemetryModeAgentic, 200*time.Millisecond, nil, "", "", "https://b.example", nil)
	store.RecordAction("t1", "snapshot", TelemetryModeAgentic, 50*time.Millisecond, nil, "", "", "", nil)
	store.RecordAction("t1", "click", TelemetryModeAgentic, 30*time.Millisecond, errors.New("boom"), ErrCatInputError, "missing_ref", "", nil)

	time.Sleep(15 * time.Millisecond)
	store.SetMode("t1", TelemetryModeHuman)
	store.RecordAwaitingHuman("t1")
	store.RecordAction("t1", "type", TelemetryModeHuman, 20*time.Millisecond, nil, "", "", "", nil)
	store.RecordAction("t1", "scroll", TelemetryModeHuman, 10*time.Millisecond, nil, "", "", "", nil)
	store.RecordAction("t1", "screenshot", TelemetryModeHuman, 40*time.Millisecond, nil, "", "", "", nil)
	store.RecordAction("t1", "eval", TelemetryModeHuman, 15*time.Millisecond, nil, "", "", "", nil)
	store.RecordAction("t1", "fill_login", TelemetryModeHuman, 25*time.Millisecond, nil, "", "", "", nil)
	store.RecordAction("t1", "custom_op", TelemetryModeHuman, 5*time.Millisecond, nil, "", "", "", nil)
	time.Sleep(15 * time.Millisecond)
	store.CloseTab("t1")

	snap := store.Snapshot()
	if snap.Version != diagnosticsSchemaVersion {
		t.Fatalf("version = %d, want %d", snap.Version, diagnosticsSchemaVersion)
	}
	if snap.Aggregate.TotalActions != 10 || snap.Aggregate.SuccessCount != 9 || snap.Aggregate.FailureCount != 1 {
		t.Fatalf("unexpected aggregate counts: %+v", snap.Aggregate)
	}
	if snap.Aggregate.ModeSwitches != 1 || snap.Aggregate.AwaitingHumanCount != 1 {
		t.Fatalf("unexpected modeSwitches/awaitingHuman: %d / %d", snap.Aggregate.ModeSwitches, snap.Aggregate.AwaitingHumanCount)
	}
	ag := snap.Aggregate.ByMode[string(TelemetryModeAgentic)]
	if ag.Actions.Navigations != 2 || ag.Actions.Snapshots != 1 || ag.Actions.Clicks != 1 || ag.Actions.Total != 4 || ag.FailureCount != 1 || ag.Turns != 1 {
		t.Fatalf("unexpected agentic mode stats: %+v", ag)
	}
	if ag.DurationMs < 10 {
		t.Fatalf("expected agentic DurationMs >= 10, got %d", ag.DurationMs)
	}
	hu := snap.Aggregate.ByMode[string(TelemetryModeHuman)]
	if hu.Actions.Types != 1 || hu.Actions.Scrolls != 1 || hu.Actions.Screenshots != 1 || hu.Actions.Evals != 1 || hu.Actions.Autofills != 1 || hu.Actions.Other != 1 || hu.Actions.Total != 6 || hu.Turns != 1 {
		t.Fatalf("unexpected human mode stats: %+v", hu)
	}
	if hu.DurationMs < 10 {
		t.Fatalf("expected human DurationMs >= 10, got %d", hu.DurationMs)
	}
	if snap.Aggregate.ErrorsByCategory[string(ErrCatInputError)] != 1 {
		t.Fatalf("unexpected ErrorsByCategory: %+v", snap.Aggregate.ErrorsByCategory)
	}
	if snap.Aggregate.NavigationLatency.Count != 2 || snap.Aggregate.NavigationLatency.LastMs != 200 || snap.Aggregate.NavigationLatency.AvgMs != 150 || snap.Aggregate.NavigationLatency.MaxMs != 200 {
		t.Fatalf("unexpected navigation latency: %+v", snap.Aggregate.NavigationLatency)
	}
	if snap.Aggregate.Latency.Count != 10 || snap.Aggregate.Latency.LastMs != 5 || snap.Aggregate.Latency.P50Ms <= 0 {
		t.Fatalf("unexpected overall latency: %+v", snap.Aggregate.Latency)
	}

	tabSnap, ok := snap.Tabs["t1"]
	if !ok || !tabSnap.Closed || tabSnap.CurrentMode != TelemetryModeHuman {
		t.Fatalf("unexpected tab telemetry: ok=%v tab=%+v", ok, tabSnap)
	}

	// Verify Export bundles telemetry and errors.
	exp := store.Export()
	if exp.Telemetry.Aggregate.TotalActions != 10 || len(exp.Errors) != 1 {
		t.Fatalf("unexpected export: total=%d errs=%d", exp.Telemetry.Aggregate.TotalActions, len(exp.Errors))
	}

	// Close & reload from disk.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reloaded := NewDiagnosticsStore(stateDir, nil)
	defer reloaded.Close()

	rsnap := reloaded.Snapshot()
	if rsnap.Aggregate.TotalActions != 10 || rsnap.Aggregate.ModeSwitches != 1 || rsnap.Aggregate.AwaitingHumanCount != 1 {
		t.Fatalf("reloaded telemetry mismatch: %+v", rsnap.Aggregate)
	}
	if rerrs := reloaded.Errors("", 10); len(rerrs) != 1 || rerrs[0].ID != 1 {
		t.Fatalf("reloaded errors mismatch: %+v", rerrs)
	}
	// New error after reload must have monotonic ID = 2.
	reloaded.RecordError(ErrorLogEntry{Category: ErrCatCDP, Message: "after reload"}, nil)
	if rerrs := reloaded.Errors("", 10); len(rerrs) != 2 || rerrs[1].ID != 2 {
		t.Fatalf("expected monotonic ID 2 after reload, got %+v", rerrs)
	}

	// ClearErrors & ResetTelemetry.
	if err := reloaded.ClearErrors(); err != nil {
		t.Fatalf("ClearErrors: %v", err)
	}
	if got := reloaded.Errors("", 10); len(got) != 0 {
		t.Fatalf("expected 0 errors after clear, got %d", len(got))
	}
	if err := reloaded.ResetTelemetry(map[string]TelemetryMode{"open-1": TelemetryModeAgentic}); err != nil {
		t.Fatalf("ResetTelemetry: %v", err)
	}
	afterReset := reloaded.Snapshot()
	if afterReset.Aggregate.TotalActions != 0 || afterReset.Aggregate.ModeSwitches != 0 {
		t.Fatalf("expected reset counters, got %+v", afterReset.Aggregate)
	}
	if _, ok := afterReset.Tabs["open-1"]; !ok {
		t.Fatalf("expected open tab preserved after ResetTelemetry")
	}
}

func TestLatencyAccumulatorRollingWindow256(t *testing.T) {
	var acc latencyAccumulator
	// First 256 samples are 1000ms.
	for i := 0; i < 256; i++ {
		acc.add(1000)
	}
	// Next 256 samples overwrite the rolling window with 10ms.
	for i := 0; i < 256; i++ {
		acc.add(10)
	}
	st := acc.stats()
	if st.Count != 512 || st.LastMs != 10 || st.MaxMs != 1000 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.P50Ms != 10 {
		t.Fatalf("expected rolling window P50=10 after overwriting all 256 slots, got %d", st.P50Ms)
	}
	if st.AvgMs < 504 || st.AvgMs > 506 {
		t.Fatalf("expected avg ~505, got %v", st.AvgMs)
	}
}

func TestManagerDiagnosticsAndDispatchHumanInput(t *testing.T) {
	stateDir := t.TempDir()
	mock := NewMockEngineDriver()
	mock.RegisterPage(MockPage{
		URL:   "https://diag.example.com/",
		Title: "Diag",
		Nodes: []RawDOMNode{
			{BackendNodeID: 1, Tag: "button", Label: "Go", Visible: true, Rect: Rect{X: 10, Y: 10, Width: 80, Height: 30}},
		},
	})

	var mu sync.Mutex
	var diagEvents int
	mgr := NewManager(ManagerConfig{
		StateDir: stateDir,
		Driver:   mock,
		OnEvent: func(ev BrowserEvent) {
			if ev.Type == "diagnostics_changed" && ev.Telemetry != nil {
				mu.Lock()
				diagEvents++
				mu.Unlock()
			}
		},
	})
	defer mgr.Close()

	ctx := WithActionMode(context.Background(), TelemetryModeAgentic)
	tab, err := mgr.Open(ctx, OpenTabOptions{URL: "https://diag.example.com/"})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := mgr.Snapshot(ctx, SnapshotOptions{TabID: tab.TabID})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Click(ctx, ClickOptions{TabID: tab.TabID, Ref: "@e1", SnapshotEpoch: snap.SnapshotEpoch}); err != nil {
		t.Fatal(err)
	}

	// Switch to human mode: agentic Click must fail with ErrHumanRequired (human_mode_active).
	if _, err := mgr.SetInputMode(tab.TabID, InputModeHuman); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Click(ctx, ClickOptions{TabID: tab.TabID, Ref: "@e1", SnapshotEpoch: snap.SnapshotEpoch}); !errors.Is(err, ErrHumanRequired) || !strings.Contains(err.Error(), "human_mode_active") {
		t.Fatalf("expected ErrHumanRequired(human_mode_active), got %v", err)
	}

	// Direct human input must succeed and record under human mode.
	if err := mgr.DispatchHumanInput(context.Background(), tab.TabID, TrustedInputEvent{Kind: "click", X: 20, Y: 20, Button: "left"}); err != nil {
		t.Fatalf("DispatchHumanInput: %v", err)
	}
	// Missing tab input logs input_error.
	if err := mgr.DispatchHumanInput(context.Background(), "nonexistent-tab", TrustedInputEvent{Kind: "click", X: 1, Y: 1}); !errors.Is(err, ErrTabNotFound) {
		t.Fatalf("expected ErrTabNotFound, got %v", err)
	}

	// Emit crash, load_error, and console error events.
	mock.EmitEvent(EngineEvent{Kind: "load_error", TabID: tab.TabID, Status: 404, URL: "https://diag.example.com/miss?token=abc", Reason: "HTTP 404"})
	mock.EmitEvent(EngineEvent{Kind: "console", TabID: tab.TabID, Level: "error", Text: "TypeError bearer secret_console_tok"})
	mock.EmitEvent(EngineEvent{Kind: "cdp_error", TabID: tab.TabID, Reason: "cdp_-32000", Text: "Node not found"})
	time.Sleep(80 * time.Millisecond)

	tel := mgr.GetTelemetry()
	hu := tel.Aggregate.ByMode[string(TelemetryModeHuman)]
	if hu.Actions.Clicks != 2 || hu.SuccessCount != 1 || hu.FailureCount != 1 {
		t.Fatalf("expected 2 human clicks (1 ok, 1 failed), got %+v", hu)
	}
	if tel.Aggregate.ErrorsByCategory[string(ErrCatInputError)] < 1 {
		t.Fatalf("expected input_error recorded, got %+v", tel.Aggregate.ErrorsByCategory)
	}
	if tel.Aggregate.ErrorsByCategory[string(ErrCatLoad)] < 1 {
		t.Fatalf("expected load error recorded, got %+v", tel.Aggregate.ErrorsByCategory)
	}
	if tel.Aggregate.ErrorsByCategory[string(ErrCatConsole)] < 1 {
		t.Fatalf("expected console error recorded, got %+v", tel.Aggregate.ErrorsByCategory)
	}
	if tel.Aggregate.ErrorsByCategory[string(ErrCatCDP)] < 1 {
		t.Fatalf("expected cdp error recorded, got %+v", tel.Aggregate.ErrorsByCategory)
	}

	allErrs := mgr.GetErrorLogs("", 50)
	raw, _ := json.Marshal(allErrs)
	if strings.Contains(string(raw), "secret_console_tok") || strings.Contains(string(raw), "token=abc") {
		t.Fatalf("Manager error logs leaked secrets: %s", string(raw))
	}

	exp, err := mgr.ExportDiagnostics()
	if err != nil || len(exp.Errors) == 0 {
		t.Fatalf("ExportDiagnostics failed: err=%v len=%d", err, len(exp.Errors))
	}

	time.Sleep(250 * time.Millisecond)
	mu.Lock()
	gotEvents := diagEvents
	mu.Unlock()
	if gotEvents == 0 {
		t.Fatal("expected at least one diagnostics_changed event")
	}
}

func TestDiagnosticsStoreNoWritesAfterClose(t *testing.T) {
	dir := t.TempDir()
	store := NewDiagnosticsStore(dir, nil)
	store.RecordError(ErrorLogEntry{
		Category: ErrCatLoad,
		Message:  "initial error",
	}, nil)
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Remove the browser diagnostics dir, then attempt post-close writes;
	// none may recreate errors.jsonl or telemetry.json.
	bdir := filepath.Join(dir, "browser")
	if err := os.RemoveAll(bdir); err != nil {
		t.Fatalf("RemoveAll(%s): %v", bdir, err)
	}
	store.RecordError(ErrorLogEntry{
		Category: ErrCatPolicyBlocked,
		Message:  "late error after close",
	}, nil)
	store.RecordAction("tab-1", "click", TelemetryModeAgentic, time.Millisecond, errors.New("late err"), ErrCatToolError, "", "", nil)
	if err := store.Flush(); err != nil {
		t.Fatalf("Flush after Close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := os.Stat(bdir); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to be recreated after Close, stat err=%v", bdir, err)
	}
}
