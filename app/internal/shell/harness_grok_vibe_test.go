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
	"time"

	"apex/app/internal/acp"
)

// fakeInstaller stands in for npm and uv: it writes the files that ApexCode looks for after an install.
type fakeInstaller struct {
	calls       []string
	vibeVersion string
	outdated    string // output of `uv pip list --outdated`
}

func (f *fakeInstaller) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	write := func(path, body string) error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(body), 0o755)
	}
	after := func(flag string) string {
		if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	switch {
	case name == "npm" && args[0] == "install":
		pkg := filepath.Join(after("--prefix"), "node_modules", "@xai-official", "grok")
		return nil, errors.Join(
			write(filepath.Join(pkg, "package.json"), `{"name":"@xai-official/grok","version":"1.0.122"}`),
			write(filepath.Join(pkg, "bin", "grok-native"+exe), ""),
		)
	case name == "uv" && args[0] == "venv":
		return nil, os.MkdirAll(args[len(args)-1], 0o755)
	case name == "uv" && args[1] == "list":
		return []byte(f.outdated), nil
	case name == "uv" && args[1] == "install":
		venv := after("--python")
		site := filepath.Join(venv, "lib", "python3.14", "site-packages")
		if runtime.GOOS == "windows" {
			site = filepath.Join(venv, "Lib", "site-packages")
		}
		old, _ := filepath.Glob(filepath.Join(site, "mistral_vibe-*"))
		for _, dir := range old {
			_ = os.RemoveAll(dir)
		}
		return nil, errors.Join(
			write(filepath.Join(venv, venvBinDir(), "vibe-acp"+exe), ""),
			write(filepath.Join(venv, venvBinDir(), "vibe-app-server"+exe), ""),
			os.MkdirAll(filepath.Join(site, "mistral_vibe-"+f.vibeVersion+".dist-info"), 0o755),
		)
	}
	return nil, errors.New("unexpected command")
}

func newFakeInstallManager(t *testing.T) (*HarnessManager, *fakeInstaller) {
	t.Helper()
	for _, id := range []string{"grok", "vibe"} {
		t.Setenv(acp.OverrideEnv(id), "")
	}
	f := &fakeInstaller{vibeVersion: "3.2.9"}
	m := NewHarnessManager(t.TempDir(), nil)
	m.runCmd = f.run
	return m, f
}

func envValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == key {
			return v, true
		}
	}
	return "", false
}

func TestGrokLaunchIsolatesAccounts(t *testing.T) {
	m, _ := newFakeInstallManager(t)
	st, err := m.InstallHarness(context.Background(), "grok", "")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Installed || st.InstallKind != "npm" || !strings.Contains(st.Version, "1.0.122") && st.Version != "" {
		t.Errorf("status = %+v", st)
	}
	work, err := m.AddAccount("grok", "Work")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetAccountAPIKey("grok", work.ID, "xai-work"); err != nil {
		t.Fatal(err)
	}
	cfg, err := m.ResolveLaunch("grok", work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Args, []string{"--no-auto-update", "agent", "stdio"}) || !strings.HasPrefix(filepath.Base(cfg.Command), "grok-native") {
		t.Errorf("launch = %s %v", cfg.Command, cfg.Args)
	}
	if home, _ := envValue(cfg.Env, "GROK_HOME"); home != work.ConfigDir {
		t.Errorf("GROK_HOME = %q, want %q", home, work.ConfigDir)
	}
	if key, _ := envValue(cfg.Env, "XAI_API_KEY"); key != "xai-work" {
		t.Errorf("XAI_API_KEY = %q", key)
	}
	other, err := m.ResolveLaunch("grok", st.Accounts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := envValue(other.Env, "XAI_API_KEY"); leaked {
		t.Error("the default account got the key of another account")
	}
	if home, _ := envValue(other.Env, "GROK_HOME"); home != st.Accounts[0].ConfigDir {
		t.Errorf("default GROK_HOME = %q", home)
	}
}

func TestVibeInstallLaunchAndUpdate(t *testing.T) {
	if _, err := acp.Resolve("node", acp.FallbackDirs()); err != nil {
		t.Skip("node not found")
	}
	m, f := newFakeInstallManager(t)
	st, err := m.InstallHarness(context.Background(), "vibe", "")
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != "3.2.9" || st.InstallKind != "uv" || st.InstallPackage != "mistral-vibe" {
		t.Errorf("status = %+v", st)
	}
	venv := filepath.Join(st.InstallDir, "venv")
	want := []string{"uv venv --allow-existing --python 3.14 " + venv, "uv pip install --python " + venv + " mistral-vibe"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("commands = %q, want %q", f.calls, want)
	}

	def := st.Accounts[0]
	work, err := m.AddAccount("vibe", "Work")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetAccountAPIKey("vibe", work.ID, "mistral-work"); err != nil {
		t.Fatal(err)
	}
	cfg, err := m.ResolveLaunch("vibe", work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(cfg.Command), "node") || len(cfg.Args) != 2 ||
		filepath.Base(cfg.Args[0]) != "vibe-app-server-acp.mjs" || !strings.HasPrefix(filepath.Base(cfg.Args[1]), "vibe-app-server") {
		t.Errorf("launch = %s %v, want the bridge over vibe-app-server", cfg.Command, cfg.Args)
	}
	if script, err := os.ReadFile(cfg.Args[0]); err != nil || string(script) != string(vibeBridgeScript) {
		t.Errorf("the bridge was not written: %v", err)
	}
	// The process env comes before the machine-wide keyring in Vibe, so a saved key needs no switch.
	for key, want := range map[string]string{"VIBE_HOME": work.ConfigDir, "MISTRAL_API_KEY": "mistral-work", "VIBE_AUTH_MECHANISM": "api_key"} {
		if got, _ := envValue(cfg.Env, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if _, set := envValue(cfg.Env, "VIBE_TEST_DISABLE_KEYRING"); set {
		t.Error("VIBE_TEST_DISABLE_KEYRING is only for accounts without a saved key")
	}

	// Without a saved key Vibe would fall back to the key in the OS keyring, which every account shares. This variable
	// is a test switch of Vibe (checked with 3.2.9): if a later Vibe drops it, accounts are no longer isolated.
	cfg, err = m.ResolveLaunch("vibe", def.ID)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"VIBE_HOME": def.ConfigDir, "VIBE_TEST_DISABLE_KEYRING": "1", "VIBE_TOKEN_STORE": "file"} {
		if got, _ := envValue(cfg.Env, key); got != want {
			t.Errorf("default account: %s = %q, want %q", key, got, want)
		}
	}
	if _, leaked := envValue(cfg.Env, "MISTRAL_API_KEY"); leaked {
		t.Error("the default account got the key of another account")
	}

	f.outdated = "Using Python 3.14\n" + `[{"name":"httpx","latest_version":"9.9.9"},{"name":"mistral-vibe","version":"3.2.9","latest_version":"3.3.0"}]`
	infos := m.CheckHarnessUpdates(context.Background())
	if len(infos) != 1 || !infos[0].UpdateAvailable || infos[0].LatestVersion != "3.3.0" {
		t.Errorf("update check = %+v", infos)
	}
	f.vibeVersion = "3.3.0"
	res, err := m.UpdateHarness(context.Background(), "vibe")
	if err != nil {
		t.Fatal(err)
	}
	if res.NewVersion != "3.3.0" || !strings.HasSuffix(f.calls[len(f.calls)-1], "--upgrade mistral-vibe") {
		t.Errorf("update = %+v after %q", res, f.calls)
	}
	f.outdated = "[]"
	if infos := m.CheckHarnessUpdates(context.Background()); len(infos) != 1 || infos[0].UpdateAvailable {
		t.Errorf("update check when current = %+v", infos)
	}
}

func TestVibeInstallWithoutUV(t *testing.T) {
	empty := t.TempDir()
	for _, key := range []string{"PATH", "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
		t.Setenv(key, empty)
	}
	if _, err := acp.Resolve("uv", acp.FallbackDirs()); err == nil {
		t.Skip("uv is in a system directory")
	}
	_, err := NewHarnessManager(t.TempDir(), nil).InstallHarness(context.Background(), "vibe", "")
	if err == nil || !strings.Contains(err.Error(), "uv not found") || !strings.Contains(err.Error(), "https://docs.astral.sh/uv/") {
		t.Errorf("install without uv = %v, want a message that says how to get it", err)
	}
}

func TestVibeWithoutAppServerSaysSo(t *testing.T) {
	if _, _, err := (harnessTools{}).vibeBridgeLaunch(t.TempDir()); !errors.Is(err, ErrHarnessNotInstalled) {
		t.Errorf("err = %v, want ErrHarnessNotInstalled", err)
	}
}

func TestGrokAndVibeAuthProbes(t *testing.T) {
	for _, tc := range []struct {
		name, harness, file, body string
		ok                        bool
		detail                    string
	}{
		{"grok nothing", "grok", "", "", false, ""},
		{"grok login", "grok", "auth.json", `{"https://x.ai":{"auth_mode":"oidc","email":"a@example.com"}}`, true, "a@example.com"},
		{"grok login without email", "grok", "auth.json", `{"s":{"auth_mode":"web_login"}}`, true, "xAI login"},
		{"grok stored key", "grok", "auth.json", `{"s":{"auth_mode":"api_key"}}`, true, "api key"},
		{"grok logged out", "grok", "auth.json", `{}`, false, ""},
		{"vibe nothing", "vibe", "", "", false, ""},
		{"vibe key", "vibe", ".env", "FOO=1\nexport MISTRAL_API_KEY='abc'\n", true, "api key"},
		{"vibe empty key", "vibe", ".env", "MISTRAL_API_KEY=\n", false, ""},
		{"vibe sign-in", "vibe", "oidc_tokens.json", `{"access_token":"x"}`, true, "Mistral account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			probe := probeGrokAuth
			if tc.harness == "vibe" {
				probe = probeVibeAuth
			}
			if ok, detail := probe(dir); ok != tc.ok || detail != tc.detail {
				t.Errorf("probe = %v, %q; want %v, %q", ok, detail, tc.ok, tc.detail)
			}
		})
	}
}

func TestGrokLoginBeatsSavedKeyIsShown(t *testing.T) {
	m, _ := newFakeInstallManager(t)
	st, err := m.InstallHarness(context.Background(), "grok", "")
	if err != nil {
		t.Fatal(err)
	}
	acc := st.Accounts[0]
	if err := m.SetAccountAPIKey("grok", acc.ID, "xai-key"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acc.ConfigDir, "auth.json"), []byte(`{"s":{"auth_mode":"oidc"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, h := range m.ListHarnesses() {
		if h.ID == "grok" && !strings.Contains(h.Accounts[0].AuthDetail, "instead of the saved API key") {
			t.Errorf("auth detail = %q, want a note that the login is used", h.Accounts[0].AuthDetail)
		}
	}
}

func TestGrokAndVibeSignInUsesTheAccountDirectory(t *testing.T) {
	m, _ := newFakeInstallManager(t)
	var launched string
	m.openGUI = func(cmd string) error { launched = cmd; return nil }
	st, err := m.InstallHarness(context.Background(), "grok", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.LaunchAccountSignIn("grok", st.Accounts[0].ID); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"GROK_HOME=", "grok-native", " login", st.Accounts[0].ConfigDir} {
		if !strings.Contains(launched, part) {
			t.Errorf("Grok sign-in %q lacks %q", launched, part)
		}
	}

	r, id := newDesktopVibeRig(t, "ok")
	result, err := r.m.LaunchAccountSignIn("vibe", id)
	if err != nil || !result.Launched || result.Command != "" {
		t.Fatal("Vibe did not launch native sign-in")
	}
}

func TestStripHostAccountEnvDirsForGuests(t *testing.T) {
	got := stripHostAccountEnvDirs([]string{
		"GROK_HOME=/h", "VIBE_HOME=/h", "VIBE_TOKEN_STORE=file", "VIBE_TEST_DISABLE_KEYRING=1", "MISTRAL_API_KEY=k",
	})
	if !slices.Equal(got, []string{"MISTRAL_API_KEY=k"}) {
		t.Errorf("guest env = %v", got)
	}
}

func TestPublishedPrices(t *testing.T) {
	for _, tc := range []struct {
		harness, model  string
		in, out, cached float64
	}{
		{"grok", "grok-4.7", 2, 6, 0.5},
		{"grok", "grok-4.5", 2, 6, 0.3},
		{"vibe", "mistral-large-4-0", 0.7, 2.1, 0.07},
		{"vibe", "Mistral Large 4", 0.7, 2.1, 0.07},
		// Not published: 0, never the price of another model.
		{"grok", "grok-4.8", 0, 0, 0},
		{"grok", "default", 0, 0, 0},
		{"vibe", "devstral-x", 0, 0, 0},
	} {
		if in, out, cached := pricingPerMillion(tc.harness, tc.model); in != tc.in || out != tc.out || cached != tc.cached {
			t.Errorf("price of %s %s = %v, %v, %v", tc.harness, tc.model, in, out, cached)
		}
	}
}

func TestGrokEffortsPerModel(t *testing.T) {
	models := expandModelEfforts(&acp.SessionModelState{AvailableModels: []acp.ModelInfo{
		{ModelID: "grok-4.6", Name: "Grok 4.6", Efforts: []string{"low", "xhigh", "bogus"}},
		{ModelID: "plain", Name: "Plain"},
	}})
	var ids []string
	for _, m := range models.AvailableModels {
		ids = append(ids, m.ModelID)
	}
	if want := []string{"grok-4.6", "grok-4.6:low", "grok-4.6:xhigh", "plain"}; !slices.Equal(ids, want) {
		t.Errorf("models = %v, want %v", ids, want)
	}
}

func TestQuestionWaitForGrokAndVibe(t *testing.T) {
	// Vibe ends a tool call after 60s by default, so ask_question has to return "pending" before that.
	for _, harness := range []string{"grok", "vibe"} {
		if got := questionWaitFor(harness); got != 45*time.Second {
			t.Errorf("questionWaitFor(%s) = %v, want 45s", harness, got)
		}
	}
}
