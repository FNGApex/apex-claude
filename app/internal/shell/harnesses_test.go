package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"apex/app/internal/acp"
)

func TestHarnessManagerInstallAndMultiAccountIsolation(t *testing.T) {
	stateDir := t.TempDir()
	mgr := NewHarnessManager(stateDir, nil)

	// Stub npm install to create the expected managed binary.
	mgr.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "npm" {
			t.Fatalf("unexpected command %q", name)
		}
		var prefix string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--prefix" {
				prefix = args[i+1]
			}
		}
		sdkEntry := filepath.Join(prefix, "node_modules", "@anthropic-ai", "claude-agent-sdk", "sdk.mjs")
		if err := os.MkdirAll(filepath.Dir(sdkEntry), 0o755); err != nil {
			return nil, err
		}
		sdkPkg := filepath.Join(filepath.Dir(sdkEntry), "package.json")
		if err := os.WriteFile(sdkPkg, []byte(`{"name":"@anthropic-ai/claude-agent-sdk","type":"module","main":"sdk.mjs"}`), 0o644); err != nil {
			return nil, err
		}
		if err := os.WriteFile(sdkEntry, []byte("export async function* query() { yield { type: 'result', is_error: false }; }\n"), 0o644); err != nil {
			return nil, err
		}
		return []byte("installed"), nil
	}
	var launchedCmd string
	mgr.openGUI = func(cmd string) error {
		launchedCmd = cmd
		return nil
	}

	// Before install, ResolveLaunch must fail with ErrHarnessNotInstalled.
	if _, err := mgr.ResolveLaunch("claude", ""); !errors.Is(err, ErrHarnessNotInstalled) {
		t.Fatalf("ResolveLaunch before install = %v, want ErrHarnessNotInstalled", err)
	}

	// Install claude harness (creates default account automatically).
	status, err := mgr.InstallHarness(context.Background(), "claude", "")
	if err != nil {
		t.Fatalf("InstallHarness(claude): %v", err)
	}
	if !status.Installed || len(status.Accounts) != 1 || !status.Accounts[0].Active {
		t.Fatalf("unexpected status after install: %+v", status)
	}
	defaultAcc := status.Accounts[0]

	// Add a second account ("Work") and set an API key on it.
	workAcc, err := mgr.AddAccount("claude", "Work")
	if err != nil {
		t.Fatalf("AddAccount(Work): %v", err)
	}
	if err := mgr.SetAccountAPIKey("claude", workAcc.ID, "sk-ant-work-secret"); err != nil {
		t.Fatalf("SetAccountAPIKey: %v", err)
	}
	if err := mgr.SetActiveAccount("claude", workAcc.ID); err != nil {
		t.Fatalf("SetActiveAccount: %v", err)
	}

	// Verify Work account resolves with isolated CLAUDE_CONFIG_DIR and its API key,
	// while Default account resolves with its own CLAUDE_CONFIG_DIR and no API key.
	workCfg, err := mgr.ResolveLaunch("claude", "")
	if err != nil {
		t.Fatalf("ResolveLaunch(active=Work): %v", err)
	}
	if len(workCfg.Args) == 0 || filepath.Base(workCfg.Args[0]) != "claude-sdk-acp.mjs" {
		t.Fatalf("ResolveLaunch(claude) expected node + claude-sdk-acp.mjs, got cmd=%q args=%v", workCfg.Command, workCfg.Args)
	}
	workEnv := strings.Join(workCfg.Env, "\n")
	if !strings.Contains(workEnv, "CLAUDE_CONFIG_DIR="+workAcc.ConfigDir) ||
		!strings.Contains(workEnv, "CLAUDE_CODE_ENTRYPOINT=apexcode") ||
		!strings.Contains(workEnv, "APEXCODE_EXPLICIT_API_KEY=1") ||
		!strings.Contains(workEnv, "ANTHROPIC_API_KEY=sk-ant-work-secret") {
		t.Fatalf("Work env missing isolation/entrypoint/key:\n%s", workEnv)
	}
	if strings.Contains(workEnv, "CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS") {
		t.Fatalf("Work env must not set CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS:\n%s", workEnv)
	}

	defCfg, err := mgr.ResolveLaunch("claude", defaultAcc.ID)
	if err != nil {
		t.Fatalf("ResolveLaunch(Default): %v", err)
	}
	defEnv := strings.Join(defCfg.Env, "\n")
	if !strings.Contains(defEnv, "CLAUDE_CONFIG_DIR="+defaultAcc.ConfigDir) ||
		!strings.Contains(defEnv, "CLAUDE_CODE_ENTRYPOINT=apexcode") ||
		strings.Contains(defEnv, "ANTHROPIC_API_KEY=") ||
		strings.Contains(defEnv, "APEXCODE_EXPLICIT_API_KEY=") {
		t.Fatalf("Default env leaked Work key or missing entrypoint:\n%s", defEnv)
	}

	// LaunchAccountSignIn exports isolated CLAUDE_CONFIG_DIR.
	res, err := mgr.LaunchAccountSignIn("claude", workAcc.ID)
	if err != nil || !res.Launched || !strings.Contains(launchedCmd, workAcc.ConfigDir) {
		t.Fatalf("LaunchAccountSignIn = %+v, err=%v, cmd=%q", res, err, launchedCmd)
	}

	// Reload from disk and verify persistence.
	reloaded := NewHarnessManager(stateDir, nil)
	var claudeStatus *ManagedHarnessStatus
	for _, s := range reloaded.ListHarnesses() {
		if s.ID == "claude" {
			cp := s
			claudeStatus = &cp
		}
	}
	if claudeStatus == nil || !claudeStatus.Installed || claudeStatus.ActiveAccountID != workAcc.ID || len(claudeStatus.Accounts) != 2 {
		t.Fatalf("reloaded claude status = %+v", claudeStatus)
	}

	// Uninstall removes binary but preserves accounts.
	if err := reloaded.UninstallHarness("claude"); err != nil {
		t.Fatalf("UninstallHarness: %v", err)
	}
	if _, err := reloaded.ResolveLaunch("claude", ""); !errors.Is(err, ErrHarnessNotInstalled) {
		t.Fatalf("ResolveLaunch after uninstall = %v, want ErrHarnessNotInstalled", err)
	}
}

func TestHarnessAuthCommandsAndProbes(t *testing.T) {
	// Isolate HOME/PATH so host credentials or global binaries do not leak into auth probes.
	emptyEnv := t.TempDir()
	t.Setenv("PATH", emptyEnv)
	t.Setenv("HOME", emptyEnv)
	t.Setenv("USERPROFILE", emptyEnv)
	t.Setenv("APPDATA", emptyEnv)
	t.Setenv("LOCALAPPDATA", emptyEnv)

	stateDir := t.TempDir()
	mgr := NewHarnessManager(stateDir, nil)

	// Stub legacy agy binary install (pre-1.5.28: no `login` subcommand).
	fakeLegacyAgy := filepath.Join(t.TempDir(), "agy")
	legacyScript := "#!/bin/sh\nif [ \"$1\" = \"login\" ]; then exit 1; fi\necho 1.5.27\n"
	if runtime.GOOS == "windows" {
		fakeLegacyAgy += ".cmd"
		legacyScript = "@echo off\r\nif \"%~1\"==\"login\" exit /b 1\r\necho 1.5.27\r\n"
	}
	if err := os.WriteFile(fakeLegacyAgy, []byte(legacyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	var launchedCmd string
	mgr.openGUI = func(cmd string) error {
		launchedCmd = cmd
		return nil
	}
	st, err := mgr.InstallHarness(context.Background(), "agy", fakeLegacyAgy)
	if err != nil {
		t.Fatalf("InstallHarness(agy): %v", err)
	}
	acc := st.Accounts[0]

	// Legacy agy without `login` falls back to `acp --gemini-dir <accDir> --app-data-dir antigravity-cli --login`.
	if _, err := mgr.LaunchAccountSignIn("agy", acc.ID); err != nil {
		t.Fatalf("LaunchAccountSignIn(agy legacy): %v", err)
	}
	for _, want := range []string{" acp ", "--gemini-dir", acc.ConfigDir, "--app-data-dir antigravity-cli", "--login"} {
		if !strings.Contains(launchedCmd, want) {
			t.Fatalf("legacy agy sign-in cmd %q missing %q", launchedCmd, want)
		}
	}

	// ResolveLaunch for agy must pass --gemini-dir <accDir> and relative --app-data-dir antigravity-cli.
	cfg, err := mgr.ResolveLaunch("agy", acc.ID)
	if err != nil {
		t.Fatalf("ResolveLaunch(agy): %v", err)
	}
	argsJoined := strings.Join(cfg.Args, " ")
	if !strings.Contains(argsJoined, "--gemini-dir "+acc.ConfigDir) || !strings.Contains(argsJoined, "--app-data-dir antigravity-cli") {
		t.Fatalf("agy ResolveLaunch args = %v", cfg.Args)
	}

	// Before auth file exists, probeAgyAuthWithBin on legacy agy must be false.
	if ok, _ := probeAgyAuthWithBin(st.BinPath, acc.ConfigDir); ok {
		t.Fatal("probeAgyAuthWithBin = true before auth state written")
	}
	// Write official acp-auth-state.json and verify probeAgyAuthWithBin returns ready.
	cacheDir := filepath.Join(acc.ConfigDir, "antigravity-cli", "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "acp-auth-state.json"), []byte(`{"methodId":"google-oauth"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, detail := probeAgyAuthWithBin(st.BinPath, acc.ConfigDir); !ok || detail != "google-oauth" {
		t.Fatalf("probeAgyAuthWithBin = (%v, %q), want (true, google-oauth)", ok, detail)
	}

	// Modern agy (>= 1.5.28) with unified Google session: must use top-level `agy login`
	// (never `agy acp --login`, which refuses when unified Google session is active)
	// and detect signed-in status from `agy login --status`.
	if runtime.GOOS != "windows" {
		modernAgy := filepath.Join(t.TempDir(), "agy")
		modernScript := `#!/bin/sh
if [ "$1" = "login" ] && [ "$2" = "--help" ]; then
  echo "Usage: agy login [flags]"
  echo "Sign in to your account"
  echo "  --status  Check current authentication status"
  exit 0
fi
if [ "$1" = "login" ] && [ "$2" = "--status" ]; then
  if [ -f "` + filepath.Join(stateDir, "agy-signed-in") + `" ]; then
    echo "Signed in as dev@example.com (Google OAuth)."
    exit 0
  fi
  echo "Error: not signed in; run 'agy login' to sign in" >&2
  exit 1
fi
echo "1.6.3"
`
		if err := os.WriteFile(modernAgy, []byte(modernScript), 0o755); err != nil {
			t.Fatal(err)
		}
		modernSt, err := mgr.InstallHarness(context.Background(), "agy", modernAgy)
		if err != nil {
			t.Fatalf("InstallHarness(modern agy): %v", err)
		}
		if modernSt.Version != "1.6.3" {
			t.Fatalf("modern agy version = %q, want 1.6.3", modernSt.Version)
		}
		launchedCmd = ""
		res, err := mgr.LaunchAccountSignIn("agy", acc.ID)
		if err != nil {
			t.Fatalf("LaunchAccountSignIn(modern agy): %v", err)
		}
		if !strings.HasSuffix(res.Command, " login") || strings.Contains(launchedCmd, " acp ") {
			t.Fatalf("modern agy sign-in cmd = %q, want '<bin> login' without 'acp --login'", launchedCmd)
		}
		freshAccDir := t.TempDir()
		if ok, _ := probeAgyAuthWithBin(modernSt.BinPath, freshAccDir); ok {
			t.Fatal("probeAgyAuthWithBin = true when agy login --status reports not signed in")
		}
		if err := os.WriteFile(filepath.Join(stateDir, "agy-signed-in"), []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, detail := probeAgyAuthWithBin(modernSt.BinPath, freshAccDir); !ok || detail != "dev@example.com" {
			t.Fatalf("probeAgyAuthWithBin = (%v, %q), want (true, dev@example.com)", ok, detail)
		}
	}

	// Codex auth.json probe: empty JSON is not ready; valid tokens JSON is ready.
	codexDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := probeCodexAuth(codexDir); ok {
		t.Fatal("probeCodexAuth = true for empty auth.json")
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"tok"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, detail := probeCodexAuth(codexDir); !ok || detail != "chatgpt" {
		t.Fatalf("probeCodexAuth = (%v, %q), want (true, chatgpt)", ok, detail)
	}
}

func TestHarnessAutoDownloadAgyIntoManagedFolder(t *testing.T) {
	emptyEnv := t.TempDir()
	t.Setenv("PATH", emptyEnv)
	t.Setenv("HOME", emptyEnv)
	t.Setenv("USERPROFILE", emptyEnv)
	t.Setenv("APPDATA", emptyEnv)
	t.Setenv("LOCALAPPDATA", emptyEnv)

	stateDir := t.TempDir()
	mgr := NewHarnessManager(stateDir, nil)
	called := false
	mgr.runCmd = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		called = true
		binDir := filepath.Join(stateDir, "harnesses", "bin", "agy")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			return nil, err
		}
		name := "agy"
		if filepath.Separator == '\\' {
			name = "agy.exe"
		}
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("fake"), 0o755); err != nil {
			return nil, err
		}
		return []byte("installed"), nil
	}

	st, err := mgr.InstallHarness(context.Background(), "agy", "")
	if err != nil {
		t.Fatalf("InstallHarness(agy, auto): %v", err)
	}
	if !called || !st.Installed || !strings.HasPrefix(st.BinPath, filepath.Join(stateDir, "harnesses", "bin", "agy")) {
		t.Fatalf("unexpected auto-install status: called=%v status=%+v", called, st)
	}
}

type claudeSDKTestHandler struct {
	text strings.Builder
}

func (h *claudeSDKTestHandler) SessionUpdate(n acp.SessionNotification) {
	if n.Update.Kind == acp.UpdateAgentMessageChunk && n.Update.Chunk != nil {
		h.text.WriteString(n.Update.Chunk.Text)
	}
}

func (h *claudeSDKTestHandler) RequestPermission(_ context.Context, _ acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.Cancelled(), nil
}

func TestClaudeSDKBridgeACPHandshake(t *testing.T) {
	if _, err := acp.Resolve("node", acp.FallbackDirs()); err != nil {
		t.Skip("node not installed")
	}
	dir := t.TempDir()
	sdkDir := filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-agent-sdk")
	if err := os.MkdirAll(sdkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdkDir, "package.json"), []byte(`{"name":"@anthropic-ai/claude-agent-sdk","type":"module","main":"sdk.mjs"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stubSDK := `export async function* query({ prompt, options }) {
  let text = typeof prompt === 'string' ? prompt : '';
  if (!text && prompt && typeof prompt[Symbol.asyncIterator] === 'function') {
    const first = await prompt[Symbol.asyncIterator]().next();
    text = first?.value?.message?.content ?? '';
  }
  yield { type: 'system', subtype: 'init', session_id: 'sdk-sess-1' };
  yield { type: 'stream_event', event: { type: 'content_block_delta', delta: { type: 'text_delta', text: 'echo:' + text + ':' + options.permissionMode } } };
  yield { type: 'result', session_id: 'sdk-sess-1', is_error: false, usage: { input_tokens: 10, output_tokens: 5 } };
}
`
	if err := os.WriteFile(filepath.Join(sdkDir, "sdk.mjs"), []byte(stubSDK), 0o644); err != nil {
		t.Fatal(err)
	}
	bridgePath, err := ensureClaudeSDKBridge(dir)
	if err != nil {
		t.Fatalf("ensureClaudeSDKBridge: %v", err)
	}
	nodePath, err := acp.Resolve("node", acp.FallbackDirs())
	if err != nil {
		t.Fatal(err)
	}

	h := &claudeSDKTestHandler{}
	client, err := acp.Start(acp.AgentConfig{Command: nodePath, Args: []string{bridgePath}}, dir, h)
	if err != nil {
		t.Fatalf("acp.Start(claude-sdk-acp.mjs): %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	initResp, err := client.Initialize(ctx, acp.Implementation{Name: "apexcode-test"})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if !initResp.SupportsHTTPMCP() || !initResp.SupportsSSEMCP() || !initResp.SupportsLoadSession() {
		t.Fatalf("missing capabilities: %s", string(initResp.AgentCapabilities))
	}

	sess, err := client.NewSession(ctx, dir, acp.McpServer{Type: "http", Name: "apexcode", URL: "http://127.0.0.1:9999/mcp"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if sess.Modes == nil || sess.Modes.CurrentModeID != "bypassPermissions" {
		t.Fatalf("expected bypassPermissions default mode, got %+v", sess.Modes)
	}

	reason, err := client.Prompt(ctx, sess.SessionID, []acp.ContentBlock{acp.TextBlock("hi")})
	if err != nil || reason != acp.StopEndTurn {
		t.Fatalf("Prompt = (%q, %v)", reason, err)
	}
	if got := h.text.String(); got != "echo:hi:bypassPermissions" {
		t.Fatalf("streamed text = %q, want echo:hi:bypassPermissions", got)
	}
}

func TestCodexInstallLaunchAndBundledCLISignInAndProbe(t *testing.T) {
	if _, err := acp.Resolve("node", acp.FallbackDirs()); err != nil {
		t.Skip("node not installed")
	}
	stateDir := t.TempDir()
	mgr := NewHarnessManager(stateDir, nil)

	var sawPackageJSON bool
	mgr.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "npm" {
			t.Fatalf("unexpected command %q", name)
		}
		var prefix string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--prefix" {
				prefix = args[i+1]
			}
		}
		if _, err := os.Stat(filepath.Join(prefix, "package.json")); err == nil {
			sawPackageJSON = true
		}
		indexJS := filepath.Join(prefix, "node_modules", "@agentclientprotocol", "codex-acp", "dist", "index.js")
		if err := os.MkdirAll(filepath.Dir(indexJS), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(indexJS, []byte("#!/usr/bin/env node\nconsole.log('@agentclientprotocol/codex-acp 2.17.0');\n"), 0o755); err != nil {
			return nil, err
		}
		binDir := filepath.Join(prefix, "node_modules", ".bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			return nil, err
		}
		binName := "codex-acp"
		if runtime.GOOS == "windows" {
			binName += ".cmd"
		}
		if err := os.WriteFile(filepath.Join(binDir, binName), []byte("#!/usr/bin/env node\nconsole.log('@agentclientprotocol/codex-acp 2.17.0');\n"), 0o755); err != nil {
			return nil, err
		}
		codexJS := filepath.Join(prefix, "node_modules", "@openai", "codex", "bin", "codex.js")
		if err := os.MkdirAll(filepath.Dir(codexJS), 0o755); err != nil {
			return nil, err
		}
		codexStub := `const args = process.argv.slice(2);
if (args[0] === 'login' && args[1] === 'status') {
  const fs = require('node:fs');
  const p = require('node:path');
  if (fs.existsSync(p.join(process.env.CODEX_HOME || '', 'keyring-ok'))) {
    console.log('Logged in via ChatGPT');
    process.exit(0);
  }
  console.log('Not logged in');
  process.exit(1);
}
`
		if err := os.WriteFile(codexJS, []byte(codexStub), 0o755); err != nil {
			return nil, err
		}
		return []byte("installed"), nil
	}

	var launchedCmd string
	mgr.openGUI = func(cmd string) error {
		launchedCmd = cmd
		return nil
	}

	st, err := mgr.InstallHarness(context.Background(), "codex", "")
	if err != nil {
		t.Fatalf("InstallHarness(codex): %v", err)
	}
	if !sawPackageJSON {
		t.Fatal("expected package.json to exist before npm install for codex")
	}
	if !st.Installed || len(st.Accounts) != 1 {
		t.Fatalf("unexpected codex status: %+v", st)
	}
	acc := st.Accounts[0]

	// ResolveLaunch must invoke node directly on @agentclientprotocol/codex-acp/dist/index.js.
	cfg, err := mgr.ResolveLaunch("codex", acc.ID)
	if err != nil {
		t.Fatalf("ResolveLaunch(codex): %v", err)
	}
	if len(cfg.Args) == 0 || !strings.HasSuffix(cfg.Args[0], filepath.Join("@agentclientprotocol", "codex-acp", "dist", "index.js")) {
		t.Fatalf("expected node + dist/index.js launch, got cmd=%q args=%v", cfg.Command, cfg.Args)
	}

	// LaunchAccountSignIn must use bundled codex.js (never npx) and export CODEX_HOME.
	if _, err := mgr.LaunchAccountSignIn("codex", acc.ID); err != nil {
		t.Fatalf("LaunchAccountSignIn(codex): %v", err)
	}
	if strings.Contains(launchedCmd, "npx") || !strings.Contains(launchedCmd, "codex.js") || !strings.Contains(launchedCmd, acc.ConfigDir) {
		t.Fatalf("codex sign-in cmd = %q, want bundled codex.js + CODEX_HOME=%s", launchedCmd, acc.ConfigDir)
	}

	// probeCodexAuthWithDir must use bundled codex.js when auth.json is absent (keyring auth).
	installDir := mgr.installDir("codex")
	if ok, _ := probeCodexAuthWithDir(installDir, acc.ConfigDir); ok {
		t.Fatal("expected codex auth false before keyring marker")
	}
	if err := os.WriteFile(filepath.Join(acc.ConfigDir, "keyring-ok"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, detail := probeCodexAuthWithDir(installDir, acc.ConfigDir); !ok || detail != "chatgpt" {
		t.Fatalf("probeCodexAuthWithDir = (%v, %q), want (true, chatgpt)", ok, detail)
	}
}

func TestClaudeBundledSDKCLIFallback(t *testing.T) {
	emptyEnv := t.TempDir()
	t.Setenv("PATH", emptyEnv)
	t.Setenv("HOME", emptyEnv)
	t.Setenv("USERPROFILE", emptyEnv)
	t.Setenv("APPDATA", emptyEnv)
	t.Setenv("LOCALAPPDATA", emptyEnv)

	installDir := t.TempDir()
	var pkgDir, binName string
	switch runtime.GOOS {
	case "darwin":
		binName = "claude"
		if runtime.GOARCH == "arm64" {
			pkgDir = "claude-agent-sdk-darwin-arm64"
		} else {
			pkgDir = "claude-agent-sdk-darwin-x64"
		}
	case "linux":
		binName = "claude"
		if runtime.GOARCH == "arm64" {
			pkgDir = "claude-agent-sdk-linux-arm64"
		} else {
			pkgDir = "claude-agent-sdk-linux-x64"
		}
	case "windows":
		binName = "claude.exe"
		if runtime.GOARCH == "arm64" {
			pkgDir = "claude-agent-sdk-win32-arm64"
		} else {
			pkgDir = "claude-agent-sdk-win32-x64"
		}
	default:
		t.Skip("unsupported test GOOS")
	}
	bundledBin := filepath.Join(installDir, "node_modules", "@anthropic-ai", pkgDir, binName)
	if err := os.MkdirAll(filepath.Dir(bundledBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundledBin, []byte("#!/bin/sh\necho '{\"loggedIn\":true,\"email\":\"sdk@example.com\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := resolveManagedClaudeCLI(installDir)
	if got != bundledBin {
		t.Fatalf("resolveManagedClaudeCLI = %q, want %q", got, bundledBin)
	}
	// Even if a global `claude` binary exists on PATH, resolveClaudeCLI must prefer the
	// version-matched native binary bundled inside the managed SDK directory.
	globalBin := filepath.Join(emptyEnv, binName)
	if err := os.WriteFile(globalBin, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if resolved := resolveClaudeCLI(installDir); resolved != bundledBin {
		t.Fatalf("resolveClaudeCLI = %q, want managed bundled binary %q over global %q", resolved, bundledBin, globalBin)
	}
	spec, _ := specByID("claude")
	accDir := t.TempDir()
	signIn := buildSignInCommand(spec, installDir, "", accDir)
	if !strings.Contains(signIn, "CLAUDE_CONFIG_DIR=") || !strings.Contains(signIn, accDir) {
		t.Fatalf("claude sign-in cmd missing CLAUDE_CONFIG_DIR: %q", signIn)
	}
	if !strings.Contains(signIn, bundledBin) {
		t.Fatalf("claude sign-in cmd should invoke bundled claude binary %q, got %q", bundledBin, signIn)
	}
	if strings.Contains(signIn, "npx") {
		t.Fatalf("claude sign-in cmd should not fall back to npx when bundled or global claude exists: %q", signIn)
	}
}

func TestDefaultRunCmdAndProbeBinaryVersionWithThinPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shebang test")
	}
	toolDir := t.TempDir()
	runtimeBin := filepath.Join(toolDir, "fake-node-rt")
	if err := os.WriteFile(runtimeBin, []byte("#!/bin/sh\necho \"rt-ok:$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wrapperBin := filepath.Join(toolDir, "fake-npm-wrapper")
	if err := os.WriteFile(wrapperBin, []byte("#!/usr/bin/env fake-node-rt\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate a macOS GUI app inheriting only /usr/bin:/bin (missing toolDir and homebrew).
	t.Setenv("PATH", "/usr/bin:/bin")
	out, err := defaultRunCmd(context.Background(), wrapperBin)
	if err != nil {
		t.Fatalf("defaultRunCmd with thin PATH failed: %v (out=%q)", err, string(out))
	}
	if !strings.Contains(string(out), "rt-ok:"+wrapperBin) {
		t.Fatalf("unexpected wrapper output: %q", string(out))
	}

	// Also verify probeBinaryVersion runs a .mjs script with #!/usr/bin/env node under thin PATH.
	if _, err := acp.Resolve("node", acp.FallbackDirs()); err == nil {
		mjs := filepath.Join(t.TempDir(), "bridge.mjs")
		if err := os.WriteFile(mjs, []byte("#!/usr/bin/env node\nconsole.log('bridge 1.2.3');\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if ver := probeBinaryVersion(context.Background(), mjs); ver != "bridge 1.2.3" {
			t.Fatalf("probeBinaryVersion(.mjs under thin PATH) = %q, want %q", ver, "bridge 1.2.3")
		}
	}
}

func TestLiveThinPathAllHarnessesSmoke(t *testing.T) {
	if os.Getenv("APEXCODE_LIVE_HARNESS_SMOKE") != "1" {
		t.Skip("set APEXCODE_LIVE_HARNESS_SMOKE=1 to run live npm/agy install + ACP initialize smoke test")
	}
	if runtime.GOOS == "windows" {
		t.Skip("macOS/Linux thin PATH smoke test")
	}
	// Simulate macOS LaunchServices GUI thin PATH.
	t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	stateDir := filepath.Join(t.TempDir(), "ApexCode Test State")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewHarnessManager(stateDir, nil)
	var lastSignInCmd string
	mgr.openGUI = func(cmd string) error {
		lastSignInCmd = cmd
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	for _, id := range []string{"agy", "claude", "codex"} {
		t.Run(id, func(t *testing.T) {
			st, err := mgr.InstallHarness(ctx, id, "")
			if err != nil {
				t.Fatalf("InstallHarness(%s) under thin PATH failed: %v", id, err)
			}
			if !st.Installed || st.Version == "" || len(st.Accounts) == 0 {
				t.Fatalf("unexpected status after install for %s: %+v", id, st)
			}
			acc := st.Accounts[0]
			t.Logf("%s: installed version=%q auth=%s (%s)", id, st.Version, acc.AuthStatus, acc.AuthDetail)

			lastSignInCmd = ""
			res, err := mgr.LaunchAccountSignIn(id, acc.ID)
			if err != nil || !res.Launched || lastSignInCmd == "" {
				t.Fatalf("LaunchAccountSignIn(%s) = (%+v, %v), cmd=%q", id, res, err, lastSignInCmd)
			}
			t.Logf("%s sign-in cmd: %s", id, lastSignInCmd)
			if id == "agy" && strings.Contains(lastSignInCmd, " acp ") {
				t.Fatalf("modern agy sign-in should use 'agy login', not 'acp --login': %q", lastSignInCmd)
			}
			if id == "codex" && strings.Contains(lastSignInCmd, "npx") {
				t.Fatalf("codex sign-in should use bundled codex CLI, not npx: %q", lastSignInCmd)
			}
			if id == "claude" && strings.Contains(lastSignInCmd, "npx") {
				t.Fatalf("claude sign-in should use bundled/native claude CLI, not npx: %q", lastSignInCmd)
			}

			cfg, err := mgr.ResolveLaunch(id, acc.ID)
			if err != nil {
				t.Fatalf("ResolveLaunch(%s): %v", id, err)
			}
			client, err := acp.Start(cfg, stateDir, &claudeSDKTestHandler{})
			if err != nil {
				t.Fatalf("acp.Start(%s) under thin PATH: %v", id, err)
			}
			defer client.Close()

			initCtx, initCancel := context.WithTimeout(ctx, 15*time.Second)
			initResp, err := client.Initialize(initCtx, acp.Implementation{Name: "apexcode-smoke", Version: "0.1"})
			initCancel()
			if err != nil {
				t.Fatalf("Initialize(%s) under thin PATH: %v", id, err)
			}
			if initResp.ProtocolVersion != acp.ProtocolVersion {
				t.Fatalf("Initialize(%s) protocolVersion=%d, want %d", id, initResp.ProtocolVersion, acp.ProtocolVersion)
			}
			t.Logf("%s ACP initialize OK: %s %s", id, initResp.AgentInfo.Name, initResp.AgentInfo.Version)
		})
	}
}

// A test without a managed install gets neither claude nor codex, even with both on PATH.
func TestResolveClaudeAndCodexRefuseHostCLIInTests(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		mockTool(t, dir, name)
	}
	t.Setenv("PATH", dir)
	for _, installDir := range []string{"", t.TempDir()} {
		if got := resolveClaudeCLI(installDir); got != "" {
			t.Errorf("resolveClaudeCLI(%q) = %q", installDir, got)
		}
		if got, args := resolveCodexCLI(installDir); got != "" || args != nil {
			t.Errorf("resolveCodexCLI(%q) = %q %q", installDir, got, args)
		}
	}
}

func TestResolveClaudeLogoutRefusesHostCLIInTests(t *testing.T) {
	installDir := t.TempDir()
	host := filepath.Join(t.TempDir(), "claude")
	otherHost := filepath.Join(t.TempDir(), "other-claude")
	for _, path := range []string{"", host, filepath.Join(installDir, "..", "claude"), filepath.Join(installDir, "missing-claude")} {
		if mayLogout(installDir, path) {
			t.Errorf("mayLogout(%q) = true", path)
		}
	}
	managed := filepath.Join(installDir, "claude")
	if err := os.WriteFile(managed, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	if mayLogout("", host) || !mayLogout(installDir, managed) {
		t.Error("only a managed program may log out")
	}

	testHostCLI = func(string) (string, error) { return host, nil }
	t.Cleanup(func() { testHostCLI = nil })
	if got := resolveClaudeCLI(installDir); got != host || !mayLogout(installDir, got) {
		t.Errorf("a test's own lookup was not used: %q", got)
	}
	if mayLogout(installDir, otherHost) {
		t.Errorf("mayLogout allowed arbitrary outside path %q while testHostCLI returned %q", otherHost, host)
	}
}

func testBundledClaudeRelPath(t *testing.T) (pkgDir, binName string) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		binName = "claude"
		if runtime.GOARCH == "arm64" {
			return "claude-agent-sdk-darwin-arm64", binName
		}
		return "claude-agent-sdk-darwin-x64", binName
	case "linux":
		binName = "claude"
		if runtime.GOARCH == "arm64" {
			return "claude-agent-sdk-linux-arm64", binName
		}
		return "claude-agent-sdk-linux-x64", binName
	case "windows":
		binName = "claude.exe"
		if runtime.GOARCH == "arm64" {
			return "claude-agent-sdk-win32-arm64", binName
		}
		return "claude-agent-sdk-win32-x64", binName
	default:
		t.Skip("unsupported test GOOS")
		return "", ""
	}
}

func TestResolveClaudeAndCodexRejectOutsideSymlinksInTests(t *testing.T) {
	pkgDir, claudeBinName := testBundledClaudeRelPath(t)
	codexBinName := "codex"
	if runtime.GOOS == "windows" {
		codexBinName = "codex.cmd"
	}

	t.Run("linked_dir_outside", func(t *testing.T) {
		installDir := t.TempDir()
		outside := t.TempDir()

		// Populate outside dummy CLIs and link managed subdirectories to outside.
		outClaudeDir := filepath.Join(outside, "claude-pkg")
		if err := os.MkdirAll(outClaudeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outClaudeDir, claudeBinName), []byte("fake"), 0o755); err != nil {
			t.Fatal(err)
		}
		managedClaudeDir := filepath.Join(installDir, "node_modules", "@anthropic-ai", pkgDir)
		if err := os.MkdirAll(filepath.Dir(managedClaudeDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := linkDir(outClaudeDir, managedClaudeDir); err != nil {
			t.Fatalf("linkDir(claude): %v", err)
		}
		linkedClaude := filepath.Join(managedClaudeDir, claudeBinName)
		if isWithinResolvedDir(installDir, linkedClaude) {
			t.Fatalf("isWithinResolvedDir accepted dir-linked outside claude %q", linkedClaude)
		}
		if got := resolveClaudeCLI(installDir); got != "" {
			t.Fatalf("resolveClaudeCLI accepted dir-linked outside binary: %q", got)
		}
		if mayLogout(installDir, linkedClaude) {
			t.Fatalf("mayLogout accepted dir-linked outside binary: %q", linkedClaude)
		}

		// Codex JS behind a linked directory.
		codexJSInstall := t.TempDir()
		outCodexBinDir := filepath.Join(outside, "codex-bin")
		if err := os.MkdirAll(outCodexBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outCodexBinDir, "codex.js"), []byte("console.log('fake');\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		managedCodexBinDir := filepath.Join(codexJSInstall, "node_modules", "@openai", "codex", "bin")
		if err := os.MkdirAll(filepath.Dir(managedCodexBinDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := linkDir(outCodexBinDir, managedCodexBinDir); err != nil {
			t.Fatalf("linkDir(codex.js): %v", err)
		}
		if got, args := resolveCodexCLI(codexJSInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted dir-linked outside codex.js: %q %v", got, args)
		}

		// Managed .bin/codex behind a linked directory.
		codexDotBinInstall := t.TempDir()
		outDotBin := filepath.Join(outside, "dotbin")
		if err := os.MkdirAll(outDotBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDotBin, codexBinName), []byte("fake"), 0o755); err != nil {
			t.Fatal(err)
		}
		managedDotBin := filepath.Join(codexDotBinInstall, "node_modules", ".bin")
		if err := os.MkdirAll(filepath.Dir(managedDotBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := linkDir(outDotBin, managedDotBin); err != nil {
			t.Fatalf("linkDir(.bin): %v", err)
		}
		if got, args := resolveCodexCLI(codexDotBinInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted dir-linked outside .bin/codex: %q %v", got, args)
		}

		// Managed outside links must still fail closed even when testHostCLI is non-nil (e.g. error-returning).
		testHostCLI = func(string) (string, error) { return "", errors.New("no host cli") }
		t.Cleanup(func() { testHostCLI = nil })
		if got := resolveClaudeCLI(installDir); got != "" {
			t.Fatalf("resolveClaudeCLI accepted dir-linked outside binary with erroring testHostCLI: %q", got)
		}
		if got, args := resolveCodexCLI(codexJSInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted dir-linked outside codex.js with erroring testHostCLI: %q %v", got, args)
		}
		if got, args := resolveCodexCLI(codexDotBinInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted dir-linked outside .bin/codex with erroring testHostCLI: %q %v", got, args)
		}
	})

	t.Run("file_symlink_outside", func(t *testing.T) {
		outside := t.TempDir()
		outClaude := filepath.Join(outside, claudeBinName)
		outCodexJS := filepath.Join(outside, "codex.js")
		outCodexBin := filepath.Join(outside, codexBinName)
		for _, p := range []string{outClaude, outCodexJS, outCodexBin} {
			if err := os.WriteFile(p, []byte("fake"), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		installDir := t.TempDir()
		managedClaude := filepath.Join(installDir, "node_modules", "@anthropic-ai", pkgDir, claudeBinName)
		if err := os.MkdirAll(filepath.Dir(managedClaude), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outClaude, managedClaude); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("os.Symlink unavailable without privilege/Developer Mode on Windows: %v", err)
			}
			t.Fatalf("os.Symlink(claude): %v", err)
		}
		if isWithinResolvedDir(installDir, managedClaude) {
			t.Fatalf("isWithinResolvedDir accepted file symlink outside installDir: %q", managedClaude)
		}
		if got := resolveClaudeCLI(installDir); got != "" {
			t.Fatalf("resolveClaudeCLI accepted outside symlink: %q", got)
		}
		if mayLogout(installDir, managedClaude) {
			t.Fatalf("mayLogout accepted outside symlink: %q", managedClaude)
		}

		codexJSInstall := t.TempDir()
		managedCodexJS := codexCLIPath(codexJSInstall)
		if err := os.MkdirAll(filepath.Dir(managedCodexJS), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outCodexJS, managedCodexJS); err != nil {
			t.Fatalf("os.Symlink(codex.js): %v", err)
		}
		if got, args := resolveCodexCLI(codexJSInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted outside codex.js symlink: %q %v", got, args)
		}

		codexBinInstall := t.TempDir()
		managedCodexBin := filepath.Join(codexBinInstall, "node_modules", ".bin", codexBinName)
		if err := os.MkdirAll(filepath.Dir(managedCodexBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outCodexBin, managedCodexBin); err != nil {
			t.Fatalf("os.Symlink(.bin/codex): %v", err)
		}
		if got, args := resolveCodexCLI(codexBinInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted outside .bin/codex symlink: %q %v", got, args)
		}

		// Managed outside symlinks must still fail closed even when testHostCLI is non-nil (e.g. error-returning).
		testHostCLI = func(string) (string, error) { return "", errors.New("no host cli") }
		t.Cleanup(func() { testHostCLI = nil })
		if got := resolveClaudeCLI(installDir); got != "" {
			t.Fatalf("resolveClaudeCLI accepted outside symlink with erroring testHostCLI: %q", got)
		}
		if got, args := resolveCodexCLI(codexJSInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted outside codex.js symlink with erroring testHostCLI: %q %v", got, args)
		}
		if got, args := resolveCodexCLI(codexBinInstall); got != "" || args != nil {
			t.Fatalf("resolveCodexCLI accepted outside .bin/codex symlink with erroring testHostCLI: %q %v", got, args)
		}
	})
}

func TestMayLogoutScopesTestHostCLI(t *testing.T) {
	installDir := t.TempDir()
	allowedHost := filepath.Join(t.TempDir(), "claude-allowed")
	otherHost := filepath.Join(t.TempDir(), "claude-other")
	if err := os.WriteFile(allowedHost, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherHost, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(installDir, "claude")
	if err := os.WriteFile(managed, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}

	if isWithinResolvedDir("", managed) || isWithinResolvedDir(installDir, "") || isWithinResolvedDir(installDir, installDir) {
		t.Fatal("isWithinResolvedDir must reject empty paths and dir itself")
	}
	if !isWithinResolvedDir(installDir, managed) {
		t.Fatal("isWithinResolvedDir rejected real managed file inside installDir")
	}

	testHostCLI = func(name string) (string, error) {
		if name != "claude" {
			return "", errors.New("unexpected name")
		}
		return allowedHost, nil
	}
	t.Cleanup(func() { testHostCLI = nil })

	if !mayLogout(installDir, allowedHost) {
		t.Fatalf("mayLogout rejected exact testHostCLI path %q", allowedHost)
	}
	uncleanAllowed := filepath.Join(filepath.Dir(allowedHost), ".", filepath.Base(allowedHost))
	if !mayLogout(installDir, uncleanAllowed) {
		t.Fatalf("mayLogout rejected unclean equivalent of testHostCLI path %q", uncleanAllowed)
	}
	if !mayLogout(installDir, managed) {
		t.Fatalf("mayLogout rejected managed path %q while testHostCLI set", managed)
	}
	if mayLogout(installDir, otherHost) {
		t.Fatalf("mayLogout allowed unrelated outside path %q while testHostCLI returned %q", otherHost, allowedHost)
	}
	if mayLogout(installDir, "") {
		t.Fatal("mayLogout allowed empty path")
	}

	testHostCLI = func(string) (string, error) { return "", errors.New("no host cli") }
	if mayLogout(installDir, allowedHost) {
		t.Fatal("mayLogout allowed outside path when testHostCLI returned error")
	}
}
