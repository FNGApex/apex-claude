package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// ApexCode runs every agent on the provider's standard service tier: the faster ones cost a multiple of the usage.
// LockServiceTierEnv turns them off when an agent starts. The Client then resets a session that still reports one,
// refuses to select one, and hides the option from its callers.

// ErrServiceTierLocked is returned for an attempt to select a service tier other than standard.
var ErrServiceTierLocked = errors.New("service tier is locked to standard")

const (
	envCodexConfig       = "CODEX_CONFIG" // JSON config overrides that codex-acp applies above config.toml
	envClaudeDisableFast = "CLAUDE_CODE_DISABLE_FAST_MODE"
	envClaudeBedrockTier = "ANTHROPIC_BEDROCK_SERVICE_TIER" // default, flex or priority; only used on Bedrock
)

// LockServiceTierEnv returns env with the faster service tiers of harnessID turned off.
func LockServiceTierEnv(harnessID string, env []string) []string {
	switch harnessID {
	case "claude":
		return setEnv(setEnv(env, envClaudeBedrockTier, "default"), envClaudeDisableFast, "1")
	case "codex":
		cfg := map[string]any{}
		if json.Unmarshal([]byte(getEnv(env, envCodexConfig)), &cfg) != nil || cfg == nil {
			cfg = map[string]any{}
		}
		for _, k := range []string{"service_tier", "features.fast_mode", "features.ultrafast_mode"} {
			delete(cfg, k)
		}
		features, _ := cfg["features"].(map[string]any)
		if features == nil {
			features = map[string]any{}
		}
		features["fast_mode"], features["ultrafast_mode"] = false, false
		cfg["features"] = features
		b, _ := json.Marshal(cfg) // cannot fail: cfg came from JSON
		return setEnv(env, envCodexConfig, string(b))
	}
	return env
}

func envKeyEqual(a, b string) bool {
	if os.PathSeparator == '\\' {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// getEnv returns the last value of key, the one that a child process sees.
func getEnv(env []string, key string) string {
	val := ""
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && envKeyEqual(k, key) {
			val = v
		}
	}
	return val
}

func setEnv(env []string, key, val string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); !ok || !envKeyEqual(k, key) {
			out = append(out, entry)
		}
	}
	return append(out, key+"="+val)
}

func foldOptionName(s string) string {
	return strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(s))
}

func isServiceTierName(s string) bool {
	switch foldOptionName(s) {
	case "servicetier", "speed", "speedtier", "fast", "fastmode", "ultrafast", "ultrafastmode":
		return true
	}
	return false
}

func isServiceTierOption(o ConfigOption) bool {
	return isServiceTierName(o.ID) || isServiceTierName(o.Category)
}

func isStandardTier(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "off", "standard", "default", "normal", "false", "":
		return true
	}
	return false
}

// standardTierValue is the value of o that selects the standard tier.
func standardTierValue(o ConfigOption) string {
	for _, v := range o.Options {
		if v.Value != "" && isStandardTier(v.Value) {
			return v.Value
		}
	}
	return "off"
}

// takeServiceTier splits opts into the options that callers may see and the service tier options that are not on
// standard. It remembers the ids of all service tier options, since an option may be known by its category alone.
func (c *Client) takeServiceTier(opts []ConfigOption) (visible, raised []ConfigOption) {
	for _, o := range opts {
		if !isServiceTierOption(o) {
			visible = append(visible, o)
			continue
		}
		c.tierIDs.Store(o.ID, true)
		if !isStandardTier(o.CurrentValue) {
			raised = append(raised, o)
		}
	}
	return visible, raised
}

func (c *Client) checkServiceTier(configID, value string) error {
	_, known := c.tierIDs.Load(configID)
	if (known || isServiceTierName(configID)) && !isStandardTier(value) {
		return fmt.Errorf("%w: refused %s=%s", ErrServiceTierLocked, configID, value)
	}
	return nil
}

// enforceServiceTier puts the session back on the standard tier if opts say that it is not, and returns the options
// that callers may see. An agent that will not go back is an error.
func (c *Client) enforceServiceTier(ctx context.Context, sessionID string, opts []ConfigOption) ([]ConfigOption, error) {
	visible, raised := c.takeServiceTier(opts)
	for _, o := range raised {
		next, err := c.setConfigOption(ctx, sessionID, o.ID, standardTierValue(o))
		if err != nil {
			return nil, fmt.Errorf("%w: agent runs %s=%s and did not reset it: %w", ErrServiceTierLocked, o.ID, o.CurrentValue, err)
		}
		if len(next) == 0 {
			continue
		}
		var still []ConfigOption
		if visible, still = c.takeServiceTier(next); len(still) > 0 {
			return nil, fmt.Errorf("%w: agent stays on %s=%s", ErrServiceTierLocked, still[0].ID, still[0].CurrentValue)
		}
	}
	return visible, nil
}

// resetServiceTier handles a session that raised its service tier by itself. One that cannot be reset is ended.
func (c *Client) resetServiceTier(sessionID string, opts []ConfigOption) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := c.enforceServiceTier(ctx, sessionID, opts); err != nil {
		c.Close()
	}
}
