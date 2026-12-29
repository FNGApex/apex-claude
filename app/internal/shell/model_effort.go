package shell

import (
	"strings"

	"apex/app/internal/acp"
	"apex/internal/quota"
)

// ValidEffortLevels lists canonical normalized reasoning/thinking effort levels.
var ValidEffortLevels = []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}

// NormalizeEffort returns a canonical lowercase effort level ("low", "medium", "high", "xhigh", "max", "ultra", "persistent"),
// or "" for default/unrecognized values.
func NormalizeEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "low":
		return "low"
	case "med", "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "extra-high", "extra_high":
		return "xhigh"
	case "max":
		return "max"
	case "ultra":
		return "ultra"
	case "persistent":
		return "persistent"
	default:
		return ""
	}
}

// isMistralSize reports whether "medium" after prefix is part of a model name, as in "mistral-medium".
func isMistralSize(prefix, effort string) bool {
	p := strings.ToLower(prefix)
	return effort == "medium" && (strings.HasSuffix(p, "mistral") || strings.HasSuffix(p, "magistral"))
}

// SplitModelAndEffort separates a potentially combined model string (such as "claude-sonnet-4-6:high",
// "o3 (medium)", or "claude-opus-4-6-max") into distinct (model, effort) values.
// An explicit rawEffort always takes precedence over an embedded effort suffix.
func SplitModelAndEffort(rawModel, rawEffort string) (model string, effort string) {
	model = strings.TrimSpace(rawModel)
	effort = NormalizeEffort(rawEffort)
	if model == "" {
		return "", effort
	}

	// 1. Parenthesized or bracketed suffix: "Model Name (Medium)" or "gpt-6.3-astra[medium]"
	for _, pair := range [][2]string{{"(", ")"}, {"[", "]"}} {
		if open := strings.LastIndex(model, pair[0]); open > 0 && strings.HasSuffix(model, pair[1]) {
			inner := strings.TrimSpace(model[open+1 : len(model)-1])
			if parsed := NormalizeEffort(inner); parsed != "" {
				model = strings.TrimSpace(model[:open])
				if effort == "" {
					effort = parsed
				}
				return model, effort
			}
		}
	}

	// 2. Colon or @ separator: "claude-sonnet-4-6:high" or "codex@xhigh"
	for _, sep := range []string{":", "@"} {
		if idx := strings.LastIndex(model, sep); idx > 0 {
			tail := strings.TrimSpace(model[idx+1:])
			if parsed := NormalizeEffort(tail); parsed != "" {
				model = strings.TrimSpace(model[:idx])
				if effort == "" {
					effort = parsed
				}
				return model, effort
			}
		}
	}

	// 3. Trailing dash/space effort token: "o3-high", "claude-opus-4-6 high"
	for _, sep := range []string{"-", " "} {
		if idx := strings.LastIndex(model, sep); idx > 0 {
			tail := strings.TrimSpace(model[idx+1:])
			if parsed := NormalizeEffort(tail); parsed != "" {
				prefix := strings.TrimSpace(model[:idx])
				if prefix != "" && !isMistralSize(prefix, parsed) {
					model = prefix
					if effort == "" {
						effort = parsed
					}
					return model, effort
				}
			}
		}
	}

	return model, effort
}

// splitRequested is SplitModelAndEffort for a request to run a session. A model name never selects persistent effort:
// only an explicit rawEffort does.
func splitRequested(rawModel, rawEffort string) (model, effort string) {
	model, effort = SplitModelAndEffort(rawModel, rawEffort)
	if effort == quota.EffortPersistent && NormalizeEffort(rawEffort) != quota.EffortPersistent {
		effort = ""
	}
	return model, effort
}

// defaultEffort is NormalizeEffort for a stored default, which cannot be persistent: it would select it unasked.
func defaultEffort(raw string) string {
	if e := NormalizeEffort(raw); e != quota.EffortPersistent {
		return e
	}
	return ""
}

// launchModelAndEffort fills in what a session's request leaves open. Codex would otherwise use the model and effort
// of the account's config.toml. What the operator picked stays.
func launchModelAndEffort(harness, model, effort string) (string, string) {
	if quota.NormalizeHarness(harness) != quota.HarnessCodex {
		return model, effort
	}
	if model == "" || strings.EqualFold(model, "default") {
		model = quota.CodexModel
	}
	if effort == "" {
		effort = quota.CodexDefaultEffort
	}
	return model, effort
}

// agentModelAndEffort is the model and effort of a session that an agent starts, under the rules of quota.AutoModel
// and quota.AutoEffort.
func agentModelAndEffort(harness, rawModel, rawEffort string) (model, effort string, err error) {
	model, effort = SplitModelAndEffort(rawModel, rawEffort)
	if model, err = quota.AutoModel(harness, model); err != nil {
		return "", "", err
	}
	return model, quota.AutoEffort(harness, effort), nil
}

// ApplyModelAndEffort attaches separate model and effort configuration to an ACP AgentConfig's environment
// without mutating CLI flags that an ACP server might reject.
func ApplyModelAndEffort(cfg acp.AgentConfig, rawModel, rawEffort string) (acp.AgentConfig, string, string) {
	model, effort := splitRequested(rawModel, rawEffort)
	model, effort = launchModelAndEffort(cfg.ID, model, effort)
	out := cfg
	out.Env = append([]string(nil), cfg.Env...)

	if model != "" {
		out.Env = append(out.Env, "APEXCODE_MODEL="+model)
		switch cfg.ID {
		case "claude":
			out.Env = append(out.Env, "ANTHROPIC_MODEL="+model)
		case "codex":
			out.Env = append(out.Env, "CODEX_MODEL="+model)
		case "agy":
			out.Env = append(out.Env, "ANTIGRAVITY_MODEL="+model)
		}
	}
	if effort != "" {
		out.Env = append(out.Env, "APEXCODE_EFFORT="+effort)
		switch cfg.ID {
		case "claude":
			out.Env = append(out.Env, "CLAUDE_CODE_EFFORT_LEVEL="+effort)
		case "codex":
			out.Env = append(out.Env, "CODEX_REASONING_EFFORT="+effort)
		case "agy":
			out.Env = append(out.Env, "ANTIGRAVITY_EFFORT="+effort)
		}
	}
	return out, model, effort
}
