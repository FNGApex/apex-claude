package quota

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeModelFamily(t *testing.T) {
	tests := []struct {
		harness string
		model   string
		want    string
	}{
		{"claude", "claude-sonnet-4-6", "sonnet"},
		{"claude", "claudeAgent/claude-sonnet-5-5", "sonnet"},
		{"claude", "claude-opus-4-6", "opus"},
		{"claude", "claude-haiku-4-5", "haiku"},
		{"claude", "claude-fable-5-2", "fable"},
		{"claude", "claude-mythos-5", "mythos"},
		{"claude", "", "sonnet"},
		{"claude-code", "default", "sonnet"},
		{"agy", "gemini-helium", "helium"},
		{"agy", "Gemini Helium (High)", "helium"},
		{"agy", "Gemini Helium (Low)", "helium"},
		{"agy", "gemini-4-neon", "neon"},
		{"agy", "Gemini Neon (High)", "neon"},
		{"agy", "gemini-4-carbon", "carbon"},
		{"agy", "Gemini Carbon (Medium)", "carbon"},
		{"antigravity", "", "helium"},
		{"codex", "o3", "codex"},
		{"codex", "gpt-5-codex", "codex"},
		{"codex", "default", "codex"},
		{"", "o3-mini", "codex"},
		{"", "gpt-5", "codex"},
	}

	for _, tc := range tests {
		got := NormalizeModelFamily(tc.harness, tc.model)
		if got != tc.want {
			t.Errorf("NormalizeModelFamily(%q, %q) = %q, want %q", tc.harness, tc.model, got, tc.want)
		}
	}
}

func TestStorePersistenceAndFileMode(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	s := NewStore(dir).WithClock(func() time.Time { return base })

	var notified atomic.Int32
	var mu sync.Mutex
	var lastCount int
	s.OnChange(func(snap UsageSnapshot) {
		notified.Add(1)
		mu.Lock()
		lastCount = len(snap.Accounts)
		mu.Unlock()
		// Calling Snapshot inside listener must not deadlock.
		_ = s.Snapshot()
	})

	u := s.RecordUsage("claude", "acc-1", "claude-sonnet-4-6", 1200, 300, 0.045)
	if u.TotalTokens != 1500 || u.TurnCount != 1 || u.ModelFamily != "sonnet" || u.Headroom != 1.0 || u.Status != StatusHealthy {
		t.Fatalf("unexpected usage: %+v", u)
	}
	if err := s.SetSoftLimit("claude", "acc-1", "sonnet", 2000, 1.0); err != nil {
		t.Fatalf("SetSoftLimit: %v", err)
	}
	s.UpdateWindows("claude", "acc-1", "sonnet", []UsageWindow{
		{Name: "5h", Utilization: 0.4, ResetsAt: base.Add(2 * time.Hour), Source: "header"},
	})

	if notified.Load() != 3 {
		t.Fatalf("expected 3 notifications, got %d", notified.Load())
	}
	mu.Lock()
	if lastCount != 1 {
		t.Fatalf("expected 1 account in snapshot, got %d", lastCount)
	}
	mu.Unlock()

	path := filepath.Join(dir, FileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected mode 0600, got %o", info.Mode().Perm())
	}

	// Reload in a fresh store instance.
	s2 := NewStore(dir).WithClock(func() time.Time { return base })
	snap := s2.Snapshot()
	if len(snap.Accounts) != 1 {
		t.Fatalf("expected 1 persisted account, got %d", len(snap.Accounts))
	}
	got := snap.Accounts[0]
	if got.InputTokens != 1200 || got.OutputTokens != 300 || got.TotalTokens != 1500 {
		t.Fatalf("token mismatch after reload: %+v", got)
	}
	// Soft token limit headroom = 1 - 1500/2000 = 0.25 (lower than 1 - 0.4 = 0.60).
	if got.Headroom < 0.249 || got.Headroom > 0.251 || got.Status != StatusConstrained {
		t.Fatalf("expected headroom=0.25 constrained, got %.4f %s", got.Headroom, got.Status)
	}
}

func TestSoftLimitsAndWindowExpiry(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s := NewStore("").WithClock(func() time.Time { return now })

	if err := s.SetSoftLimit("agy", "default", "neon", 1000, 2.0); err != nil {
		t.Fatal(err)
	}
	u := s.RecordUsage("agy", "default", "gemini-4-neon", 800, 160, 0.20)
	if u.Headroom < 0.039 || u.Headroom > 0.041 || u.Status != StatusThrottled {
		t.Fatalf("expected throttled at 0.04 headroom, got %.4f %s", u.Headroom, u.Status)
	}

	// Cost limit lower than token limit takes precedence.
	if err := s.SetSoftLimit("agy", "default", "helium", 0, 1.0); err != nil {
		t.Fatal(err)
	}
	u2 := s.RecordUsage("agy", "default", "gemini-helium", 100, 50, 0.80)
	if u2.Headroom < 0.199 || u2.Headroom > 0.201 || u2.Status != StatusConstrained {
		t.Fatalf("expected constrained at 0.20 cost headroom, got %.4f %s", u2.Headroom, u2.Status)
	}

	// Window resets automatically once clock passes ResetsAt.
	s.UpdateWindows("claude", "default", "opus", []UsageWindow{
		{Name: "5h", Utilization: 0.98, ResetsAt: now.Add(30 * time.Minute), Source: "oauth"},
	})
	if st := s.Snapshot().Accounts[2].Status; st != StatusThrottled {
		t.Fatalf("expected throttled before reset, got %s", st)
	}
	now = now.Add(31 * time.Minute)
	snap := s.Snapshot()
	var opus AccountUsage
	for _, a := range snap.Accounts {
		if a.Harness == "claude" && a.ModelFamily == "opus" {
			opus = a
		}
	}
	if opus.Headroom != 1.0 || opus.Status != StatusHealthy {
		t.Fatalf("expected opus recovered after window reset, got %.2f %s", opus.Headroom, opus.Status)
	}
}

func TestCooldownExpiryAndClear(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s := NewStore("").WithClock(func() time.Time { return now })

	u := s.RecordRateLimit("claude", "default", "claude-sonnet-4-6", 2*time.Minute, "429")
	if u.Status != StatusCooldown || u.Headroom != 0.0 || u.CooldownReason != "429" {
		t.Fatalf("expected cooldown, got %+v", u)
	}

	// Advance past cooldown expiry.
	now = now.Add(2*time.Minute + time.Second)
	snap := s.Snapshot()
	if snap.Accounts[0].Status != StatusHealthy || snap.Accounts[0].Headroom != 1.0 {
		t.Fatalf("expected recovered after cooldown expiry, got %+v", snap.Accounts[0])
	}

	// Explicit clear before expiry.
	s.RecordRateLimit("claude", "default", "claude-sonnet-4-6", 10*time.Minute, "overloaded")
	if err := s.ClearCooldown("claude", "default", "sonnet"); err != nil {
		t.Fatalf("ClearCooldown: %v", err)
	}
	snap = s.Snapshot()
	if snap.Accounts[0].Status != StatusHealthy || !snap.Accounts[0].CooldownUntil.IsZero() {
		t.Fatalf("expected cleared cooldown, got %+v", snap.Accounts[0])
	}
}

func TestClaudeOAuthProbe(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	const secretToken = "sk-ant-oat01-super-secret-token"

	var sawBeta string
	var sawAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawBeta = r.Header.Get("anthropic-beta")
		sawAuth = r.Header.Get("Authorization") == "Bearer "+secretToken
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"five_hour":        map[string]any{"utilization": 65.0, "resets_at": now.Add(2 * time.Hour).Format(time.RFC3339)},
			"seven_day":        map[string]any{"utilization": 20.0, "resets_at": now.Add(48 * time.Hour).Format(time.RFC3339)},
			"seven_day_sonnet": map[string]any{"utilization": 92.0, "resets_at": now.Add(48 * time.Hour).Format(time.RFC3339)},
			"seven_day_opus":   map[string]any{"utilization": 15.0, "resets_at": now.Add(48 * time.Hour).Format(time.RFC3339)},
			"extra_usage":      map[string]any{"is_enabled": true, "monthly_limit": 5000, "used_credits": 500, "utilization": 10.0},
		})
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	creds := map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken": secretToken,
			"expiresAt":   now.Add(time.Hour).UnixMilli(),
		},
	}
	raw, err := json.Marshal(creds)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, ".credentials.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	storeDir := t.TempDir()
	store := NewStore(storeDir).WithClock(func() time.Time { return now })
	probe := &ClaudeOAuthProbe{
		ConfigDir:  cfgDir,
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
		Timeout:    4 * time.Second,
		Now:        func() time.Time { return now },
	}

	windows, err := probe.Probe(context.Background(), store, "default")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if sawBeta != "oauth-2025-04-20" || !sawAuth {
		t.Fatalf("unexpected headers: beta=%q authOK=%v", sawBeta, sawAuth)
	}
	if len(windows) != 5 {
		t.Fatalf("expected 5 windows, got %d: %+v", len(windows), windows)
	}

	// Ensure secret token is never persisted in usage_limits.json.
	persistedBytes, err := os.ReadFile(filepath.Join(storeDir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(persistedBytes), secretToken) {
		t.Fatalf("secret token leaked into %s", FileName)
	}

	snap := store.Snapshot()
	byFam := map[string]AccountUsage{}
	for _, a := range snap.Accounts {
		byFam[a.ModelFamily] = a
	}
	if byFam[WildcardFamily].Headroom < 0.349 || byFam[WildcardFamily].Headroom > 0.351 {
		t.Fatalf("expected wildcard headroom ~0.35, got %+v", byFam[WildcardFamily])
	}
	if byFam["sonnet"].Headroom < 0.079 || byFam["sonnet"].Headroom > 0.081 {
		t.Fatalf("expected sonnet headroom ~0.08, got %+v", byFam["sonnet"])
	}
	if byFam["opus"].Headroom < 0.849 || byFam["opus"].Headroom > 0.851 {
		t.Fatalf("expected opus headroom ~0.85, got %+v", byFam["opus"])
	}

	// Missing credentials fail gracefully.
	missingProbe := &ClaudeOAuthProbe{ConfigDir: t.TempDir(), Endpoint: srv.URL, HTTPClient: srv.Client()}
	if _, err := missingProbe.Probe(context.Background(), store, "default"); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("expected ErrNoCredentials, got %v", err)
	}

	// 429 triggers account-wide cooldown without leaking token.
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv429.Close()
	probe429 := &ClaudeOAuthProbe{
		ConfigDir:  cfgDir,
		Endpoint:   srv429.URL,
		HTTPClient: srv429.Client(),
		Now:        func() time.Time { return now },
	}
	_, err = probe429.Probe(context.Background(), store, "rate-limited-acc")
	if err == nil || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("expected sanitized 429 error, got %v", err)
	}
	foundCooldown := false
	for _, a := range store.Snapshot().Accounts {
		if a.AccountID == "rate-limited-acc" && a.Status == StatusCooldown {
			foundCooldown = true
		}
	}
	if !foundCooldown {
		t.Fatalf("expected rate-limited-acc in cooldown")
	}
}

func TestPerProviderTierSelectionAndMultiAccountFailover(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s := NewStore("").WithClock(func() time.Time { return now })

	// Claude security tier MUST map to fable (NOT enterprise-only mythos).
	secDec, err := s.SelectForTier(RouteRequest{
		Tier:    "security",
		Harness: "claude",
	})
	if err != nil {
		t.Fatalf("SelectForTier claude security: %v", err)
	}
	if secDec.Selected.Harness != HarnessClaude || secDec.Selected.ModelFamily != "fable" || secDec.Selected.Model != "fable" {
		t.Fatalf("expected claude security -> fable, got %+v", secDec.Selected)
	}

	// Antigravity security tier maps to carbon.
	agySec, err := s.SelectForTier(RouteRequest{
		Tier:    "security",
		Harness: "agy",
	})
	if err != nil {
		t.Fatalf("SelectForTier agy security: %v", err)
	}
	if agySec.Selected.Harness != HarnessAgy || agySec.Selected.ModelFamily != "carbon" {
		t.Fatalf("expected agy security -> carbon, got %+v", agySec.Selected)
	}

	// TOS isolation: rate-limiting Claude MUST NOT silently cross-failover to Antigravity or Codex.
	s.RecordRateLimit("claude", "default", "claude-sonnet-4-6", 5*time.Minute, "429")
	dec, err := s.SelectForTier(RouteRequest{
		Tier:             "standard",
		PreferredHarness: "claude",
	})
	if err != nil {
		t.Fatalf("SelectForTier claude standard under cooldown: %v", err)
	}
	if dec.Selected.Harness != HarnessClaude {
		t.Fatalf("must stay strictly within claude (no cross-provider failover), got %+v", dec)
	}
	if dec.Status != StatusCooldown {
		t.Fatalf("expected cooldown status when single claude account is rate-limited, got %+v", dec)
	}

	// RequireHealthy fails cleanly instead of hopping providers.
	if _, err := s.SelectForTier(RouteRequest{
		Tier:             "standard",
		PreferredHarness: "claude",
		RequireHealthy:   true,
	}); err == nil {
		t.Fatal("expected error when RequireHealthy and claude is in cooldown")
	}

	// Multi-account failover WITHIN the same provider still works seamlessly.
	s.RecordRateLimit("claude", "acc-1", "claude-sonnet-4-6", 5*time.Minute, "429")
	dec, err = s.SelectForTier(RouteRequest{
		Tier:             "standard",
		PreferredHarness: "claude",
		Candidates: []TierCandidate{
			{Harness: "claude", AccountID: "acc-1", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
			{Harness: "claude", AccountID: "acc-2", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
			// Even if another provider candidate is passed, it is strictly excluded when target is claude.
			{Harness: "agy", AccountID: "acc-5", Model: "Gemini Helium (High)", ModelFamily: "helium", Available: true},
		},
	})
	if err != nil {
		t.Fatalf("SelectForTier multi-account: %v", err)
	}
	if dec.Selected.Harness != HarnessClaude || dec.Selected.AccountID != "acc-2" || !dec.FallbackUsed {
		t.Fatalf("expected same-provider failover to claude/acc-2, got %+v", dec)
	}

	// Account-wide wildcard window affects every family of that account.
	s.UpdateWindows("claude", "acc-2", WildcardFamily, []UsageWindow{
		{Name: "5h", Utilization: 0.99, ResetsAt: now.Add(time.Hour), Source: "oauth"},
	})
	_, err = s.SelectForTier(RouteRequest{
		Tier:           "standard",
		Harness:        "claude",
		RequireHealthy: true,
		Candidates: []TierCandidate{
			{Harness: "claude", AccountID: "acc-2", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
		},
	})
	if err == nil {
		t.Fatalf("expected error when RequireHealthy and wildcard window exhausted")
	}

	// Fast tier selects low effort for agy.
	dec, err = s.SelectForTier(RouteRequest{
		Tier:    "fast",
		Harness: "agy",
		Candidates: []TierCandidate{
			{Harness: "agy", AccountID: "default", Model: "Gemini Helium (Low)", ModelFamily: "helium", Available: true},
		},
	})
	if err != nil {
		t.Fatalf("SelectForTier fast: %v", err)
	}
	if dec.Selected.Effort != "low" {
		t.Fatalf("expected fast effort=low, got %q", dec.Selected.Effort)
	}
}

func TestAllConstrainedSameProviderCooldownRanking(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	cands := []TierCandidate{
		{Harness: "claude", AccountID: "default", Model: "claude-opus-4-6", ModelFamily: "opus", Available: true},
		{Harness: "claude", AccountID: "acc-2", Model: "claude-opus-4-6", ModelFamily: "opus", Available: true},
	}

	// 1. Default account in hard 429 cooldown must not beat non-cooldown throttled account on same provider.
	s1 := NewStore("").WithClock(func() time.Time { return now })
	s1.RecordRateLimit("claude", "default", "claude-opus-4-6", 10*time.Minute, "429")
	s1.UpdateWindows("claude", "acc-2", "opus", []UsageWindow{
		{Name: "5h", Utilization: 0.99, ResetsAt: now.Add(time.Hour), Source: "local"},
	})
	dec, err := s1.SelectForTier(RouteRequest{
		Tier:       "deep",
		Harness:    "claude",
		Candidates: cands,
	})
	if err != nil {
		t.Fatalf("SelectForTier throttled vs cooldown: %v", err)
	}
	if dec.Selected.AccountID != "acc-2" || dec.Status != StatusThrottled || !dec.FallbackUsed {
		t.Fatalf("expected non-cooldown throttled claude/acc-2, got %+v", dec)
	}

	// 2. Non-cooldown account at 0.00 headroom (soft limit) still beats default account in hard cooldown.
	s2 := NewStore("").WithClock(func() time.Time { return now })
	s2.RecordRateLimit("claude", "default", "claude-opus-4-6", 10*time.Minute, "429")
	if err := s2.SetSoftLimit("claude", "acc-2", "opus", 100, 0); err != nil {
		t.Fatal(err)
	}
	s2.RecordUsage("claude", "acc-2", "claude-opus-4-6", 100, 0, 0.01)
	dec, err = s2.SelectForTier(RouteRequest{
		Tier:       "deep",
		Harness:    "claude",
		Candidates: cands,
	})
	if err != nil {
		t.Fatalf("SelectForTier zero-headroom throttled vs cooldown: %v", err)
	}
	if dec.Selected.AccountID != "acc-2" || dec.Status != StatusThrottled {
		t.Fatalf("expected non-cooldown claude/acc-2 at 0.00 headroom, got %+v", dec)
	}

	// 3. When all accounts are in hard cooldown, soonest expiry wins over preferredBonus.
	s3 := NewStore("").WithClock(func() time.Time { return now })
	s3.RecordRateLimit("claude", "default", "claude-opus-4-6", 10*time.Minute, "429")
	s3.RecordRateLimit("claude", "acc-2", "claude-opus-4-6", 1*time.Minute, "429")
	dec, err = s3.SelectForTier(RouteRequest{
		Tier:       "deep",
		Harness:    "claude",
		Candidates: cands,
	})
	if err != nil {
		t.Fatalf("SelectForTier all-cooldown: %v", err)
	}
	if dec.Selected.AccountID != "acc-2" || dec.Status != StatusCooldown || !dec.FallbackUsed {
		t.Fatalf("expected soonest-expiring cooldown claude/acc-2, got %+v", dec)
	}
}

func TestAgyAndCodexUsageProbes(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	s := NewStore("").WithClock(func() time.Time { return now })

	// Antigravity `agy usage --json` probe parses remaining_fraction -> utilization for 5h & weekly (7d).
	agyProbe := &AgyUsageProbe{
		BinPath: "agy",
		Run: func(_ context.Context, _ string, _ []string, _ []string) ([]byte, error) {
			return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.41,"reset_time":"2026-12-29T08:00:00Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.87,"reset_time":"2026-12-28T22:30:00Z"}]}]}}}`), nil
		},
	}
	wins, err := agyProbe.Probe(context.Background(), s, "acc-5")
	if err != nil {
		t.Fatalf("AgyUsageProbe: %v", err)
	}
	if len(wins) != 2 {
		t.Fatalf("expected 2 agy windows, got %+v", wins)
	}
	snap := s.Snapshot()
	if len(snap.Accounts) != 1 || snap.Accounts[0].Harness != HarnessAgy {
		t.Fatalf("expected agy wildcard usage bucket, got %+v", snap.Accounts)
	}
	byName := map[string]UsageWindow{}
	for _, w := range snap.Accounts[0].Windows {
		byName[w.Name] = w
	}
	if math.Abs(byName["5h"].Utilization-0.13) > 0.001 {
		t.Fatalf("expected agy 5h utilization ~0.13, got %+v", byName["5h"])
	}
	if math.Abs(byName["7d"].Utilization-0.59) > 0.001 {
		t.Fatalf("expected agy 7d utilization ~0.59, got %+v", byName["7d"])
	}

	// Codex OAuth usage probe parses primary (5h) & secondary (7d) windows.
	codexDir := t.TempDir()
	authJSON := `{"tokens":{"access_token":"secret-codex-tok","account_id":"cgpt-1"}}`
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-codex-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":24,"limit_window_seconds":18000,"reset_at":1798498800},"secondary_window":{"used_percent":52,"limit_window_seconds":604800,"reset_at":1799017200}}}`))
	}))
	defer srv.Close()

	codexProbe := &CodexUsageProbe{
		CodexHome: codexDir,
		Endpoint:  srv.URL,
		Now:       func() time.Time { return now },
	}
	cWins, err := codexProbe.Probe(context.Background(), s, "default")
	if err != nil {
		t.Fatalf("CodexUsageProbe: %v", err)
	}
	if len(cWins) != 2 || math.Abs(cWins[0].Utilization-0.24) > 0.001 || math.Abs(cWins[1].Utilization-0.52) > 0.001 {
		t.Fatalf("unexpected codex windows: %+v", cWins)
	}
}
