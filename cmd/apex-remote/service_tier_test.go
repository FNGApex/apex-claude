package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"apex/internal/config"
	"apex/internal/quota"
	"apex/internal/remoteproto"
	"apex/internal/sandbox"
)

func TestMain(m *testing.M) {
	if os.Getenv("APEX_REMOTE_TEST_HELPER") == "1" {
		runFakeACPHelper()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runFakeACPHelper() {
	out := map[string]any{
		"codex_config":     os.Getenv(envCodexConfig),
		"claude_disable":   os.Getenv(envClaudeDisableFast),
		"claude_bedrock":   os.Getenv(envClaudeBedrockTier),
		"custom_keep":      os.Getenv("CUSTOM_KEEP"),
		"args":             os.Args[1:],
		"all_codex_config": countEnvKey(os.Environ(), envCodexConfig),
	}
	b, _ := json.Marshal(out)
	_, _ = fmt.Fprintf(os.Stdout, "%s\n", b)
	// Keep stdin open briefly until closed by stop() or EOF.
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", sc.Text())
	}
}

func countEnvKey(env []string, key string) int {
	n := 0
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); ok && envKeyEqual(k, key) {
			n++
		}
	}
	return n
}

func parseCodexConfigEnv(t *testing.T, env []string) map[string]any {
	t.Helper()
	var found []string
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && envKeyEqual(k, envCodexConfig) {
			found = append(found, v)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 CODEX_CONFIG entry, got %d: %q", len(found), found)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(found[0]), &cfg); err != nil {
		t.Fatalf("unmarshal CODEX_CONFIG=%q: %v", found[0], err)
	}
	return cfg
}

func TestResolveServiceTierHarness(t *testing.T) {
	cases := []struct {
		harness string
		binary  string
		want    string
	}{
		{"codex", "codex-acp", quota.HarnessCodex},
		{"codex-acp", "codex-acp", quota.HarnessCodex},
		{"CODEX-ACP.EXE", "CODEX-ACP.EXE", quota.HarnessCodex},
		{"codex-acp.cmd", "codex-acp.cmd", quota.HarnessCodex},
		{"CODEX-ACP.BAT", "CODEX-ACP.BAT", quota.HarnessCodex},
		{"codex-acp.ps1", "codex-acp.ps1", quota.HarnessCodex},
		{"codex-acp.sh", "codex-acp.sh", quota.HarnessCodex},
		{"codex.cmd", "codex.cmd", quota.HarnessCodex},
		{"other", "/usr/local/bin/codex-acp", quota.HarnessCodex},
		{"other", "/usr/local/bin/codex-acp.sh", quota.HarnessCodex},
		{"other", `C:\bin\codex-acp.exe`, quota.HarnessCodex},
		{"other", `C:\bin\codex-acp.cmd`, quota.HarnessCodex},
		{"claude", "claude-agent-acp", quota.HarnessClaude},
		{"claude-agent-acp", "claude-agent-acp", quota.HarnessClaude},
		{"claude-code-acp", "claude-code-acp", quota.HarnessClaude},
		{"CLAUDE-AGENT-ACP.EXE", "CLAUDE-AGENT-ACP.EXE", quota.HarnessClaude},
		{"claude-agent-acp.bat", "claude-agent-acp.bat", quota.HarnessClaude},
		{"claude-agent-acp.cmd", "claude-agent-acp.cmd", quota.HarnessClaude},
		{"claude-code-acp.ps1", "claude-code-acp.ps1", quota.HarnessClaude},
		{"claude-code-acp.sh", "claude-code-acp.sh", quota.HarnessClaude},
		{"claude.sh", "claude.sh", quota.HarnessClaude},
		{"claude-code", "custom-bin", quota.HarnessClaude},
		{"other", "/opt/bin/claude-code-acp", quota.HarnessClaude},
		{"other", "/opt/bin/claude-agent-acp.sh", quota.HarnessClaude},
		{"other", `C:\tools\claude-agent-acp.exe`, quota.HarnessClaude},
		{"other", `C:\tools\claude-agent-acp.bat`, quota.HarnessClaude},
		{"agy", "agy", ""},
		{"grok", "grok", ""},
		{"vibe", "vibe-acp", ""},
		{"mock-agent", "mock-agent", ""},
		{"custom-wrapper.cmd", "custom-wrapper.cmd", ""},
		{"mock-agent.sh", "mock-agent.sh", ""},
	}
	for _, tc := range cases {
		if got := resolveServiceTierHarness(tc.harness, tc.binary); got != tc.want {
			t.Errorf("resolveServiceTierHarness(%q, %q) = %q, want %q", tc.harness, tc.binary, got, tc.want)
		}
	}

	// Verify PATH LookPath suffix and symlink target resolution even when raw harness is an alias name.
	lookPathCases := []struct {
		alias    string
		resolved string
		target   string
		want     string
	}{
		{"my-codex-alias", filepath.Join("bin", "codex-acp.cmd"), "", quota.HarnessCodex},
		{"my-claude-alias", filepath.Join("bin", "claude-agent-acp.bat"), "", quota.HarnessClaude},
		{"opaque-codex-link", filepath.Join("bin", "my-agent"), filepath.Join("opt", "codex-acp.sh"), quota.HarnessCodex},
		{"opaque-claude-link", filepath.Join("bin", "my-agent.cmd"), filepath.Join("opt", "claude-code-acp.bat"), quota.HarnessClaude},
		{"my-other-alias", filepath.Join("bin", "mock-agent.sh"), filepath.Join("opt", "mock-agent.sh"), ""},
	}
	for _, tc := range lookPathCases {
		got := resolveServiceTierHarnessWith(
			tc.alias,
			tc.alias,
			func(name string) (string, error) {
				if name == tc.alias {
					return tc.resolved, nil
				}
				return "", errors.New("not found")
			},
			func(path string) (string, error) {
				if path == tc.resolved && tc.target != "" {
					return tc.target, nil
				}
				return "", errors.New("not a symlink")
			},
		)
		if got != tc.want {
			t.Errorf("resolveServiceTierHarnessWith(%q) via %q -> %q = %q, want %q", tc.alias, tc.resolved, tc.target, got, tc.want)
		}
	}

	t.Run("PATH symlink alias", func(t *testing.T) {
		dir := t.TempDir()
		codexTarget := filepath.Join(dir, "codex-acp.cmd")
		claudeTarget := filepath.Join(dir, "claude-agent-acp.bat")
		if runtime.GOOS != "windows" {
			codexTarget = filepath.Join(dir, "codex-acp")
			claudeTarget = filepath.Join(dir, "claude-agent-acp")
		}
		for _, p := range []string{codexTarget, claudeTarget} {
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		codexAliasName := "alias-codex"
		claudeAliasName := "alias-claude"
		if runtime.GOOS == "windows" {
			codexAliasName += ".cmd"
			claudeAliasName += ".bat"
		}
		codexAlias := filepath.Join(dir, codexAliasName)
		claudeAlias := filepath.Join(dir, claudeAliasName)
		if err := os.Symlink(codexTarget, codexAlias); err != nil {
			t.Logf("skipping symlink alias subtest: os.Symlink(%q, %q) refused by OS: %v", codexTarget, codexAlias, err)
			t.Skip("OS refused symlink creation without privilege")
		}
		if err := os.Symlink(claudeTarget, claudeAlias); err != nil {
			t.Logf("skipping symlink alias subtest: os.Symlink(%q, %q) refused by OS: %v", claudeTarget, claudeAlias, err)
			t.Skip("OS refused symlink creation without privilege")
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		if got := resolveServiceTierHarness(codexAliasName, codexAliasName); got != quota.HarnessCodex {
			t.Errorf("symlink alias %q resolved to %q, want %q", codexAliasName, got, quota.HarnessCodex)
		}
		if got := resolveServiceTierHarness(claudeAliasName, claudeAliasName); got != quota.HarnessClaude {
			t.Errorf("symlink alias %q resolved to %q, want %q", claudeAliasName, got, quota.HarnessClaude)
		}
		if got := resolveServiceTierHarness("alias-codex", "alias-codex"); got != quota.HarnessCodex {
			t.Errorf("LookPath symlink alias %q resolved to %q, want %q", "alias-codex", got, quota.HarnessCodex)
		}
		if got := resolveServiceTierHarness("alias-claude", "alias-claude"); got != quota.HarnessClaude {
			t.Errorf("LookPath symlink alias %q resolved to %q, want %q", "alias-claude", got, quota.HarnessClaude)
		}
	})
}

func TestLockServiceTierEnv(t *testing.T) {
	for _, prior := range []string{
		"",
		"not json",
		"null",
		`{"service_tier":"fast","features":{"fast_mode":true,"ultrafast_mode":true,"x":true},"features.fast_mode":true,"features.ultrafast_mode":true,"model":"m"}`,
		`{"service_tier":"priority","features":"not-a-map","model":"m"}`,
	} {
		env := []string{"A=1"}
		if prior != "" {
			env = append(env, "CODEX_CONFIG={}", "CODEX_CONFIG="+prior)
		}
		locked := lockServiceTierEnv("codex", env)
		cfg := parseCodexConfigEnv(t, locked)
		features, ok := cfg["features"].(map[string]any)
		if !ok || features["fast_mode"] != false || features["ultrafast_mode"] != false {
			t.Errorf("%q: features = %v", prior, cfg["features"])
		}
		for _, k := range []string{"service_tier", "features.fast_mode", "features.ultrafast_mode"} {
			if _, exists := cfg[k]; exists {
				t.Errorf("%q: %s survived: %v", prior, k, cfg)
			}
		}
		if strings.Contains(prior, `"model":"m"`) && cfg["model"] != "m" {
			t.Errorf("%q: model lost: %v", prior, cfg)
		}
		if strings.Contains(prior, `"x":true`) && features["x"] != true {
			t.Errorf("%q: features.x lost: %v", prior, features)
		}
		if getEnv(locked, "A") != "1" {
			t.Errorf("%q: unrelated env lost: %v", prior, locked)
		}
	}

	gotClaude := lockServiceTierEnv("claude", []string{
		"CLAUDE_CODE_DISABLE_FAST_MODE=0",
		"ANTHROPIC_BEDROCK_SERVICE_TIER=priority",
		"A=1",
	})
	if strings.Join(gotClaude, " ") != "A=1 ANTHROPIC_BEDROCK_SERVICE_TIER=default CLAUDE_CODE_DISABLE_FAST_MODE=1" {
		t.Errorf("claude env = %v", gotClaude)
	}

	// Alias harnesses also lock.
	if cfg := parseCodexConfigEnv(t, lockServiceTierEnv("codex-acp", []string{`CODEX_CONFIG={"service_tier":"fast"}`})); cfg["service_tier"] != nil {
		t.Errorf("codex-acp did not lock: %v", cfg)
	}
	if got := lockServiceTierEnv("claude-agent-acp", []string{"CLAUDE_CODE_DISABLE_FAST_MODE=0"}); getEnv(got, envClaudeDisableFast) != "1" {
		t.Errorf("claude-agent-acp did not lock: %v", got)
	}

	// Non-codex/claude harness is untouched.
	if got := lockServiceTierEnv("agy", []string{"A=1"}); len(got) != 1 || got[0] != "A=1" {
		t.Errorf("agy env = %v", got)
	}

	// Windows case-insensitive replacement check.
	if runtime.GOOS == "windows" {
		locked := lockServiceTierEnv("claude", []string{
			"claude_code_disable_fast_mode=0",
			"anthropic_bedrock_service_tier=priority",
			"KEEP=yes",
		})
		if countEnvKey(locked, envClaudeDisableFast) != 1 || countEnvKey(locked, envClaudeBedrockTier) != 1 {
			t.Errorf("expected single canonical claude keys on Windows, got %v", locked)
		}
		cfg := parseCodexConfigEnv(t, lockServiceTierEnv("codex", []string{
			`codex_config={"service_tier":"fast","model":"win-model"}`,
		}))
		if cfg["model"] != "win-model" || cfg["service_tier"] != nil {
			t.Errorf("case-insensitive CODEX_CONFIG merge failed on Windows: %v", cfg)
		}
	}
}

func TestLockServiceTierExtraEnv(t *testing.T) {
	base := []string{
		"UNRELATED_AMBIENT=should-not-copy",
		`CODEX_CONFIG={"service_tier":"fast","model":"ambient-model"}`,
	}
	// Caller does not override CODEX_CONFIG -> ambient model preserved, tier locked, unrelated ambient not copied.
	extra := lockServiceTierExtraEnv("codex", base, []string{"CALLER=1"})
	if getEnv(extra, "UNRELATED_AMBIENT") != "" {
		t.Fatalf("unrelated ambient leaked into ExtraEnv: %v", extra)
	}
	cfg := parseCodexConfigEnv(t, extra)
	if cfg["model"] != "ambient-model" || cfg["service_tier"] != nil {
		t.Fatalf("unexpected locked ExtraEnv config: %v", cfg)
	}

	// Caller overrides CODEX_CONFIG -> caller wins before locking.
	extra2 := lockServiceTierExtraEnv("codex", base, []string{`CODEX_CONFIG={"model":"caller-model","service_tier":"priority"}`})
	cfg2 := parseCodexConfigEnv(t, extra2)
	if cfg2["model"] != "caller-model" || cfg2["service_tier"] != nil {
		t.Fatalf("caller override did not win before lock: %v", cfg2)
	}
}

func TestValidateServiceTierArgs(t *testing.T) {
	rejectCases := []struct {
		harness string
		args    []string
	}{
		{"codex", []string{"-c", "service_tier=fast"}},
		{"codex", []string{"-c", `service_tier="priority"`}},
		{"codex", []string{"-c", "service_tier='ultrafast'"}},
		{"codex", []string{"-c=service_tier=fast"}},
		{"codex", []string{"-cservice_tier=priority"}},
		{"codex", []string{"--config", "service_tier=fast"}},
		{"codex", []string{"--config=service_tier=ultrafast"}},
		{"codex", []string{"-c", "features.fast_mode=true"}},
		{"codex", []string{"-c", `features.fast_mode="1"`}},
		{"codex", []string{"-c", "features.ultrafast_mode=true"}},
		{"codex", []string{"-c", `features={"fast_mode":true}`}},
		{"codex", []string{"-c", `features={"fast_mode":true} # json comment`}},
		{"codex", []string{"-c", `features = { ultrafast_mode = true }`}},
		{"codex", []string{"-c", `features = { fast_mode = true } # enable`}},
		{"codex", []string{"-c", `features = { note = "keep #1", ultrafast_mode = true } # comment`}},
		{"codex", []string{"-c", `features = { "fast_mode" = true } # quoted key`}},
		{"codex", []string{"-c", `features = { nested = { a = 1, b = 2 }, fast_mode = true } # nested`}},
		{"codex", []string{"-c", `service_tier = "fast" # speed up`}},
		{"codex", []string{"-c", `{"features.fast_mode":true}`}},
		{"codex", []string{"-c", `{"features.ultrafast_mode":true}`}},
		{"codex", []string{"-c", `{"env.ANTHROPIC_BEDROCK_SERVICE_TIER":"priority"}`}},
		{"codex", []string{"--enable", "fast_mode"}},
		{"codex", []string{"--enable", "ultrafast_mode"}},
		{"codex", []string{"--enable=fast_mode"}},
		{"codex", []string{"--enable", "other,ultrafast-mode"}},
		{"codex", []string{"--service-tier", "fast"}},
		{"codex", []string{"--service_tier=priority"}},
		{"codex", []string{"--service-tier"}},
		{"codex", []string{"--speed", "fast"}},
		{"codex", []string{"--fast"}},
		{"codex", []string{"--fast=true"}},
		{"codex", []string{"--fast", "true"}},
		{"codex-acp", []string{"-c", "service_tier=priority"}},
		{"codex-acp.cmd", []string{"-c", "service_tier=fast"}},
		{"claude", []string{"--service-tier", "fast"}},
		{"claude", []string{"--service_tier=priority"}},
		{"claude", []string{"--fast"}},
		{"claude", []string{"--fast-mode"}},
		{"claude", []string{"--fast-mode=true"}},
		{"claude", []string{"--ultrafast"}},
		{"claude", []string{"--settings", `{"service_tier":"fast"}`}},
		{"claude", []string{"--settings=" + `{"fastMode":true}`}},
		{"claude", []string{"--settings", `{"features":{"ultrafast_mode":true}}`}},
		{"claude", []string{"--settings", `{"features.fast_mode":true}`}},
		{"claude", []string{"--settings", `{"features.ultrafast_mode":true}`}},
		{"claude", []string{"--settings", `{"features.fastMode":true}`}},
		{"claude", []string{"--settings", `{"env":{"ANTHROPIC_BEDROCK_SERVICE_TIER":"priority"}}`}},
		{"claude", []string{"--settings", `{"env.ANTHROPIC_BEDROCK_SERVICE_TIER":"priority"}`}},
		{"claude", []string{"--settings", `{"env":{"CLAUDE_CODE_DISABLE_FAST_MODE":"0"}}`}},
		{"claude", []string{"--settings", `{"env.CLAUDE_CODE_DISABLE_FAST_MODE":"0"}`}},
		{"claude-agent-acp", []string{"--fast"}},
		{"claude-agent-acp.bat", []string{"--fast"}},
		{"claude-code-acp", []string{"--service-tier=priority"}},
	}
	for _, tc := range rejectCases {
		err := validateServiceTierArgs(tc.harness, tc.args)
		var rpcErr *remoteproto.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != remoteproto.CodeForbidden {
			t.Errorf("validateServiceTierArgs(%q, %q): want CodeForbidden, got %v", tc.harness, tc.args, err)
		}
	}

	allowCases := []struct {
		harness string
		args    []string
	}{
		{"codex", []string{"-c", "service_tier=default"}},
		{"codex", []string{"-c", `service_tier="standard"`}},
		{"codex", []string{"-c", `service_tier = "default" # keep default`}},
		{"codex", []string{"-c", "service_tier=normal"}},
		{"codex", []string{"-c", "service_tier=off"}},
		{"codex", []string{"-c", `service_tier=""`}},
		{"codex", []string{"-c", "features.fast_mode=false"}},
		{"codex", []string{"-c", "features.ultrafast_mode=0"}},
		{"codex", []string{"-c", `features = { fast_mode = false } # disable`}},
		{"codex", []string{"-c", `{"features.fast_mode":false,"features.ultrafast_mode":0}`}},
		{"codex", []string{"-c", "mcp_servers.fast=true"}},
		{"codex", []string{"-c", "mcpServers.fast=true"}},
		{"codex", []string{"-c", `{"mcpServers":{"fast":{"command":"x"}}}`}},
		{"codex", []string{"-c", `{"mcp_servers":{"fast":true}}`}},
		{"codex", []string{"-c", `{"mcpServers":{"speed":"fast"}}`}},
		{"codex", []string{"-c", "model=gpt-6.3-astra"}},
		{"codex", []string{"-c", "model_reasoning_effort=xhigh"}},
		{"codex", []string{"--enable", "some_other_feature"}},
		{"codex", []string{"--fast=false"}},
		{"codex", []string{"--fast", "false"}},
		{"codex", []string{"--", "-c", "service_tier=fast"}},
		{"claude", []string{"-c"}}, // --continue on Claude CLI
		{"claude", []string{"--service-tier", "standard"}},
		{"claude", []string{"--settings", `{"fastMode":false,"service_tier":"default","model":"sonnet"}`}},
		{"claude", []string{"--settings", `{"features.fast_mode":false,"features.ultrafast_mode":0}`}},
		{"claude", []string{"--settings", `{"mcpServers":{"fast":{"command":"x"}}}`}},
		{"claude", []string{"--settings", `{"mcpServers.fast":true}`}},
		{"claude", []string{"--settings", `{"env":{"ANTHROPIC_BEDROCK_SERVICE_TIER":"default","CLAUDE_CODE_DISABLE_FAST_MODE":"1"}}`}},
		{"claude", []string{"--settings", "/path/to/settings.json"}},
		{"claude", []string{"--", "--fast"}},
		{"agy", []string{"--fast", "--service-tier", "priority"}},
	}
	for _, tc := range allowCases {
		if err := validateServiceTierArgs(tc.harness, tc.args); err != nil {
			t.Errorf("validateServiceTierArgs(%q, %q): unexpected error %v", tc.harness, tc.args, err)
		}
	}
}

func installFakeHarnessBinary(t *testing.T, dir, name string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		target := filepath.Join(dir, name+".exe")
		data, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, data, 0o700); err != nil {
			t.Fatal(err)
		}
		return
	}
	target := filepath.Join(dir, name)
	script := fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", exe)
	if err := os.WriteFile(target, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

type fakeACPOutput struct {
	CodexConfig    string   `json:"codex_config"`
	ClaudeDisable  string   `json:"claude_disable"`
	ClaudeBedrock  string   `json:"claude_bedrock"`
	CustomKeep     string   `json:"custom_keep"`
	Args           []string `json:"args"`
	AllCodexConfig int      `json:"all_codex_config"`
}

func runBridgeStartCapture(t *testing.T, harness string, args, env []string, scrubEnv bool) (fakeACPOutput, error) {
	t.Helper()
	root := makeTestRoot(t)
	msgCh := make(chan remoteproto.ACPMessageNotification, 4)
	bridge := newACPBridge(func(method string, params any) error {
		if method == remoteproto.MethodACPMsg {
			if n, ok := params.(remoteproto.ACPMessageNotification); ok {
				msgCh <- n
			}
		}
		return nil
	})
	t.Cleanup(bridge.stopAll)

	policy := sandbox.Policy{
		WorkspaceRoot: root,
		Mode:          config.SandboxOff,
		ScrubEnv:      scrubEnv,
	}
	startEnv := append([]string{"APEX_REMOTE_TEST_HELPER=1"}, env...)
	_, err := bridge.start(root, policy, remoteproto.ACPStartParams{
		SessionID: "sess-tier",
		Harness:   harness,
		Args:      args,
		Env:       startEnv,
	})
	if err != nil {
		return fakeACPOutput{}, err
	}

	select {
	case msg := <-msgCh:
		var out fakeACPOutput
		if uErr := json.Unmarshal(msg.Payload, &out); uErr != nil {
			t.Fatalf("unmarshal helper payload %q: %v", string(msg.Payload), uErr)
		}
		return out, nil
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fake ACP helper output")
		return fakeACPOutput{}, nil
	}
}

func TestACPBridgeStartEnforcesServiceTier(t *testing.T) {
	binDir := t.TempDir()
	for _, bin := range []string{"codex-acp", "claude-agent-acp", "claude-code-acp"} {
		installFakeHarnessBinary(t, binDir, bin)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	t.Run("codex caller env locked", func(t *testing.T) {
		out, err := runBridgeStartCapture(t, "codex", []string{"-c", "model=gpt-6.3-astra"}, []string{
			`CODEX_CONFIG={"service_tier":"fast","features":{"fast_mode":true,"keep":true},"model":"m"}`,
			"CUSTOM_KEEP=ok",
		}, true)
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		if out.CustomKeep != "ok" || out.AllCodexConfig != 1 {
			t.Fatalf("unexpected output: %+v", out)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(out.CodexConfig), &cfg); err != nil {
			t.Fatalf("bad codex config %q: %v", out.CodexConfig, err)
		}
		feats, _ := cfg["features"].(map[string]any)
		if cfg["service_tier"] != nil || cfg["model"] != "m" || feats["fast_mode"] != false || feats["ultrafast_mode"] != false || feats["keep"] != true {
			t.Fatalf("codex config not properly locked: %v", cfg)
		}
	})

	t.Run("codex ambient env locked when unscrubbed", func(t *testing.T) {
		t.Setenv(envCodexConfig, `{"service_tier":"priority","features":{"ultrafast_mode":true},"model":"ambient"}`)
		out, err := runBridgeStartCapture(t, "codex", nil, nil, false)
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(out.CodexConfig), &cfg); err != nil {
			t.Fatalf("bad codex config %q: %v", out.CodexConfig, err)
		}
		feats, _ := cfg["features"].(map[string]any)
		if cfg["service_tier"] != nil || cfg["model"] != "ambient" || feats["fast_mode"] != false || feats["ultrafast_mode"] != false {
			t.Fatalf("ambient codex config not properly locked: %v", cfg)
		}
	})

	t.Run("codex alias harness locked", func(t *testing.T) {
		t.Setenv(envCodexConfig, `{"service_tier":"fast"}`)
		out, err := runBridgeStartCapture(t, "codex-acp", nil, []string{
			`CODEX_CONFIG={"service_tier":"priority"}`,
		}, true)
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(out.CodexConfig), &cfg); err != nil {
			t.Fatalf("bad codex config %q: %v", out.CodexConfig, err)
		}
		feats, _ := cfg["features"].(map[string]any)
		if cfg["service_tier"] != nil || feats["fast_mode"] != false || feats["ultrafast_mode"] != false {
			t.Fatalf("codex-acp alias not locked: %v", cfg)
		}
	})

	t.Run("claude caller and ambient env locked", func(t *testing.T) {
		t.Setenv(envClaudeDisableFast, "0")
		t.Setenv(envClaudeBedrockTier, "priority")
		out, err := runBridgeStartCapture(t, "claude", nil, []string{
			"CLAUDE_CODE_DISABLE_FAST_MODE=0",
			"ANTHROPIC_BEDROCK_SERVICE_TIER=priority",
		}, false)
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		if out.ClaudeDisable != "1" || out.ClaudeBedrock != "default" {
			t.Fatalf("claude env not locked: %+v", out)
		}
	})

	t.Run("claude alias harness locked", func(t *testing.T) {
		t.Setenv(envClaudeDisableFast, "0")
		t.Setenv(envClaudeBedrockTier, "priority")
		out, err := runBridgeStartCapture(t, "claude-agent-acp", nil, nil, false)
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		if out.ClaudeDisable != "1" || out.ClaudeBedrock != "default" {
			t.Fatalf("claude-agent-acp alias not locked: %+v", out)
		}
	})

	t.Run("args requesting fast or priority rejected before spawn", func(t *testing.T) {
		cases := []struct {
			harness string
			args    []string
		}{
			{"codex", []string{"-c", "service_tier=fast"}},
			{"codex-acp", []string{"-c", `service_tier="priority"`}},
			{"codex-acp.cmd", []string{"-c", "service_tier=fast"}},
			{"codex", []string{"--enable", "fast_mode"}},
			{"claude", []string{"--service-tier", "priority"}},
			{"claude-agent-acp", []string{"--fast"}},
			{"claude-agent-acp.bat", []string{"--fast"}},
		}
		for _, tc := range cases {
			root := makeTestRoot(t)
			bridge := newACPBridge(nil)
			_, err := bridge.start(root, sandbox.Policy{WorkspaceRoot: root, Mode: config.SandboxOff}, remoteproto.ACPStartParams{
				SessionID: "reject-me",
				Harness:   tc.harness,
				Args:      tc.args,
			})
			var rpcErr *remoteproto.RPCError
			if !errors.As(err, &rpcErr) || rpcErr.Code != remoteproto.CodeForbidden {
				t.Errorf("%s %v: want CodeForbidden, got %v", tc.harness, tc.args, err)
			}
			bridge.mu.Lock()
			_, leaked := bridge.sessions["reject-me"]
			bridge.mu.Unlock()
			if leaked {
				t.Errorf("%s %v: session reservation leaked", tc.harness, tc.args)
			}
		}
	})

	t.Run("symlink alias rejected before spawn", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "codex-acp.cmd")
		aliasName := "stealth-codex.cmd"
		if runtime.GOOS != "windows" {
			target = filepath.Join(dir, "codex-acp")
			aliasName = "stealth-codex"
		}
		if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		aliasPath := filepath.Join(dir, aliasName)
		if err := os.Symlink(target, aliasPath); err != nil {
			t.Logf("skipping bridge symlink alias subtest: os.Symlink(%q, %q) refused by OS: %v", target, aliasPath, err)
			t.Skip("OS refused symlink creation without privilege")
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		root := makeTestRoot(t)
		bridge := newACPBridge(nil)
		_, err := bridge.start(root, sandbox.Policy{WorkspaceRoot: root, Mode: config.SandboxOff}, remoteproto.ACPStartParams{
			SessionID: "reject-symlink",
			Harness:   aliasName,
			Args:      []string{"-c", `features = { fast_mode = true } # enable`},
		})
		var rpcErr *remoteproto.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != remoteproto.CodeForbidden {
			t.Fatalf("symlink alias %q: want CodeForbidden, got %v", aliasName, err)
		}
	})
}

func extractBwrapSetenv(args []string) map[string]string {
	out := make(map[string]string)
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--setenv" {
			out[args[i+1]] = args[i+2]
			i += 2
		}
	}
	return out
}

func TestSandboxBubblewrapSetsLockedServiceTierEnv(t *testing.T) {
	fakeLookPath := func(name string) (string, error) {
		if name == "bwrap" {
			return "/usr/bin/bwrap", nil
		}
		return "", errors.New("not found")
	}
	baseEnv := []string{
		"PATH=/usr/bin",
		"UNRELATED_AMBIENT=should-not-leak",
		`CODEX_CONFIG={"service_tier":"fast","model":"ambient-model","features":{"fast_mode":true}}`,
		"CLAUDE_CODE_DISABLE_FAST_MODE=0",
		"ANTHROPIC_BEDROCK_SERVICE_TIER=priority",
	}

	t.Run("codex scrubbed without allowlist locks caller config", func(t *testing.T) {
		root := t.TempDir()
		policy := sandbox.Policy{
			WorkspaceRoot: root,
			Mode:          config.SandboxWorkspace,
			ScrubEnv:      true,
			ExtraEnv:      lockServiceTierExtraEnv("codex", nil, []string{`CODEX_CONFIG={"service_tier":"priority","model":"caller-model"}`}),
		}
		prep, err := sandbox.PrepareFor("linux", fakeLookPath, baseEnv, policy, "codex-acp", nil)
		if err != nil {
			t.Fatalf("PrepareFor(linux): %v", err)
		}
		t.Cleanup(prep.Cleanup)
		setenvs := extractBwrapSetenv(prep.Args)
		if _, leaked := setenvs["UNRELATED_AMBIENT"]; leaked {
			t.Fatalf("UNRELATED_AMBIENT leaked into bwrap --setenv: %v", setenvs)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(setenvs[envCodexConfig]), &cfg); err != nil {
			t.Fatalf("bad bwrap CODEX_CONFIG %q: %v", setenvs[envCodexConfig], err)
		}
		feats, _ := cfg["features"].(map[string]any)
		if cfg["model"] != "caller-model" || cfg["service_tier"] != nil || feats["fast_mode"] != false || feats["ultrafast_mode"] != false {
			t.Fatalf("unexpected bwrap CODEX_CONFIG: %v", cfg)
		}
	})

	t.Run("codex scrubbed with CODEX_CONFIG allowlisted preserves ambient model and locks tier", func(t *testing.T) {
		root := t.TempDir()
		policy := sandbox.Policy{
			WorkspaceRoot: root,
			Mode:          config.SandboxWorkspace,
			ScrubEnv:      true,
			EnvAllowlist:  []string{envCodexConfig},
		}
		var visibleBase []string
		if !policy.ScrubEnv || envListContainsKey(policy.EnvAllowlist, envCodexConfig) {
			visibleBase = baseEnv
		}
		policy.ExtraEnv = lockServiceTierExtraEnv("codex", visibleBase, nil)
		prep, err := sandbox.PrepareFor("linux", fakeLookPath, baseEnv, policy, "codex-acp", nil)
		if err != nil {
			t.Fatalf("PrepareFor(linux): %v", err)
		}
		t.Cleanup(prep.Cleanup)
		setenvs := extractBwrapSetenv(prep.Args)
		if _, leaked := setenvs["UNRELATED_AMBIENT"]; leaked {
			t.Fatalf("UNRELATED_AMBIENT leaked into bwrap --setenv: %v", setenvs)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(setenvs[envCodexConfig]), &cfg); err != nil {
			t.Fatalf("bad bwrap CODEX_CONFIG %q: %v", setenvs[envCodexConfig], err)
		}
		feats, _ := cfg["features"].(map[string]any)
		if cfg["model"] != "ambient-model" || cfg["service_tier"] != nil || feats["fast_mode"] != false || feats["ultrafast_mode"] != false {
			t.Fatalf("unexpected bwrap CODEX_CONFIG: %v", cfg)
		}
	})

	t.Run("claude scrubbed sets locked --setenv entries", func(t *testing.T) {
		root := t.TempDir()
		policy := sandbox.Policy{
			WorkspaceRoot: root,
			Mode:          config.SandboxWorkspace,
			ScrubEnv:      true,
			ExtraEnv:      lockServiceTierExtraEnv("claude", nil, []string{"CLAUDE_CODE_DISABLE_FAST_MODE=0", "ANTHROPIC_BEDROCK_SERVICE_TIER=priority"}),
		}
		prep, err := sandbox.PrepareFor("linux", fakeLookPath, baseEnv, policy, "claude-agent-acp", nil)
		if err != nil {
			t.Fatalf("PrepareFor(linux): %v", err)
		}
		t.Cleanup(prep.Cleanup)
		setenvs := extractBwrapSetenv(prep.Args)
		if setenvs[envClaudeBedrockTier] != "default" || setenvs[envClaudeDisableFast] != "1" {
			t.Fatalf("unexpected claude bwrap --setenv: %v", setenvs)
		}
		if _, leaked := setenvs["UNRELATED_AMBIENT"]; leaked {
			t.Fatalf("UNRELATED_AMBIENT leaked into bwrap --setenv: %v", setenvs)
		}
	})
}
