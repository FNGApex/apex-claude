package quota

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// FamilyRef identifies a model-family entry for a single ACP provider.
type FamilyRef struct {
	Harness     string `json:"harness"`
	ModelFamily string `json:"modelFamily"`
	Effort      string `json:"effort,omitempty"`
}

// ProviderTier lists the model families configured for a capability tier across
// independent ACP providers. Selection stays strictly within one explicitly
// chosen provider (never automatically crossing providers).
type ProviderTier struct {
	Tier    string      `json:"tier"`
	Members []FamilyRef `json:"members"`
}

// TierCandidate is a concrete account/model option submitted to SelectForTier.
type TierCandidate struct {
	Harness     string `json:"harness"`
	AccountID   string `json:"accountId"`
	Model       string `json:"model"`
	ModelFamily string `json:"modelFamily"`
	Effort      string `json:"effort,omitempty"`
	// ServiceTier is HarnessServiceTier on a selected candidate, whatever the input says.
	ServiceTier string `json:"serviceTier,omitempty"`
	Available   bool   `json:"available"`
}

// RouteRequest asks the store to pick the best available model within ONE
// provider and ONE account for a capability tier. Cross-provider and
// cross-account failover are intentionally never performed automatically.
type RouteRequest struct {
	Tier             string                 `json:"tier"`
	Effort           string                 `json:"effort,omitempty"`
	Harness          string                 `json:"harness,omitempty"`
	AccountID        string                 `json:"accountId,omitempty"`
	PreferredHarness string                 `json:"preferredHarness,omitempty"`
	ExcludeHarnesses []string               `json:"excludeHarnesses,omitempty"`
	RequireHealthy   bool                   `json:"requireHealthy,omitempty"`
	Candidates       []TierCandidate        `json:"candidates,omitempty"`
	CustomTiers      map[string][]FamilyRef `json:"customTiers,omitempty"`
}

// ScoredCandidate captures the live quota score for one evaluated candidate.
type ScoredCandidate struct {
	Candidate TierCandidate `json:"candidate"`
	Headroom  float64       `json:"headroom"`
	Status    string        `json:"status"`
	Score     float64       `json:"score"`
	Preferred bool          `json:"preferred"`
	Reason    string        `json:"reason,omitempty"`
	cooldown  time.Time
	groupRank int
}

// RouteDecision reports the chosen candidate, live headroom, and same-provider alternates.
type RouteDecision struct {
	Selected     TierCandidate     `json:"selected"`
	Tier         string            `json:"tier"`
	Headroom     float64           `json:"headroom"`
	Status       string            `json:"status"`
	Reason       string            `json:"reason"`
	FallbackUsed bool              `json:"fallbackUsed"`
	Alternates   []ScoredCandidate `json:"alternates,omitempty"`
}

// DefaultProviderTiers returns the per-provider capability tier catalog.
// Claude security uses Fable (Mythos is enterprise Project Red Team only).
// Providers are independent and never automatically pooled across one another.
func DefaultProviderTiers() map[string]ProviderTier {
	return map[string]ProviderTier{
		"fast": {
			Tier: "fast",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "haiku", Effort: "low"},
				{Harness: HarnessAgy, ModelFamily: "helium", Effort: "low"},
				{Harness: HarnessCodex, ModelFamily: "codex", Effort: CodexDefaultEffort},
				{Harness: HarnessGrok, ModelFamily: "grok", Effort: "low"},
				{Harness: HarnessVibe, ModelFamily: "mistral", Effort: "low"},
			},
		},
		"standard": {
			Tier: "standard",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "sonnet"},
				{Harness: HarnessAgy, ModelFamily: "helium"},
				{Harness: HarnessCodex, ModelFamily: "codex", Effort: CodexDefaultEffort},
				{Harness: HarnessGrok, ModelFamily: "grok", Effort: "medium"},
				{Harness: HarnessVibe, ModelFamily: "mistral", Effort: "medium"},
			},
		},
		"deep": {
			Tier: "deep",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "opus"},
				{Harness: HarnessAgy, ModelFamily: "neon"},
				{Harness: HarnessCodex, ModelFamily: "codex", Effort: CodexDefaultEffort},
				{Harness: HarnessGrok, ModelFamily: "grok", Effort: "high"},
				{Harness: HarnessVibe, ModelFamily: "mistral", Effort: "high"},
			},
		},
		"audit": {
			Tier: "audit",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "fable"},
				{Harness: HarnessAgy, ModelFamily: "carbon"},
			},
		},
		"security": {
			Tier: "security",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "fable"},
				{Harness: HarnessAgy, ModelFamily: "carbon"},
			},
		},
	}
}

// DefaultCandidatesForTier returns canonical default candidates for a built-in tier.
// When harness is non-empty, only candidates for that single provider are returned.
func DefaultCandidatesForTier(tier string) []TierCandidate {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "fast":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "haiku", ModelFamily: "haiku", Effort: "low", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Helium (Low)", ModelFamily: "helium", Effort: "low", Available: true},
			{Harness: HarnessCodex, AccountID: DefaultAccountID, Model: CodexModel, ModelFamily: "codex", Effort: CodexDefaultEffort, Available: true},
			{Harness: HarnessGrok, AccountID: DefaultAccountID, Model: "default", ModelFamily: "grok", Effort: "low", Available: true},
			{Harness: HarnessVibe, AccountID: DefaultAccountID, Model: "default", ModelFamily: "mistral", Effort: "low", Available: true},
		}
	case "standard":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "sonnet", ModelFamily: "sonnet", Effort: "medium", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Helium (High)", ModelFamily: "helium", Effort: "high", Available: true},
			{Harness: HarnessCodex, AccountID: DefaultAccountID, Model: CodexModel, ModelFamily: "codex", Effort: CodexDefaultEffort, Available: true},
			{Harness: HarnessGrok, AccountID: DefaultAccountID, Model: "default", ModelFamily: "grok", Effort: "medium", Available: true},
			{Harness: HarnessVibe, AccountID: DefaultAccountID, Model: "default", ModelFamily: "mistral", Effort: "medium", Available: true},
		}
	case "deep":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "opus", ModelFamily: "opus", Effort: "high", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Neon (High)", ModelFamily: "neon", Effort: "high", Available: true},
			{Harness: HarnessCodex, AccountID: DefaultAccountID, Model: CodexModel, ModelFamily: "codex", Effort: CodexDefaultEffort, Available: true},
			{Harness: HarnessGrok, AccountID: DefaultAccountID, Model: "default", ModelFamily: "grok", Effort: "high", Available: true},
			{Harness: HarnessVibe, AccountID: DefaultAccountID, Model: "default", ModelFamily: "mistral", Effort: "high", Available: true},
		}
	case "audit":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "fable", ModelFamily: "fable", Effort: "medium", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Carbon (Medium)", ModelFamily: "carbon", Effort: "medium", Available: true},
		}
	case "security":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "fable", ModelFamily: "fable", Effort: "high", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Carbon (High)", ModelFamily: "carbon", Effort: "high", Available: true},
		}
	default:
		return nil
	}
}

// DefaultCandidatesForHarnessTier returns canonical defaults strictly scoped to one harness.
func DefaultCandidatesForHarnessTier(harness, tier string) []TierCandidate {
	nh := NormalizeHarness(harness)
	all := DefaultCandidatesForTier(tier)
	if nh == "" {
		return all
	}
	var out []TierCandidate
	for _, c := range all {
		if NormalizeHarness(c.Harness) == nh {
			out = append(out, c)
		}
	}
	return out
}

// SelectForTier chooses the best available model for req.Tier strictly within
// a single ACP provider and single account using live headroom and active
// cooldowns. It never automatically fails over across providers or accounts.
func (s *Store) SelectForTier(req RouteRequest) (RouteDecision, error) {
	tier := strings.ToLower(strings.TrimSpace(req.Tier))
	if tier == "" {
		return RouteDecision{}, fmt.Errorf("quota: tier is required")
	}

	members, err := resolveTierMembers(tier, req.CustomTiers)
	if err != nil {
		return RouteDecision{}, err
	}

	excluded := make(map[string]bool, len(req.ExcludeHarnesses))
	for _, h := range req.ExcludeHarnesses {
		if nh := NormalizeHarness(h); nh != "" {
			excluded[nh] = true
		}
	}

	// Pin strictly to ONE provider harness: explicit Harness, else PreferredHarness,
	// else first available candidate's harness, else first non-excluded member's harness.
	targetHarness := NormalizeHarness(req.Harness)
	if targetHarness == "" {
		targetHarness = NormalizeHarness(req.PreferredHarness)
	}
	if targetHarness == "" {
		for _, raw := range req.Candidates {
			if !raw.Available {
				continue
			}
			nh := NormalizeHarness(raw.Harness)
			if nh != "" && !excluded[nh] {
				targetHarness = nh
				break
			}
		}
	}
	if targetHarness == "" {
		for _, m := range members {
			nh := NormalizeHarness(m.Harness)
			if nh != "" && !excluded[nh] {
				targetHarness = nh
				break
			}
		}
	}
	if targetHarness == "" || excluded[targetHarness] {
		return RouteDecision{}, fmt.Errorf("quota: no eligible provider harness for tier %q", tier)
	}

	targetAccount := ""
	if strings.TrimSpace(req.AccountID) != "" {
		targetAccount = NormalizeAccountID(req.AccountID)
	}

	candidates := req.Candidates
	if len(candidates) == 0 {
		acc := DefaultAccountID
		if targetAccount != "" {
			acc = targetAccount
		}
		candidates = DefaultCandidatesForHarnessTier(targetHarness, tier)
		if len(candidates) == 0 {
			for _, m := range members {
				nh := NormalizeHarness(m.Harness)
				if nh != targetHarness {
					continue
				}
				candidates = append(candidates, TierCandidate{
					Harness:     nh,
					AccountID:   acc,
					Model:       m.ModelFamily,
					ModelFamily: m.ModelFamily,
					Effort:      m.Effort,
					Available:   true,
				})
			}
		} else {
			for i := range candidates {
				candidates[i].AccountID = acc
			}
		}
	}

	// Enforce single-account pinning (never cycle or fail over across accounts).
	if targetAccount == "" {
		seenAccounts := make(map[string]struct{})
		for _, raw := range candidates {
			if !raw.Available {
				continue
			}
			if NormalizeHarness(raw.Harness) != targetHarness {
				continue
			}
			na := NormalizeAccountID(raw.AccountID)
			seenAccounts[na] = struct{}{}
			targetAccount = na
		}
		if len(seenAccounts) > 1 {
			return RouteDecision{}, fmt.Errorf("quota: refusing to route across multiple %s accounts without explicit accountId", targetHarness)
		}
	}

	snap := s.Snapshot()
	byKey := make(map[AccountKey]AccountUsage, len(snap.Accounts))
	for _, u := range snap.Accounts {
		byKey[AccountKey{Harness: u.Harness, AccountID: u.AccountID, ModelFamily: u.ModelFamily}] = u
	}

	type memberMeta struct {
		rank   int
		effort string
	}
	groupIndex := make(map[string]memberMeta, len(members))
	for i, m := range members {
		nh := NormalizeHarness(m.Harness)
		if nh != targetHarness {
			continue
		}
		nf := NormalizeModelFamily(nh, m.ModelFamily)
		key := nh + "/" + nf
		if _, exists := groupIndex[key]; !exists {
			groupIndex[key] = memberMeta{rank: i, effort: m.Effort}
		}
	}

	var matched []ScoredCandidate
	for _, raw := range candidates {
		if !raw.Available {
			continue
		}
		nh := NormalizeHarness(raw.Harness)
		if nh != targetHarness || excluded[nh] {
			continue
		}
		na := NormalizeAccountID(raw.AccountID)
		if targetAccount != "" && na != targetAccount {
			continue
		}
		famInput := raw.ModelFamily
		if strings.TrimSpace(famInput) == "" {
			famInput = raw.Model
		}
		nf := NormalizeModelFamily(nh, famInput)
		meta, ok := groupIndex[nh+"/"+nf]
		if !ok {
			continue
		}

		c := raw
		c.Harness = nh
		c.AccountID = na
		c.ModelFamily = nf
		if c.Model == "" {
			c.Model = nf
		}
		model, err := AutoModel(nh, c.Model)
		if err != nil {
			continue
		}
		c.Model = model
		if c.Effort == "" {
			if strings.TrimSpace(req.Effort) != "" {
				c.Effort = strings.TrimSpace(req.Effort)
			} else if meta.effort != "" {
				c.Effort = meta.effort
			}
		}
		c.Effort = AutoEffort(nh, c.Effort)
		c.ServiceTier = HarnessServiceTier(nh)

		headroom, status, cooldownUntil, cooldownReason := effectiveQuota(byKey, nh, na, nf)
		score := headroom

		reason := status
		if status == StatusCooldown && cooldownReason != "" {
			reason = fmt.Sprintf("cooldown: %s", cooldownReason)
		}

		matched = append(matched, ScoredCandidate{
			Candidate: c,
			Headroom:  headroom,
			Status:    status,
			Score:     score,
			Reason:    reason,
			cooldown:  cooldownUntil,
			groupRank: meta.rank,
		})
	}

	if len(matched) == 0 {
		return RouteDecision{}, fmt.Errorf("quota: no available %s candidates match tier %q", targetHarness, tier)
	}

	var eligible []ScoredCandidate
	allConstrained := false
	if req.RequireHealthy {
		for _, sc := range matched {
			if sc.Status == StatusHealthy {
				eligible = append(eligible, sc)
			}
		}
		if len(eligible) == 0 {
			return RouteDecision{}, fmt.Errorf("quota: no healthy %s candidates available for tier %q", targetHarness, tier)
		}
	} else {
		for _, sc := range matched {
			if sc.Status != StatusCooldown && sc.Headroom > ExhaustedHeadroom {
				eligible = append(eligible, sc)
			}
		}
		if len(eligible) == 0 {
			allConstrained = true
			eligible = make([]ScoredCandidate, len(matched))
			copy(eligible, matched)
		}
	}

	sort.SliceStable(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		aCool := a.Status == StatusCooldown
		bCool := b.Status == StatusCooldown
		if aCool != bCool {
			return !aCool
		}
		if aCool && bCool && !a.cooldown.Equal(b.cooldown) {
			return a.cooldown.Before(b.cooldown)
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.groupRank != b.groupRank {
			return a.groupRank < b.groupRank
		}
		if a.Candidate.AccountID != b.Candidate.AccountID {
			return a.Candidate.AccountID < b.Candidate.AccountID
		}
		return a.Candidate.Model < b.Candidate.Model
	})

	chosen := eligible[0]

	// Flag fallback only if another model on the SAME account was bypassed due to cooldown/exhaustion.
	fallbackUsed := false
	var bypassedDesc string
	for _, sc := range matched {
		if sc.Candidate.Model != chosen.Candidate.Model &&
			(sc.Status == StatusCooldown || sc.Headroom <= ExhaustedHeadroom) {
			fallbackUsed = true
			bypassedDesc = fmt.Sprintf("%s/%s/%s (%s)", sc.Candidate.Harness, sc.Candidate.AccountID, sc.Candidate.ModelFamily, sc.Status)
			break
		}
	}

	alternates := make([]ScoredCandidate, 0, len(matched)-1)
	for _, sc := range matched {
		if sc.Candidate.Harness == chosen.Candidate.Harness &&
			sc.Candidate.AccountID == chosen.Candidate.AccountID &&
			sc.Candidate.Model == chosen.Candidate.Model &&
			sc.Candidate.ModelFamily == chosen.Candidate.ModelFamily {
			continue
		}
		alternates = append(alternates, sc)
	}
	sort.SliceStable(alternates, func(i, j int) bool {
		a, b := alternates[i], alternates[j]
		aCool := a.Status == StatusCooldown
		bCool := b.Status == StatusCooldown
		if aCool != bCool {
			return !aCool
		}
		if aCool && bCool && !a.cooldown.Equal(b.cooldown) {
			return a.cooldown.Before(b.cooldown)
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.groupRank < b.groupRank
	})

	reason := fmt.Sprintf("selected %s/%s/%s (headroom=%.2f, %s)",
		chosen.Candidate.Harness, chosen.Candidate.AccountID, chosen.Candidate.Model, chosen.Headroom, chosen.Status)
	if fallbackUsed && bypassedDesc != "" {
		reason += "; same-account model fallback from " + bypassedDesc
	} else if allConstrained {
		reason += "; account constrained"
	}

	return RouteDecision{
		Selected:     chosen.Candidate,
		Tier:         tier,
		Headroom:     chosen.Headroom,
		Status:       chosen.Status,
		Reason:       reason,
		FallbackUsed: fallbackUsed,
		Alternates:   alternates,
	}, nil
}

func resolveTierMembers(tier string, custom map[string][]FamilyRef) ([]FamilyRef, error) {
	if custom != nil {
		for k, v := range custom {
			if strings.ToLower(strings.TrimSpace(k)) == tier && len(v) > 0 {
				return v, nil
			}
		}
	}
	defaults := DefaultProviderTiers()
	g, ok := defaults[tier]
	if !ok || len(g.Members) == 0 {
		return nil, fmt.Errorf("quota: unknown capability tier %q", tier)
	}
	return g.Members, nil
}

func effectiveQuota(byKey map[AccountKey]AccountUsage, harness, accountID, family string) (float64, string, time.Time, string) {
	headroom := 1.0
	status := StatusHealthy
	var cooldownUntil time.Time
	var cooldownReason string

	keys := []AccountKey{
		{Harness: harness, AccountID: accountID, ModelFamily: family},
		{Harness: harness, AccountID: accountID, ModelFamily: WildcardFamily},
	}
	for _, k := range keys {
		u, ok := byKey[k]
		if !ok {
			continue
		}
		if u.Status == StatusCooldown {
			status = StatusCooldown
			headroom = 0.0
			if cooldownUntil.IsZero() || u.CooldownUntil.After(cooldownUntil) {
				cooldownUntil = u.CooldownUntil
				cooldownReason = u.CooldownReason
			}
			continue
		}
		if u.Headroom < headroom {
			headroom = u.Headroom
		}
	}

	if status == StatusCooldown {
		return 0.0, StatusCooldown, cooldownUntil, cooldownReason
	}
	switch {
	case headroom <= ExhaustedHeadroom:
		status = StatusThrottled
	case headroom < ConstrainedHeadroom:
		status = StatusConstrained
	default:
		status = StatusHealthy
	}
	return headroom, status, time.Time{}, ""
}
