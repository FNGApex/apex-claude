package shell

import (
	"context"
	"math"
	"os/exec"
	"strings"
	"sync"
	"time"

	"apex/app/internal/acp"
	"apex/internal/quota"
)

// canonicalTierOrder fixes the display and API order of per-provider capability tiers.
var canonicalTierOrder = []string{"fast", "standard", "deep", "audit", "security"}

// ClearCooldownRequest clears an active cooldown for a usage bucket.
type ClearCooldownRequest struct {
	Harness     string `json:"harness"`
	AccountID   string `json:"accountId"`
	ModelFamily string `json:"modelFamily"`
}

// UsageService exposes per-account usage limits (5h & weekly), rate-limit
// cooldowns, and same-account capability tier selection over ApexCode's
// authenticated loopback RPC API. Providers and accounts remain strictly
// isolated (no automatic cross-provider or cross-account failover).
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
			svc.emitter.Emit(EventUsageChanged, svc.accountSnapshot(snap))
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

// GetUsageSnapshot returns a freshly computed per-account snapshot containing
// only real 5-hour, weekly and monthly provider windows and active cooldowns.
func (s *UsageService) GetUsageSnapshot() quota.UsageSnapshot {
	return s.accountSnapshot(s.store.Snapshot())
}

func isRealQuotaWindow(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "5h", "5-hour", "5hour", "7d", "weekly", "week", "month":
		return true
	default:
		return false
	}
}

func filterRealQuotaWindows(wins []quota.UsageWindow) []quota.UsageWindow {
	if len(wins) == 0 {
		return nil
	}
	var out []quota.UsageWindow
	for _, w := range wins {
		if isRealQuotaWindow(w.Name) {
			out = append(out, w)
		}
	}
	return out
}

func recomputeAccountHeadroom(u *quota.AccountUsage, now time.Time) {
	if !u.CooldownUntil.IsZero() && u.CooldownUntil.After(now) {
		u.Headroom = 0.0
		u.Status = quota.StatusCooldown
		return
	}
	if !u.CooldownUntil.IsZero() && !u.CooldownUntil.After(now) {
		u.CooldownUntil = time.Time{}
		u.CooldownReason = ""
	}
	headroom := 1.0
	for _, w := range u.Windows {
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			continue
		}
		util := w.Utilization
		if math.IsNaN(util) || util < 0 {
			util = 0
		} else if math.IsInf(util, 1) || util > 1 {
			util = 1
		}
		wh := 1.0 - util
		if wh < headroom {
			headroom = wh
		}
	}
	u.Headroom = headroom
	switch {
	case u.Headroom <= quota.ExhaustedHeadroom:
		u.Status = quota.StatusThrottled
	case u.Headroom < quota.ConstrainedHeadroom:
		u.Status = quota.StatusConstrained
	default:
		u.Status = quota.StatusHealthy
	}
}

func (s *UsageService) accountSnapshot(raw quota.UsageSnapshot) quota.UsageSnapshot {
	type accKey struct{ harness, accountID string }
	now := time.Now().UTC()

	// Collapse store buckets by (harness, accountID) into a single account-wide ("*") row.
	collapsed := make(map[accKey]quota.AccountUsage)
	var rawOrder []accKey
	for _, u := range raw.Accounts {
		k := accKey{u.Harness, u.AccountID}
		acc, exists := collapsed[k]
		if !exists {
			rawOrder = append(rawOrder, k)
			acc = quota.AccountUsage{
				Harness:     u.Harness,
				AccountID:   u.AccountID,
				Label:       u.Label,
				ModelFamily: quota.WildcardFamily,
				Headroom:    1.0,
				Status:      quota.StatusHealthy,
			}
		}
		acc.InputTokens += u.InputTokens
		acc.OutputTokens += u.OutputTokens
		acc.TotalTokens += u.TotalTokens
		acc.CostUSD += u.CostUSD
		acc.TurnCount += u.TurnCount
		if u.LastUpdated.After(acc.LastUpdated) {
			acc.LastUpdated = u.LastUpdated
		}
		if !u.CooldownUntil.IsZero() && u.CooldownUntil.After(acc.CooldownUntil) {
			acc.CooldownUntil = u.CooldownUntil
			acc.CooldownReason = u.CooldownReason
		}
		if u.ModelFamily == quota.WildcardFamily {
			if wins := filterRealQuotaWindows(u.Windows); len(wins) > 0 {
				acc.Windows = wins
			}
		}
		collapsed[k] = acc
	}
	for k, acc := range collapsed {
		recomputeAccountHeadroom(&acc, now)
		collapsed[k] = acc
	}

	var managedMeta []HarnessAccount
	if s.harnesses != nil {
		managedMeta = s.harnesses.ListAccountsMeta()
	}
	managedHarnesses := make(map[string]bool)
	for _, a := range managedMeta {
		managedHarnesses[quota.NormalizeHarness(a.Harness)] = true
	}

	accounts := make([]quota.AccountUsage, 0, len(managedMeta)+len(collapsed))
	emitted := make(map[accKey]bool)

	// 1. Emit one row per managed account (dropping stale "default" rows for managed harnesses).
	for _, a := range managedMeta {
		nh := quota.NormalizeHarness(a.Harness)
		na := quota.NormalizeAccountID(a.ID)
		k := accKey{nh, na}
		if emitted[k] {
			continue
		}
		emitted[k] = true
		row, ok := collapsed[k]
		if !ok {
			row = quota.AccountUsage{
				Harness:     nh,
				AccountID:   na,
				ModelFamily: quota.WildcardFamily,
				Headroom:    1.0,
				Status:      quota.StatusHealthy,
			}
		}
		row.Label = a.Label
		row.Active = a.Active
		accounts = append(accounts, row)
	}

	// 2. For harnesses without managed accounts, include collapsed store accounts.
	for _, k := range rawOrder {
		if managedHarnesses[k.harness] || emitted[k] {
			continue
		}
		emitted[k] = true
		accounts = append(accounts, collapsed[k])
	}

	return quota.UsageSnapshot{
		UpdatedAt: raw.UpdatedAt,
		Accounts:  accounts,
	}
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

// SelectForTier chooses the best available model for req.Tier strictly within
// one ACP provider and one account using live quota headroom. It never
// automatically cycles or fails over to another account.
func (s *UsageService) SelectForTier(req quota.RouteRequest) (quota.RouteDecision, error) {
	target := quota.NormalizeHarness(req.Harness)
	if target == "" {
		target = quota.NormalizeHarness(req.PreferredHarness)
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" && s.harnesses != nil && target != "" {
		accountID = s.harnesses.ActiveAccountID(target)
	}
	if accountID != "" {
		req.AccountID = accountID
	}
	if len(req.Candidates) == 0 {
		req.Candidates = s.liveCandidatesForTier(target, accountID, req.Tier, req.CustomTiers)
	}
	return s.store.SelectForTier(req)
}

func (s *UsageService) liveCandidatesForTier(harness, accountID, tier string, customTiers map[string][]quota.FamilyRef) []quota.TierCandidate {
	normTier := strings.ToLower(strings.TrimSpace(tier))
	normHarness := quota.NormalizeHarness(harness)
	normAccount := ""
	if strings.TrimSpace(accountID) != "" {
		normAccount = quota.NormalizeAccountID(accountID)
	}
	var defaults []quota.TierCandidate
	if normHarness != "" {
		defaults = quota.DefaultCandidatesForHarnessTier(normHarness, normTier)
	} else {
		defaults = quota.DefaultCandidatesForTier(normTier)
	}
	if normAccount != "" {
		for i := range defaults {
			defaults[i].AccountID = normAccount
		}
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
		targetAcc := normAccount
		if targetAcc == "" {
			if active := s.harnesses.ActiveAccountID(nh); active != "" {
				targetAcc = quota.NormalizeAccountID(active)
			}
		}
		if targetAcc != "" && na != targetAcc {
			continue
		}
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

// ClearCooldown clears any active rate-limit cooldown for the specified account.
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

// RecordAccountLimits stores the limits that a running agent reported for its account. Nothing is stored for a limit
// that ApexCode does not know. An account that may go on past its allowance at extra cost still counts as used up.
func (s *UsageService) RecordAccountLimits(harness, accountID string, limits []acp.AccountLimit) {
	var windows []quota.UsageWindow
	for _, l := range limits {
		w := quota.UsageWindow{Name: l.Name, Utilization: l.UsedPercent / 100, Source: "agent"}
		switch l.Name {
		case "week":
			w.Name = "7d"
		case "month":
		default:
			continue
		}
		w.ResetsAt, _ = time.Parse(time.RFC3339, l.ResetsAt)
		windows = append(windows, w)
	}
	if len(windows) > 0 {
		s.store.UpdateWindows(harness, accountID, quota.WildcardFamily, windows)
	}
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
