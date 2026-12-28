package shell

import (
	"context"
	"strings"
	"sync"
	"time"

	"apex/internal/quota"
)

// canonicalTierOrder fixes the display and API order of equivalence groups.
var canonicalTierOrder = []string{"fast", "standard", "deep", "audit", "security"}

// SetSoftLimitRequest configures optional soft token and USD cost budgets for a usage bucket.
type SetSoftLimitRequest struct {
	Harness     string  `json:"harness"`
	AccountID   string  `json:"accountId"`
	ModelFamily string  `json:"modelFamily"`
	MaxTokens   int64   `json:"maxTokens"`
	MaxCostUSD  float64 `json:"maxCostUsd"`
}

// ClearCooldownRequest clears an active cooldown for a usage bucket.
type ClearCooldownRequest struct {
	Harness     string `json:"harness"`
	AccountID   string `json:"accountId"`
	ModelFamily string `json:"modelFamily"`
}

// UsageService exposes cross-provider usage limits, rate-limit cooldowns, and
// equivalence-group tier routing over ApexCode's authenticated loopback RPC API.
type UsageService struct {
	mu        sync.Mutex
	stateDir  string
	store     *quota.Store
	harnesses *HarnessManager
	emitter   Emitter
	probeFn   func(ctx context.Context, store *quota.Store, configDir, accountID string) ([]quota.UsageWindow, error)

	stopOnce sync.Once
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
}

// NewUsageService creates a UsageService backed by <stateDir>/usage_limits.json.
// harnesses may be nil (falls back to quota.DefaultCandidatesForTier).
func NewUsageService(stateDir string, harnesses *HarnessManager, emitter Emitter) *UsageService {
	ctx, cancel := context.WithCancel(context.Background())
	svc := &UsageService{
		stateDir:  stateDir,
		store:     quota.NewStore(stateDir),
		harnesses: harnesses,
		emitter:   emitter,
		probeFn:   quota.ProbeClaudeOAuth,
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	close(svc.done)
	svc.store.OnChange(func(snap quota.UsageSnapshot) {
		if svc.emitter != nil {
			if snap.Accounts == nil {
				snap.Accounts = []quota.AccountUsage{}
			}
			svc.emitter.Emit(EventUsageChanged, snap)
		}
	})
	return svc
}

// Store returns the underlying quota.Store.
func (s *UsageService) Store() *quota.Store {
	return s.store
}

// GetUsageSnapshot returns a freshly computed snapshot of all tracked usage buckets.
func (s *UsageService) GetUsageSnapshot() quota.UsageSnapshot {
	snap := s.store.Snapshot()
	if snap.Accounts == nil {
		snap.Accounts = []quota.AccountUsage{}
	}
	return snap
}

// GetEquivalenceGroups returns built-in cross-provider tier mappings in canonical order.
func (s *UsageService) GetEquivalenceGroups() []quota.EquivalenceGroup {
	groups := quota.DefaultEquivalenceGroups()
	out := make([]quota.EquivalenceGroup, 0, len(canonicalTierOrder))
	for _, tier := range canonicalTierOrder {
		if g, ok := groups[tier]; ok {
			out = append(out, g)
		}
	}
	return out
}

// SelectForTier chooses the best available candidate for req.Tier using live quota headroom.
// When req.Candidates is empty, it populates real enabled candidates from HarnessManager
// accounts and models, falling back to quota.DefaultCandidatesForTier when none match.
func (s *UsageService) SelectForTier(req quota.RouteRequest) (quota.RouteDecision, error) {
	if len(req.Candidates) == 0 {
		req.Candidates = s.liveCandidatesForTier(req.Tier, req.CustomGroups)
	}
	return s.store.SelectForTier(req)
}

func (s *UsageService) liveCandidatesForTier(tier string, customGroups map[string][]quota.FamilyRef) []quota.TierCandidate {
	normTier := strings.ToLower(strings.TrimSpace(tier))
	defaults := quota.DefaultCandidatesForTier(normTier)
	if s.harnesses == nil || normTier == "" {
		return defaults
	}

	var members []quota.FamilyRef
	if customGroups != nil {
		for k, v := range customGroups {
			if strings.ToLower(strings.TrimSpace(k)) == normTier && len(v) > 0 {
				members = v
				break
			}
		}
	}
	if len(members) == 0 {
		if g, ok := quota.DefaultEquivalenceGroups()[normTier]; ok {
			members = g.Members
		}
	}
	if len(members) == 0 {
		return defaults
	}

	allowed := make(map[string]string, len(members)) // harness/family -> default effort
	for _, m := range members {
		nh := quota.NormalizeHarness(m.Harness)
		nf := quota.NormalizeModelFamily(nh, m.ModelFamily)
		if _, exists := allowed[nh+"/"+nf]; !exists {
			allowed[nh+"/"+nf] = m.Effort
		}
	}

	repoSnap := s.harnesses.ListModels()
	catalogs := repoSnap.Accounts
	if len(catalogs) == 0 {
		catalogs = repoSnap.Providers
	}

	type candKey struct{ harness, accountID, model string }
	seen := make(map[candKey]bool)
	var out []quota.TierCandidate

	for _, cat := range catalogs {
		nh := quota.NormalizeHarness(cat.HarnessID)
		na := quota.NormalizeAccountID(cat.AccountID)
		for _, m := range cat.Models {
			if !m.Enabled {
				continue
			}
			nf := quota.NormalizeModelFamily(nh, m.ID)
			defaultEffort, ok := allowed[nh+"/"+nf]
			if !ok {
				nf = quota.NormalizeModelFamily(nh, m.Name)
				defaultEffort, ok = allowed[nh+"/"+nf]
				if !ok {
					continue
				}
			}
			key := candKey{nh, na, m.ID}
			if seen[key] {
				continue
			}
			seen[key] = true

			effort := defaultEffort
			if effort == "" && len(m.Efforts) > 0 {
				effort = m.Efforts[0]
			}
			out = append(out, quota.TierCandidate{
				Harness:     nh,
				AccountID:   na,
				Model:       m.ID,
				ModelFamily: nf,
				Effort:      effort,
				Available:   true,
			})
		}
	}

	if len(out) == 0 {
		return defaults
	}
	return out
}

// SetSoftLimit updates soft token and USD cost limits for the specified usage bucket.
func (s *UsageService) SetSoftLimit(req SetSoftLimitRequest) (quota.UsageSnapshot, error) {
	if err := s.store.SetSoftLimit(req.Harness, req.AccountID, req.ModelFamily, req.MaxTokens, req.MaxCostUSD); err != nil {
		return s.GetUsageSnapshot(), err
	}
	return s.GetUsageSnapshot(), nil
}

// ClearCooldown clears any active rate-limit cooldown for the specified usage bucket.
func (s *UsageService) ClearCooldown(req ClearCooldownRequest) (quota.UsageSnapshot, error) {
	if err := s.store.ClearCooldown(req.Harness, req.AccountID, req.ModelFamily); err != nil {
		return s.GetUsageSnapshot(), err
	}
	return s.GetUsageSnapshot(), nil
}

// RefreshUsage runs bounded best-effort Claude OAuth usage probes for active/configured Claude accounts.
func (s *UsageService) RefreshUsage() (quota.UsageSnapshot, error) {
	s.mu.Lock()
	probe := s.probeFn
	parentCtx := s.ctx
	harnesses := s.harnesses
	s.mu.Unlock()

	if probe == nil {
		return s.GetUsageSnapshot(), nil
	}

	type target struct {
		accountID string
		configDir string
	}
	var targets []target
	if harnesses != nil {
		for _, h := range harnesses.ListHarnesses() {
			if quota.NormalizeHarness(h.ID) != quota.HarnessClaude {
				continue
			}
			for _, acc := range h.Accounts {
				dir := harnesses.resolveAccountDir("claude", acc.ID)
				if dir == "" {
					dir = acc.ConfigDir
				}
				targets = append(targets, target{
					accountID: quota.NormalizeAccountID(acc.ID),
					configDir: dir,
				})
			}
		}
	}
	if len(targets) == 0 {
		targets = append(targets, target{accountID: quota.DefaultAccountID, configDir: ""})
	}

	probeCtx, cancel := context.WithTimeout(parentCtx, 8*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for _, tgt := range targets {
		wg.Add(1)
		go func(t target) {
			defer wg.Done()
			ctx, c := context.WithTimeout(probeCtx, quota.DefaultClaudeOAuthTimeout)
			defer c()
			_, _ = probe(ctx, s.store, t.configDir, t.accountID)
		}(tgt)
	}
	wg.Wait()
	return s.GetUsageSnapshot(), nil
}

// RecordUsage accumulates token and cost usage for (harness, accountID, model).
func (s *UsageService) RecordUsage(harness, accountID, model string, inputTok, outputTok int64, costUSD float64) {
	if s == nil || s.store == nil {
		return
	}
	s.store.RecordUsage(harness, accountID, model, inputTok, outputTok, costUSD)
}

// RecordRateLimit places (harness, accountID, model) into cooldown for retryAfter.
func (s *UsageService) RecordRateLimit(harness, accountID, model string, retryAfter time.Duration, reason string) {
	if s == nil || s.store == nil {
		return
	}
	s.store.RecordRateLimit(harness, accountID, model, retryAfter, reason)
}

// ServiceShutdown stops any in-flight or periodic probe cleanly.
func (s *UsageService) ServiceShutdown() error {
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.done != nil {
			<-s.done
		}
	})
	return nil
}

// isRateLimitError reports whether msg indicates a provider rate-limit, quota, or overload error.
func isRateLimitError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "429") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "overloaded") ||
		strings.Contains(lower, "quota exceeded") ||
		strings.Contains(lower, "too many requests")
}
