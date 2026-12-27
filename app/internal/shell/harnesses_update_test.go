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
)

func TestHarnessUpdateSemverComparison(t *testing.T) {
	if got := extractSemver("agy v1.5.28 (build 42)"); got != "1.5.28" {
		t.Fatalf("extractSemver = %q, want 1.5.28", got)
	}
	if got := extractSemver("v0.2.10-beta.1"); got != "0.2.10-beta.1" {
		t.Fatalf("extractSemver prerelease = %q, want 0.2.10-beta.1", got)
	}

	cases := []struct {
		installed string
		latest    string
		wantNewer bool
	}{
		{"0.2.9", "0.2.10", true},
		{"v0.2.10", "0.2.10", false},
		{"0.2.11", "0.2.10", false},
		{"1.2.3-beta.1", "1.2.3", true},
		{"1.2.3", "1.2.3-beta.1", false},
		{"1.2.3-alpha.1", "1.2.3-beta.1", true},
		{"agy 1.5.20", "1.5.28", true},
		{"", "1.0.0", false},
		{"1.0.0", "", false},
	}
	for _, tc := range cases {
		if got := isNewerVersion(tc.installed, tc.latest); got != tc.wantNewer {
			t.Errorf("isNewerVersion(%q, %q) = %v, want %v", tc.installed, tc.latest, got, tc.wantNewer)
		}
	}
}

func TestHarnessCheckUpdatesDetection(t *testing.T) {
	stateDir := t.TempDir()
	mgr := NewHarnessManager(stateDir, nil)
	mgr.now = func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }
	mgr.probeAuth = func(_, _ string) (bool, string) { return false, "" }

	// Install claude (0.2.10) and codex (0.4.5), leaving agy uninstalled.
	mgr.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "npm" {
			t.Fatalf("unexpected command %q %v", name, args)
		}
		if len(args) >= 3 && args[0] == "view" {
			switch args[1] {
			case "@anthropic-ai/claude-agent-sdk":
				return []byte("0.2.15\n"), nil
			case "@agentclientprotocol/codex-acp":
				return []byte("0.4.5\n"), nil
			default:
				return nil, errors.New("unexpected package: " + args[1])
			}
		}
		// npm install stub
		var prefix string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--prefix" {
				prefix = args[i+1]
			}
		}
		pkg := args[len(args)-1]
		switch {
		case strings.HasPrefix(pkg, "@anthropic-ai/claude-agent-sdk"):
			sdkDir := filepath.Join(prefix, "node_modules", "@anthropic-ai", "claude-agent-sdk")
			if err := os.MkdirAll(sdkDir, 0o755); err != nil {
				return nil, err
			}
			_ = os.WriteFile(filepath.Join(sdkDir, "package.json"), []byte(`{"name":"@anthropic-ai/claude-agent-sdk","version":"0.2.10","type":"module","main":"sdk.mjs"}`), 0o644)
			_ = os.WriteFile(filepath.Join(sdkDir, "sdk.mjs"), []byte("export {};\n"), 0o644)
		case strings.HasPrefix(pkg, "@agentclientprotocol/codex-acp"):
			pkgDir := filepath.Join(prefix, "node_modules", "@agentclientprotocol", "codex-acp")
			if err := os.MkdirAll(pkgDir, 0o755); err != nil {
				return nil, err
			}
			_ = os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"@agentclientprotocol/codex-acp","version":"0.4.5"}`), 0o644)
			binDir := filepath.Join(prefix, "node_modules", ".bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				return nil, err
			}
			binName := "codex-acp"
			if runtime.GOOS == "windows" {
				binName += ".cmd"
			}
			_ = os.WriteFile(filepath.Join(binDir, binName), []byte("echo 0.4.5\n"), 0o755)
		}
		return []byte("ok"), nil
	}

	if _, err := mgr.InstallHarness(context.Background(), "claude", ""); err != nil {
		t.Fatalf("InstallHarness(claude): %v", err)
	}
	if _, err := mgr.InstallHarness(context.Background(), "codex", ""); err != nil {
		t.Fatalf("InstallHarness(codex): %v", err)
	}

	infos := mgr.CheckHarnessUpdates(context.Background())
	if len(infos) != 2 {
		t.Fatalf("CheckHarnessUpdates returned %d entries, want 2: %+v", len(infos), infos)
	}

	byID := map[string]HarnessUpdateInfo{}
	for _, info := range infos {
		byID[info.HarnessID] = info
	}

	cld, ok := byID["claude"]
	if !ok {
		t.Fatalf("missing claude update info: %+v", infos)
	}
	if cld.InstalledVersion != "0.2.10" || cld.LatestVersion != "0.2.15" || !cld.UpdateAvailable || !cld.CanUpdateInPlace {
		t.Fatalf("unexpected claude update info: %+v", cld)
	}
	if cld.CheckedAt != "2026-06-01T12:00:00Z" {
		t.Fatalf("unexpected claude CheckedAt = %q", cld.CheckedAt)
	}

	cdx, ok := byID["codex"]
	if !ok {
		t.Fatalf("missing codex update info: %+v", infos)
	}
	if cdx.InstalledVersion != "0.4.5" || cdx.LatestVersion != "0.4.5" || cdx.UpdateAvailable || !cdx.CanUpdateInPlace {
		t.Fatalf("unexpected codex update info: %+v", cdx)
	}
}

func TestHarnessUpdateInPlacePreservesAccounts(t *testing.T) {
	stateDir := t.TempDir()
	mgr := NewHarnessManager(stateDir, nil)
	mgr.probeAuth = func(_, _ string) (bool, string) { return false, "" }

	sdkVersion := "0.2.10"
	var sawLatestArg bool

	mgr.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "npm" {
			t.Fatalf("unexpected command %q %v", name, args)
		}
		var prefix string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--prefix" {
				prefix = args[i+1]
			}
		}
		pkgArg := args[len(args)-1]
		if pkgArg == "@anthropic-ai/claude-agent-sdk@latest" {
			sawLatestArg = true
			sdkVersion = "0.2.15"
		}
		sdkDir := filepath.Join(prefix, "node_modules", "@anthropic-ai", "claude-agent-sdk")
		if err := os.MkdirAll(sdkDir, 0o755); err != nil {
			return nil, err
		}
		_ = os.WriteFile(filepath.Join(sdkDir, "package.json"), []byte(`{"name":"@anthropic-ai/claude-agent-sdk","version":"`+sdkVersion+`","type":"module","main":"sdk.mjs"}`), 0o644)
		_ = os.WriteFile(filepath.Join(sdkDir, "sdk.mjs"), []byte("export const version = '"+sdkVersion+"';\n"), 0o644)
		return []byte("installed " + sdkVersion), nil
	}

	status, err := mgr.InstallHarness(context.Background(), "claude", "")
	if err != nil {
		t.Fatalf("InstallHarness(claude): %v", err)
	}
	defaultAcc := status.Accounts[0]

	workAcc, err := mgr.AddAccount("claude", "Work")
	if err != nil {
		t.Fatalf("AddAccount(Work): %v", err)
	}
	if err := mgr.SetAccountAPIKey("claude", workAcc.ID, "sk-ant-keep-me"); err != nil {
		t.Fatalf("SetAccountAPIKey: %v", err)
	}
	if err := mgr.SetActiveAccount("claude", workAcc.ID); err != nil {
		t.Fatalf("SetActiveAccount: %v", err)
	}
	markerPath := filepath.Join(defaultAcc.ConfigDir, "custom-settings.json")
	if err := os.WriteFile(markerPath, []byte(`{"keep":true}`), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	res, err := mgr.UpdateHarness(context.Background(), "claude")
	if err != nil {
		t.Fatalf("UpdateHarness(claude): %v", err)
	}
	if !sawLatestArg {
		t.Fatalf("expected npm install with @anthropic-ai/claude-agent-sdk@latest")
	}
	if res.PreviousVersion != "0.2.10" || res.NewVersion != "0.2.15" || !res.Updated {
		t.Fatalf("unexpected update result: %+v", res)
	}
	if res.Status.Version != "0.2.15" || res.Status.ActiveAccountID != workAcc.ID || len(res.Status.Accounts) != 2 {
		t.Fatalf("unexpected updated status: %+v", res.Status)
	}

	// Verify accounts, API key, and custom files are untouched.
	if data, err := os.ReadFile(markerPath); err != nil || string(data) != `{"keep":true}` {
		t.Fatalf("default account marker lost after update: data=%q err=%v", string(data), err)
	}
	envMap := readAccountEnvFile(workAcc.ConfigDir)
	if envMap["ANTHROPIC_API_KEY"] != "sk-ant-keep-me" {
		t.Fatalf("work account API key lost after update: %+v", envMap)
	}

	// Verify persisted registry.json has new version and both accounts.
	reloaded := NewHarnessManager(stateDir, nil)
	reloaded.probeAuth = func(_, _ string) (bool, string) { return false, "" }
	var found *ManagedHarnessStatus
	for _, h := range reloaded.ListHarnesses() {
		if h.ID == "claude" {
			cp := h
			found = &cp
		}
	}
	if found == nil || found.Version != "0.2.15" || len(found.Accounts) != 2 || found.ActiveAccountID != workAcc.ID {
		t.Fatalf("reloaded claude state mismatch: %+v", found)
	}
}

func TestHarnessUpdateInPlaceAgyPreservesAccounts(t *testing.T) {
	stateDir := t.TempDir()
	mgr := NewHarnessManager(stateDir, nil)
	mgr.probeAuth = func(_, _ string) (bool, string) { return false, "" }

	// Seed an initial local agy binary to install.
	srcDir := t.TempDir()
	srcBin := filepath.Join(srcDir, "agy")
	if runtime.GOOS == "windows" {
		srcBin += ".exe"
	}
	if err := os.WriteFile(srcBin, []byte("v1"), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}

	status, err := mgr.InstallHarness(context.Background(), "agy", srcBin)
	if err != nil {
		t.Fatalf("InstallHarness(agy): %v", err)
	}
	accDir := status.Accounts[0].ConfigDir
	credPath := filepath.Join(accDir, "oauth_creds.json")
	if err := os.WriteFile(credPath, []byte(`{"token":"preserve-me"}`), 0o600); err != nil {
		t.Fatalf("write agy cred: %v", err)
	}

	// Stub the official installer command to write an updated binary into installDir("agy").
	downloadCalled := false
	mgr.runCmd = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		downloadCalled = true
		dst := filepath.Join(mgr.installDir("agy"), "agy")
		if runtime.GOOS == "windows" {
			dst += ".exe"
		}
		if err := os.WriteFile(dst, []byte("v2"), 0o755); err != nil {
			return nil, err
		}
		return []byte("updated"), nil
	}

	res, err := mgr.UpdateHarness(context.Background(), "agy")
	if err != nil {
		t.Fatalf("UpdateHarness(agy): %v", err)
	}
	if !downloadCalled {
		t.Fatalf("expected downloadManagedBinary to be invoked for agy update")
	}
	if !res.Status.Installed || len(res.Status.Accounts) != 1 {
		t.Fatalf("unexpected agy status after update: %+v", res.Status)
	}
	binData, err := os.ReadFile(res.Status.BinPath)
	if err != nil || string(binData) != "v2" {
		t.Fatalf("expected updated agy binary contents 'v2', got %q (err=%v)", string(binData), err)
	}
	if credData, err := os.ReadFile(credPath); err != nil || string(credData) != `{"token":"preserve-me"}` {
		t.Fatalf("agy account credentials lost after update: data=%q err=%v", string(credData), err)
	}
}

func TestHarnessUpdateErrors(t *testing.T) {
	mgr := NewHarnessManager(t.TempDir(), nil)
	if _, err := mgr.UpdateHarness(context.Background(), "nonexistent"); !errors.Is(err, ErrUnknownHarness) {
		t.Fatalf("UpdateHarness(nonexistent) = %v, want ErrUnknownHarness", err)
	}
	if _, err := mgr.UpdateHarness(context.Background(), "claude"); !errors.Is(err, ErrHarnessNotInstalled) {
		t.Fatalf("UpdateHarness(uninstalled claude) = %v, want ErrHarnessNotInstalled", err)
	}
}
