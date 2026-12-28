package shell

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"

	"apex/internal/quota"
)

// canonicalTierOrder fixes the display and API order of per-provider capability tiers.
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

// UsageService exposes per-ACP usage limits (5h & weekly), rate-limit cooldowns,
// soft budgets, and same-provider capability tier selection over ApexCode's
// authenticated loopback RPC API. Providers remain strictly isolated (no
// automatic cross-provider pooling or failover).
type UsageService struct {
	mu            sync.Mutex
	stateDir      string
	store         *quota.Store
	harnesses     *HarnessManager
	emitter       Emitter
	claudeProbeFn func(ctx context.Context, store *quota.Store, configDir, accountID string) ([]quota.UsageWindow, error)
	agyProbeFn    func(ctx context.Context, store *quota.Store, binPath, accountID string, env []string) ([]quota.UsageWindow, error)
	codexProbeFn  func(ctx context.Context, store *quota.Store, codexHome, accountID string) ([]quota.UsageWindow, error)

	refreshStarted bool
	stopOnce       sync.Once
	ctx            context.Context
	cancel         context.CancelFunc
	done           chan struct{}
}

// NewUsageService creates a UsageService backed by <stateDir>/usage_limits.json.
// harnesses may be nil (falls back to quota.DefaultCandidatesForHarnessTier).
func NewUsageService(stateDir string, harnesses *HarnessManager, emitter Emitter) *UsageService {
	ctx, cancel := context.WithCancel(context.Background())
	svc := &UsageService{
		stateDir:      stateDir,
		store:         quota.NewStore(stateDir),
		harnesses:     harnesses,
		emitter:       emitter,
		claudeProbeFn: quota.ProbeClaudeOAuth,
		agyProbeFn:    quota.ProbeAgyUsage,
		codexProbeFn:  quota.ProbeCodexUsage,
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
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

// StartAutoRefresh runs an initial non-blocking background usage probe for all
// configured ACPs and repeats every interval until ServiceShutdown.
func (s *UsageService) StartAutoRefresh(interval time.Duration) {
	if interval <= 0 {
		return
	}
	s.mu.Lock()
	if s.refreshStarted {
		s.mu.Unlock()
		return
	}
	s.refreshStarted = true
	done := make(chan struct{})
	s.done = done
	ctx := s.ctx
	s.mu.Unlock()

	go func() {
		defer close(done)
		// Initial best-effort probe right after startup.
		_, _ = s.RefreshUsage()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = s.RefreshUsage()
			}
		}
	}()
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

// GetProviderTiers returns built-in per-provider capability tier mappings in canonical order.
func (s *UsageService) GetProviderTiers() []quota.ProviderTier {
	groups := quota.DefaultProviderTiers()
	out := make([]quota.ProviderTier, 0, len(canonicalTierOrder))
	for _, tier := range canonicalTierOrder {
		if g, ok := groups[tier]; ok {
			out = append(out, g)
		}
	}
	return out
}

// SelectForTier chooses the best available account/model for req.Tier strictly
// within one ACP provider using live quota headroom. When req.Candidates is
// empty, it populates live enabled candidates from HarnessManager accounts and
// models for that provider, falling back to quota.DefaultCandidatesForHarnessTier.
func (s *UsageService) SelectForTier(req quota.RouteRequest) (quota.RouteDecision, error) {
	if len(req.Candidates) == 0 {
		target := quota.NormalizeHarness(req.Harness)
		if target == "" {
			target = quota.NormalizeHarness(req.PreferredHarness)
		}
		req.Candidates = s.liveCandidatesForTier(target, req.Tier, req.CustomTiers)
	}
	return s.store.SelectForTier(req)
}

func (s *UsageService) liveCandidatesForTier(harness, tier string, customTiers map[string][]quota.FamilyRef) []quota.TierCandidate {
	normTier := strings.ToLower(strings.TrimSpace(tier))
	normHarness := quota.NormalizeHarness(harness)
	var defaults []quota.TierCandidate
	if normHarness != "" {
		defaults = quota.DefaultCandidatesForHarnessTier(normHarness, normTier)
	} else {
		defaults = quota.DefaultCandidatesForTier(normTier)
	}
	if s.harnesses == nil || normTier == "" {
		return defaults
	}

	var members []quota.FamilyRef
	if customTiers != nil {
		for k, v := range customTiers {
			if strings.ToLower(strings.TrimSpace(k)) == normTier && len(v) > 0 {
				members = v
				break
			}
		}
	}
	if len(members) == 0 {
		if g, ok := quota.DefaultProviderTiers()[normTier]; ok {
			members = g.Members
		}
	}
	if len(members) == 0 {
		return defaults
	}

	allowed := make(map[string]string, len(members)) // harness/family -> default effort
	for _, m := range members {
		nh := quota.NormalizeHarness(m.Harness)
		if normHarness != "" && nh != normHarness {
			continue
		}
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
		if normHarness != "" && nh != normHarness {
			continue
		}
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

// RefreshUsage runs bounded best-effort 5-hour and weekly usage probes
// concurrently for configured Antigravity (`agy`), Claude (`claude`), and
// Codex (`codex`) accounts.
func (s *UsageService) RefreshUsage() (quota.UsageSnapshot, error) {
	s.mu.Lock()
	claudeProbe := s.claudeProbeFn
	agyProbe := s.agyProbeFn
	codexProbe := s.codexProbeFn
	parentCtx := s.ctx
	harnesses := s.harnesses
	s.mu.Unlock()

	type claudeTarget struct {
		accountID string
		configDir string
	}
	type agyTarget struct {
		accountID string
		binPath   string
		env       []string
	}
	type codexTarget struct {
		accountID string
		codexHome string
	}

	var claudeTargets []claudeTarget
	var agyTargets []agyTarget
	var codexTargets []codexTarget

	if harnesses != nil {
		for _, h := range harnesses.ListHarnesses() {
			nh := quota.NormalizeHarness(h.ID)
			switch nh {
			case quota.HarnessClaude:
				for _, acc := range h.Accounts {
					dir := harnesses.resolveAccountDir("claude", acc.ID)
					if dir == "" {
						dir = acc.ConfigDir
					}
					claudeTargets = append(claudeTargets, claudeTarget{
						accountID: quota.NormalizeAccountID(acc.ID),
						configDir: dir,
					})
				}
			case quota.HarnessAgy:
				binPath := strings.TrimSpace(h.BinPath)
				if binPath == "" {
					binPath, _ = exec.LookPath("agy")
				}
				if len(h.Accounts) > 0 {
					// Probe active account (or first account) via agy CLI.
					accID := h.ActiveAccountID
					if accID == "" {
						accID = h.Accounts[0].ID
					}
					accDir := harnesses.resolveAccountDir("agy", accID)
					agyTargets = append(agyTargets, agyTarget{
						accountID: quota.NormalizeAccountID(accID),
						binPath:   binPath,
						env:       accountEnvPairs("agy", accDir),
					})
				} else if binPath != "" {
					agyTargets = append(agyTargets, agyTarget{
						accountID: quota.DefaultAccountID,
						binPath:   binPath,
					})
				}
			case quota.HarnessCodex:
				for _, acc := range h.Accounts {
					dir := harnesses.resolveAccountDir("codex", acc.ID)
					if dir == "" {
						dir = acc.ConfigDir
					}
					codexTargets = append(codexTargets, codexTarget{
						accountID: quota.NormalizeAccountID(acc.ID),
						codexHome: dir,
					})
				}
			}
		}
	}

	// Also probe default user-home profiles when no managed accounts exist for a harness.
	if len(claudeTargets) == 0 {
		claudeTargets = append(claudeTargets, claudeTarget{accountID: quota.DefaultAccountID, configDir: ""})
	}
	if len(agyTargets) == 0 {
		if bin, err := exec.LookPath("agy"); err == nil && bin != "" {
			agyTargets = append(agyTargets, agyTarget{accountID: quota.DefaultAccountID, binPath: bin})
		}
	}
	if len(codexTargets) == 0 {
		codexTargets = append(codexTargets, codexTarget{accountID: quota.DefaultAccountID, codexHome: ""})
	}

	probeCtx, cancel := context.WithTimeout(parentCtx, 8*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	if claudeProbe != nil {
		for _, tgt := range claudeTargets {
			wg.Add(1)
			go func(t claudeTarget) {
				defer wg.Done()
				ctx, c := context.WithTimeout(probeCtx, quota.DefaultClaudeOAuthTimeout)
				defer c()
				_, _ = claudeProbe(ctx, s.store, t.configDir, t.accountID)
			}(tgt)
		}
	}
	if agyProbe != nil {
		for _, tgt := range agyTargets {
			wg.Add(1)
			go func(t agyTarget) {
				defer wg.Done()
				ctx, c := context.WithTimeout(probeCtx, quota.DefaultAgyUsageTimeout)
				defer c()
				_, _ = agyProbe(ctx, s.store, t.binPath, t.accountID, t.env)
			}(tgt)
		}
	}
	if codexProbe != nil {
		for _, tgt := range codexTargets {
			wg.Add(1)
			go func(t codexTarget) {
				defer wg.Done()
				ctx, c := context.WithTimeout(probeCtx, quota.DefaultCodexUsageTimeout)
				defer c()
				_, _ = codexProbe(ctx, s.store, t.codexHome, t.accountID)
			}(tgt)
		}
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
