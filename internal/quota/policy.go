package quota

import (
	"fmt"
	"strings"
)

// ServiceTierStandard is the only provider service tier ApexCode runs on. A service tier is a provider speed and
// billing class (Codex "priority"/"fast"/"ultrafast", Claude fast mode) that multiplies usage. It is unrelated to
// reasoning effort and to Apex capability tiers, of which one is also named "fast".
const ServiceTierStandard = "standard"

// HarnessServiceTier returns the service tier that ApexCode can vouch for on a harness. It is empty for Grok Build: xAI
// documents Fast as the default for some models on some plans, and no switch for it was found.
func HarnessServiceTier(harness string) string {
	if NormalizeHarness(harness) == HarnessGrok {
		return ""
	}
	return ServiceTierStandard
}

// Codex runs only as CodexModel, at CodexDefaultEffort or CodexMaxAutoEffort.
const (
	CodexModel         = "gpt-6.3-astra"
	CodexDefaultEffort = "high"
	CodexMaxAutoEffort = "xhigh"
)

// EffortPersistent is Codex's long-running persistent mode. Only an operator may choose it.
const EffortPersistent = "persistent"

// AutoEffort returns the effort for a session that the operator did not configure by hand: one that a router, a
// default, or another agent chose. It never returns EffortPersistent, and holds Codex to high or xhigh.
func AutoEffort(harness, effort string) string {
	e := strings.ToLower(strings.TrimSpace(effort))
	if NormalizeHarness(harness) == HarnessCodex {
		switch e {
		case "xhigh", "extra-high", "extra_high", "max", "ultra", EffortPersistent:
			return CodexMaxAutoEffort
		default:
			return CodexDefaultEffort
		}
	}
	if e == EffortPersistent {
		return "xhigh"
	}
	return strings.TrimSpace(effort)
}

// AutoModel returns the model for a session that the operator did not configure by hand. For Codex, an unspecified
// model becomes CodexModel, because the account's own default may be another one, and any other model is an error.
func AutoModel(harness, model string) (string, error) {
	m := strings.TrimSpace(model)
	if NormalizeHarness(harness) != HarnessCodex {
		return m, nil
	}
	base := strings.ToLower(m)
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.IndexAny(base, "[(:@"); i > 0 { // effort suffix, e.g. "gpt-6.3-astra[high]"
		base = base[:i]
	}
	switch strings.ReplaceAll(strings.TrimSpace(base), " ", "-") {
	case "", "default", HarnessCodex, CodexModel, strings.TrimPrefix(CodexModel, "gpt-"):
		return CodexModel, nil
	}
	return "", fmt.Errorf("codex model %q is not allowed: agents run Codex only as %s", m, CodexModel)
}
