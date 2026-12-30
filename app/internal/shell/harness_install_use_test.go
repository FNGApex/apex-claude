package shell

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"apex/app/internal/acp"
	"apex/internal/swarm"
)

func useTestManager(t *testing.T, id string) *HarnessManager {
	t.Helper()
	r, _ := newInstallRig(t)
	for _, key := range []string{acp.OverrideEnv(id), acp.EnvCommandOverride, "CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "VIBE_HOME", "GEMINI_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	good := t.TempDir()
	node := mockTool(t, good, "node")
	t.Setenv("PATH", good)
	r.m.trustToolPath = func(path string) bool { return path == good || path == node }
	if err := mockInstallFile(r.m, id); err != nil {
		t.Fatal(err)
	}
	if id == "claude" {
		if _, err := ensureClaudeSDKBridge(r.m.installDir(id)); err != nil {
			t.Fatal(err)
		}
	}
	return r.m
}

func TestHarnessInstallAccountEnv(t *testing.T) {
	for id, want := range map[string]map[string]string{
		"agy":    {"ANTIGRAVITY_API_KEY": mockToken, "GEMINI_API_KEY": mockToken},
		"claude": {"ANTHROPIC_API_KEY": mockToken},
		"codex":  {"OPENAI_API_KEY": mockToken},
		"grok":   {"XAI_API_KEY": mockToken},
		"vibe":   {"MISTRAL_API_KEY": mockToken, "VIBE_AUTH_MECHANISM": "api_key"},
	} {
		t.Run(id, func(t *testing.T) {
			m := useTestManager(t, id)
			a, err := m.AddAccount(id, "Test")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.SetAccountAPIKey(id, a.ID, mockToken); err != nil {
				t.Fatal(err)
			}
			env := readAccountEnvFile(a.ConfigDir)
			if !maps.Equal(env, want) {
				t.Fatal("unexpected saved variables")
			}
			env["NODE_OPTIONS"], env["PATH"], env["unsafe\nname"] = mockLeak, mockLeak, mockLeak
			if id != "agy" {
				env["GEMINI_API_KEY"] = mockLeak
			}
			data, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(a.ConfigDir, "env.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			defer log.SetOutput(log.Writer())
			log.SetOutput(&logs)
			cfg, err := m.ResolveAccountLaunch(id, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			for name, value := range want {
				if !slices.Contains(cfg.Env, name+"="+value) {
					t.Errorf("missing %s", name)
				}
			}
			if strings.Contains(strings.Join(cfg.Env, "\n"), mockLeak) || !slices.Contains(cfg.Env, "APEXCODE_EXPLICIT_API_KEY=1") ||
				slices.Contains(cfg.Env, "VIBE_TEST_DISABLE_KEYRING=1") {
				t.Fatal("unexpected daemon environment")
			}
			if !strings.Contains(logs.String(), "NODE_OPTIONS") || !strings.Contains(logs.String(), "PATH") ||
				strings.Contains(logs.String(), mockLeak) || strings.Contains(logs.String(), mockToken) || strings.Contains(logs.String(), "unsafe") {
				t.Fatal("missing ignored name or leaked unsafe log data")
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
				t.Fatal("changed env.json")
			}
		})
	}
}

func TestHarnessInstallAccountEnvRefused(t *testing.T) {
	for _, kind := range []string{"delegated", "linked", "directory", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			r, _ := newInstallRig(t)
			if err := mockInstallFile(r.m, "grok"); err != nil {
				t.Fatal(err)
			}
			id := r.account("grok")
			path := filepath.Join(r.m.accountDir("grok", id), "env.json")
			data := []byte(`{"XAI_API_KEY":"mock"}`)
			switch kind {
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "delegated":
				createDelegatedFile(t, path)
			case "linked":
				target := filepath.Join(t.TempDir(), "target")
				if runtime.GOOS == "windows" {
					// A junction exercises reparse-point rejection without symlink privileges.
					if err := linkDir(filepath.Dir(target), path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
				path = target
			case "malformed":
				data = []byte("{")
			}
			if kind != "directory" {
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			r.m.probeAuth = func(string, string) (bool, string) {
				t.Fatal("probed a refused account")
				return false, ""
			}
			a := r.harness("grok").Accounts[0]
			if a.AuthDetail != accountPermissionsDetail || a.HasAPIKey || a.AuthStatus != "auth-needed" {
				t.Fatalf("missing permissions hint: %+v", a)
			}
			if _, err := r.l.StartLogin("grok", id); !errors.Is(err, swarm.HarnessInstallPermissions) {
				t.Fatalf("login: %v", err)
			}
			if _, err := r.m.ResolveAccountLaunch("grok", id); !errors.Is(err, swarm.HarnessInstallPermissions) {
				t.Fatalf("launch: %v", err)
			}
			if kind != "directory" {
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
					t.Fatal("modified refused file")
				}
			}
		})
	}
}

func TestHarnessInstallDesktopLegacyEnv(t *testing.T) {
	m := useTestManager(t, "grok")
	a, err := m.AddAccount("grok", "Work")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.ConfigDir, "env.json")
	if err := os.WriteFile(path, []byte(`{"CUSTOM":"legacy"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := m.ResolveAccountLaunch("grok", a.ID)
	if err != nil || slices.Contains(cfg.Env, "CUSTOM=legacy") || slices.Contains(cfg.Env, "APEXCODE_EXPLICIT_API_KEY=1") {
		t.Fatalf("ignored variable used on daemon: %v", err)
	}
	if m.listHarnesses("grok", nil)[0].Accounts[0].HasAPIKey {
		t.Fatal("ignored variable reported as an API key")
	}
	desktop := NewHarnessManager(m.stateDir, nil)
	cfg, err = desktop.ResolveLaunch("grok", a.ID)
	if err != nil || !slices.Contains(cfg.Env, "CUSTOM=legacy") {
		t.Fatalf("desktop lost custom environment: %v", err)
	}
}

func TestHarnessInstallDesktopRetainedAccount(t *testing.T) {
	m := useTestManager(t, "claude")
	desktop := NewHarnessManager(m.stateDir, nil)
	desktop.probeAuth = nil
	opened := 0
	desktop.openGUI = func(string) error { opened++; return nil }
	a, err := desktop.AddAccount("claude", "Retained")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := desktop.LaunchAccountSignIn("claude", a.ID); err != nil || opened != 1 {
		t.Fatalf("legacy sign-in: %v", err)
	}
	if err := os.WriteFile(m.installMarker("claude"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if res, err := desktop.LaunchAccountSignIn("claude", a.ID); !errors.Is(err, errHarnessQuarantined) || res.Command != "" || opened != 1 {
		t.Fatalf("marked sign-in: %+v, %v", res, err)
	}
	err = desktop.RemoveAccount("claude", a.ID)
	if err == nil || !strings.Contains(err.Error(), "not signed out at the provider") {
		t.Fatalf("missing provider sign-out warning: %v", err)
	}
	if _, err := os.Stat(a.ConfigDir); !errors.Is(err, os.ErrNotExist) || m.ActiveAccountID("claude") != "" || !m.installIncomplete("claude") {
		t.Fatal("removal did not clear the account and preserve the marker")
	}
}

func TestHarnessInstallPairedRetainedAccount(t *testing.T) {
	host, svc, em, id := newHarnessHost(t)
	waitHarnessEvent(t, em, "resync after connecting", func(ev SwarmHostHarnessEvent) bool { return ev.HostID == id && ev.Resync })
	m := host.cfg.HarnessHost.(*HarnessLogins).m
	acc, err := svc.AddHostHarnessAccount(id, "claude", "Retained")
	if err != nil {
		t.Fatal(err)
	}
	login, err := svc.StartHostHarnessLogin(id, "claude", acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitHarnessEvent(t, em, "mock sign-in", func(ev SwarmHostHarnessEvent) bool {
		return ev.Login != nil && ev.Login.LoginID == login.LoginID && ev.Login.Prompt != nil
	})
	if err := os.WriteFile(m.installMarker("claude"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := svc.RemoveHostHarnessAccount(id, "claude", acc.ID)
	if err != nil || !result.OK || !result.ProviderLogoutSkipped {
		t.Fatalf("expected successful removal with skipped logout: %+v %v", result, err)
	}
	waitHarnessEvent(t, em, "account removed", func(ev SwarmHostHarnessEvent) bool {
		return ev.Harness != nil && ev.Harness.ID == "claude" && !ev.Harness.Installed && len(ev.Harness.Accounts) == 0
	})
	if logins, err := svc.HostHarnessLogins(id); err != nil || len(logins) != 0 {
		t.Fatalf("sign-in not retired: %+v %v", logins, err)
	}
	if _, err := os.Stat(m.accountDir("claude", acc.ID)); !errors.Is(err, os.ErrNotExist) || m.ActiveAccountID("claude") != "" || !m.installIncomplete("claude") {
		t.Fatal("removal did not clear the account and preserve the marker")
	}
}

func TestHarnessInstallLateOptionalCLI(t *testing.T) {
	for _, name := range []string{"claude", "codex", "codex.js"} {
		t.Run(name, func(t *testing.T) {
			id := strings.TrimSuffix(name, ".js")
			m := useTestManager(t, id)
			dir := m.installDir(id)
			path := codexCLIPath(dir)
			switch name {
			case "claude":
				platform := strings.NewReplacer("windows", "win32", "amd64", "x64").Replace(runtime.GOOS + "-" + runtime.GOARCH)
				path = filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-agent-sdk-"+platform, "claude")
			case "codex":
				path = filepath.Join(dir, "node_modules", ".bin", "codex")
			}
			if runtime.GOOS == "windows" && name != "codex.js" {
				path += ".exe"
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			h, _ := m.harnessInstall(id)
			if !h.Installed {
				t.Fatal("missing optional CLI blocked initial validation")
			}
			createDelegatedFile(t, path)
			if bin, _, _ := m.loginCommand(id, h.BinPath, ""); bin != "" {
				t.Fatalf("selected late delegated program %q", bin)
			}
			// Verify the desktop resolver really does see the late candidate.
			bin, args, _ := (harnessTools{}).loginCommand(dir, id, h.BinPath, "")
			if bin != path && !slices.Contains(args, path) {
				t.Fatalf("desktop selection %q %q, want %q", bin, args, path)
			}
		})
	}
}

func TestHarnessInstallLateLinkedProbe(t *testing.T) {
	r, _ := newInstallRig(t)
	m := r.m
	if err := mockInstallFile(m, "codex"); err != nil {
		t.Fatal(err)
	}
	dir := m.installDir("codex")
	path := codexCLIPath(dir)
	if err := os.MkdirAll(filepath.Dir(filepath.Dir(path)), 0700); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := linkDir(target, filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if h, _ := m.harnessInstall("codex"); !h.Installed {
		t.Fatal("initial validation failed before the linked script appeared")
	}
	if err := os.WriteFile(filepath.Join(target, filepath.Base(path)), nil, 0600); err != nil {
		t.Fatal(err)
	}
	good := t.TempDir()
	node := mockTool(t, good, "node")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyExecutableAtomic(self, node); err != nil {
		t.Fatal(err)
	}
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", good)
	t.Setenv(mockLoginEnv, "status:0:Logged in using ChatGPT")
	m.trustToolPath = func(path string) bool { return path == good || path == node }
	acc := t.TempDir()
	if ok, _ := m.hostTools().probeCodexAuthWithDir(dir, acc); ok {
		t.Fatal("daemon probed using a late linked script")
	}
	if ok, _ := probeCodexAuthWithDir(dir, acc); ok {
		t.Fatal("desktop test probe accepted an outside linked script")
	}

	// Re-link to an absolute target inside installDir: daemon trust still rejects the
	// absolute link/junction while test-mode resolved containment accepts the mock CLI.
	if err := os.Remove(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	inDirTarget, err := os.MkdirTemp(dir, "linked-bin-")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", origPath)
	if err := linkDir(inDirTarget, filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", good)
	if err := os.WriteFile(filepath.Join(inDirTarget, filepath.Base(path)), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := m.hostTools().probeCodexAuthWithDir(dir, acc); ok {
		t.Fatal("daemon probed using a late in-dir linked script")
	}
	if ok, _ := probeCodexAuthWithDir(dir, acc); !ok {
		t.Fatal("desktop probe did not reach the mock CLI")
	}
}

func TestHarnessInstallLateCodexIndex(t *testing.T) {
	m := useTestManager(t, "codex")
	path := codexACPIndexPath(m.installDir("codex"))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Replace the validated file while resolving node for the actual launch.
	tools := m.hostTools()
	trust := tools.trusted
	replaced := false
	tools.trusted = func(candidate string) bool {
		if !replaced && trust(candidate) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			createDelegatedFile(t, path)
			replaced = true
		}
		return trust(candidate)
	}
	if _, err := m.resolveLaunch("codex", "", tools); !replaced || !errors.Is(err, swarm.HarnessInstallPermissions) {
		t.Fatalf("late ACP script: %v", err)
	}
}
