// Package quota tracks cross-provider usage limits, rate-limit cooldowns, and
// soft budgets per (harness, accountId, modelFamily), and routes capability
// tiers across equivalent providers (Claude, Antigravity, Codex).
package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// FileName is the persistent store file written inside stateDir with mode 0600.
	FileName = "usage_limits.json"

	// DefaultAccountID is used when callers omit an explicit account identifier.
	DefaultAccountID = "default"

	// WildcardFamily represents account-wide limits (e.g. Claude 5h/7d windows)
	// that apply across every model family of that (harness, accountId).
	WildcardFamily = "*"

	// Canonical harnesses.
	HarnessClaude = "claude"
	HarnessAgy    = "agy"
	HarnessCodex  = "codex"

	// Canonical status values.
	StatusHealthy     = "healthy"
	StatusConstrained = "constrained"
	StatusThrottled   = "throttled"
	StatusCooldown    = "cooldown"

	// Headroom thresholds.
	ExhaustedHeadroom   = 0.05
	ConstrainedHeadroom = 0.30

	stateVersion = 1
)

// AccountKey uniquely identifies a tracked usage bucket.
type AccountKey struct {
	Harness     string `json:"harness"`
	AccountID   string `json:"accountId"`
	ModelFamily string `json:"modelFamily"`
}

func (k AccountKey) String() string {
	return k.Harness + "/" + k.AccountID + "/" + k.ModelFamily
}

// UsageWindow captures a provider or local utilization window.
type UsageWindow struct {
	Name            string    `json:"name"`
	Utilization     float64   `json:"utilization"`
	ResetsAt        time.Time `json:"resetsAt,omitempty"`
	RemainingTokens int64     `json:"remainingTokens,omitempty"`
	LimitTokens     int64     `json:"limitTokens,omitempty"`
	Source          string    `json:"source"`
}

// AccountUsage tracks cumulative usage, windows, soft limits, and cooldowns
// for a single (harness, accountId, modelFamily) key.
type AccountUsage struct {
	Harness          string        `json:"harness"`
	AccountID        string        `json:"accountId"`
	Label            string        `json:"label,omitempty"`
	ModelFamily      string        `json:"modelFamily"`
	InputTokens      int64         `json:"inputTokens"`
	OutputTokens     int64         `json:"outputTokens"`
	TotalTokens      int64         `json:"totalTokens"`
	CostUSD          float64       `json:"costUsd"`
	TurnCount        int64         `json:"turnCount"`
	Windows          []UsageWindow `json:"windows,omitempty"`
	SoftTokenLimit   int64         `json:"softTokenLimit,omitempty"`
	SoftCostLimitUSD float64       `json:"softCostLimitUsd,omitempty"`
	CooldownUntil    time.Time     `json:"cooldownUntil,omitempty"`
	CooldownReason   string        `json:"cooldownReason,omitempty"`
	LastUpdated      time.Time     `json:"lastUpdated,omitempty"`
	Headroom         float64       `json:"headroom"`
	Status           string        `json:"status"`
}

// UsageSnapshot is a point-in-time sorted view of all tracked buckets.
type UsageSnapshot struct {
	UpdatedAt time.Time      `json:"updatedAt"`
	Accounts  []AccountUsage `json:"accounts"`
}

type persistedState struct {
	Version   int            `json:"version"`
	UpdatedAt time.Time      `json:"updatedAt"`
	Accounts  []AccountUsage `json:"accounts"`
}

// Store is a thread-safe persistent usage-limit store backed by
// <stateDir>/usage_limits.json (written atomically with mode 0600).
type Store struct {
	mu        sync.RWMutex
	stateDir  string
	filePath  string
	now       func() time.Time
	accounts  map[AccountKey]*AccountUsage
	listeners []func(UsageSnapshot)
	updatedAt time.Time
}

// NewStore opens or initializes a usage-limit store inside stateDir.
// Passing an empty stateDir creates an in-memory store.
func NewStore(stateDir string) *Store {
	s := &Store{
		stateDir: stateDir,
		now:      time.Now,
		accounts: make(map[AccountKey]*AccountUsage),
	}
	if stateDir != "" {
		s.filePath = filepath.Join(stateDir, FileName)
		_ = s.loadLocked()
	}
	return s
}

// WithClock overrides the clock used for timestamps, window expiry, and cooldowns.
func (s *Store) WithClock(fn func() time.Time) *Store {
	if fn == nil {
		fn = time.Now
	}
	s.mu.Lock()
	s.now = fn
	s.mu.Unlock()
	return s
}

// NormalizeHarness maps known harness spellings to canonical lowercase names.
func NormalizeHarness(harness string) string {
	h := strings.ToLower(strings.TrimSpace(harness))
	switch h {
	case "claude", "claude-code", "claudecode", "claudeagent", "claude_agent":
		return HarnessClaude
	case "agy", "antigravity":
		return HarnessAgy
	case "codex":
		return HarnessCodex
	default:
		return h
	}
}

// NormalizeAccountID normalizes empty account IDs to DefaultAccountID.
func NormalizeAccountID(accountID string) string {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return DefaultAccountID
	}
	return id
}

// NormalizeModelFamily maps concrete model identifiers (e.g.
// "claude-sonnet-4-6", "Gemini Neon (High)", "gpt-5-codex") to canonical
// family names used for quota tracking and cross-provider tier routing.
func NormalizeModelFamily(harness, model string) string {
	h := NormalizeHarness(harness)
	m := strings.ToLower(strings.TrimSpace(model))

	// Strip provider prefix like "claudeAgent/claude-sonnet-5-5" or "openai/o3".
	if idx := strings.LastIndex(m, "/"); idx >= 0 && idx+1 < len(m) {
		m = strings.TrimSpace(m[idx+1:])
	}

	// Strip trailing parenthetical effort tags like " (high)" before exact checks,
	// while still allowing substring matches.
	if idx := strings.Index(m, "("); idx >= 0 {
		m = strings.TrimSpace(m[:idx])
	}

	if m == "" || m == "default" {
		switch h {
		case HarnessClaude:
			return "sonnet"
		case HarnessAgy:
			return "helium"
		case HarnessCodex:
			return "codex"
		default:
			return "default"
		}
	}

	switch {
	case strings.Contains(m, "mythos"):
		return "mythos"
	case strings.Contains(m, "fable"):
		return "fable"
	case strings.Contains(m, "opus"):
		return "opus"
	case strings.Contains(m, "sonnet"):
		return "sonnet"
	case strings.Contains(m, "haiku"):
		return "haiku"
	case strings.Contains(m, "carbon"):
		return "carbon"
	case strings.Contains(m, "neon"):
		return "neon"
	case strings.Contains(m, "helium"):
		return "helium"
	case strings.Contains(m, "hydrogen"):
		return "hydrogen"
	case strings.Contains(m, "codex"):
		return "codex"
	case h == HarnessCodex && (strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4") || strings.HasPrefix(m, "gpt")):
		return "codex"
	case m == "o1" || m == "o3" || m == "o4" || strings.HasPrefix(m, "o1-") || strings.HasPrefix(m, "o3-") || strings.HasPrefix(m, "o4-") || strings.HasPrefix(m, "gpt-"):
		return "codex"
	default:
		if h == HarnessCodex {
			return "codex"
		}
		return m
	}
}

func normalizeKey(harness, accountID, model string, allowWildcard bool) AccountKey {
	h := NormalizeHarness(harness)
	a := NormalizeAccountID(accountID)
	trimmed := strings.TrimSpace(model)
	if allowWildcard && (trimmed == "" || trimmed == WildcardFamily || strings.EqualFold(trimmed, "all")) {
		return AccountKey{Harness: h, AccountID: a, ModelFamily: WildcardFamily}
	}
	return AccountKey{
		Harness:     h,
		AccountID:   a,
		ModelFamily: NormalizeModelFamily(h, trimmed),
	}
}

// OnChange registers a callback invoked with a fresh snapshot after any mutation.
// Callbacks run without holding the store mutex.
func (s *Store) OnChange(fn func(UsageSnapshot)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.listeners = append(s.listeners, fn)
	s.mu.Unlock()
}

// RecordUsage accumulates token and cost usage for (harness, accountID, model).
func (s *Store) RecordUsage(harness, accountID, model string, inputTok, outputTok int64, costUSD float64) AccountUsage {
	if inputTok < 0 {
		inputTok = 0
	}
	if outputTok < 0 {
		outputTok = 0
	}
	if costUSD < 0 || math.IsNaN(costUSD) || math.IsInf(costUSD, 0) {
		costUSD = 0
	}

	key := normalizeKey(harness, accountID, model, false)

	s.mu.Lock()
	now := s.now().UTC()
	u := s.ensureLocked(key)
	u.InputTokens += inputTok
	u.OutputTokens += outputTok
	u.TotalTokens += inputTok + outputTok
	u.CostUSD += costUSD
	u.TurnCount++
	u.LastUpdated = now
	recomputeUsage(u, now)
	s.updatedAt = now
	_ = s.persistLocked()
	result := cloneUsage(*u)
	snap, listeners := s.snapshotLocked(now), s.copyListenersLocked()
	s.mu.Unlock()

	notifyListeners(listeners, snap)
	return result
}

// RecordRateLimit puts (harness, accountID, model) into cooldown for retryAfter.
// Passing "*" or "all" for model marks an account-wide cooldown.
func (s *Store) RecordRateLimit(harness, accountID, model string, retryAfter time.Duration, reason string) AccountUsage {
	if retryAfter <= 0 {
		retryAfter = 60 * time.Second
	}
	key := normalizeKey(harness, accountID, model, true)

	s.mu.Lock()
	now := s.now().UTC()
	u := s.ensureLocked(key)
	until := now.Add(retryAfter)
	if until.After(u.CooldownUntil) {
		u.CooldownUntil = until
	}
	if r := strings.TrimSpace(reason); r != "" {
		u.CooldownReason = r
	} else if u.CooldownReason == "" {
		u.CooldownReason = "rate limited"
	}
	u.LastUpdated = now
	recomputeUsage(u, now)
	s.updatedAt = now
	_ = s.persistLocked()
	result := cloneUsage(*u)
	snap, listeners := s.snapshotLocked(now), s.copyListenersLocked()
	s.mu.Unlock()

	notifyListeners(listeners, snap)
	return result
}

// UpdateWindows merges utilization windows by Name into (harness, accountID, modelFamily).
// Passing "*" or "all" for modelFamily updates account-wide windows.
func (s *Store) UpdateWindows(harness, accountID, modelFamily string, windows []UsageWindow) AccountUsage {
	key := normalizeKey(harness, accountID, modelFamily, true)

	s.mu.Lock()
	now := s.now().UTC()
	u := s.ensureLocked(key)
	u.Windows = mergeWindows(u.Windows, windows)
	u.LastUpdated = now
	recomputeUsage(u, now)
	s.updatedAt = now
	_ = s.persistLocked()
	result := cloneUsage(*u)
	snap, listeners := s.snapshotLocked(now), s.copyListenersLocked()
	s.mu.Unlock()

	notifyListeners(listeners, snap)
	return result
}

// SetSoftLimit configures optional soft token and USD cost budgets for a bucket.
func (s *Store) SetSoftLimit(harness, accountID, modelFamily string, maxTokens int64, maxCostUSD float64) error {
	if NormalizeHarness(harness) == "" {
		return errors.New("quota: harness is required")
	}
	if maxTokens < 0 {
		return fmt.Errorf("quota: maxTokens must be >= 0, got %d", maxTokens)
	}
	if maxCostUSD < 0 || math.IsNaN(maxCostUSD) || math.IsInf(maxCostUSD, 0) {
		return fmt.Errorf("quota: maxCostUSD must be >= 0, got %v", maxCostUSD)
	}

	key := normalizeKey(harness, accountID, modelFamily, true)

	s.mu.Lock()
	now := s.now().UTC()
	u := s.ensureLocked(key)
	u.SoftTokenLimit = maxTokens
	u.SoftCostLimitUSD = maxCostUSD
	u.LastUpdated = now
	recomputeUsage(u, now)
	s.updatedAt = now
	err := s.persistLocked()
	snap, listeners := s.snapshotLocked(now), s.copyListenersLocked()
	s.mu.Unlock()

	notifyListeners(listeners, snap)
	return err
}

// ClearCooldown clears any active cooldown for (harness, accountID, modelFamily).
func (s *Store) ClearCooldown(harness, accountID, modelFamily string) error {
	if NormalizeHarness(harness) == "" {
		return errors.New("quota: harness is required")
	}
	key := normalizeKey(harness, accountID, modelFamily, true)

	s.mu.Lock()
	u, ok := s.accounts[key]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	now := s.now().UTC()
	u.CooldownUntil = time.Time{}
	u.CooldownReason = ""
	u.LastUpdated = now
	recomputeUsage(u, now)
	s.updatedAt = now
	err := s.persistLocked()
	snap, listeners := s.snapshotLocked(now), s.copyListenersLocked()
	s.mu.Unlock()

	notifyListeners(listeners, snap)
	return err
}

// Snapshot returns a sorted, freshly-computed snapshot of all tracked accounts.
func (s *Store) Snapshot() UsageSnapshot {
	s.mu.RLock()
	now := s.now().UTC()
	snap := s.snapshotLocked(now)
	s.mu.RUnlock()
	return snap
}

func (s *Store) ensureLocked(key AccountKey) *AccountUsage {
	u, ok := s.accounts[key]
	if !ok {
		u = &AccountUsage{
			Harness:     key.Harness,
			AccountID:   key.AccountID,
			ModelFamily: key.ModelFamily,
			Headroom:    1.0,
			Status:      StatusHealthy,
		}
		s.accounts[key] = u
	}
	return u
}

func (s *Store) snapshotLocked(now time.Time) UsageSnapshot {
	out := make([]AccountUsage, 0, len(s.accounts))
	for _, u := range s.accounts {
		cp := cloneUsage(*u)
		recomputeUsage(&cp, now)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Harness != out[j].Harness {
			return out[i].Harness < out[j].Harness
		}
		if out[i].AccountID != out[j].AccountID {
			return out[i].AccountID < out[j].AccountID
		}
		return out[i].ModelFamily < out[j].ModelFamily
	})
	updatedAt := s.updatedAt
	if updatedAt.IsZero() {
		updatedAt = now
	}
	return UsageSnapshot{
		UpdatedAt: updatedAt,
		Accounts:  out,
	}
}

func (s *Store) copyListenersLocked() []func(UsageSnapshot) {
	if len(s.listeners) == 0 {
		return nil
	}
	cp := make([]func(UsageSnapshot), len(s.listeners))
	copy(cp, s.listeners)
	return cp
}

func notifyListeners(listeners []func(UsageSnapshot), snap UsageSnapshot) {
	for _, fn := range listeners {
		fn(snap)
	}
}

func (s *Store) loadLocked() error {
	data, err := os.ReadFile(s.filePath)
	if err != nil {
		return err
	}
	var st persistedState
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	now := s.now().UTC()
	for _, raw := range st.Accounts {
		allowWild := raw.ModelFamily == WildcardFamily || strings.EqualFold(strings.TrimSpace(raw.ModelFamily), "all")
		key := normalizeKey(raw.Harness, raw.AccountID, raw.ModelFamily, allowWild)
		cp := cloneUsage(raw)
		cp.Harness = key.Harness
		cp.AccountID = key.AccountID
		cp.ModelFamily = key.ModelFamily
		recomputeUsage(&cp, now)
		s.accounts[key] = &cp
	}
	s.updatedAt = st.UpdatedAt
	return nil
}

func (s *Store) persistLocked() error {
	if s.filePath == "" {
		return nil
	}
	if err := os.MkdirAll(s.stateDir, 0o755); err != nil {
		return err
	}
	now := s.now().UTC()
	snap := s.snapshotLocked(now)
	st := persistedState{
		Version:   stateVersion,
		UpdatedAt: snap.UpdatedAt,
		Accounts:  snap.Accounts,
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(s.stateDir, ".usage_limits-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.filePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func mergeWindows(existing, incoming []UsageWindow) []UsageWindow {
	if len(incoming) == 0 {
		if len(existing) == 0 {
			return nil
		}
		cp := make([]UsageWindow, len(existing))
		copy(cp, existing)
		return cp
	}
	byName := make(map[string]UsageWindow, len(existing)+len(incoming))
	order := make([]string, 0, len(existing)+len(incoming))
	for _, w := range existing {
		name := strings.TrimSpace(w.Name)
		if name == "" {
			continue
		}
		if _, seen := byName[name]; !seen {
			order = append(order, name)
		}
		w.Name = name
		w.Utilization = clamp01(w.Utilization)
		byName[name] = w
	}
	for _, w := range incoming {
		name := strings.TrimSpace(w.Name)
		if name == "" {
			continue
		}
		if _, seen := byName[name]; !seen {
			order = append(order, name)
		}
		w.Name = name
		w.Utilization = clamp01(w.Utilization)
		byName[name] = w
	}
	out := make([]UsageWindow, 0, len(order))
	for _, name := range order {
		out = append(out, byName[name])
	}
	return out
}

func recomputeUsage(u *AccountUsage, now time.Time) {
	if !u.CooldownUntil.IsZero() && u.CooldownUntil.After(now) {
		u.Headroom = 0.0
		u.Status = StatusCooldown
		return
	}
	// Cooldown expired: clear stale reason/timestamp in the computed view.
	if !u.CooldownUntil.IsZero() && !u.CooldownUntil.After(now) {
		u.CooldownUntil = time.Time{}
		u.CooldownReason = ""
	}

	headroom := 1.0
	for _, w := range u.Windows {
		// Expired windows no longer constrain headroom.
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			continue
		}
		wh := 1.0 - clamp01(w.Utilization)
		if w.LimitTokens > 0 && w.Utilization == 0 && w.RemainingTokens < w.LimitTokens {
			rem := w.RemainingTokens
			if rem < 0 {
				rem = 0
			}
			wh = clamp01(float64(rem) / float64(w.LimitTokens))
		}
		if wh < headroom {
			headroom = wh
		}
	}
	if u.SoftTokenLimit > 0 {
		th := clamp01(1.0 - float64(u.TotalTokens)/float64(u.SoftTokenLimit))
		if th < headroom {
			headroom = th
		}
	}
	if u.SoftCostLimitUSD > 0 {
		ch := clamp01(1.0 - u.CostUSD/u.SoftCostLimitUSD)
		if ch < headroom {
			headroom = ch
		}
	}

	u.Headroom = clamp01(headroom)
	switch {
	case u.Headroom <= ExhaustedHeadroom:
		u.Status = StatusThrottled
	case u.Headroom < ConstrainedHeadroom:
		u.Status = StatusConstrained
	default:
		u.Status = StatusHealthy
	}
}

func cloneUsage(u AccountUsage) AccountUsage {
	if len(u.Windows) > 0 {
		w := make([]UsageWindow, len(u.Windows))
		copy(w, u.Windows)
		u.Windows = w
	}
	return u
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if math.IsInf(v, 1) || v >= 1 {
		return 1
	}
	return v
}
