package quota

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const preferredBonus = 0.02

// FamilyRef identifies a provider/model-family pair in an equivalence group.
type FamilyRef struct {
	Harness     string `json:"harness"`
	ModelFamily string `json:"modelFamily"`
	Effort      string `json:"effort,omitempty"`
}

// EquivalenceGroup maps a capability tier to interchangeable provider families.
type EquivalenceGroup struct {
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
	Available   bool   `json:"available"`
}

// RouteRequest asks the store to pick the best candidate for a capability tier.
type RouteRequest struct {
	Tier             string                 `json:"tier"`
	Effort           string                 `json:"effort,omitempty"`
	PreferredHarness string                 `json:"preferredHarness,omitempty"`
	ExcludeHarnesses []string               `json:"excludeHarnesses,omitempty"`
	RequireHealthy   bool                   `json:"requireHealthy,omitempty"`
	Candidates       []TierCandidate        `json:"candidates,omitempty"`
	CustomGroups     map[string][]FamilyRef `json:"customGroups,omitempty"`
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

// RouteDecision reports the chosen candidate, live headroom, and alternates.
type RouteDecision struct {
	Selected     TierCandidate     `json:"selected"`
	Tier         string            `json:"tier"`
	Headroom     float64           `json:"headroom"`
	Status       string            `json:"status"`
	Reason       string            `json:"reason"`
	FallbackUsed bool              `json:"fallbackUsed"`
	Alternates   []ScoredCandidate `json:"alternates,omitempty"`
}

// DefaultEquivalenceGroups returns the built-in cross-provider tier mappings.
func DefaultEquivalenceGroups() map[string]EquivalenceGroup {
	return map[string]EquivalenceGroup{
		"standard": {
			Tier: "standard",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "sonnet"},
				{Harness: HarnessAgy, ModelFamily: "helium"},
				{Harness: HarnessCodex, ModelFamily: "codex"},
			},
		},
		"deep": {
			Tier: "deep",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "opus"},
				{Harness: HarnessAgy, ModelFamily: "neon"},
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
				{Harness: HarnessClaude, ModelFamily: "mythos"},
				{Harness: HarnessAgy, ModelFamily: "carbon"},
			},
		},
		"fast": {
			Tier: "fast",
			Members: []FamilyRef{
				{Harness: HarnessClaude, ModelFamily: "haiku", Effort: "low"},
				{Harness: HarnessAgy, ModelFamily: "helium", Effort: "low"},
			},
		},
	}
}

// DefaultCandidatesForTier returns canonical default candidates for a built-in tier.
func DefaultCandidatesForTier(tier string) []TierCandidate {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "fast":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "haiku", ModelFamily: "haiku", Effort: "low", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Helium (Low)", ModelFamily: "helium", Effort: "low", Available: true},
		}
	case "standard":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "sonnet", ModelFamily: "sonnet", Effort: "medium", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Helium (High)", ModelFamily: "helium", Effort: "high", Available: true},
			{Harness: HarnessCodex, AccountID: DefaultAccountID, Model: "default", ModelFamily: "codex", Effort: "medium", Available: true},
		}
	case "deep":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "opus", ModelFamily: "opus", Effort: "high", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Neon (High)", ModelFamily: "neon", Effort: "high", Available: true},
		}
	case "audit":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "fable", ModelFamily: "fable", Effort: "medium", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Carbon (Medium)", ModelFamily: "carbon", Effort: "medium", Available: true},
		}
	case "security":
		return []TierCandidate{
			{Harness: HarnessClaude, AccountID: DefaultAccountID, Model: "mythos", ModelFamily: "mythos", Effort: "high", Available: true},
			{Harness: HarnessAgy, AccountID: DefaultAccountID, Model: "Gemini Carbon (High)", ModelFamily: "carbon", Effort: "high", Available: true},
		}
	default:
		return nil
	}
}

// SelectForTier chooses the best available candidate for req.Tier using live
// headroom, active cooldowns, soft limits, and equivalence groups.
func (s *Store) SelectForTier(req RouteRequest) (RouteDecision, error) {
	tier := strings.ToLower(strings.TrimSpace(req.Tier))
	if tier == "" {
		return RouteDecision{}, fmt.Errorf("quota: tier is required")
	}

	members, err := resolveGroupMembers(tier, req.CustomGroups)
	if err != nil {
		return RouteDecision{}, err
	}

	excluded := make(map[string]bool, len(req.ExcludeHarnesses))
	for _, h := range req.ExcludeHarnesses {
		if nh := NormalizeHarness(h); nh != "" {
			excluded[nh] = true
		}
	}
	preferred := NormalizeHarness(req.PreferredHarness)

	candidates := req.Candidates
	if len(candidates) == 0 {
		candidates = DefaultCandidatesForTier(tier)
		if len(candidates) == 0 {
			for _, m := range members {
				candidates = append(candidates, TierCandidate{
					Harness:     NormalizeHarness(m.Harness),
					AccountID:   DefaultAccountID,
					Model:       m.ModelFamily,
					ModelFamily: m.ModelFamily,
					Effort:      m.Effort,
					Available:   true,
				})
			}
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
		if excluded[nh] {
			continue
		}
		na := NormalizeAccountID(raw.AccountID)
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
		if c.Effort == "" {
			if strings.TrimSpace(req.Effort) != "" {
				c.Effort = strings.TrimSpace(req.Effort)
			} else if meta.effort != "" {
				c.Effort = meta.effort
			}
		}

		headroom, status, cooldownUntil, cooldownReason := effectiveQuota(byKey, nh, na, nf)
		isPreferred := preferred != "" && nh == preferred
		score := headroom
		if isPreferred && status != StatusCooldown {
			score += preferredBonus
		}

		reason := status
		if status == StatusCooldown && cooldownReason != "" {
			reason = fmt.Sprintf("cooldown: %s", cooldownReason)
		}

		matched = append(matched, ScoredCandidate{
			Candidate: c,
			Headroom:  headroom,
			Status:    status,
			Score:     score,
			Preferred: isPreferred,
			Reason:    reason,
			cooldown:  cooldownUntil,
			groupRank: meta.rank,
		})
	}

	if len(matched) == 0 {
		return RouteDecision{}, fmt.Errorf("quota: no available candidates match tier %q", tier)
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
			return RouteDecision{}, fmt.Errorf("quota: no healthy candidates available for tier %q", tier)
		}
	} else {
		for _, sc := range matched {
			if sc.Status != StatusCooldown && sc.Headroom > ExhaustedHeadroom {
				eligible = append(eligible, sc)
			}
		}
		if len(eligible) == 0 {
			// All candidates are exhausted or cooled down: pick the best remaining one.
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
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		// When both are in cooldown, prefer soonest expiry.
		if aCool && bCool && !a.cooldown.Equal(b.cooldown) {
			return a.cooldown.Before(b.cooldown)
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

	// Determine whether failover occurred compared to the preferred harness or
	// primary equivalence-group member (or a bypassed constrained account).
	fallbackUsed := false
	var bypassedDesc string
	primaryHarness := NormalizeHarness(members[0].Harness)
	if preferred != "" && chosen.Candidate.Harness != preferred {
		fallbackUsed = true
		bypassedDesc = fmt.Sprintf("preferred %s", preferred)
		for _, sc := range matched {
			if sc.Candidate.Harness == preferred {
				bypassedDesc = fmt.Sprintf("%s/%s (%s)", sc.Candidate.Harness, sc.Candidate.ModelFamily, sc.Status)
				break
			}
		}
	} else if preferred == "" && chosen.Candidate.Harness != primaryHarness {
		fallbackUsed = true
		bypassedDesc = fmt.Sprintf("primary %s", primaryHarness)
		for _, sc := range matched {
			if sc.Candidate.Harness == primaryHarness {
				bypassedDesc = fmt.Sprintf("%s/%s (%s)", sc.Candidate.Harness, sc.Candidate.ModelFamily, sc.Status)
				break
			}
		}
	} else {
		// Same harness: flag failover if an account of the same harness/family was cooled down or exhausted.
		for _, sc := range matched {
			if sc.Candidate.Harness == chosen.Candidate.Harness &&
				sc.Candidate.ModelFamily == chosen.Candidate.ModelFamily &&
				sc.Candidate.AccountID != chosen.Candidate.AccountID &&
				(sc.Status == StatusCooldown || sc.Headroom <= ExhaustedHeadroom) {
				fallbackUsed = true
				bypassedDesc = fmt.Sprintf("%s/%s/%s (%s)", sc.Candidate.Harness, sc.Candidate.AccountID, sc.Candidate.ModelFamily, sc.Status)
				break
			}
		}
	}

	// Build alternates list excluding the exact selected candidate.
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
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if aCool && bCool && !a.cooldown.Equal(b.cooldown) {
			return a.cooldown.Before(b.cooldown)
		}
		return a.groupRank < b.groupRank
	})

	reason := fmt.Sprintf("selected %s/%s/%s (headroom=%.2f, %s)",
		chosen.Candidate.Harness, chosen.Candidate.AccountID, chosen.Candidate.Model, chosen.Headroom, chosen.Status)
	if fallbackUsed && bypassedDesc != "" {
		reason += "; failover from " + bypassedDesc
	} else if allConstrained {
		reason += "; all candidates constrained"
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

func resolveGroupMembers(tier string, custom map[string][]FamilyRef) ([]FamilyRef, error) {
	if custom != nil {
		for k, v := range custom {
			if strings.ToLower(strings.TrimSpace(k)) == tier && len(v) > 0 {
				return v, nil
			}
		}
	}
	defaults := DefaultEquivalenceGroups()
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
