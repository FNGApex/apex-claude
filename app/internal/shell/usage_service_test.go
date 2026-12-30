package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"apex/app/internal/mcpbroker"
	"apex/internal/quota"
)

type captureEmitter struct {
	mu     sync.Mutex
	events []emittedEvent
	ch     chan emittedEvent
}

type emittedEvent struct {
	name string
	data any
}

func newCaptureEmitter() *captureEmitter {
	return &captureEmitter{ch: make(chan emittedEvent, 64)}
}

func (e *captureEmitter) Emit(event string, data any) {
	ev := emittedEvent{name: event, data: data}
	e.mu.Lock()
	e.events = append(e.events, ev)
	e.mu.Unlock()
	select {
	case e.ch <- ev:
	default:
	}
}

func (e *captureEmitter) all() []emittedEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]emittedEvent, len(e.events))
	copy(out, e.events)
	return out
}

func (e *captureEmitter) waitFor(t *testing.T, name string, timeout time.Duration) emittedEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-e.ch:
			if ev.name == name {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %q", name)
		}
	}
}

func TestUsageServiceWindowsAndCooldowns(t *testing.T) {
	stateDir := t.TempDir()
	em := newCaptureEmitter()
	svc := NewUsageService(stateDir, nil, em)
	defer svc.ServiceShutdown()

	snap := svc.GetUsageSnapshot()
	if snap.Accounts == nil || len(snap.Accounts) != 0 {
		t.Fatalf("expected empty non-nil Accounts, got %#v", snap.Accounts)
	}

	svc.Store().UpdateWindows("claude", "acc-1", quota.WildcardFamily, []quota.UsageWindow{
		{Name: "5h", Utilization: 0.96, Source: "oauth"},
		{Name: "7d", Utilization: 0.25, Source: "oauth"},
		{Name: "extra", Utilization: 0.99, Source: "oauth"},
	})
	svc.RecordUsage("claude", "acc-1", "claude-sonnet-4-6", 800, 180, 1.5)
	ev := em.waitFor(t, EventUsageChanged, 2*time.Second)
	if _, ok := ev.data.(quota.UsageSnapshot); !ok {
		t.Fatalf("expected quota.UsageSnapshot payload, got %T", ev.data)
	}

	snap = svc.GetUsageSnapshot()
	if len(snap.Accounts) != 1 || snap.Accounts[0].ModelFamily != quota.WildcardFamily {
		t.Fatalf("expected single collapsed account row, got %+v", snap.Accounts)
	}
	if len(snap.Accounts[0].Windows) != 2 {
		t.Fatalf("expected only real 5h & 7d windows (no extra), got %+v", snap.Accounts[0].Windows)
	}
	if snap.Accounts[0].Status != quota.StatusThrottled {
		t.Fatalf("expected throttled status at 96%% 5h utilization, got %q (headroom=%.2f)",
			snap.Accounts[0].Status, snap.Accounts[0].Headroom)
	}

	svc.RecordRateLimit("claude", "acc-1", "sonnet", 5*time.Minute, "429 too many requests")
	snap = svc.GetUsageSnapshot()
	if snap.Accounts[0].Status != quota.StatusCooldown {
		t.Fatalf("expected cooldown status, got %q", snap.Accounts[0].Status)
	}

	snap, err := svc.ClearCooldown(ClearCooldownRequest{
		Harness:     "claude",
		AccountID:   "acc-1",
		ModelFamily: quota.WildcardFamily,
	})
	if err != nil {
		t.Fatalf("ClearCooldown: %v", err)
	}
	if snap.Accounts[0].Status == quota.StatusCooldown {
		t.Fatalf("expected cooldown cleared, still %q", snap.Accounts[0].Status)
	}

	// Verify persistence on disk.
	reloaded := NewUsageService(stateDir, nil, nil)
	defer reloaded.ServiceShutdown()
	rs := reloaded.GetUsageSnapshot()
	if len(rs.Accounts) != 1 || rs.Accounts[0].TotalTokens != 980 {
		t.Fatalf("expected persisted usage 980 tokens, got %+v", rs.Accounts)
	}
}

func TestUsageServiceProviderTiersAndNoAccountCycling(t *testing.T) {
	stateDir := t.TempDir()
	svc := NewUsageService(stateDir, nil, newCaptureEmitter())
	defer svc.ServiceShutdown()

	tiers := svc.GetProviderTiers()
	wantOrder := []string{"fast", "standard", "deep", "audit", "security"}
	if len(tiers) != len(wantOrder) {
		t.Fatalf("expected %d provider tiers, got %d", len(wantOrder), len(tiers))
	}
	for i, w := range wantOrder {
		if tiers[i].Tier != w {
			t.Fatalf("tier[%d]: want %q, got %q", i, w, tiers[i].Tier)
		}
	}

	// Verify Claude security tier maps to fable (not enterprise-only mythos).
	secDec, err := svc.SelectForTier(quota.RouteRequest{
		Tier:    "security",
		Harness: "claude",
	})
	if err != nil {
		t.Fatalf("SelectForTier(security): %v", err)
	}
	if secDec.Selected.Harness != "claude" || secDec.Selected.ModelFamily != "fable" {
		t.Fatalf("expected claude security -> fable, got %+v", secDec)
	}

	// TOS compliance: rate-limiting Claude acc-1 MUST NOT automatically cycle to acc-2 or cross to agy.
	svc.RecordRateLimit("claude", "acc-1", "sonnet", 5*time.Minute, "HTTP 429")
	dec, err := svc.SelectForTier(quota.RouteRequest{
		Tier:      "standard",
		Harness:   "claude",
		AccountID: "acc-1",
		Candidates: []quota.TierCandidate{
			{Harness: "claude", AccountID: "acc-1", Model: "sonnet", ModelFamily: "sonnet", Available: true},
			{Harness: "claude", AccountID: "acc-2", Model: "sonnet", ModelFamily: "sonnet", Available: true},
			{Harness: "agy", AccountID: "default", Model: "Gemini Helium (High)", ModelFamily: "helium", Available: true},
		},
	})
	if err != nil {
		t.Fatalf("SelectForTier(standard): %v", err)
	}
	if dec.Selected.Harness != "claude" || dec.Selected.AccountID != "acc-1" || dec.Status != quota.StatusCooldown || dec.FallbackUsed {
		t.Fatalf("must stay pinned to claude/acc-1 (never cycle to acc-2), got %+v", dec)
	}

	// Exhausted 5h window on default claude account stays throttled without swapping providers/accounts.
	svc.Store().UpdateWindows("claude", quota.DefaultAccountID, quota.WildcardFamily, []quota.UsageWindow{
		{Name: "5h", Utilization: 0.99, Source: "oauth"},
	})
	deepDec, err := svc.SelectForTier(quota.RouteRequest{
		Tier:             "deep",
		PreferredHarness: "claude",
	})
	if err != nil {
		t.Fatalf("SelectForTier(deep): %v", err)
	}
	if deepDec.Selected.Harness != "claude" || deepDec.Status != quota.StatusThrottled {
		t.Fatalf("expected strictly claude throttled (no cross-provider/account swap), got %+v", deepDec)
	}
}

func TestUsageServiceManagedAccountsAndActivePinning(t *testing.T) {
	stateDir := t.TempDir()
	hm := NewHarnessManager(stateDir, nil)
	acc1, err := hm.AddAccount("claude", "Personal")
	if err != nil {
		t.Fatalf("AddAccount(1): %v", err)
	}
	acc2, err := hm.AddAccount("claude", "Work")
	if err != nil {
		t.Fatalf("AddAccount(2): %v", err)
	}
	if err := hm.SetActiveAccount("claude", acc2.ID); err != nil {
		t.Fatalf("SetActiveAccount: %v", err)
	}
	if got := hm.ActiveAccountID("claude"); got != acc2.ID {
		t.Fatalf("ActiveAccountID(claude) = %q, want %q", got, acc2.ID)
	}

	svc := NewUsageService(stateDir, hm, nil)
	defer svc.ServiceShutdown()

	// Seed a stale "default" bucket and real 5h/7d windows on acc2.
	svc.RecordUsage("claude", quota.DefaultAccountID, "claude-sonnet-4-6", 5000, 1000, 0.5)
	svc.Store().UpdateWindows("claude", acc2.ID, quota.WildcardFamily, []quota.UsageWindow{
		{Name: "5h", Utilization: 0.55, Source: "oauth"},
		{Name: "7d", Utilization: 0.15, Source: "oauth"},
	})

	snap := svc.GetUsageSnapshot()
	var claudeRows []quota.AccountUsage
	for _, a := range snap.Accounts {
		if a.Harness == "claude" {
			claudeRows = append(claudeRows, a)
		}
	}
	if len(claudeRows) != 2 {
		t.Fatalf("expected exactly 2 managed claude rows (dropping stale default), got %+v", claudeRows)
	}
	var sawAcc1, sawAcc2 bool
	for _, r := range claudeRows {
		if r.AccountID == quota.DefaultAccountID {
			t.Fatalf("stale default row should be dropped when managed accounts exist: %+v", r)
		}
		if r.AccountID == acc1.ID {
			sawAcc1 = true
			if r.Active || r.Label != "Personal" {
				t.Fatalf("unexpected acc1 row: %+v", r)
			}
		}
		if r.AccountID == acc2.ID {
			sawAcc2 = true
			if !r.Active || r.Label != "Work" || len(r.Windows) != 2 {
				t.Fatalf("unexpected acc2 row: %+v", r)
			}
		}
	}
	if !sawAcc1 || !sawAcc2 {
		t.Fatalf("missing expected managed accounts: %+v", claudeRows)
	}

	// Put active acc2 into cooldown: SelectForTier without explicit AccountID must stay pinned to acc2, never cycling to acc1.
	svc.RecordRateLimit("claude", acc2.ID, "sonnet", 5*time.Minute, "429")
	dec, err := svc.SelectForTier(quota.RouteRequest{
		Tier:    "standard",
		Harness: "claude",
	})
	if err != nil {
		t.Fatalf("SelectForTier: %v", err)
	}
	if dec.Selected.AccountID != acc2.ID || dec.Status != quota.StatusCooldown {
		t.Fatalf("must stay pinned to active %s (never cycle to %s), got %+v", acc2.ID, acc1.ID, dec)
	}
}

func TestUsageServiceRefreshUsage(t *testing.T) {
	stateDir := t.TempDir()
	svc := NewUsageService(stateDir, nil, newCaptureEmitter())
	defer svc.ServiceShutdown()

	var claudeCalled, agyCalled, codexCalled int
	var mu sync.Mutex
	svc.claudeProbeFn = func(_ context.Context, store *quota.Store, _, accountID string) ([]quota.UsageWindow, error) {
		mu.Lock()
		claudeCalled++
		mu.Unlock()
		wins := []quota.UsageWindow{
			{Name: "5h", Utilization: 0.42, Source: "oauth"},
			{Name: "7d", Utilization: 0.65, Source: "oauth"},
		}
		store.UpdateWindows(quota.HarnessClaude, accountID, quota.WildcardFamily, wins)
		return wins, nil
	}
	svc.agyProbeFn = func(_ context.Context, store *quota.Store, _, accountID string, _ []string) ([]quota.UsageWindow, error) {
		mu.Lock()
		agyCalled++
		mu.Unlock()
		wins := []quota.UsageWindow{
			{Name: "5h", Utilization: 0.13, Source: "agy-cli"},
			{Name: "7d", Utilization: 0.59, Source: "agy-cli"},
		}
		store.UpdateWindows(quota.HarnessAgy, accountID, quota.WildcardFamily, wins)
		return wins, nil
	}
	svc.codexProbeFn = func(_ context.Context, store *quota.Store, _, accountID string) ([]quota.UsageWindow, error) {
		mu.Lock()
		codexCalled++
		mu.Unlock()
		wins := []quota.UsageWindow{
			{Name: "5h", Utilization: 0.20, Source: "codex-oauth"},
			{Name: "7d", Utilization: 0.35, Source: "codex-oauth"},
		}
		store.UpdateWindows(quota.HarnessCodex, accountID, quota.WildcardFamily, wins)
		return wins, nil
	}

	snap, err := svc.RefreshUsage()
	if err != nil {
		t.Fatalf("RefreshUsage: %v", err)
	}
	if claudeCalled == 0 || codexCalled == 0 {
		t.Fatalf("expected claude and codex probes to be invoked (claude=%d agy=%d codex=%d)", claudeCalled, agyCalled, codexCalled)
	}
	if len(snap.Accounts) < 2 {
		t.Fatalf("unexpected refreshed snapshot: %+v", snap.Accounts)
	}
}

func TestUsageServiceSessionManagerRateLimitAndGuardrails(t *testing.T) {
	stateDir := t.TempDir()
	em := newCaptureEmitter()
	ws := NewWorkspaceRegistry(em)
	mgr := NewSessionManager(em, ws)
	usage := NewUsageService(stateDir, nil, em)
	defer usage.ServiceShutdown()
	swarmSvc := NewSwarmService(filepath.Join(stateDir, "swarms-unused"), em)
	defer swarmSvc.ServiceShutdown()

	mgr.SetUsageService(usage)
	mgr.SetSwarmService(swarmSvc)

	// Add a top-level thread and a delegated worker thread directly.
	orch := mgr.newThread("t1", "", "Orch")
	orch.harness = "claude"
	orch.accountID = "acc-1"
	orch.model = "claude-sonnet-4-6"
	mgr.regMu.Lock()
	mgr.threads[orch.id] = orch
	mgr.order = append(mgr.order, orch)
	mgr.regMu.Unlock()

	worker := mgr.newThread("t2", "", "Worker")
	worker.parentThreadID = orch.id
	worker.role = RoleWorker
	worker.harness = "claude"
	mgr.regMu.Lock()
	mgr.threads[worker.id] = worker
	mgr.order = append(mgr.order, worker)
	mgr.regMu.Unlock()

	// Thread callbacks record usage and rate limit safely.
	orch.onUsage("claude", "acc-1", "claude-sonnet-4-6", 250, 0, 0.25)
	orch.onRateLimit("claude", "acc-1", "claude-sonnet-4-6", 2*time.Minute, "HTTP 429 rate limit exceeded")

	snap := usage.GetUsageSnapshot()
	if len(snap.Accounts) != 1 {
		t.Fatalf("expected 1 usage account, got %+v", snap.Accounts)
	}
	if snap.Accounts[0].TotalTokens != 250 || snap.Accounts[0].Status != quota.StatusCooldown {
		t.Fatalf("unexpected account state: %+v", snap.Accounts[0])
	}

	// Guardrails: delegated workers MUST be denied swarm_start, swarm_request, swarm_conclude, spawn_subagent, spawn_internal_subagent.
	ctx := context.Background()
	if _, err := mgr.SwarmStart(ctx, worker.id, mcpbroker.SwarmStartArgs{Title: "bad"}); err == nil {
		t.Fatal("expected worker SwarmStart to be denied")
	}
	if _, err := mgr.SwarmRequest(ctx, worker.id, mcpbroker.SwarmRequestArgs{SwarmID: "s1", Prompt: "bad"}); err == nil {
		t.Fatal("expected worker SwarmRequest to be denied")
	}
	if _, err := mgr.SwarmConclude(ctx, worker.id, mcpbroker.SwarmConcludeArgs{SwarmID: "s1"}); err == nil {
		t.Fatal("expected worker SwarmConclude to be denied")
	}
	if _, err := mgr.SpawnSubagent(ctx, worker.id, mcpbroker.SpawnSubagentArgs{Brief: "bad"}); err == nil {
		t.Fatal("expected worker SpawnSubagent to be denied")
	}
	if _, err := mgr.SpawnInternalSubagent(ctx, worker.id, mcpbroker.SpawnSubagentArgs{Brief: "bad"}); err == nil {
		t.Fatal("expected worker SpawnInternalSubagent to be denied")
	}

	// Non-worker thread can query quota via MCP backend.
	if _, err := mgr.QuotaStatus(ctx, orch.id); err != nil {
		t.Fatalf("QuotaStatus: %v", err)
	}
	if _, err := mgr.QuotaSelect(ctx, orch.id, mcpbroker.QuotaSelectArgs{Tier: "standard"}); err != nil {
		t.Fatalf("QuotaSelect: %v", err)
	}
	if !isRateLimitError("API Error: 429 Too Many Requests") || !isRateLimitError("model overloaded") || !isRateLimitError("quota exceeded") {
		t.Fatal("expected rate-limit patterns to be detected")
	}
	if isRateLimitError("syntax error on line 10") {
		t.Fatal("did not expect syntax error to match rate-limit detection")
	}
}

func TestMCPToolsListGatedBySwarmQuotaEnabled(t *testing.T) {
	listTools := func(t *testing.T, mgr *SessionManager) map[string]bool {
		t.Helper()
		b, err := mcpbroker.Start(mgr)
		if err != nil {
			t.Fatalf("mcpbroker.Start: %v", err)
		}
		defer b.Close()
		tok, err := b.IssueToken("t1")
		if err != nil {
			t.Fatalf("IssueToken: %v", err)
		}
		req, _ := http.NewRequest(http.MethodPost, b.URL(), bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("tools/list HTTP: %v", err)
		}
		defer resp.Body.Close()
		var out struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode tools/list: %v", err)
		}
		names := make(map[string]bool, len(out.Result.Tools))
		for _, tool := range out.Result.Tools {
			names[tool.Name] = true
		}
		return names
	}

	em := newCaptureEmitter()
	mgr := NewSessionManager(em, NewWorkspaceRegistry(em))

	// Unattached: swarm/quota/reflection tools must NOT be advertised.
	unattached := listTools(t, mgr)
	if unattached[mcpbroker.ToolSwarmStart] || unattached[mcpbroker.ToolQuotaStatus] || unattached[mcpbroker.ToolReflectionDigest] {
		t.Fatalf("expected swarm/quota/reflection tools omitted when services unattached, got %v", unattached)
	}

	// Attached: all 10 tools MUST be advertised.
	stateDir := t.TempDir()
	usage := NewUsageService(stateDir, nil, em)
	defer usage.ServiceShutdown()
	swarmSvc := NewSwarmService(filepath.Join(stateDir, "swarms"), em)
	defer swarmSvc.ServiceShutdown()
	mgr.SetUsageService(usage)
	mgr.SetSwarmService(swarmSvc)

	attached := listTools(t, mgr)
	for _, want := range []string{
		mcpbroker.ToolSwarmStart,
		mcpbroker.ToolSwarmRequest,
		mcpbroker.ToolSwarmStatus,
		mcpbroker.ToolSwarmPost,
		mcpbroker.ToolSwarmRead,
		mcpbroker.ToolSwarmConclude,
		mcpbroker.ToolQuotaStatus,
		mcpbroker.ToolQuotaSelect,
		mcpbroker.ToolReflectionList,
		mcpbroker.ToolReflectionDigest,
	} {
		if !attached[want] {
			t.Fatalf("expected tool %q to be listed when services attached", want)
		}
	}
}

func TestUsageServiceExpiredWindowParityAndNaNSafety(t *testing.T) {
	baseNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	resetAt := baseNow.Add(30 * time.Minute)

	// 1. Expired-window parity between quota.Store and recomputeAccountHeadroom
	//    (before ResetsAt -> throttled; at ResetsAt and after ResetsAt -> cleared).
	for _, tc := range []struct {
		name         string
		now          time.Time
		wantHeadroom float64
		wantStatus   string
	}{
		{"before_reset", baseNow, 0.0, quota.StatusThrottled},
		{"at_exact_reset", resetAt, 0.80, quota.StatusHealthy},
		{"after_reset", resetAt.Add(time.Second), 0.80, quota.StatusHealthy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windows := []quota.UsageWindow{
				{Name: "5h", Utilization: 1.0, ResetsAt: resetAt, Source: "codex-oauth"},
				{Name: "7d", Utilization: 0.20, ResetsAt: baseNow.Add(48 * time.Hour), Source: "codex-oauth"},
			}
			store := quota.NewStore("").WithClock(func() time.Time { return tc.now })
			store.UpdateWindows(quota.HarnessCodex, "acc-1", quota.WildcardFamily, windows)
			storeAcc := store.Snapshot().Accounts[0]

			svcAcc := quota.AccountUsage{
				Harness:     quota.HarnessCodex,
				AccountID:   "acc-1",
				ModelFamily: quota.WildcardFamily,
				Windows:     windows,
			}
			recomputeAccountHeadroom(&svcAcc, tc.now)

			if math.Abs(storeAcc.Headroom-tc.wantHeadroom) > 1e-9 || storeAcc.Status != tc.wantStatus {
				t.Errorf("quota.Store: got headroom=%.4f status=%q, want %.4f %q",
					storeAcc.Headroom, storeAcc.Status, tc.wantHeadroom, tc.wantStatus)
			}
			if math.Abs(svcAcc.Headroom-tc.wantHeadroom) > 1e-9 || svcAcc.Status != tc.wantStatus {
				t.Errorf("recomputeAccountHeadroom: got headroom=%.4f status=%q, want %.4f %q",
					svcAcc.Headroom, svcAcc.Status, tc.wantHeadroom, tc.wantStatus)
			}
			if math.Abs(storeAcc.Headroom-svcAcc.Headroom) > 1e-9 || storeAcc.Status != svcAcc.Status {
				t.Errorf("parity mismatch: store=(%.4f,%q) svc=(%.4f,%q)",
					storeAcc.Headroom, storeAcc.Status, svcAcc.Headroom, svcAcc.Status)
			}
		})
	}

	// 2. NaN / +Inf / -Inf safety in recomputeAccountHeadroom matches quota.Store clamp01.
	t.Run("nan_and_inf_safety", func(t *testing.T) {
		future := baseNow.Add(time.Hour)
		cases := []struct {
			name         string
			windows      []quota.UsageWindow
			wantHeadroom float64
			wantStatus   string
		}{
			{
				name:         "nan_only_treated_as_zero_utilization",
				windows:      []quota.UsageWindow{{Name: "5h", Utilization: math.NaN(), ResetsAt: future, Source: "oauth"}},
				wantHeadroom: 1.0,
				wantStatus:   quota.StatusHealthy,
			},
			{
				name: "nan_with_active_window_keeps_active_headroom",
				windows: []quota.UsageWindow{
					{Name: "5h", Utilization: math.NaN(), ResetsAt: future, Source: "oauth"},
					{Name: "7d", Utilization: 0.25, ResetsAt: future, Source: "oauth"},
				},
				wantHeadroom: 0.75,
				wantStatus:   quota.StatusHealthy,
			},
			{
				name:         "pos_inf_clamped_to_full_utilization",
				windows:      []quota.UsageWindow{{Name: "5h", Utilization: math.Inf(1), ResetsAt: future, Source: "oauth"}},
				wantHeadroom: 0.0,
				wantStatus:   quota.StatusThrottled,
			},
			{
				name:         "neg_inf_clamped_to_zero_utilization",
				windows:      []quota.UsageWindow{{Name: "5h", Utilization: math.Inf(-1), ResetsAt: future, Source: "oauth"}},
				wantHeadroom: 1.0,
				wantStatus:   quota.StatusHealthy,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				acc := quota.AccountUsage{
					Harness:     quota.HarnessCodex,
					AccountID:   "acc-1",
					ModelFamily: quota.WildcardFamily,
					Windows:     tc.windows,
				}
				recomputeAccountHeadroom(&acc, baseNow)
				if math.IsNaN(acc.Headroom) || math.Abs(acc.Headroom-tc.wantHeadroom) > 1e-9 || acc.Status != tc.wantStatus {
					t.Errorf("%s: got headroom=%v status=%q, want %.4f %q",
						tc.name, acc.Headroom, acc.Status, tc.wantHeadroom, tc.wantStatus)
				}
			})
		}
	})

	// 3. End-to-end UsageService.GetUsageSnapshot clears expired exhausted window.
	t.Run("usage_service_snapshot_skips_expired_exhausted_window", func(t *testing.T) {
		svc := NewUsageService(t.TempDir(), nil, nil)
		defer svc.ServiceShutdown()

		past := time.Now().UTC().Add(-time.Minute)
		future := time.Now().UTC().Add(time.Hour)
		svc.Store().UpdateWindows(quota.HarnessCodex, "acc-expired", quota.WildcardFamily, []quota.UsageWindow{
			{Name: "5h", Utilization: 1.0, ResetsAt: past, Source: "codex-oauth"},
			{Name: "7d", Utilization: 0.01, ResetsAt: future, Source: "codex-oauth"},
		})
		snap := svc.GetUsageSnapshot()
		if len(snap.Accounts) != 1 {
			t.Fatalf("expected 1 account, got %+v", snap.Accounts)
		}
		acc := snap.Accounts[0]
		if math.Abs(acc.Headroom-0.99) > 1e-9 || acc.Status != quota.StatusHealthy {
			t.Fatalf("expected expired 5h window skipped leaving headroom=0.99 healthy, got headroom=%.4f status=%q",
				acc.Headroom, acc.Status)
		}
	})
}
