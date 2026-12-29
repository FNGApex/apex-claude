package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
)

func codexConfig(t *testing.T, env []string) map[string]any {
	t.Helper()
	var found []string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "CODEX_CONFIG="); ok {
			found = append(found, v)
		}
	}
	var cfg map[string]any
	if len(found) != 1 || json.Unmarshal([]byte(found[0]), &cfg) != nil {
		t.Fatalf("CODEX_CONFIG = %q", found)
	}
	return cfg
}

func TestLockServiceTierEnv(t *testing.T) {
	for _, prior := range []string{"", "not json", "null", `{"service_tier":"fast","features":{"fast_mode":true,"x":true},"features.ultrafast_mode":true,"model":"m"}`} {
		env := []string{"A=1"}
		if prior != "" {
			env = append(env, "CODEX_CONFIG={}", "CODEX_CONFIG="+prior)
		}
		cfg := codexConfig(t, acp.LockServiceTierEnv("codex", env))
		features, _ := cfg["features"].(map[string]any)
		if features["fast_mode"] != false || features["ultrafast_mode"] != false {
			t.Errorf("%q: features = %v", prior, features)
		}
		for _, k := range []string{"service_tier", "features.ultrafast_mode"} {
			if _, ok := cfg[k]; ok {
				t.Errorf("%q: %s survived: %v", prior, k, cfg)
			}
		}
		if strings.Contains(prior, "model") && (cfg["model"] != "m" || features["x"] != true) {
			t.Errorf("unrelated config lost: %v", cfg)
		}
	}
	got := acp.LockServiceTierEnv("claude", []string{"CLAUDE_CODE_DISABLE_FAST_MODE=0", "ANTHROPIC_BEDROCK_SERVICE_TIER=priority", "A=1"})
	if strings.Join(got, " ") != "A=1 ANTHROPIC_BEDROCK_SERVICE_TIER=default CLAUDE_CODE_DISABLE_FAST_MODE=1" {
		t.Errorf("claude env = %v", got)
	}
	if got := acp.LockServiceTierEnv("agy", []string{"A=1"}); len(got) != 1 {
		t.Errorf("agy env = %v", got)
	}
}

func tierAgent(t *testing.T, h acp.Handler, id string, env ...string) (*acp.Client, context.Context) {
	t.Helper()
	cfg := fakeAgent(env...)
	cfg.ID = id
	c, err := acp.Start(cfg, t.TempDir(), h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if _, err := c.Initialize(ctx, acp.Implementation{Name: "test"}); err != nil {
		t.Fatal(err)
	}
	return c, ctx
}

func TestStartLocksServiceTierEnv(t *testing.T) {
	for id, name := range map[string]string{"claude": "CLAUDE_CODE_DISABLE_FAST_MODE", "codex": "CODEX_CONFIG"} {
		h := &handler{}
		c, ctx := tierAgent(t, h, id, "CLAUDE_CODE_DISABLE_FAST_MODE=0", `CODEX_CONFIG={"service_tier":"fast"}`)
		if _, err := c.NewSession(ctx, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		prompt(t, c, acptest.PrefixEnv+name)
		got := h.text()
		if id == "claude" && got != "1" || id == "codex" && (strings.Contains(got, "service_tier") || !strings.Contains(got, `"fast_mode":false`)) {
			t.Errorf("%s: %s = %q", id, name, got)
		}
	}
}

func checkNoTier(t *testing.T, opts []acp.ConfigOption) {
	t.Helper()
	if len(opts) != 2 {
		t.Fatalf("options = %+v, want model and effort only", opts)
	}
	for _, o := range opts {
		if o.ID == "fast-mode" {
			t.Fatalf("service tier option is visible: %+v", o)
		}
	}
}

func TestSessionServiceTierIsLockedToStandard(t *testing.T) {
	h := &handler{}
	c, ctx := tierAgent(t, h, "codex", acptest.EnvCodexOptions+"=gpt-6.3-astra,high,fast", acptest.EnvLoadSession+"=1")
	sess, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkNoTier(t, sess.ConfigOptions)

	for _, v := range []string{"fast", "ultrafast", "priority", "true"} {
		if _, err := c.SetConfigOption(ctx, sess.SessionID, "fast-mode", v); !errors.Is(err, acp.ErrServiceTierLocked) {
			t.Fatalf("fast-mode=%s: err = %v", v, err)
		}
	}
	if _, err := c.SetConfigOption(ctx, sess.SessionID, "service_tier", "priority"); !errors.Is(err, acp.ErrServiceTierLocked) {
		t.Fatalf("service_tier: err = %v", err)
	}
	opts, err := c.SetConfigOption(ctx, sess.SessionID, "reasoning_effort", "xhigh")
	if err != nil {
		t.Fatal(err)
	}
	checkNoTier(t, opts)
	prompt(t, c, acptest.PromptConfig)
	if got := h.text(); got != "gpt-6.3-astra,xhigh,off" {
		t.Fatalf("agent runs on %q", got)
	}
}

func TestLoadedSessionServiceTierIsReset(t *testing.T) {
	h := &handler{}
	c, ctx := tierAgent(t, h, "codex", acptest.EnvCodexOptions+"=gpt-6.3-astra,high,fast", acptest.EnvLoadSession+"=1")
	sess, err := c.LoadSession(ctx, "old", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkNoTier(t, sess.ConfigOptions)
	prompt(t, c, acptest.PromptConfig)
	if got := h.text(); got != "gpt-6.3-astra,high,off" {
		t.Fatalf("agent runs on %q", got)
	}
}

func TestSessionThatKeepsFastTierFails(t *testing.T) {
	c, ctx := tierAgent(t, &handler{}, "codex", acptest.EnvCodexOptions+"=gpt-6.3-astra,high,fast", acptest.EnvStuckOption+"=fast-mode")
	if _, err := c.NewSession(ctx, t.TempDir()); !errors.Is(err, acp.ErrServiceTierLocked) {
		t.Fatalf("err = %v", err)
	}
}

func TestServiceTierRaisedByAgentIsReset(t *testing.T) {
	h := &handler{}
	c, ctx := tierAgent(t, h, "codex", acptest.EnvCodexOptions+"=gpt-6.3-astra,high,off")
	if _, err := c.NewSession(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	prompt(t, c, acptest.PromptRaiseTier)
	for _, u := range h.snapshot() {
		if u.Kind == acp.UpdateConfigOption {
			checkNoTier(t, u.ConfigOptions)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		prompt(t, c, acptest.PromptConfig)
		if strings.HasSuffix(h.text(), "gpt-6.3-astra,high,off") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tier was not reset: %q", h.text())
		}
	}
}
