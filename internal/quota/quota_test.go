package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		{"grok", "", "grok"},
		{"grok-build", "default", "grok"},
		{"grok", "grok-4.7", "grok"},
		{"grok", "claude-sonnet-5-5", "sonnet"},
		{"vibe", "", "mistral"},
		{"mistral-vibe", "mistral-large-4-0", "mistral"},
		{"vibe", "devstral-x", "mistral"},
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
	s.UpdateWindows("claude", "acc-1", WildcardFamily, []UsageWindow{
		{Name: "5h", Utilization: 0.75, ResetsAt: base.Add(2 * time.Hour), Source: "oauth"},
	})

	if notified.Load() != 2 {
		t.Fatalf("expected 2 notifications, got %d", notified.Load())
	}
	mu.Lock()
	if lastCount != 2 {
		t.Fatalf("expected 2 buckets in snapshot, got %d", lastCount)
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
	if len(snap.Accounts) != 2 {
		t.Fatalf("expected 2 persisted buckets, got %d", len(snap.Accounts))
	}
	var gotWild, gotSonnet AccountUsage
	for _, a := range snap.Accounts {
		if a.ModelFamily == WildcardFamily {
			gotWild = a
		} else {
			gotSonnet = a
		}
	}
	if gotSonnet.InputTokens != 1200 || gotSonnet.OutputTokens != 300 || gotSonnet.TotalTokens != 1500 {
		t.Fatalf("token mismatch after reload: %+v", gotSonnet)
	}
	// 5h window headroom = 1 - 0.75 = 0.25 (constrained).
	if gotWild.Headroom < 0.249 || gotWild.Headroom > 0.251 || gotWild.Status != StatusConstrained {
		t.Fatalf("expected headroom=0.25 constrained, got %.4f %s", gotWild.Headroom, gotWild.Status)
	}
}

func TestWindowHeadroomAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s := NewStore("").WithClock(func() time.Time { return now })

	// Window resets automatically once clock passes ResetsAt.
	s.UpdateWindows("claude", "default", WildcardFamily, []UsageWindow{
		{Name: "5h", Utilization: 0.98, ResetsAt: now.Add(30 * time.Minute), Source: "oauth"},
		{Name: "7d", Utilization: 0.20, ResetsAt: now.Add(48 * time.Hour), Source: "oauth"},
	})
	if st := s.Snapshot().Accounts[0].Status; st != StatusThrottled {
		t.Fatalf("expected throttled before reset, got %s", st)
	}
	now = now.Add(31 * time.Minute)
	snap := s.Snapshot()
	acc := snap.Accounts[0]
	if acc.Headroom < 0.799 || acc.Headroom > 0.801 || acc.Status != StatusHealthy {
		t.Fatalf("expected recovered to 7d headroom ~0.80 after 5h reset, got %.2f %s", acc.Headroom, acc.Status)
	}
}

func TestCooldownExpiryAndClear(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s := NewStore("").WithClock(func() time.Time { return now })

	u := s.RecordRateLimit("claude", "default", "claude-sonnet-4-6", 2*time.Minute, "429")
	if u.ModelFamily != WildcardFamily || u.Status != StatusCooldown || u.Headroom != 0.0 || u.CooldownReason != "429" {
		t.Fatalf("expected account-wide cooldown, got %+v", u)
	}

	// Advance past cooldown expiry.
	now = now.Add(2*time.Minute + time.Second)
	snap := s.Snapshot()
	if snap.Accounts[0].Status != StatusHealthy || snap.Accounts[0].Headroom != 1.0 {
		t.Fatalf("expected recovered after cooldown expiry, got %+v", snap.Accounts[0])
	}

	// Explicit clear before expiry.
	s.RecordRateLimit("claude", "default", "claude-sonnet-4-6", 10*time.Minute, "overloaded")
	if err := s.ClearCooldown("claude", "default", WildcardFamily); err != nil {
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
	if len(windows) != 2 {
		t.Fatalf("expected 2 account-wide windows (5h, 7d), got %d: %+v", len(windows), windows)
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
	if len(snap.Accounts) != 1 || snap.Accounts[0].ModelFamily != WildcardFamily {
		t.Fatalf("expected only wildcard account bucket, got %+v", snap.Accounts)
	}
	if snap.Accounts[0].Headroom < 0.349 || snap.Accounts[0].Headroom > 0.351 {
		t.Fatalf("expected wildcard headroom ~0.35, got %+v", snap.Accounts[0])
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

	// TOS compliance: NEVER automatically cycle across accounts.
	// 1. Multiple accounts without explicit AccountID must return an error.
	s.RecordRateLimit("claude", "acc-1", "claude-sonnet-4-6", 5*time.Minute, "429")
	if _, err := s.SelectForTier(RouteRequest{
		Tier:             "standard",
		PreferredHarness: "claude",
		Candidates: []TierCandidate{
			{Harness: "claude", AccountID: "acc-1", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
			{Harness: "claude", AccountID: "acc-2", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
			{Harness: "agy", AccountID: "acc-5", Model: "Gemini Helium (High)", ModelFamily: "helium", Available: true},
		},
	}); err == nil {
		t.Fatal("expected error when routing across multiple accounts without explicit AccountID")
	}

	// 2. Pinned exhausted/cooldown account MUST NOT swap to healthy acc-2.
	dec, err = s.SelectForTier(RouteRequest{
		Tier:             "standard",
		Harness:          "claude",
		AccountID:        "acc-1",
		Candidates: []TierCandidate{
			{Harness: "claude", AccountID: "acc-1", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
			{Harness: "claude", AccountID: "acc-2", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
		},
	})
	if err != nil {
		t.Fatalf("SelectForTier pinned acc-1 under cooldown: %v", err)
	}
	if dec.Selected.AccountID != "acc-1" || dec.Status != StatusCooldown || dec.FallbackUsed {
		t.Fatalf("must stay pinned to acc-1 (never cycle to acc-2), got %+v", dec)
	}

	// 3. RequireHealthy with pinned exhausted account returns error instead of swapping to acc-2.
	if _, err := s.SelectForTier(RouteRequest{
		Tier:           "standard",
		Harness:        "claude",
		AccountID:      "acc-1",
		RequireHealthy: true,
		Candidates: []TierCandidate{
			{Harness: "claude", AccountID: "acc-1", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
			{Harness: "claude", AccountID: "acc-2", Model: "claude-sonnet-4-6", ModelFamily: "sonnet", Available: true},
		},
	}); err == nil {
		t.Fatal("expected error when RequireHealthy and pinned account is in cooldown")
	}

	// Account-wide wildcard window affects every family of that account.
	s.UpdateWindows("claude", "acc-2", WildcardFamily, []UsageWindow{
		{Name: "5h", Utilization: 0.99, ResetsAt: now.Add(time.Hour), Source: "oauth"},
	})
	_, err = s.SelectForTier(RouteRequest{
		Tier:           "standard",
		Harness:        "claude",
		AccountID:      "acc-2",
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

func TestPinnedAccountExhaustedNeverCycles(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	cands := []TierCandidate{
		{Harness: "claude", AccountID: "acc-1", Model: "claude-opus-4-6", ModelFamily: "opus", Available: true},
		{Harness: "claude", AccountID: "acc-2", Model: "claude-opus-4-6", ModelFamily: "opus", Available: true},
	}

	s := NewStore("").WithClock(func() time.Time { return now })
	s.UpdateWindows("claude", "acc-1", WildcardFamily, []UsageWindow{
		{Name: "5h", Utilization: 0.99, ResetsAt: now.Add(time.Hour), Source: "oauth"},
	})
	dec, err := s.SelectForTier(RouteRequest{
		Tier:       "deep",
		Harness:    "claude",
		AccountID:  "acc-1",
		Candidates: cands,
	})
	if err != nil {
		t.Fatalf("SelectForTier pinned exhausted acc-1: %v", err)
	}
	if dec.Selected.AccountID != "acc-1" || dec.Status != StatusThrottled || dec.FallbackUsed {
		t.Fatalf("expected pinned exhausted claude/acc-1 without cycling, got %+v", dec)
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

func TestGrokAndVibeRouting(t *testing.T) {
	s := NewStore("")
	efforts := map[string]string{"fast": "low", "standard": "medium", "deep": "high"}
	for harness, family := range map[string]string{HarnessGrok: "grok", HarnessVibe: "mistral"} {
		for tier, effort := range efforts {
			dec, err := s.SelectForTier(RouteRequest{Tier: tier, Harness: harness})
			if err != nil {
				t.Fatalf("%s %s: %v", harness, tier, err)
			}
			got := dec.Selected
			// "default" leaves the model to the CLI, so no id is made up here.
			if got.Harness != harness || got.ModelFamily != family || got.Effort != effort || got.Model != "default" {
				t.Errorf("%s %s = %+v", harness, tier, got)
			}
		}
	}
	// They come last, so a request without a harness is routed as before.
	for tier := range efforts {
		dec, err := s.SelectForTier(RouteRequest{Tier: tier})
		if err != nil {
			t.Fatal(err)
		}
		if h := dec.Selected.Harness; h == HarnessGrok || h == HarnessVibe {
			t.Errorf("%s without a harness went to %s", tier, h)
		}
	}
	for _, tier := range []string{"audit", "security"} {
		for _, harness := range []string{HarnessGrok, HarnessVibe} {
			if dec, err := s.SelectForTier(RouteRequest{Tier: tier, Harness: harness}); err == nil && dec.Selected.Harness == harness {
				t.Errorf("%s must not be offered for %s", harness, tier)
			}
		}
	}
}

func writeTestClaudeCreds(t *testing.T, now time.Time) string {
	t.Helper()
	cfgDir := t.TempDir()
	raw, err := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken": "test-claude-oauth-token",
			"expiresAt":   now.Add(time.Hour).UnixMilli(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, ".credentials.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgDir
}

func writeTestCodexCreds(t *testing.T) string {
	t.Helper()
	codexDir := t.TempDir()
	authJSON := `{"tokens":{"access_token":"test-codex-oauth-token","account_id":"test-cgpt-acc"}}`
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return codexDir
}

func TestOAuthUtilizationPercentRegression(t *testing.T) {
	t.Run("normalizeOAuthUtilization_unit", func(t *testing.T) {
		unitCases := []struct {
			name string
			in   float64
			want float64
		}{
			{"negative", -5, 0.0},
			{"zero", 0, 0.0},
			{"half_percent", 0.5, 0.005},
			{"one_percent_int", 1, 0.01},
			{"one_percent_float", 1.0, 0.01},
			{"two_percent", 2, 0.02},
			{"fifty_percent", 50, 0.50},
			{"hundred_percent", 100, 1.0},
			{"over_hundred", 120, 1.0},
			{"nan", math.NaN(), 0.0},
			{"pos_inf", math.Inf(1), 0.0},
			{"neg_inf", math.Inf(-1), 0.0},
		}
		for _, tc := range unitCases {
			got := normalizeOAuthUtilization(tc.in)
			if math.IsNaN(got) || math.Abs(got-tc.want) > 1e-9 {
				t.Errorf("%s: normalizeOAuthUtilization(%v) = %v, want %v", tc.name, tc.in, got, tc.want)
			}
		}
	})

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	futureReset := now.Add(3 * time.Hour)
	claudeCfgDir := writeTestClaudeCreds(t, now)
	codexDir := writeTestCodexCreds(t)

	httpCases := []struct {
		rawJSON      string
		wantUtil     float64
		wantHeadroom float64
		wantStatus   string
	}{
		{"0", 0.0, 1.0, StatusHealthy},
		{"0.5", 0.005, 0.995, StatusHealthy},
		{"1", 0.01, 0.99, StatusHealthy},
		{"1.0", 0.01, 0.99, StatusHealthy},
		{"2", 0.02, 0.98, StatusHealthy},
		{"50", 0.50, 0.50, StatusHealthy},
		{"100", 1.0, 0.0, StatusThrottled},
		{"120", 1.0, 0.0, StatusThrottled},
		{"-5", 0.0, 1.0, StatusHealthy},
	}

	for _, tc := range httpCases {
		t.Run("codex_used_percent_"+tc.rawJSON, func(t *testing.T) {
			payload := fmt.Sprintf(
				`{"rate_limit":{"primary_window":{"used_percent":%s,"limit_window_seconds":18000,"reset_at":%d}}}`,
				tc.rawJSON, futureReset.Unix(),
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(payload))
			}))
			defer srv.Close()

			store := NewStore("").WithClock(func() time.Time { return now })
			probe := &CodexUsageProbe{
				CodexHome:  codexDir,
				Endpoint:   srv.URL,
				HTTPClient: srv.Client(),
				Now:        func() time.Time { return now },
			}
			wins, err := probe.Probe(context.Background(), store, "acc-1")
			if err != nil {
				t.Fatalf("CodexUsageProbe.Probe: %v", err)
			}
			if len(wins) != 1 {
				t.Fatalf("expected 1 window, got %+v", wins)
			}
			if math.Abs(wins[0].Utilization-tc.wantUtil) > 1e-9 {
				t.Errorf("codex used_percent=%s: window utilization = %.6f, want %.6f", tc.rawJSON, wins[0].Utilization, tc.wantUtil)
			}
			snap := store.Snapshot()
			if len(snap.Accounts) != 1 {
				t.Fatalf("expected 1 store account, got %+v", snap.Accounts)
			}
			acc := snap.Accounts[0]
			if math.Abs(acc.Headroom-tc.wantHeadroom) > 1e-9 {
				t.Errorf("codex used_percent=%s: headroom = %.6f, want %.6f", tc.rawJSON, acc.Headroom, tc.wantHeadroom)
			}
			if acc.Status != tc.wantStatus {
				t.Errorf("codex used_percent=%s: status = %q, want %q", tc.rawJSON, acc.Status, tc.wantStatus)
			}
		})

		t.Run("claude_utilization_"+tc.rawJSON, func(t *testing.T) {
			payload := fmt.Sprintf(
				`{"five_hour":{"utilization":%s,"resets_at":%q}}`,
				tc.rawJSON, futureReset.Format(time.RFC3339),
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(payload))
			}))
			defer srv.Close()

			store := NewStore("").WithClock(func() time.Time { return now })
			probe := &ClaudeOAuthProbe{
				ConfigDir:  claudeCfgDir,
				Endpoint:   srv.URL,
				HTTPClient: srv.Client(),
				Now:        func() time.Time { return now },
			}
			wins, err := probe.Probe(context.Background(), store, "acc-1")
			if err != nil {
				t.Fatalf("ClaudeOAuthProbe.Probe: %v", err)
			}
			if len(wins) != 1 {
				t.Fatalf("expected 1 window, got %+v", wins)
			}
			if math.Abs(wins[0].Utilization-tc.wantUtil) > 1e-9 {
				t.Errorf("claude utilization=%s: window utilization = %.6f, want %.6f", tc.rawJSON, wins[0].Utilization, tc.wantUtil)
			}
			snap := store.Snapshot()
			if len(snap.Accounts) != 1 {
				t.Fatalf("expected 1 store account, got %+v", snap.Accounts)
			}
			acc := snap.Accounts[0]
			if math.Abs(acc.Headroom-tc.wantHeadroom) > 1e-9 {
				t.Errorf("claude utilization=%s: headroom = %.6f, want %.6f", tc.rawJSON, acc.Headroom, tc.wantHeadroom)
			}
			if acc.Status != tc.wantStatus {
				t.Errorf("claude utilization=%s: status = %q, want %q", tc.rawJSON, acc.Status, tc.wantStatus)
			}
		})
	}
}

func TestCodexRateLimitAllowedAndLimitReached(t *testing.T) {
	baseNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	codexDir := writeTestCodexCreds(t)

	runProbe := func(t *testing.T, store *Store, clock func() time.Time, body string) []UsageWindow {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		probe := &CodexUsageProbe{
			CodexHome:  codexDir,
			Endpoint:   srv.URL,
			HTTPClient: srv.Client(),
			Now:        clock,
		}
		wins, err := probe.Probe(context.Background(), store, "acc-1")
		if err != nil {
			t.Fatalf("CodexUsageProbe.Probe: %v", err)
		}
		return wins
	}

	t.Run("limit_reached_true_overrides_low_used_percent", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		resetAt := now.Add(2 * time.Hour).Unix()
		body := fmt.Sprintf(
			`{"rate_limit":{"limit_reached":true,"primary_window":{"used_percent":1,"limit_window_seconds":18000,"reset_at":%d}}}`,
			resetAt,
		)
		wins := runProbe(t, store, func() time.Time { return now }, body)
		if len(wins) != 1 || wins[0].Utilization != 1.0 {
			t.Fatalf("expected primary utilization 1.0 when limit_reached=true, got %+v", wins)
		}
		acc := store.Snapshot().Accounts[0]
		if acc.Headroom != 0.0 || acc.Status != StatusThrottled {
			t.Fatalf("expected headroom=0.0 throttled, got headroom=%.4f status=%q", acc.Headroom, acc.Status)
		}

		// Advancing clock past ResetsAt clears the exhausted state automatically.
		now = now.Add(2*time.Hour + time.Second)
		acc = store.Snapshot().Accounts[0]
		if acc.Headroom != 1.0 || acc.Status != StatusHealthy {
			t.Fatalf("expected cleared state after ResetsAt, got headroom=%.4f status=%q", acc.Headroom, acc.Status)
		}
	})

	t.Run("allowed_false_overrides_and_clears_on_subsequent_allowed_true", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		resetAt := now.Add(2 * time.Hour).Unix()

		exhaustedBody := fmt.Sprintf(
			`{"rate_limit":{"allowed":false,"primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_at":%d}}}`,
			resetAt,
		)
		runProbe(t, store, func() time.Time { return now }, exhaustedBody)
		acc := store.Snapshot().Accounts[0]
		if acc.Headroom != 0.0 || acc.Status != StatusThrottled {
			t.Fatalf("expected headroom=0.0 throttled on allowed=false, got headroom=%.4f status=%q", acc.Headroom, acc.Status)
		}

		// Subsequent probe with allowed=true, limit_reached=false clears immediately before ResetsAt.
		recoveredBody := fmt.Sprintf(
			`{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":1,"limit_window_seconds":18000,"reset_at":%d}}}`,
			resetAt,
		)
		wins := runProbe(t, store, func() time.Time { return now }, recoveredBody)
		if len(wins) != 1 || math.Abs(wins[0].Utilization-0.01) > 1e-9 {
			t.Fatalf("expected utilization 0.01 on recovery probe, got %+v", wins)
		}
		acc = store.Snapshot().Accounts[0]
		if math.Abs(acc.Headroom-0.99) > 1e-9 || acc.Status != StatusHealthy {
			t.Fatalf("expected immediate recovery to headroom=0.99 healthy, got headroom=%.4f status=%q", acc.Headroom, acc.Status)
		}
	})

	t.Run("allowed_false_picks_highest_utilization_active_window", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		primaryReset := now.Add(2 * time.Hour).Unix()
		secondaryReset := now.Add(48 * time.Hour).Unix()

		body := fmt.Sprintf(
			`{"rate_limit":{"allowed":false,"primary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":98,"limit_window_seconds":604800,"reset_at":%d}}}`,
			primaryReset, secondaryReset,
		)
		wins := runProbe(t, store, func() time.Time { return now }, body)
		if len(wins) != 2 {
			t.Fatalf("expected 2 windows, got %+v", wins)
		}
		if math.Abs(wins[0].Utilization-0.20) > 1e-9 {
			t.Errorf("expected primary window unchanged at 0.20, got %.4f", wins[0].Utilization)
		}
		if wins[1].Utilization != 1.0 {
			t.Errorf("expected secondary window clamped to 1.0, got %.4f", wins[1].Utilization)
		}
		acc := store.Snapshot().Accounts[0]
		if acc.Headroom != 0.0 || acc.Status != StatusThrottled {
			t.Fatalf("expected headroom=0.0 throttled, got headroom=%.4f status=%q", acc.Headroom, acc.Status)
		}
	})

	t.Run("allowed_false_tie_breaks_to_earlier_window", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		resetAt := now.Add(2 * time.Hour).Unix()
		body := fmt.Sprintf(
			`{"rate_limit":{"allowed":false,"primary_window":{"used_percent":50,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":50,"limit_window_seconds":604800,"reset_at":%d}}}`,
			resetAt, resetAt,
		)
		wins := runProbe(t, store, func() time.Time { return now }, body)
		if len(wins) != 2 {
			t.Fatalf("expected 2 windows, got %+v", wins)
		}
		if wins[0].Utilization != 1.0 || math.Abs(wins[1].Utilization-0.50) > 1e-9 {
			t.Fatalf("expected tie to mark primary (earlier) window 1.0 and leave secondary 0.50, got %+v", wins)
		}
	})

	t.Run("absent_flags_do_not_trigger_exhaustion", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		resetAt := now.Add(2 * time.Hour).Unix()
		body := fmt.Sprintf(
			`{"rate_limit":{"primary_window":{"used_percent":1,"limit_window_seconds":18000,"reset_at":%d}}}`,
			resetAt,
		)
		runProbe(t, store, func() time.Time { return now }, body)
		acc := store.Snapshot().Accounts[0]
		if math.Abs(acc.Headroom-0.99) > 1e-9 || acc.Status != StatusHealthy {
			t.Fatalf("expected headroom=0.99 healthy when flags absent, got headroom=%.4f status=%q", acc.Headroom, acc.Status)
		}
	})

	t.Run("allowed_false_without_windows_never_creates_permanent_block", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		wins := runProbe(t, store, func() time.Time { return now }, `{"rate_limit":{"allowed":false,"limit_reached":true}}`)
		if len(wins) != 0 {
			t.Fatalf("expected no synthetic window when response has no windows, got %+v", wins)
		}
		if snap := store.Snapshot(); len(snap.Accounts) != 0 {
			t.Fatalf("expected no blocking account entry created, got %+v", snap.Accounts)
		}
	})

	t.Run("allowed_false_skips_expired_and_picks_active_window", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		primaryReset := now.Add(2 * time.Hour).Unix()
		secondaryReset := now.Add(-1 * time.Hour).Unix()
		body := fmt.Sprintf(
			`{"rate_limit":{"allowed":false,"primary_window":{"used_percent":1,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":90,"limit_window_seconds":604800,"reset_at":%d}}}`,
			primaryReset, secondaryReset,
		)
		wins := runProbe(t, store, func() time.Time { return now }, body)
		if len(wins) != 2 {
			t.Fatalf("expected 2 windows, got %+v", wins)
		}
		if wins[0].Utilization != 1.0 || math.Abs(wins[1].Utilization-0.90) > 1e-9 {
			t.Fatalf("expected active primary marked 1.0 and expired secondary unchanged at 0.90, got %+v", wins)
		}
		acc := store.Snapshot().Accounts[0]
		if acc.Headroom != 0.0 || acc.Status != StatusThrottled {
			t.Fatalf("expected headroom=0.0 throttled, got headroom=%.4f status=%q", acc.Headroom, acc.Status)
		}
	})

	t.Run("allowed_false_skips_zero_reset_window", func(t *testing.T) {
		now := baseNow
		store := NewStore("").WithClock(func() time.Time { return now })
		futureReset := now.Add(2 * time.Hour).Unix()
		body := fmt.Sprintf(
			`{"rate_limit":{"allowed":false,"primary_window":{"used_percent":80,"limit_window_seconds":18000},"secondary_window":{"used_percent":1,"limit_window_seconds":604800,"reset_at":%d}}}`,
			futureReset,
		)
		wins := runProbe(t, store, func() time.Time { return now }, body)
		if len(wins) != 2 {
			t.Fatalf("expected 2 windows, got %+v", wins)
		}
		if math.Abs(wins[0].Utilization-0.80) > 1e-9 || wins[1].Utilization != 1.0 {
			t.Fatalf("expected zero-reset primary unchanged at 0.80 and bounded secondary marked 1.0, got %+v", wins)
		}

		// When the only window omits reset_at, do not clamp it to an unexpirable 1.0.
		storeOnlyZero := NewStore("").WithClock(func() time.Time { return now })
		winsZero := runProbe(t, storeOnlyZero, func() time.Time { return now }, `{"rate_limit":{"limit_reached":true,"primary_window":{"used_percent":1,"limit_window_seconds":18000}}}`)
		if len(winsZero) != 1 || math.Abs(winsZero[0].Utilization-0.01) > 1e-9 {
			t.Fatalf("expected single zero-reset window left at 0.01, got %+v", winsZero)
		}
	})
}

func TestOAuthProbeRecoveryFromStaleThrottledState(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	futureReset := now.Add(3 * time.Hour)
	storeDir := t.TempDir()

	// Seed persisted store with stale Utilization: 1.0 (throttled, headroom 0.0) on both Codex and Claude.
	store := NewStore(storeDir).WithClock(func() time.Time { return now })
	store.UpdateWindows(HarnessCodex, "acc-1", WildcardFamily, []UsageWindow{
		{Name: "5h", Utilization: 1.0, ResetsAt: futureReset, Source: "codex-oauth"},
	})
	store.UpdateWindows(HarnessClaude, "acc-1", WildcardFamily, []UsageWindow{
		{Name: "5h", Utilization: 1.0, ResetsAt: futureReset, Source: "oauth"},
	})

	// Confirm both start throttled and rejected when RequireHealthy is set.
	for _, harness := range []string{HarnessCodex, HarnessClaude} {
		if _, err := store.SelectForTier(RouteRequest{
			Tier:           "standard",
			Harness:        harness,
			AccountID:      "acc-1",
			RequireHealthy: true,
		}); err == nil {
			t.Fatalf("expected seeded stale %s account to fail RequireHealthy before recovery", harness)
		}
	}

	// Run successful Codex probe returning used_percent: 1.
	codexDir := writeTestCodexCreds(t)
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":1,"limit_window_seconds":18000,"reset_at":%d}}}`, futureReset.Unix())
	}))
	defer codexSrv.Close()
	codexProbe := &CodexUsageProbe{
		CodexHome:  codexDir,
		Endpoint:   codexSrv.URL,
		HTTPClient: codexSrv.Client(),
		Now:        func() time.Time { return now },
	}
	if _, err := codexProbe.Probe(context.Background(), store, "acc-1"); err != nil {
		t.Fatalf("codex recovery probe: %v", err)
	}

	// Run successful Claude probe returning utilization: 1.
	claudeCfgDir := writeTestClaudeCreds(t, now)
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":1,"resets_at":%q}}`, futureReset.Format(time.RFC3339))
	}))
	defer claudeSrv.Close()
	claudeProbe := &ClaudeOAuthProbe{
		ConfigDir:  claudeCfgDir,
		Endpoint:   claudeSrv.URL,
		HTTPClient: claudeSrv.Client(),
		Now:        func() time.Time { return now },
	}
	if _, err := claudeProbe.Probe(context.Background(), store, "acc-1"); err != nil {
		t.Fatalf("claude recovery probe: %v", err)
	}

	// Verify both live store and freshly reloaded store from disk show 0.01 utilization, 0.99 headroom, healthy status,
	// and SelectForTier offers both accounts as healthy again.
	reloaded := NewStore(storeDir).WithClock(func() time.Time { return now })
	for label, st := range map[string]*Store{"live": store, "reloaded": reloaded} {
		byHarness := make(map[string]AccountUsage)
		for _, a := range st.Snapshot().Accounts {
			if a.AccountID == "acc-1" && a.ModelFamily == WildcardFamily {
				byHarness[a.Harness] = a
			}
		}
		for _, harness := range []string{HarnessCodex, HarnessClaude} {
			acc, ok := byHarness[harness]
			if !ok {
				t.Fatalf("%s: missing %s account", label, harness)
			}
			if len(acc.Windows) != 1 || math.Abs(acc.Windows[0].Utilization-0.01) > 1e-9 {
				t.Errorf("%s/%s: expected window utilization 0.01, got %+v", label, harness, acc.Windows)
			}
			if math.Abs(acc.Headroom-0.99) > 1e-9 || acc.Status != StatusHealthy {
				t.Errorf("%s/%s: expected headroom=0.99 healthy, got headroom=%.4f status=%q", label, harness, acc.Headroom, acc.Status)
			}
			dec, err := st.SelectForTier(RouteRequest{
				Tier:           "standard",
				Harness:        harness,
				AccountID:      "acc-1",
				RequireHealthy: true,
			})
			if err != nil {
				t.Fatalf("%s/%s: SelectForTier after recovery failed: %v", label, harness, err)
			}
			if dec.Status != StatusHealthy || math.Abs(dec.Headroom-0.99) > 1e-9 || dec.Selected.AccountID != "acc-1" {
				t.Errorf("%s/%s: unexpected SelectForTier decision: %+v", label, harness, dec)
			}
		}
	}
}
