package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"apex/app/internal/acp"
	"apex/internal/swarm"
)

func mockTool(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHarnessInstallTrustedRuntime(t *testing.T) {
	r, events := newInstallRig(t)
	bad, linked, good := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", strings.Join([]string{bad, linked, good}, string(os.PathListSeparator)))
	t.Setenv(acp.OverrideEnv("codex"), "")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("APEX_TEST_LOGIN_PATH", good)
	t.Setenv(mockLoginEnv, "status:0:Logged in using ChatGPT")
	mockTool(t, bad, "node")
	mockTool(t, linked, "node")
	mockTool(t, good, "uv")
	// Reject both an untrusted directory and a trusted one whose node
	// resolves through an unsafe link. No installed tools are used.
	r.m.trustToolPath = func(path string) bool {
		return path == good || path == linked || filepath.Dir(path) == good
	}
	if _, err := r.m.hostTools().hostInstallerCommand("uv"); err != swarm.HarnessInstallNeedsNode {
		t.Fatalf("Vibe without trusted node: %v", err)
	}
	node := mockTool(t, good, "node")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyExecutableAtomic(self, node); err != nil {
		t.Fatal(err)
	}
	tools := r.m.hostTools()
	cmd, err := tools.hostInstallerCommand("uv")
	if err != nil || !slices.Contains(cmd.Env, "PATH="+good) {
		t.Fatalf("Vibe prerequisites: %v", err)
	}
	r.m.probeAuth = r.m.defaultProbeAccountAuth
	dir := r.m.installDir("codex")
	r.m.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		for _, path := range []string{codexCLIPath(dir), codexACPIndexPath(dir)} {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, nil, 0600); err != nil {
				return nil, err
			}
		}
		return nil, mockInstallFile(r.m, "codex")
	}
	if err := r.l.InstallHarness("codex"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "codex", true)
	h := installEvent(t, events, "codex", false)
	if !h.Installed || h.BinPath != "" || !h.LoginSupported || len(h.Accounts) != 1 || h.Accounts[0].AuthStatus != "ready" {
		t.Fatalf("post-install probe: %+v", h)
	}
	bin, args, env := r.m.loginCommand("codex", "", "test")
	if bin != node || len(args) == 0 || args[0] != codexCLIPath(dir) || !slices.Contains(tools.loginEnviron(env), "PATH="+good) {
		t.Fatalf("login: %q %q", bin, args)
	}
	cfg, err := r.m.ResolveAccountLaunch("codex", h.ActiveAccountID)
	if err != nil || cfg.Command != node || len(cfg.Args) == 0 || cfg.Args[0] != codexACPIndexPath(dir) || !slices.Contains(cfg.Env, "PATH="+good) {
		t.Fatalf("launch: %q %q %v", cfg.Command, cfg.Args, err)
	}
	if err := os.Remove(node); err != nil {
		t.Fatal(err)
	}
	if bin, _, _ := r.m.loginCommand("codex", "", "test"); bin != "" {
		t.Fatalf("untrusted login: %q", bin)
	}
	if _, err := r.m.ResolveAccountLaunch("codex", h.ActiveAccountID); !errors.Is(err, acp.ErrAccountUnavailable) {
		t.Fatalf("untrusted launch: %v", err)
	}
}

func TestHarnessInstallNoAmbientLogin(t *testing.T) {
	r, _ := newInstallRig(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, id := range []string{"codex", "claude"} {
		mockTool(t, dir, id)
		if bin, _, _ := r.m.loginCommand(id, "", ""); bin != "" {
			t.Errorf("%s: ambient login %q", id, bin)
		}
	}
}

func TestHarnessInstallDaemonBridges(t *testing.T) {
	r, _ := newInstallRig(t)
	bad, good := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bad+string(os.PathListSeparator)+good)
	mockTool(t, bad, "node")
	node := mockTool(t, good, "node")
	r.m.trustToolPath = func(path string) bool { return path == good || path == node }
	for _, id := range []string{"claude", "vibe"} {
		t.Setenv(acp.OverrideEnv(id), "")
		if err := mockInstallFile(r.m, id); err != nil {
			t.Fatal(err)
		}
		if id == "claude" {
			if _, err := ensureClaudeSDKBridge(r.m.installDir(id)); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := r.m.ResolveAccountLaunch(id, "")
		if err != nil || cfg.Command != node || !slices.Contains(cfg.Env, "PATH="+good) {
			t.Fatalf("%s bridge: %q %v", id, cfg.Command, err)
		}
		if id == "vibe" && !slices.Contains(cfg.Args, vibeServerPath(r.m.installDir(id))) {
			t.Fatalf("Vibe server missing: %q", cfg.Args)
		}
	}
}

func TestHarnessInstallRechecksDuringLaunch(t *testing.T) {
	r, _ := newInstallRig(t)
	good := t.TempDir()
	t.Setenv("PATH", good)
	t.Setenv(acp.OverrideEnv("grok"), "")
	cli := mockTool(t, good, "grok")
	if _, err := r.m.privateDir("bin"); err != nil {
		t.Fatal(err)
	}
	startInstall := false
	r.m.trustToolPath = func(path string) bool {
		if startInstall && path == cli {
			if err := os.WriteFile(r.m.installMarker("grok"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return path == good || path == cli
	}
	if cfg, err := r.m.ResolveAccountLaunch("grok", ""); err != nil || cfg.Command != cli {
		t.Fatalf("trusted CLI without an account: %q %v", cfg.Command, err)
	}
	startInstall = true
	if _, err := r.m.ResolveAccountLaunch("grok", ""); !errors.Is(err, acp.ErrAccountUnavailable) {
		t.Fatalf("install started during lookup: %v", err)
	}
}

func TestHarnessInstallRequiresVibeServer(t *testing.T) {
	r, events := newInstallRig(t)
	r.m.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		if err := mockInstallFile(r.m, "vibe"); err != nil {
			return nil, err
		}
		return nil, os.Remove(vibeServerPath(r.m.installDir("vibe")))
	}
	if err := r.l.InstallHarness("vibe"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "vibe", true)
	if h := installEvent(t, events, "vibe", false); h.Installed || h.InstallError != swarm.HarnessInstallPermissions.Error() {
		t.Fatalf("missing app server: %+v", h)
	}
}

func TestHarnessInstallRejectsExternalPrograms(t *testing.T) {
	for _, id := range []string{"agy", "claude", "codex", "vibe"} {
		t.Run(id, func(t *testing.T) {
			r, _ := newInstallRig(t)
			installMockHarnesses(t, r.stateDir)
			dir := r.m.installDir(id)
			var link string
			switch id {
			case "agy":
				link = filepath.Dir(dir)
			case "claude":
				link = filepath.Dir(resolveManagedClaudeCLI(dir))
			case "codex":
				link = filepath.Join(dir, "node_modules", "@openai")
			case "vibe":
				link = filepath.Dir(vibeServerPath(dir))
			}
			outside := filepath.Join(t.TempDir(), "populated")
			if id == "codex" {
				if err := os.MkdirAll(filepath.Dir(codexCLIPath(dir)), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(codexCLIPath(dir), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(link, outside); err != nil {
				t.Fatal(err)
			}
			if err := linkDir(outside, link); err != nil {
				t.Skip(err)
			}
			if h := r.harness(id); h.Installed || h.LoginSupported {
				t.Fatalf("accepted linked program: %+v", h)
			}
			if _, err := r.m.ResolveAccountLaunch(id, ""); !errors.Is(err, acp.ErrAccountUnavailable) {
				t.Fatalf("linked launch: %v", err)
			}
		})
	}
}
