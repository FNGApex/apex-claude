package shell

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"apex/internal/swarm"
)

//go:embed vibe_app_server_acp.mjs
var vibeBridgeScript []byte

// vibeBridgeLaunch returns the command for a managed Mistral Vibe session: ApexCode's ACP bridge over the app server
// of the installed Vibe. Vibe also has an ACP server of its own (`vibe-acp`), but that one cannot steer a running turn.
// WSL, SSH and sandbox guests use it, because the bridge is not copied there. Grok Build needs no bridge.
func (t harnessTools) vibeBridgeLaunch(installDir string) (command string, args []string, err error) {
	server := vibeServerPath(installDir)
	if server == "" {
		return "", nil, fmt.Errorf("%w: Mistral Vibe has no vibe-app-server; update it in Settings → Models", ErrHarnessNotInstalled)
	}
	node, err := t.node()
	if err != nil {
		return "", nil, fmt.Errorf("node runtime not found for the Mistral Vibe bridge: %w", err)
	}
	bridge := filepath.Join(installDir, "vibe-app-server-acp.mjs")
	if existing, rErr := os.ReadFile(bridge); rErr != nil || !bytes.Equal(existing, vibeBridgeScript) {
		if err := writeFileAtomic(bridge, vibeBridgeScript, 0o755); err != nil {
			return "", nil, fmt.Errorf("write the Mistral Vibe bridge: %w", err)
		}
	}
	return node, []string{bridge, server}, nil
}

func vibeServerPath(installDir string) string {
	return resolveManagedBin(installDir, filepath.Join("venv", venvBinDir(), "vibe-app-server"))
}

// grokLogin reports whether $GROK_HOME/auth.json holds an account login, and its email if there is one. The file maps
// a scope to a credential. Anything that is not clearly an API key counts as a login.
func grokLogin(grokHome string) (login bool, email string) {
	if grokHome == "" {
		return false, ""
	}
	data, err := os.ReadFile(filepath.Join(grokHome, "auth.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, ""
	}
	if err == nil && len(bytes.TrimSpace(data)) == 0 {
		return false, ""
	}
	var entries map[string]struct {
		AuthMode string `json:"auth_mode"`
		Email    string `json:"email"`
	}
	if err != nil || json.Unmarshal(data, &entries) != nil {
		return true, ""
	}
	for _, e := range entries {
		if e.AuthMode != "api_key" {
			login = true
			email = firstNonEmpty(email, e.Email)
		}
	}
	return login, email
}

func probeGrokAuth(accDir string) (bool, string) {
	if login, email := grokLogin(accDir); login {
		return true, firstNonEmpty(email, "xAI login")
	}
	if data, err := os.ReadFile(filepath.Join(accDir, "auth.json")); err == nil && bytes.Contains(data, []byte("api_key")) {
		return true, "api key"
	}
	return false, ""
}

// vibeAccountEnv keeps the credentials of a Mistral Vibe account in its own directory. Vibe stores a key entered in its
// setup in one OS keyring entry for the whole machine, so every account without its own key would share it. The only
// switch for that is VIBE_TEST_DISABLE_KEYRING, which makes Vibe use $VIBE_HOME/.env (checked with vibe 3.2.9). An
// account with a key saved in ApexCode does not need it: Vibe reads MISTRAL_API_KEY from the environment first.
func vibeAccountEnv(accDir string) []string {
	env := []string{"VIBE_HOME=" + accDir, "VIBE_TOKEN_STORE=file"}
	if strings.TrimSpace(readAccountEnvFile(accDir)["MISTRAL_API_KEY"]) == "" {
		env = append(env, "VIBE_TEST_DISABLE_KEYRING=1")
	}
	return env
}

func probeVibeAuth(accDir string) (bool, string) {
	if data, err := os.ReadFile(filepath.Join(accDir, "oidc_tokens.json")); err == nil && len(bytes.TrimSpace(data)) > 2 {
		return true, "Mistral account"
	}
	data, err := os.ReadFile(filepath.Join(accDir, ".env"))
	if err != nil {
		return false, ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, val, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "=")
		if ok && strings.TrimSpace(key) == "MISTRAL_API_KEY" && strings.Trim(strings.TrimSpace(val), `"'`) != "" {
			return true, "api key"
		}
	}
	return false, ""
}

// desktopVibeLogins tracks local attempts through process cleanup and model
// discovery. Never wait for a login with the manager's registry mutex held.
type desktopVibeLogins struct {
	mu                                   sync.Mutex
	closed                               bool
	active                               map[string]*desktopVibeLogin
	timeout, promptTimeout, pollInterval time.Duration // shortened by tests
}

type desktopVibeLogin struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (v *desktopVibeLogins) cancelAccount(id string) {
	v.mu.Lock()
	login := v.active[id]
	v.mu.Unlock()
	if login != nil {
		login.cancel()
		<-login.done
	}
}

func (v *desktopVibeLogins) shutdown() {
	v.mu.Lock()
	v.closed = true
	var pending []*desktopVibeLogin
	for _, login := range v.active {
		login.cancel()
		pending = append(pending, login)
	}
	v.mu.Unlock()
	for _, login := range pending {
		<-login.done
	}
}

func (m *HarnessManager) launchVibeSignIn(id, dir string) (SignInResult, error) {
	if m.daemon || dir == "" || m.openURL == nil {
		return SignInResult{Detail: loginNotStarted}, nil
	}
	v := &m.vibeLogins
	v.mu.Lock()
	if v.closed || v.active[id] != nil {
		v.mu.Unlock()
		return SignInResult{}, ErrAccountBusy
	}
	ctx, cancel := context.WithCancel(context.Background())
	login := &desktopVibeLogin{cancel: cancel, done: make(chan struct{})}
	if v.active == nil {
		v.active = make(map[string]*desktopVibeLogin)
	}
	v.active[id] = login
	v.mu.Unlock()

	finish := func() {
		cancel()
		v.mu.Lock()
		delete(v.active, id)
		close(login.done)
		v.mu.Unlock()
	}
	fl, err := m.lockAccount("vibe", id, 0)
	if err != nil {
		finish()
		return SignInResult{}, err
	}
	if err := m.prepareAccountSignInContext(ctx, "vibe", id); err != nil {
		fl.Release()
		finish()
		return SignInResult{}, fmt.Errorf("account directory: %w", err)
	}
	if m.installIncomplete("vibe") {
		fl.Release()
		finish()
		return SignInResult{}, errHarnessQuarantined
	}

	// Only the initial result goes to Settings. Never publish or persist
	// the device code, the page or an error returned by the URL opener.
	ready := make(chan SignInResult, 1)
	go func() {
		defer finish()
		defer fl.Release()
		m.runVibeSignIn(ctx, id, dir, ready)
	}()
	result := <-ready
	if !result.Launched {
		<-login.done
	}
	return result, nil
}

func (m *HarnessManager) runVibeSignIn(ctx context.Context, id, dir string, ready chan<- SignInResult) {
	tools := m.hostTools()
	bin, args, env := tools.loginCommand(m.installDir("vibe"), "vibe", "", dir)
	if bin == "" || ctx.Err() != nil {
		ready <- SignInResult{Detail: loginNotStarted}
		return
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = tools.loginEnviron(env)
	v := &m.vibeLogins
	login := vibeLogin{
		stop: ctx.Done(), browser: true,
		timeout: cmp.Or(v.timeout, loginTimeout), promptTimeout: cmp.Or(v.promptTimeout, 20*time.Second),
		pollInterval: cmp.Or(v.pollInterval, 2*time.Second),
	}
	opened := false
	login.present = func(page, code string, _ time.Duration) bool {
		if ctx.Err() != nil || m.openURL(page) != nil {
			return false
		}
		opened = true
		detail := "Complete sign-in in your browser"
		if code != "" {
			detail = "Enter this code in your browser: " + code
		}
		ready <- SignInResult{Launched: true, Detail: detail}
		return true
	}
	ok, msg := login.run(cmd)
	if !opened {
		if msg == loginNoPrompt {
			msg = "Could not open a trusted Mistral sign-in page. Check your browser or update Vibe."
		}
		ready <- SignInResult{Detail: msg}
		return
	}
	if !ok || ctx.Err() != nil || !savedLogin("vibe", dir) {
		return
	}
	if authenticated, _ := probeVibeAuth(dir); !authenticated {
		return
	}
	m.emitChanged()
	discoverCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, _ = m.DiscoverModels(discoverCtx, "vibe", id)
}

// buildEnvSignInCommand runs the harness's own sign-in with the account's environment.
func buildEnvSignInCommand(spec harnessSpec, installDir, binPath, accDir string) string {
	bin := firstNonEmpty(binPath, resolveManagedBin(installDir, spec.binRelPath))
	if bin == "" {
		return spec.signInCmd
	}
	_, args, _ := strings.Cut(spec.signInCmd, " ")
	env := accountEnvPairs(spec.id, accDir)
	parts := make([]string, 0, len(env)+1)
	if runtime.GOOS == "windows" {
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			parts = append(parts, "$env:"+k+"="+psQuote(v))
		}
		return strings.Join(append(parts, "& "+psQuote(bin)+" "+args), "; ")
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		parts = append(parts, k+"="+shellQuote(v))
	}
	return strings.Join(append(parts, shellQuote(bin)+" "+args), " ")
}

// uvPythonVersion is the Python that Mistral's install guide for Vibe names. uv downloads it if it is missing.
const uvPythonVersion = "3.14"

func uvVenvDir(installDir string) string { return filepath.Join(installDir, "venv") }

// installUVPackage installs a harness from PyPI into its own virtual environment. uv itself is never installed.
func (m *HarnessManager) installUVPackage(ctx context.Context, spec harnessSpec, dir string, upgrade bool) (string, error) {
	run := func(args ...string) error {
		out, err := m.runCmd(ctx, "uv", args...)
		if err != nil {
			if msg := strings.TrimSpace(string(out)); msg != "" {
				return fmt.Errorf("uv %s for %s failed: %w (%s)", args[0], spec.pyPackage, err, msg)
			}
			return fmt.Errorf("uv %s for %s failed: %w", args[0], spec.pyPackage, err)
		}
		return nil
	}
	venv := uvVenvDir(dir)
	host, remote := ctx.Value(hostInstallKey{}).(hostInstall)
	if err := run("venv", "--allow-existing", "--python", uvPythonVersion, venv); err != nil {
		// Daemon uv output is discarded. Give setup guidance for this step
		// only, preserving specific prerequisites from the command builder.
		var safe swarm.HarnessError
		if remote && ctx.Err() == nil && !errors.As(err, &safe) {
			return "", swarm.HarnessInstallNeedsPython
		}
		return "", err
	}
	python := venv
	if remote {
		// pip can execute Python before the final install validation. Pin
		// the exact interpreter checked here instead of asking uv to find it.
		if host.check() != nil {
			return "", swarm.HarnessInstallPermissions
		}
		if !validateVibeInterpreter(dir) {
			return "", swarm.HarnessInstallNeedsPython
		}
		python = filepath.Join(dir, vibeInterpreterRel())
	}
	install := []string{"pip", "install", "--python", python}
	if upgrade {
		install = append(install, "--upgrade")
	}
	if err := run(append(install, spec.pyPackage)...); err != nil {
		return "", err
	}
	binPath := resolveManagedBin(dir, spec.binRelPath)
	if binPath == "" {
		return "", fmt.Errorf("installed package missing binary under %s", filepath.Join(dir, spec.binRelPath))
	}
	return binPath, nil
}

// readPyPackageVersion reads the version from the package's dist-info directory in the virtual environment. Running
// the CLI for it would be slow, and `vibe-acp --version` does not start with the version.
func readPyPackageVersion(installDir, pyPackage string) string {
	if installDir == "" || pyPackage == "" {
		return ""
	}
	prefix := strings.ReplaceAll(pyPackage, "-", "_") + "-"
	for _, lib := range []string{
		filepath.Join("Lib", "site-packages"),              // Windows
		filepath.Join("lib", "python3.*", "site-packages"), // elsewhere
	} {
		found, _ := filepath.Glob(filepath.Join(uvVenvDir(installDir), lib, prefix+"*.dist-info"))
		if len(found) > 0 {
			return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(found[0]), prefix), ".dist-info")
		}
	}
	return ""
}

// latestPyPackageVersion asks uv for a newer version of the installed package. It returns installed when there is none.
func (m *HarnessManager) latestPyPackageVersion(ctx context.Context, installDir, pyPackage, installed string) (string, error) {
	out, err := m.runCmd(ctx, "uv", "pip", "list", "--outdated", "--format", "json", "--python", uvVenvDir(installDir))
	if err != nil {
		return "", err
	}
	// uv may print notes on stderr before the list.
	start := bytes.IndexByte(out, '[')
	if start < 0 {
		return "", fmt.Errorf("unexpected uv output %q", strings.TrimSpace(string(out)))
	}
	var pkgs []struct {
		Name          string `json:"name"`
		LatestVersion string `json:"latest_version"`
	}
	if err := json.NewDecoder(bytes.NewReader(out[start:])).Decode(&pkgs); err != nil {
		return "", err
	}
	for _, p := range pkgs {
		if p.Name == pyPackage {
			return p.LatestVersion, nil
		}
	}
	return installed, nil
}
