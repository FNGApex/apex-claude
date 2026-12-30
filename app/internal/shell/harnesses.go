package shell

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"apex/app/internal/acp"
	"apex/internal/privatefs"
	"apex/internal/store"
	"apex/internal/swarm"
)

//go:embed claude_sdk_acp.mjs
var claudeSDKBridgeScript []byte

const claudeSDKPackageJSON = "{\"name\":\"apexcode-claude-sdk\",\"private\":true,\"type\":\"module\"}\n"

func ensureNPMDirPackageJSON(dir, pkgName string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	pkgPath := filepath.Join(dir, "package.json")
	if _, err := os.Stat(pkgPath); err != nil {
		payload := fmt.Sprintf("{\"name\":%q,\"private\":true}\n", pkgName)
		if wErr := writeFileAtomic(pkgPath, []byte(payload), 0o644); wErr != nil {
			return fmt.Errorf("write package.json: %w", wErr)
		}
	}
	return nil
}

func codexACPIndexPath(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "node_modules", "@agentclientprotocol", "codex-acp", "dist", "index.js")
}

func resolveManagedClaudeCLI(installDir string) string {
	if installDir == "" {
		return ""
	}
	binName := "claude"
	var pkgNames []string
	switch runtime.GOOS {
	case "darwin":
		if runtime.GOARCH == "arm64" {
			pkgNames = []string{"claude-agent-sdk-darwin-arm64"}
		} else {
			pkgNames = []string{"claude-agent-sdk-darwin-x64"}
		}
	case "linux":
		if runtime.GOARCH == "arm64" {
			pkgNames = []string{"claude-agent-sdk-linux-arm64", "claude-agent-sdk-linux-arm64-musl"}
		} else {
			pkgNames = []string{"claude-agent-sdk-linux-x64", "claude-agent-sdk-linux-x64-musl"}
		}
	case "windows":
		binName = "claude.exe"
		if runtime.GOARCH == "arm64" {
			pkgNames = []string{"claude-agent-sdk-win32-arm64"}
		} else {
			pkgNames = []string{"claude-agent-sdk-win32-x64"}
		}
	}
	for _, pkg := range pkgNames {
		p := filepath.Join(installDir, "node_modules", "@anthropic-ai", pkg, binName)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// resolveRealPath resolves symlinks (and NTFS directory junctions on Windows)
// and normalizes the resulting path. Missing paths or resolution errors fail closed.
func resolveRealPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" {
		return filepath.EvalSymlinks(abs)
	}
	// On Go 1.23+ on Windows, os.Lstat reports NTFS directory junctions with ModeIrregular
	// rather than ModeSymlink, causing filepath.EvalSymlinks to fail when traversing them or
	// leave a trailing junction unresolved. Resolve symlinks and junctions explicitly, then
	// normalize volume and casing via filepath.EvalSymlinks.
	cur := filepath.Clean(abs)
	for hops := 0; hops < 64; hops++ {
		vol := filepath.VolumeName(cur)
		rest := strings.TrimPrefix(cur[len(vol):], string(os.PathSeparator))
		if rest == "" {
			return filepath.EvalSymlinks(cur)
		}
		parts := strings.Split(rest, string(os.PathSeparator))
		prefix := vol + string(os.PathSeparator)
		rewritten := false
		for i, part := range parts {
			if part == "" || part == "." {
				continue
			}
			prefix = filepath.Join(prefix, part)
			fi, err := os.Lstat(prefix)
			if err != nil {
				return "", err
			}
			if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				target, rErr := os.Readlink(prefix)
				if rErr != nil {
					return "", rErr
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(prefix), target)
				}
				tail := parts[i+1:]
				if len(tail) > 0 {
					cur = filepath.Clean(filepath.Join(append([]string{target}, tail...)...))
				} else {
					cur = filepath.Clean(target)
				}
				rewritten = true
				break
			}
		}
		if !rewritten {
			return filepath.EvalSymlinks(cur)
		}
	}
	return "", errors.New("too many symlink or junction hops")
}

// isWithinResolvedDir resolves symlinks on both dir and target and reports whether
// target stays strictly inside dir. Missing paths or resolution errors fail closed.
func isWithinResolvedDir(dir, target string) bool {
	if dir == "" || target == "" {
		return false
	}
	resolvedDir, err := resolveRealPath(dir)
	if err != nil {
		return false
	}
	resolvedTarget, err := resolveRealPath(target)
	if err != nil {
		return false
	}
	resolvedDir, err = filepath.Abs(filepath.Clean(resolvedDir))
	if err != nil {
		return false
	}
	resolvedTarget, err = filepath.Abs(filepath.Clean(resolvedTarget))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(resolvedDir, resolvedTarget)
	if err != nil {
		return false
	}
	return rel != "" && rel != "." && filepath.IsLocal(rel)
}

func resolveClaudeCLI(installDir string) string {
	return harnessTools{}.resolveClaudeCLI(installDir)
}

func (t harnessTools) resolveClaudeCLI(installDir string) string {
	// Prefer the version-matched native binary bundled inside @anthropic-ai/claude-agent-sdk
	// so sign-in, auth status, and logout stay consistent with the managed SDK runtime.
	if managed := resolveManagedClaudeCLI(installDir); managed != "" || t.trusted != nil {
		if managed != "" {
			if !t.canUseProgram(installDir, managed) {
				return ""
			}
			if testing.Testing() && !isWithinResolvedDir(installDir, managed) {
				return ""
			}
		}
		return managed
	}
	if p, err := lookupHostCLI("claude"); err == nil {
		return p
	}
	return ""
}

func resolveCodexCLI(installDir string) (string, []string) {
	return harnessTools{}.resolveCodexCLI(installDir)
}

func codexCLIPath(installDir string) string {
	return filepath.Join(installDir, "node_modules", "@openai", "codex", "bin", "codex.js")
}

func (t harnessTools) resolveCodexCLI(installDir string) (string, []string) {
	if installDir != "" {
		codexJS := codexCLIPath(installDir)
		if st, err := os.Stat(codexJS); err == nil && !st.IsDir() {
			if testing.Testing() && !isWithinResolvedDir(installDir, codexJS) {
				return "", nil
			}
			if nodePath, nErr := t.node(); nErr == nil {
				if !t.canUseProgram(installDir, codexJS) {
					return "", nil
				}
				return nodePath, []string{codexJS}
			}
			if t.trusted != nil {
				return "", nil
			}
		}
		if managedBin := resolveManagedBin(installDir, filepath.Join("node_modules", ".bin", "codex")); managedBin != "" {
			if !t.canUseProgram(installDir, managedBin) {
				return "", nil
			}
			if testing.Testing() && !isWithinResolvedDir(installDir, managedBin) {
				return "", nil
			}
			return managedBin, nil
		}
	}
	if t.trusted != nil {
		return "", nil
	}
	if p, err := lookupHostCLI("codex"); err == nil {
		return p, nil
	}
	return "", nil
}

func claudeSDKEntryPath(dir string) string {
	return filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-agent-sdk", "sdk.mjs")
}

func isClaudeSDKInstalled(dir string) bool {
	if dir == "" {
		return false
	}
	if st, err := os.Stat(claudeSDKEntryPath(dir)); err != nil || st.IsDir() {
		return false
	}
	if st, err := os.Stat(filepath.Join(dir, "claude-sdk-acp.mjs")); err != nil || st.IsDir() {
		return false
	}
	return true
}

func ensureClaudeSDKBridge(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	pkgPath := filepath.Join(dir, "package.json")
	if _, err := os.Stat(pkgPath); err != nil {
		if wErr := writeFileAtomic(pkgPath, []byte(claudeSDKPackageJSON), 0o644); wErr != nil {
			return "", fmt.Errorf("write package.json: %w", wErr)
		}
	}
	bridgePath := filepath.Join(dir, "claude-sdk-acp.mjs")
	if existing, err := os.ReadFile(bridgePath); err != nil || !bytes.Equal(existing, claudeSDKBridgeScript) {
		if wErr := writeFileAtomic(bridgePath, claudeSDKBridgeScript, 0o755); wErr != nil {
			return "", fmt.Errorf("write claude-sdk-acp.mjs: %w", wErr)
		}
	}
	return bridgePath, nil
}

// testHostCLI stands in for the lookup of claude and codex on this machine. Only a test sets it.
var testHostCLI func(name string) (string, error)

var errHostCLIInTest = errors.New("a test must not use the claude or codex of this machine")

// lookupHostCLI finds the claude or codex that the operator installed. A test gets none, since it could change their
// logins: it brings a managed one, or its own lookup.
func lookupHostCLI(name string) (string, error) {
	if !testing.Testing() {
		return acp.Resolve(name, acp.FallbackDirs())
	}
	if testHostCLI == nil {
		return "", errHostCLIInTest
	}
	return testHostCLI(name)
}

// EventHarnessesChanged broadcasts updated managed harness & multi-account state across windows.
const EventHarnessesChanged = "harnesses:changed"

// Managed harness errors.
var (
	ErrUnknownHarness      = errors.New("unknown harness")
	ErrHarnessNotInstalled = errors.New("harness not installed")
	ErrUnknownAccount      = errors.New("unknown account")
	ErrEmptyAccountLabel   = errors.New("account label cannot be empty")
)

// HarnessAccount is one isolated account profile under a managed harness.
type HarnessAccount struct {
	ID         string `json:"id"`
	Harness    string `json:"harness"`
	Label      string `json:"label"`
	ConfigDir  string `json:"configDir"`
	AuthStatus string `json:"authStatus"` // "ready" | "auth-needed"
	AuthDetail string `json:"authDetail,omitempty"`
	HasAPIKey  bool   `json:"hasApiKey"`
	Active     bool   `json:"active"`
	CreatedAt  string `json:"createdAt"`
}

// ManagedHarnessStatus describes one harness's managed installation, install spec, and accounts.
type ManagedHarnessStatus struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Badge           string           `json:"badge"`
	InstallKind     string           `json:"installKind"` // "npm" | "claude-sdk" | "uv" | "binary"
	InstallPackage  string           `json:"installPackage,omitempty"`
	InstallSummary  string           `json:"installSummary"`
	InstallDir      string           `json:"installDir"`
	Installed       bool             `json:"installed"`
	BinPath         string           `json:"binPath,omitempty"`
	Version         string           `json:"version,omitempty"`
	DetectedSource  string           `json:"detectedSource,omitempty"` // for binary-adopt harnesses like agy
	AuthEnvKey      string           `json:"authEnvKey"`
	ActiveAccountID string           `json:"activeAccountId,omitempty"`
	Accounts        []HarnessAccount `json:"accounts"`
}

// SignInResult reports how an interactive account sign-in was launched.
type SignInResult struct {
	Launched bool   `json:"launched"`
	Command  string `json:"command"`
	Detail   string `json:"detail"`
}

type harnessSpec struct {
	id             string
	name           string
	badge          string
	installKind    string // "npm", "claude-sdk", "uv" or "binary"
	npmPackage     string
	pyPackage      string // PyPI package of a "uv" install
	binRelPath     string
	defaultArgs    []string
	authEnvKey     string
	signInCmd      string
	sourceBinNames []string
}

var managedHarnessSpecs = []harnessSpec{
	{
		id:             "agy",
		name:           "Antigravity",
		badge:          "AGY",
		installKind:    "binary",
		binRelPath:     "agy",
		defaultArgs:    []string{"acp", "--stdio"},
		authEnvKey:     "ANTIGRAVITY_API_KEY",
		signInCmd:      "agy login",
		sourceBinNames: []string{"agy"},
	},
	{
		id:          "claude",
		name:        "Claude Code",
		badge:       "CLD",
		installKind: "claude-sdk",
		npmPackage:  "@anthropic-ai/claude-agent-sdk",
		binRelPath:  "claude-sdk-acp.mjs",
		authEnvKey:  "ANTHROPIC_API_KEY",
		signInCmd:   "claude auth login",
	},
	{
		id:          "codex",
		name:        "Codex",
		badge:       "CDX",
		installKind: "npm",
		npmPackage:  "@agentclientprotocol/codex-acp",
		binRelPath:  filepath.Join("node_modules", ".bin", "codex-acp"),
		authEnvKey:  "OPENAI_API_KEY",
		signInCmd:   "codex login",
	},
	{
		id:          "grok",
		name:        "Grok Build",
		badge:       "GRK",
		installKind: "npm",
		npmPackage:  "@xai-official/grok",
		binRelPath:  filepath.Join("node_modules", "@xai-official", "grok", "bin", "grok-native"),
		defaultArgs: []string{"--no-auto-update", "agent", "stdio"},
		authEnvKey:  "XAI_API_KEY",
		signInCmd:   "grok login",
	},
	{
		id:          "vibe",
		name:        "Mistral Vibe",
		badge:       "VIB",
		installKind: "uv",
		pyPackage:   "mistral-vibe",
		binRelPath:  filepath.Join("venv", venvBinDir(), "vibe-acp"),
		authEnvKey:  "MISTRAL_API_KEY",
	},
}

func venvBinDir() string {
	if runtime.GOOS == "windows" {
		return "Scripts"
	}
	return "bin"
}

func specByID(id string) (harnessSpec, bool) {
	if id == "" {
		id = acp.DefaultAgent
	}
	for _, s := range managedHarnessSpecs {
		if s.id == id {
			return s, true
		}
	}
	return harnessSpec{}, false
}

type persistedAccount struct {
	ID        string `json:"id"`
	Harness   string `json:"harness"`
	Label     string `json:"label"`
	CreatedAt string `json:"createdAt"`
}

type persistedHarnessInstall struct {
	Installed   bool   `json:"installed"`
	BinPath     string `json:"binPath,omitempty"`
	Version     string `json:"version,omitempty"`
	InstalledAt string `json:"installedAt,omitempty"`
	Nonce       string `json:"installNonce,omitempty"`
}

type harnessRegistryFile struct {
	Version        int                                `json:"version"`
	NextAccountID  int                                `json:"nextAccountId"`
	Installs       map[string]persistedHarnessInstall `json:"installs"`
	ActiveAccounts map[string]string                  `json:"activeAccounts"`
	Accounts       []persistedAccount                 `json:"accounts"`
}

// check refuses a file that this version did not write whole. Taking it for a registry without accounts would hand their
// directories to new ones.
func (f *harnessRegistryFile) check() error {
	if f.Version != 1 {
		return fmt.Errorf("the harness registry has version %d, not 1", f.Version)
	}
	seen := map[string]bool{}
	for _, a := range f.Accounts {
		key := a.Harness + "/" + a.ID
		if a.Harness == "" || a.ID == "" || a.ID != filepath.Base(a.ID) || a.ID == "." || a.ID == ".." || seen[key] {
			return errors.New("the harness registry has an invalid or repeated account")
		}
		seen[key] = true
	}
	for harness, id := range f.ActiveAccounts {
		if id != "" && !seen[harness+"/"+id] {
			return errors.New("the default account of a harness is missing in the harness registry")
		}
	}
	return nil
}

// HarnessManager owns ApexCode-managed harness installations and isolated per-harness account profiles.
type HarnessManager struct {
	stateDir      string
	root          string
	emitter       Emitter
	now           func() time.Time
	runCmd        func(ctx context.Context, name string, args ...string) ([]byte, error)
	openGUI       func(cmd string) error
	probeAuth     func(harnessID, accDir string) (bool, string)
	probeModels   func(ctx context.Context, cfg acp.AgentConfig) (*acp.SessionModelState, error)
	trustToolPath func(string) bool // test override for host tool discovery
	unlinkMarker  func(string) error
	daemon        bool // set when serving HarnessLogins
	openURL       func(string) error
	vibeLogins    desktopVibeLogins

	mu              sync.Mutex
	hostOS          string // runtime.GOOS; tests set another
	registryData    []byte // the registry.json that the fields below were loaded from or saved to
	nextAccountID   int
	installs        map[string]persistedHarnessInstall
	activeAccounts  map[string]string
	accounts        []persistedAccount
	discoveryCancel context.CancelFunc
	discoveryDone   chan struct{}
}

// NewHarnessManager creates a HarnessManager rooted at <stateDir>/harnesses (or memory-only if stateDir is empty).
func NewHarnessManager(stateDir string, emitter Emitter) *HarnessManager {
	return NewHarnessManagerWithRepairBudget(stateDir, emitter, privatefs.NewRepairBudget(context.Background()))
}

// NewHarnessManagerWithRepairBudget uses repairs only during construction.
func NewHarnessManagerWithRepairBudget(stateDir string, emitter Emitter, repairs *privatefs.RetryBudget) *HarnessManager {
	cleanStateDir := strings.TrimSpace(stateDir)
	root := ""
	if cleanStateDir != "" {
		root = filepath.Join(cleanStateDir, "harnesses")
	}
	m := &HarnessManager{
		stateDir:       cleanStateDir,
		root:           root,
		emitter:        emitter,
		now:            time.Now,
		runCmd:         defaultRunCmd,
		unlinkMarker:   os.Remove,
		openGUI:        defaultLaunchTerminal,
		openURL:        openInBrowser,
		installs:       map[string]persistedHarnessInstall{},
		activeAccounts: map[string]string{},
	}
	m.probeAuth = m.defaultProbeAccountAuth
	m.hostOS = runtime.GOOS
	m.repairHarnessPrivacy(repairs)
	m.load()
	return m
}

func defaultRunCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	if install, ok := ctx.Value(hostInstallKey{}).(hostInstall); ok {
		return nil, runHostInstaller(ctx, install.ownDir, name, args...)
	}
	path, err := acp.Resolve(name, acp.FallbackDirs())
	if err != nil {
		if name == "npm" || name == "node" {
			return nil, fmt.Errorf("%s not found (install Node.js from https://nodejs.org or via Homebrew): %w", name, err)
		}
		if name == "uv" {
			return nil, fmt.Errorf("uv not found; install it from https://docs.astral.sh/uv/getting-started/installation/ and try again: %w", err)
		}
		return nil, err
	}
	var extraDirs []string
	if d := filepath.Dir(path); d != "" && d != "." {
		extraDirs = append(extraDirs, d)
	}
	if nodePath, nErr := acp.Resolve("node", acp.FallbackDirs()); nErr == nil {
		if nd := filepath.Dir(nodePath); nd != "" && nd != "." {
			extraDirs = append(extraDirs, nd)
		}
	}
	cmd := exec.CommandContext(ctx, path, args...)
	hideWindow(cmd)
	cmd.Env = append(acp.EnrichedEnviron(extraDirs...), "CI=1", "NO_COLOR=1")
	return cmd.CombinedOutput()
}

func defaultLaunchTerminal(shellCmd string) error {
	switch runtime.GOOS {
	case "darwin":
		escaped := strings.ReplaceAll(shellCmd, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		script := fmt.Sprintf(`tell application "Terminal"
activate
do script "%s"
end tell`, escaped)
		return exec.Command("osascript", "-e", script).Start()
	case "windows":
		shellExe := "powershell.exe"
		if p, err := exec.LookPath("pwsh"); err == nil {
			shellExe = p
		}
		encoded := encodePowerShellCommand(shellCmd)
		launcher := fmt.Sprintf("Start-Process -FilePath %s -ArgumentList @('-NoExit','-EncodedCommand','%s')", psQuote(shellExe), encoded)
		cmd := exec.Command(shellExe, "-NoProfile", "-WindowStyle", "Hidden", "-Command", launcher)
		hideWindow(cmd)
		return cmd.Start()
	default:
		return fmt.Errorf("automatic terminal launch is supported on macOS and Windows; run the command in your terminal")
	}
}

func encodePowerShellCommand(script string) string {
	u16 := utf16.Encode([]rune(script))
	buf := make([]byte, len(u16)*2)
	for i, v := range u16 {
		buf[i*2] = byte(v)
		buf[i*2+1] = byte(v >> 8)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

func resolveManagedBin(dir, relPath string) string {
	if dir == "" || relPath == "" {
		return ""
	}
	base := filepath.Join(dir, relPath)
	candidates := []string{base}
	if runtime.GOOS == "windows" && filepath.Ext(base) == "" {
		// Prefer executable extensions on Windows (.cmd for npm shims, .exe for native binaries).
		candidates = []string{base + ".exe", base + ".cmd", base + ".bat", base}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func (m *HarnessManager) downloadManagedBinary(ctx context.Context, spec harnessSpec, dir string) error {
	if spec.id != "agy" {
		return fmt.Errorf("%s binary not found; provide a local path to install", spec.id)
	}
	if runtime.GOOS == "windows" {
		// Remove any existing agy.exe in the managed folder so the official installer performs a fresh install.
		_ = os.Remove(filepath.Join(dir, "agy.exe"))
		shellExe := "powershell.exe"
		if ctx.Value(hostInstallKey{}) == nil {
			if p, err := exec.LookPath("pwsh"); err == nil {
				shellExe = p
			}
		}
		psScript := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$tmp = Join-Path $env:TEMP ('agy-install-' + [guid]::NewGuid().ToString('N') + '.ps1')
try {
  Invoke-WebRequest -UseBasicParsing -Uri 'https://antigravity.google/cli/install.ps1' -OutFile $tmp
  & $tmp -d %s
} finally {
  Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
}`, psQuote(dir))
		out, err := m.runCmd(ctx, shellExe, "-NoProfile", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encodePowerShellCommand(psScript))
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return fmt.Errorf("Antigravity CLI install failed: %w (%s)", err, msg)
			}
			return fmt.Errorf("Antigravity CLI install failed: %w", err)
		}
		return nil
	}
	cmdStr := fmt.Sprintf("curl -fsSL https://antigravity.google/cli/install.sh | bash -s -- --dir %s", shellQuote(dir))
	out, err := m.runCmd(ctx, "sh", "-c", cmdStr)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("Antigravity CLI install failed: %w (%s)", err, msg)
		}
		return fmt.Errorf("Antigravity CLI install failed: %w", err)
	}
	return nil
}

func (m *HarnessManager) registryPath() string {
	if m.root == "" {
		return ""
	}
	return filepath.Join(m.root, "registry.json")
}

func (m *HarnessManager) installDir(harnessID string) string {
	if m.root == "" {
		return ""
	}
	return filepath.Join(m.root, "bin", harnessID)
}

func (m *HarnessManager) accountDir(harnessID, accountID string) string {
	if m.root == "" {
		return ""
	}
	return filepath.Join(m.root, "accounts", harnessID, accountID)
}

func (m *HarnessManager) resolveAccountDir(harnessID, accountID string) string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncLocked()
	if accountID == "" {
		accountID = m.activeAccounts[harnessID]
	}
	if accountID == "" {
		return ""
	}
	for _, a := range m.accounts {
		if a.Harness == harnessID && a.ID == accountID {
			if m.daemon && m.checkHostAccount(harnessID, accountID) != nil {
				return ""
			}
			return m.accountDir(harnessID, a.ID)
		}
	}
	return ""
}

func (m *HarnessManager) load() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncLocked()
}

// syncLocked loads registry.json if another process changed it: the desktop app and apex-swarmd can share a state
// directory, and each has its own HarnessManager. If the file cannot be read, the last known state stays.
func (m *HarnessManager) syncLocked() { _ = m.reloadLocked() }

// reloadLocked is syncLocked for whatever depends on which accounts exist now: the last known state is only good enough
// to look at.
func (m *HarnessManager) reloadLocked() error {
	if err := m.readRegistryLocked(); err != nil {
		return fmt.Errorf("%w: %v", ErrHarnessRegistryUnreadable, err)
	}
	return nil
}

// currentAccountDir returns the directory of an account that exists now.
func (m *HarnessManager) currentAccountDir(harnessID, accountID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.reloadLocked(); err != nil {
		return "", err
	}
	if m.accountIndexLocked(harnessID, accountID) < 0 {
		return "", fmt.Errorf("%w: %q", ErrUnknownAccount, accountID)
	}
	if m.daemon {
		if err := m.checkHostAccount(harnessID, accountID); err != nil {
			return "", err
		}
	}
	return m.accountDir(harnessID, accountID), nil
}

// sessionAccountLocked returns the account of a new session: accountID, or the default one for "". It fails if that is
// not an account. "" means that the harness has no accounts.
func (m *HarnessManager) sessionAccountLocked(harnessID, accountID string) (string, error) {
	if accountID == "" {
		accountID = strings.TrimSpace(m.activeAccounts[harnessID])
	}
	if accountID == "" && !slices.ContainsFunc(m.accounts, func(a persistedAccount) bool { return a.Harness == harnessID }) {
		return "", nil
	}
	if accountID == "" {
		return "", ErrNoDefaultAccount
	}
	if m.accountIndexLocked(harnessID, accountID) < 0 {
		return "", fmt.Errorf("%w: %q", ErrUnknownAccount, accountID)
	}
	if err := m.checkHostAccount(harnessID, accountID); err != nil {
		return "", err
	}
	return accountID, nil
}

func (m *HarnessManager) readRegistryLocked() error {
	if m.registryPath() == "" {
		return nil
	}
	data, err := os.ReadFile(m.registryPath())
	if errors.Is(err, os.ErrNotExist) && m.registryData == nil {
		return nil // first use
	}
	if err != nil {
		return err
	}
	if m.registryData != nil && bytes.Equal(data, m.registryData) { // its size and time can stay the same after a change
		return nil
	}
	var f harnessRegistryFile
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	if err := f.check(); err != nil {
		return err
	}
	m.registryData = data
	m.nextAccountID = f.NextAccountID
	m.installs, m.activeAccounts = f.Installs, f.ActiveAccounts
	if m.installs == nil {
		m.installs = map[string]persistedHarnessInstall{}
	}
	if m.activeAccounts == nil {
		m.activeAccounts = map[string]string{}
	}
	m.accounts = f.Accounts
	return nil
}

// The OS drops the locks of a process that died, so only a hanging one makes others wait this long.
const registryLockTimeout = 3 * time.Second

// Errors of account changes. After a busy error nothing has changed.
var (
	ErrHarnessRegistryUnreadable = errors.New("the list of harness accounts on this machine cannot be read")

	ErrNoDefaultAccount = errors.New("this harness has accounts but no default one; choose one")

	ErrHarnessRegistryBusy = errors.New("another ApexCode process is changing the harness accounts; try again")
	ErrAccountFilesLeft    = errors.New("the account was removed, but some of its files, which can include its login, could not be deleted")
	ErrAccountBusy         = errors.New("a sign-in or another change of this account is running; try again when it has ended")
)

// withRegistryLocked runs fn with a current registry under both the process lock and m.mu.
func (m *HarnessManager) withRegistryLocked(fn func() error) error {
	if m.root != "" {
		if err := os.MkdirAll(m.root, 0o700); err != nil { // the lock would make it readable for others
			return err
		}
		// Beside the registry: two processes can have different temporary directories.
		fl, err := store.Lock(filepath.Join(m.root, "registry.lock"), registryLockTimeout)
		if err != nil {
			return fmt.Errorf("%w (%v)", ErrHarnessRegistryBusy, err)
		}
		defer fl.Release()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

// change rolls back even if fn panics, before another reader can reuse the cached registry.
func (m *HarnessManager) change(fn func() error) error {
	return m.changeWithAccount(func(*ownDir) error { return fn() })
}

// Roll back a newly allocated account before releasing the registry lock.
func (m *HarnessManager) changeWithAccount(fn func(created *ownDir) error) error {
	return m.withRegistryLocked(func() error {
		nextID, installs, active, accounts := m.nextAccountID, maps.Clone(m.installs), maps.Clone(m.activeAccounts), slices.Clone(m.accounts)
		saved := false
		var created ownDir
		defer func() {
			if !saved {
				m.nextAccountID, m.installs, m.activeAccounts, m.accounts = nextID, installs, active, accounts
				if created.info != nil && created.check() == nil {
					// Never remove a replacement or files added after creation.
					_ = os.Remove(created.path())
				}
			}
		}()
		if err := fn(&created); err != nil {
			return err
		}
		if err := m.saveLocked(); err != nil {
			return fmt.Errorf("save the harness registry: %w", err)
		}
		saved = true
		return nil
	})
}

// lockAccount keeps other processes from signing in, changing or removing an account until the lock is released.
func (m *HarnessManager) lockAccount(harnessID, accountID string, wait time.Duration) (*store.FileLock, error) {
	if _, err := m.currentAccountDir(harnessID, accountID); err != nil { // the ids become a file name
		return nil, err
	}
	if m.root == "" {
		return nil, nil
	}
	fl, err := store.Lock(m.accountLockPath(harnessID, accountID), wait)
	if err != nil {
		return nil, fmt.Errorf("%w (%v)", ErrAccountBusy, err)
	}
	if _, err := m.currentAccountDir(harnessID, accountID); err != nil { // removed before the lock was free
		fl.Release()
		return nil, err
	}
	return fl, nil
}

// accountLockPath is not in the account directory, which RemoveAccount deletes.
func (m *HarnessManager) accountLockPath(harnessID, accountID string) string {
	return filepath.Join(m.root, "locks", harnessID+"-"+accountID+".lock")
}

func (m *HarnessManager) accountIndexLocked(harnessID, accountID string) int {
	return slices.IndexFunc(m.accounts, func(a persistedAccount) bool { return a.Harness == harnessID && a.ID == accountID })
}

func (m *HarnessManager) saveLocked() error {
	p := m.registryPath()
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(harnessRegistryFile{
		Version:        1,
		NextAccountID:  m.nextAccountID,
		Installs:       m.installs,
		ActiveAccounts: m.activeAccounts,
		Accounts:       m.accounts,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := store.WriteMode(filepath.Dir(p), filepath.Base(p), data, 0o600, os.Rename); err != nil {
		return err
	}
	m.registryData = data
	return nil
}

func (m *HarnessManager) emitChanged() {
	if m.emitter != nil {
		m.emitter.Emit(EventHarnessesChanged, m.ListHarnesses())
	}
}

func (m *HarnessManager) emitChangedWith(list []ManagedHarnessStatus) {
	if m.emitter != nil {
		m.emitter.Emit(EventHarnessesChanged, list)
	}
}

// ListHarnesses returns the managed install state and account profiles for every supported harness.
// Snapshots registry state under m.mu and runs filesystem/CLI probes outside the lock so concurrent
// ResolveLaunch / ListModels / swarm-watcher callers are never blocked by subprocess probes.
func (m *HarnessManager) ListHarnesses() []ManagedHarnessStatus {
	return m.listHarnesses("", nil)
}

// listHarnesses lists one harness, or all of them if only is empty. After stop is closed it skips the login checks.
func (m *HarnessManager) listHarnesses(only string, stop <-chan struct{}) []ManagedHarnessStatus {
	m.mu.Lock()
	m.syncLocked()
	installs := make(map[string]persistedHarnessInstall, len(m.installs))
	for k, v := range m.installs {
		installs[k] = v
	}
	activeAccounts := make(map[string]string, len(m.activeAccounts))
	for k, v := range m.activeAccounts {
		activeAccounts[k] = v
	}
	allAccounts := append([]persistedAccount(nil), m.accounts...)
	probeAuth := m.probeAuth
	m.mu.Unlock()

	out := make([]ManagedHarnessStatus, 0, len(managedHarnessSpecs))
	for _, spec := range managedHarnessSpecs {
		if only != "" && spec.id != only {
			continue
		}
		dir := m.installDir(spec.id)
		rec := installs[spec.id]
		binPath, installed := m.installedBin(spec, rec.BinPath, m.daemon)

		detectedSrc := ""
		if spec.installKind == "binary" && stop == nil {
			for _, name := range spec.sourceBinNames {
				if p, err := acp.Resolve(name, acp.FallbackDirs()); err == nil {
					detectedSrc = p
					break
				}
			}
		}

		installSummary := fmt.Sprintf("npm install --prefix %q %s", dir, spec.npmPackage)
		if spec.installKind == "claude-sdk" {
			installSummary = fmt.Sprintf("npm install --prefix %q %s + Claude Agent SDK ACP bridge", dir, spec.npmPackage)
		} else if spec.installKind == "uv" {
			installSummary = fmt.Sprintf("uv venv --python %s %q, then uv pip install %s into it + ApexCode's bridge to vibe-app-server (needs uv; downloads Python %s if missing)",
				uvPythonVersion, uvVenvDir(dir), spec.pyPackage, uvPythonVersion)
		} else if spec.installKind == "binary" {
			targetBin := filepath.Join(dir, spec.binRelPath)
			if runtime.GOOS == "windows" && filepath.Ext(targetBin) == "" {
				targetBin += ".exe"
			}
			if detectedSrc != "" {
				installSummary = fmt.Sprintf("Copy %s into %s", detectedSrc, targetBin)
			} else if runtime.GOOS == "windows" {
				installSummary = fmt.Sprintf("Download & install Antigravity CLI (agy.exe) into %s via https://antigravity.google/cli/install.ps1", dir)
			} else {
				installSummary = fmt.Sprintf("Download & install Antigravity CLI (agy) into %s via https://antigravity.google/cli/install.sh", dir)
			}
		}

		activeID := activeAccounts[spec.id]
		var specAccounts []persistedAccount
		for _, a := range allAccounts {
			if a.Harness == spec.id {
				specAccounts = append(specAccounts, a)
			}
		}
		accounts := make([]HarnessAccount, 0, len(specAccounts))
		for _, a := range specAccounts {
			accDir := m.accountDir(spec.id, a.ID)
			accessible := !m.daemon || m.checkHostAccount(spec.id, a.ID) == nil
			var hasKey bool
			if accessible {
				env, err := accountEnv(spec, accDir, m.daemon)
				accessible = err == nil
				hasKey = accountHasAPIKey(env)
			}
			status := "auth-needed"
			authDetail := ""
			if !accessible {
				authDetail = accountPermissionsDetail
			} else if hasKey {
				status = "ready"
				authDetail = "api key"
				if spec.id == "grok" {
					if login, _ := grokLogin(accDir); login {
						authDetail = "xAI login (used instead of the saved API key)"
					}
				}
			} else if probeAuth != nil && !isClosed(stop) && (installed || stop == nil && !m.installIncomplete(spec.id)) {
				if ok, detail := probeAuth(spec.id, accDir); ok {
					status = "ready"
					authDetail = detail
				}
			}
			accounts = append(accounts, HarnessAccount{
				ID:         a.ID,
				Harness:    a.Harness,
				Label:      a.Label,
				ConfigDir:  accDir,
				AuthStatus: status,
				AuthDetail: authDetail,
				HasAPIKey:  hasKey,
				Active:     a.ID == activeID,
				CreatedAt:  a.CreatedAt,
			})
		}

		out = append(out, ManagedHarnessStatus{
			ID:              spec.id,
			Name:            spec.name,
			Badge:           spec.badge,
			InstallKind:     spec.installKind,
			InstallPackage:  firstNonEmpty(spec.npmPackage, spec.pyPackage),
			InstallSummary:  installSummary,
			InstallDir:      dir,
			Installed:       installed,
			BinPath:         binPath,
			Version:         rec.Version,
			DetectedSource:  detectedSrc,
			AuthEnvKey:      spec.authEnvKey,
			ActiveAccountID: activeID,
			Accounts:        accounts,
		})
	}
	return out
}

// harnessMeta is the install state of one harness.
type harnessMeta struct {
	Name, BinPath string
	Installed     bool
}

// harnessInstall returns the install state of one harness without probing its accounts, or false if it is unknown.
func (m *HarnessManager) harnessInstall(harnessID string) (harnessMeta, bool) {
	spec, ok := specByID(harnessID)
	if !ok || harnessID == "" {
		return harnessMeta{}, false
	}
	m.mu.Lock()
	m.syncLocked()
	binPath := m.installs[spec.id].BinPath
	m.mu.Unlock()
	binPath, installed := m.installedBin(spec, binPath, true)
	return harnessMeta{Name: spec.name, BinPath: binPath, Installed: installed}, true
}

// installedBin finds the program of a harness, preferring the recorded path.
func (m *HarnessManager) installedBin(spec harnessSpec, recorded string, host bool) (binPath string, installed bool) {
	if m.installIncomplete(spec.id) {
		return "", false
	}
	dir := m.installDir(spec.id)
	binPath = recorded
	if binPath != "" {
		if st, err := os.Stat(binPath); err != nil || st.IsDir() {
			binPath = ""
		}
	}
	if binPath == "" && dir != "" {
		binPath = resolveManagedBin(dir, spec.binRelPath)
	}
	if spec.installKind == "claude-sdk" {
		if installed = isClaudeSDKInstalled(dir); installed {
			binPath = filepath.Join(dir, spec.binRelPath)
		}
		if !installed || !host {
			return binPath, installed
		}
	}
	if host && binPath != "" && (m.validateHostInstall(binPath, spec) != nil || m.installIncomplete(spec.id)) {
		return "", false
	}
	return binPath, binPath != ""
}

// AgentInfos maps managed harness status to the AgentInfo roster used by SessionManager and the frontend.
func (m *HarnessManager) AgentInfos() []AgentInfo {
	statuses := m.ListHarnesses()
	out := make([]AgentInfo, 0, len(statuses))
	for _, s := range statuses {
		// Honor dev override env var if set.
		if strings.TrimSpace(os.Getenv(acp.OverrideEnv(s.ID))) != "" ||
			(s.ID == acp.DefaultAgent && strings.TrimSpace(os.Getenv(acp.EnvCommandOverride)) != "") {
			cfg, err := acp.Lookup(s.ID)
			info := AgentInfo{ID: s.ID, Name: s.Name, Badge: s.Badge, Available: err == nil, Detail: cfg.Command}
			if err != nil {
				info.Detail = err.Error()
			}
			out = append(out, info)
			continue
		}
		detail := s.BinPath
		if !s.Installed {
			detail = "not installed — install in Settings → Harnesses"
		}
		out = append(out, AgentInfo{
			ID:        s.ID,
			Name:      s.Name,
			Badge:     s.Badge,
			Available: s.Installed,
			Detail:    detail,
		})
	}
	return out
}

// InstallHarness installs (or updates) one managed harness after explicit user permission.
func (m *HarnessManager) InstallHarness(ctx context.Context, id, sourcePath string) (ManagedHarnessStatus, error) {
	if err := ctx.Err(); err != nil {
		return ManagedHarnessStatus{}, err
	}
	spec, ok := specByID(id)
	if !ok {
		return ManagedHarnessStatus{}, fmt.Errorf("%w: %q", ErrUnknownHarness, id)
	}
	hostDir, remote := ctx.Value(hostInstallKey{}).(hostInstall)
	if remote {
		// installOnHost holds the lock for this manager and directory through publication or rollback.
		if sourcePath != "" || hostDir.m != m || id != spec.id || !slices.Equal(hostDir.parts, []string{"bin", id}) {
			return ManagedHarnessStatus{}, swarm.HarnessInstallPermissions
		}
	} else {
		lock, err := m.lockDesktopInstall(spec.id)
		if err != nil {
			return ManagedHarnessStatus{}, err
		}
		defer lock.Release()
		if err := ctx.Err(); err != nil {
			return ManagedHarnessStatus{}, err
		}
	}
	dir := m.installDir(spec.id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ManagedHarnessStatus{}, fmt.Errorf("create harness dir: %w", err)
	}

	var binPath string
	switch spec.installKind {
	case "claude-sdk":
		if _, err := ensureClaudeSDKBridge(dir); err != nil {
			return ManagedHarnessStatus{}, fmt.Errorf("prepare claude-sdk bridge: %w", err)
		}
		out, err := m.runCmd(ctx, "npm", "install", "--prefix", dir, "--no-audit", "--no-fund", spec.npmPackage)
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return ManagedHarnessStatus{}, fmt.Errorf("npm install %s failed: %w (%s)", spec.npmPackage, err, msg)
			}
			return ManagedHarnessStatus{}, fmt.Errorf("npm install %s failed: %w", spec.npmPackage, err)
		}
		if st, err := os.Stat(claudeSDKEntryPath(dir)); err != nil || st.IsDir() {
			return ManagedHarnessStatus{}, fmt.Errorf("installed package missing SDK entry %s", claudeSDKEntryPath(dir))
		}
		binPath = filepath.Join(dir, spec.binRelPath)
		if !remote {
			if _, err := ensureClaudeSDKBridge(dir); err != nil {
				return ManagedHarnessStatus{}, fmt.Errorf("install claude-sdk bridge: %w", err)
			}
		}
	case "npm":
		if err := ensureNPMDirPackageJSON(dir, "apexcode-"+spec.id); err != nil {
			return ManagedHarnessStatus{}, fmt.Errorf("prepare %s package.json: %w", spec.id, err)
		}
		out, err := m.runCmd(ctx, "npm", "install", "--prefix", dir, "--no-audit", "--no-fund", spec.npmPackage)
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return ManagedHarnessStatus{}, fmt.Errorf("npm install %s failed: %w (%s)", spec.npmPackage, err, msg)
			}
			return ManagedHarnessStatus{}, fmt.Errorf("npm install %s failed: %w", spec.npmPackage, err)
		}
		binPath = resolveManagedBin(dir, spec.binRelPath)
		if binPath == "" {
			return ManagedHarnessStatus{}, fmt.Errorf("installed package missing binary under %s", filepath.Join(dir, spec.binRelPath))
		}
	case "uv":
		var err error
		if binPath, err = m.installUVPackage(ctx, spec, dir, false); err != nil {
			return ManagedHarnessStatus{}, err
		}
	case "binary":
		src := strings.TrimSpace(sourcePath)
		if remote {
			// Never adopt a caller-provided or PATH-resolved binary on a daemon.
			src = ""
		} else if src == "" {
			for _, name := range spec.sourceBinNames {
				if p, err := acp.Resolve(name, acp.FallbackDirs()); err == nil {
					src = p
					break
				}
			}
		}
		if src != "" {
			dest := filepath.Join(dir, spec.binRelPath)
			if runtime.GOOS == "windows" && filepath.Ext(dest) == "" {
				if ext := filepath.Ext(src); ext != "" {
					dest += ext
				}
			}
			if err := copyExecutableAtomic(src, dest); err != nil {
				return ManagedHarnessStatus{}, fmt.Errorf("copy %s binary: %w", spec.id, err)
			}
			binPath = dest
		} else {
			if err := m.downloadManagedBinary(ctx, spec, dir); err != nil {
				return ManagedHarnessStatus{}, err
			}
			binPath = resolveManagedBin(dir, spec.binRelPath)
			if binPath == "" {
				return ManagedHarnessStatus{}, fmt.Errorf("%s installer completed but binary was not found in %s", spec.id, dir)
			}
		}
	default:
		return ManagedHarnessStatus{}, fmt.Errorf("unsupported install kind %q", spec.installKind)
	}

	var ver string
	if remote {
		// Don't run newly installed binaries or return their --version output to a remote operator.
		if err := hostDir.validateInstall(binPath, spec); err != nil {
			return ManagedHarnessStatus{}, err
		}
	} else {
		ver = readPyPackageVersion(dir, spec.pyPackage)
		if ver == "" {
			ver = probeBinaryVersion(ctx, binPath)
		}
	}

	err := m.changeWithAccount(func(created *ownDir) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.installs[spec.id] = persistedHarnessInstall{
			Installed:   true,
			BinPath:     binPath,
			Version:     ver,
			InstalledAt: m.now().UTC().Format(time.RFC3339),
			Nonce:       hostDir.nonce,
		}
		// Ensure at least one default account exists so the user can sign in right away.
		if !slices.ContainsFunc(m.accounts, func(a persistedAccount) bool { return a.Harness == spec.id }) {
			rec, err := m.newAccountLocked(spec.id, "Default", created, remote)
			if err != nil {
				return err
			}
			m.activeAccounts[spec.id] = rec.ID
		}
		return nil
	})
	if err != nil {
		return ManagedHarnessStatus{}, err
	}

	if remote {
		// The host publishes a fresh snapshot once the in-progress marker is gone.
		return ManagedHarnessStatus{ID: spec.id, Installed: true, BinPath: binPath}, nil
	}
	list := m.ListHarnesses()
	m.emitChangedWith(list)
	for _, s := range list {
		if s.ID == spec.id {
			return s, nil
		}
	}
	return ManagedHarnessStatus{}, fmt.Errorf("%w: %q", ErrUnknownHarness, spec.id)
}

// UninstallHarness removes the managed binary directory for one harness (accounts are preserved).
func (m *HarnessManager) UninstallHarness(id string) error {
	spec, ok := specByID(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownHarness, id)
	}
	dir := m.installDir(spec.id)
	if dir != "" {
		lock, err := m.lockDesktopInstall(spec.id)
		if err != nil {
			return err
		}
		defer lock.Release()
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove harness dir: %w", err)
		}
	}
	err := m.change(func() error {
		delete(m.installs, spec.id)
		return nil
	})
	m.emitChanged()
	return err
}

// newAccountLocked appends an account with an empty directory. It never takes a directory that exists: that one can hold
// the login of an account that is gone, or that the registry has lost.
func (m *HarnessManager) newAccountLocked(harnessID, label string, created *ownDir, host bool) (persistedAccount, error) {
	rec := persistedAccount{Harness: harnessID, Label: label, CreatedAt: m.now().UTC().Format(time.RFC3339)}
	for {
		m.nextAccountID++
		rec.ID = fmt.Sprintf("acc-%d", m.nextAccountID)
		if m.accountIndexLocked(harnessID, rec.ID) >= 0 {
			continue
		}
		dir := m.accountDir(harnessID, rec.ID)
		if dir == "" {
			break
		}
		if host {
			if err := m.checkHostAccount(harnessID, ""); err != nil {
				return rec, err
			}
		}
		if _, err := m.credentialDir("accounts", harnessID); err != nil {
			return rec, fmt.Errorf("create account dir: %w", err)
		}
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			owned, err := m.ownDir("accounts", harnessID, rec.ID)
			if err != nil || !owned.info.IsDir() {
				return rec, errDirReplaced
			}
			*created = owned
			if host {
				if err := m.checkHostAccount(harnessID, rec.ID); err != nil {
					return rec, err
				}
			}
			if err := protectCredentialDir(dir); err != nil {
				return rec, err
			}
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return rec, fmt.Errorf("create account dir: %w", err)
		}
	}
	m.accounts = append(m.accounts, rec)
	return rec, nil
}

// AddAccount creates a new isolated account profile under harnessID and makes it active if none is active.
func (m *HarnessManager) AddAccount(harnessID, label string) (HarnessAccount, error) {
	spec, ok := specByID(harnessID)
	if !ok {
		return HarnessAccount{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return HarnessAccount{}, ErrEmptyAccountLabel
	}

	var rec persistedAccount
	var active bool
	err := m.changeWithAccount(func(created *ownDir) (err error) {
		if rec, err = m.newAccountLocked(spec.id, label, created, m.daemon); err != nil {
			return err
		}
		if m.activeAccounts[spec.id] == "" {
			m.activeAccounts[spec.id] = rec.ID
		}
		active = m.activeAccounts[spec.id] == rec.ID
		return nil
	})
	if err != nil {
		return HarnessAccount{}, err
	}

	m.emitChanged()
	return HarnessAccount{
		ID:         rec.ID,
		Harness:    rec.Harness,
		Label:      rec.Label,
		ConfigDir:  m.accountDir(spec.id, rec.ID),
		AuthStatus: "auth-needed",
		Active:     active,
		CreatedAt:  rec.CreatedAt,
	}, nil
}

// SetActiveAccount sets the default account profile used when launching threads for harnessID.
func (m *HarnessManager) SetActiveAccount(harnessID, accountID string) error {
	spec, ok := specByID(harnessID)
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	err := m.change(func() error {
		if m.accountIndexLocked(spec.id, accountID) < 0 {
			return fmt.Errorf("%w: %q", ErrUnknownAccount, accountID)
		}
		if m.daemon {
			if err := m.checkHostAccount(spec.id, accountID); err != nil {
				return err
			}
		}
		m.activeAccounts[spec.id] = accountID
		return nil
	})
	if err != nil {
		return err
	}
	m.emitChanged()
	m.emitModels()
	return nil
}

// RemoveAccount deletes an account profile and its isolated config directory.
func (m *HarnessManager) RemoveAccount(harnessID, accountID string) error {
	skipped, err := m.removeAccount(harnessID, accountID)
	if skipped {
		return errors.Join(errors.New("the account was removed locally, but you were not signed out at the provider because the installation is incomplete. Sign out with Claude directly"), err)
	}
	return err
}

// removeAccount reports skipped provider logout separately from removal failures.
func (m *HarnessManager) removeAccount(harnessID, accountID string) (providerLogoutSkipped bool, err error) {
	spec, ok := specByID(harnessID)
	if !ok {
		return false, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	if spec.id == "vibe" {
		m.vibeLogins.cancelAccount(accountID)
	}
	fl, err := m.lockAccount(spec.id, accountID, registryLockTimeout)
	if err != nil {
		return false, err
	}
	defer fl.Release()
	accDir := m.accountDir(spec.id, accountID)
	if accDir != "" {
		if _, err := m.privateDir("accounts", spec.id); err != nil {
			return false, fmt.Errorf("account directory: %w", err)
		}
	}
	err = m.change(func() error {
		idx := m.accountIndexLocked(spec.id, accountID)
		if idx < 0 {
			return fmt.Errorf("%w: %q", ErrUnknownAccount, accountID)
		}
		if m.daemon {
			if err := m.checkHostAccount(spec.id, accountID); err != nil {
				return err
			}
		}
		m.accounts = slices.Delete(m.accounts, idx, idx+1)
		if m.activeAccounts[spec.id] == accountID {
			delete(m.activeAccounts, spec.id)
			for _, a := range m.accounts {
				if a.Harness == spec.id && (!m.daemon || m.checkHostAccount(spec.id, a.ID) == nil) {
					m.activeAccounts[spec.id] = a.ID
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if accDir != "" {
		// The registry transaction may have waited for another writer. Recheck before logout and deletion.
		if m.daemon && m.checkHostAccount(spec.id, accountID) != nil {
			m.emitChanged()
			return false, ErrAccountFilesLeft
		}
		// A link in place of the directory is only deleted itself.
		if fi, err := os.Lstat(accDir); spec.id == "claude" && err == nil && fi.IsDir() {
			if m.installIncomplete(spec.id) {
				providerLogoutSkipped = true
			} else if !m.daemon {
				harnessTools{}.logoutClaudeAccount(m.installDir("claude"), accDir)
			} else if h, _ := m.harnessInstall("claude"); h.Installed {
				m.hostTools().logoutClaudeAccount(m.installDir("claude"), accDir)
				if m.checkHostAccount(spec.id, accountID) != nil {
					m.emitChanged()
					return false, ErrAccountFilesLeft
				}
			}
		}
		if err = errors.Join(m.removePrivate("accounts", spec.id, accountID), m.removePrivate(backupsName, spec.id+"-"+accountID)); err != nil {
			err = fmt.Errorf("%w: %v", ErrAccountFilesLeft, err)
		}
	}
	m.emitChanged()
	return providerLogoutSkipped, err
}

// SetAccountAPIKey saves (or clears when value is empty) an account-scoped API key in <accountDir>/env.json (0600).
func (m *HarnessManager) SetAccountAPIKey(harnessID, accountID, value string) error {
	spec, ok := specByID(harnessID)
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	m.mu.Lock()
	m.syncLocked()
	found := false
	for _, a := range m.accounts {
		if a.Harness == spec.id && a.ID == accountID {
			found = true
			break
		}
	}
	accDir := m.accountDir(spec.id, accountID)
	m.mu.Unlock()
	if !found {
		return fmt.Errorf("%w: %q", ErrUnknownAccount, accountID)
	}
	if accDir == "" {
		return errors.New("account directory unavailable")
	}
	if spec.id == "vibe" {
		m.vibeLogins.cancelAccount(accountID)
	}
	fl, err := m.lockAccount(spec.id, accountID, registryLockTimeout)
	if err != nil {
		return err
	}
	defer fl.Release()
	b := privatefs.NewRetryBudget(context.Background())
	if _, err := m.credentialDirWith(b.MkdirAll, "accounts", spec.id, accountID); err != nil {
		return fmt.Errorf("account directory: %w", err)
	}
	envPath := filepath.Join(accDir, "env.json")
	value = strings.TrimSpace(value)
	if value == "" {
		_ = os.Remove(envPath)
	} else {
		payload, err := json.Marshal(spec.apiKeyEnv(value))
		if err != nil {
			return err
		}
		if err := writeCredentialWith(b, envPath, payload, nil); err != nil {
			return err
		}
	}
	m.emitChanged()
	return nil
}

// LaunchAccountSignIn uses native OIDC for Vibe and a terminal for other harnesses.
func (m *HarnessManager) LaunchAccountSignIn(harnessID, accountID string) (SignInResult, error) {
	spec, ok := specByID(harnessID)
	if !ok {
		return SignInResult{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	m.mu.Lock()
	m.syncLocked()
	found := false
	for _, a := range m.accounts {
		if a.Harness == spec.id && a.ID == accountID {
			found = true
			break
		}
	}
	accDir := m.accountDir(spec.id, accountID)
	binPath := m.installs[spec.id].BinPath
	m.mu.Unlock()
	if !found {
		return SignInResult{}, fmt.Errorf("%w: %q", ErrUnknownAccount, accountID)
	}
	if m.installIncomplete(spec.id) {
		return SignInResult{}, errHarnessQuarantined
	}
	if binPath != "" {
		if st, err := os.Stat(binPath); err != nil || st.IsDir() {
			binPath = ""
		}
	}
	if spec.id == "vibe" {
		return m.launchVibeSignIn(accountID, accDir)
	}
	// Not during a sign-in from another machine, and none can start until the terminal is done: it waits for this lock
	// and keeps it. Only a command that the operator runs by hand is not covered, see loginPromotion.undo.
	fl, err := m.lockAccount(spec.id, accountID, 0)
	if err != nil {
		return SignInResult{}, err
	}
	defer fl.Release()
	if accDir != "" {
		if err := m.prepareAccountSignIn(spec.id, accountID); err != nil {
			return SignInResult{}, fmt.Errorf("account directory: %w", err)
		}
	}
	if m.installIncomplete(spec.id) {
		return SignInResult{}, errHarnessQuarantined
	}
	fullCmd := buildSignInCommand(spec, m.installDir(spec.id), binPath, accDir)

	terminalCmd := fullCmd
	if m.root != "" {
		terminalCmd = terminalSignIn{
			lock: m.accountLockPath(spec.id, accountID), registry: m.registryPath(),
			dirs:    []string{accDir, filepath.Dir(accDir), filepath.Dir(filepath.Dir(accDir))},
			harness: spec.id, account: accountID, cmd: fullCmd, wait: terminalLockWait,
		}.script()
	}
	if err := m.openGUI(terminalCmd); err != nil {
		return SignInResult{
			Launched: false,
			Command:  fullCmd,
			Detail:   err.Error(),
		}, nil
	}
	detail := "Opened Terminal for interactive sign-in"
	if runtime.GOOS == "windows" {
		detail = "Opened PowerShell for interactive sign-in"
	}
	return SignInResult{
		Launched: true,
		Command:  fullCmd,
		Detail:   detail,
	}, nil
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default: // also for nil
		return false
	}
}

// ActiveAccountID returns the active managed account ID for harnessID without
// running any auth probe subprocesses.
func (m *HarnessManager) ActiveAccountID(harnessID string) string {
	if m == nil {
		return ""
	}
	spec, ok := specByID(harnessID)
	if !ok {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncLocked()
	return strings.TrimSpace(m.activeAccounts[spec.id])
}

// ListAccountsMeta returns lightweight metadata for all managed accounts
// without running auth probe subprocesses.
func (m *HarnessManager) ListAccountsMeta() []HarnessAccount {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncLocked()
	out := make([]HarnessAccount, 0, len(m.accounts))
	for _, a := range m.accounts {
		out = append(out, HarnessAccount{
			ID:        a.ID,
			Harness:   a.Harness,
			Label:     a.Label,
			ConfigDir: m.accountDir(a.Harness, a.ID),
			Active:    a.ID == m.activeAccounts[a.Harness],
			CreatedAt: a.CreatedAt,
		})
	}
	return out
}

// ResolveLaunch resolves the managed binary and account-isolated environment for spawning an ACP session.
func (m *HarnessManager) ResolveLaunch(harnessID, accountID string) (acp.AgentConfig, error) {
	return m.resolveLaunch(harnessID, accountID, harnessTools{})
}

// ResolveAccountLaunch is ResolveLaunch for apex-swarmd, with the account that sessionAccount returned. It fails if that
// account does not exist now, or for "" if the harness has an account now: such a session would use the login of the
// machine instead.
func (m *HarnessManager) ResolveAccountLaunch(harnessID, accountID string) (acp.AgentConfig, error) {
	tools := m.hostTools()
	cfg, err := m.resolveLaunch(harnessID, accountID, tools)
	if err == nil {
		// An install can start (and even publish the first account) while
		// resolving the command. Let accountUse retry with that account.
		m.mu.Lock()
		err = m.reloadLocked()
		if err == nil {
			var current string
			current, err = m.sessionAccountLocked(cfg.ID, accountID)
			if err == nil && current != accountID {
				err = acp.ErrAccountUnavailable
			}
		}
		m.mu.Unlock()
		if m.installIncomplete(cfg.ID) {
			err = ErrHarnessNotInstalled
		}
	}
	if err != nil {
		// swarmd otherwise retries with an unfiltered acp.Lookup.
		if !errors.Is(err, acp.ErrAccountUnavailable) {
			err = fmt.Errorf("%w: %w", acp.ErrAccountUnavailable, err)
		}
		return acp.AgentConfig{}, err
	}
	// acp.Start applies cfg.Env last, after its desktop PATH enrichment.
	cfg.Env = append(cfg.Env, tools.pathEnv())
	return cfg, nil
}

func (m *HarnessManager) resolveLaunch(harnessID, accountID string, tools harnessTools) (acp.AgentConfig, error) {
	needAccount := tools.trusted != nil
	spec, ok := specByID(harnessID)
	if !ok {
		return acp.AgentConfig{}, fmt.Errorf("%w: %q", acp.ErrUnknownAgent, harnessID)
	}
	// Honor dev/test override env vars first. They replace the command, but not the account that a session needs.
	override := strings.TrimSpace(os.Getenv(acp.OverrideEnv(spec.id))) != "" ||
		(spec.id == acp.DefaultAgent && strings.TrimSpace(os.Getenv(acp.EnvCommandOverride)) != "")
	if override && !needAccount {
		return acp.Lookup(spec.id)
	}
	if m.installIncomplete(spec.id) {
		return acp.AgentConfig{}, ErrHarnessNotInstalled
	}

	m.mu.Lock()
	if err := m.reloadLocked(); err != nil && needAccount {
		m.mu.Unlock()
		return acp.AgentConfig{}, fmt.Errorf("%w: %w", acp.ErrAccountUnavailable, err)
	}
	rec := m.installs[spec.id]
	binPath := rec.BinPath
	if binPath == "" && m.root != "" {
		binPath = resolveManagedBin(m.installDir(spec.id), spec.binRelPath)
	}
	var err error
	if needAccount {
		var now string
		if now, err = m.sessionAccountLocked(spec.id, accountID); err == nil && now != accountID {
			err = errors.New("the harness has a default account now")
		}
	} else if accountID == "" {
		accountID = m.activeAccounts[spec.id]
	}
	var accDir string
	if m.accountIndexLocked(spec.id, accountID) >= 0 {
		accDir = m.accountDir(spec.id, accountID)
	}
	m.mu.Unlock()
	if !needAccount && m.daemon && accDir != "" {
		err = m.checkHostAccount(spec.id, accountID)
	}
	// Windows repair can remove a delegated write grant from env.json.
	// Check host trust first and launch with that same checked snapshot.
	var accEnv map[string]string
	beforeRepair := runtime.GOOS == "windows" && (needAccount || m.daemon)
	if err == nil && beforeRepair {
		accEnv, err = accountEnv(spec, accDir, true)
	}
	syncSkills := accDir != ""
	if err == nil && accDir != "" {
		syncSkills, err = m.prepareAccountSession(spec.id, accountID, needAccount)
	}
	if err == nil && !beforeRepair {
		accEnv, err = accountEnv(spec, accDir, needAccount || m.daemon)
	}
	if err != nil {
		return acp.AgentConfig{}, fmt.Errorf("%w: %w", acp.ErrAccountUnavailable, err)
	}
	if syncSkills {
		SyncAccountGlobalSkills(spec.id, accDir)
	}
	env := sessionAccountEnv(spec.id, accDir, accEnv)
	if override {
		cfg, err := tools.lookup(spec.id, true)
		cfg.Args = append(cfg.Args, accountArgs(spec.id, accDir)...)
		cfg.Env = append(slices.Clone(cfg.Env), env...)
		return cfg, err
	}

	if needAccount {
		// Preserve pre-managed CLI sessions on hosts with no account or
		// installation. Never replace a damaged or incomplete installation.
		if binPath == "" && accountID == "" && spec.id != "claude" && !rec.Installed {
			if _, err := os.Lstat(m.installDir(spec.id)); errors.Is(err, os.ErrNotExist) {
				return tools.lookup(spec.id, false)
			}
		}
		var installed bool
		if binPath, installed = m.installedBin(spec, binPath, true); !installed {
			return acp.AgentConfig{}, ErrHarnessNotInstalled
		}
	}

	if spec.installKind == "claude-sdk" {
		dir := m.installDir(spec.id)
		if !isClaudeSDKInstalled(dir) {
			return acp.AgentConfig{}, fmt.Errorf("%w: %s (install @anthropic-ai/claude-agent-sdk in Settings → Models)", ErrHarnessNotInstalled, spec.name)
		}
		bridgePath, err := ensureClaudeSDKBridge(dir)
		if err != nil {
			return acp.AgentConfig{}, fmt.Errorf("refresh claude-sdk bridge: %w", err)
		}
		nodePath, err := tools.node()
		if err != nil {
			return acp.AgentConfig{}, fmt.Errorf("node runtime not found for Claude Agent SDK: %w", err)
		}
		if !tools.canUseProgram(dir, bridgePath) || !tools.canUseProgram(dir, claudeSDKEntryPath(dir)) {
			return acp.AgentConfig{}, swarm.HarnessInstallPermissions
		}
		args := append([]string{bridgePath}, spec.defaultArgs...)
		args = append(args, accountArgs(spec.id, accDir)...)
		return acp.AgentConfig{
			ID:      spec.id,
			Name:    spec.name,
			Badge:   spec.badge,
			Command: nodePath,
			Args:    args,
			Env:     env,
		}, nil
	}

	if binPath == "" {
		return acp.AgentConfig{}, fmt.Errorf("%w: %s (install it in Settings → Harnesses)", ErrHarnessNotInstalled, spec.name)
	}
	if _, err := os.Stat(binPath); err != nil {
		return acp.AgentConfig{}, fmt.Errorf("%w: %s (%v)", ErrHarnessNotInstalled, spec.name, err)
	}

	if spec.id == "codex" {
		if indexJS := codexACPIndexPath(m.installDir(spec.id)); indexJS != "" {
			if st, err := os.Stat(indexJS); err == nil && !st.IsDir() {
				if nodePath, nErr := tools.node(); nErr == nil {
					if !tools.canUseProgram(m.installDir(spec.id), indexJS) {
						return acp.AgentConfig{}, swarm.HarnessInstallPermissions
					}
					args := append([]string{indexJS}, spec.defaultArgs...)
					args = append(args, accountArgs(spec.id, accDir)...)
					return acp.AgentConfig{
						ID:      spec.id,
						Name:    spec.name,
						Badge:   spec.badge,
						Command: nodePath,
						Args:    args,
						Env:     env,
					}, nil
				} else if needAccount {
					return acp.AgentConfig{}, nErr
				}
			}
		}
	}
	args := append([]string(nil), spec.defaultArgs...)
	args = append(args, accountArgs(spec.id, accDir)...)
	if spec.id == "vibe" {
		var err error
		dir := m.installDir(spec.id)
		if binPath, args, err = tools.vibeBridgeLaunch(dir); err != nil {
			return acp.AgentConfig{}, err
		}
		// The bridge selects the server again, including Windows shim extensions.
		if !tools.canUseProgram(dir, args[0]) || !tools.canUseProgram(dir, args[1]) {
			return acp.AgentConfig{}, swarm.HarnessInstallPermissions
		}
	}
	return acp.AgentConfig{
		ID:             spec.id,
		Name:           spec.name,
		Badge:          spec.badge,
		Command:        binPath,
		Args:           args,
		Env:            env,
		OwnProcessTree: spec.id == "vibe",
	}, nil
}

// sessionAccountEnv makes a session use the login or the saved API key of an account.
func sessionAccountEnv(harnessID, accDir string, accEnv map[string]string) []string {
	var env []string
	if harnessID == "vibe" && accDir != "" {
		env = vibeAccountEnvWithKey(accDir, accEnv["MISTRAL_API_KEY"])
	} else {
		env = accountEnvPairs(harnessID, accDir)
	}
	if len(accEnv) > 0 {
		env = append(env, "APEXCODE_EXPLICIT_API_KEY=1")
		for k, v := range accEnv {
			env = append(env, k+"="+v)
		}
	}
	if harnessID == "agy" {
		if v := strings.TrimSpace(accEnv["ANTIGRAVITY_API_KEY"]); v != "" && strings.TrimSpace(accEnv["GEMINI_API_KEY"]) == "" {
			env = append(env, "GEMINI_API_KEY="+v)
		}
		if agyKeepsLoginInFile(accDir) {
			env = append(env, agyFileStorageEnv()...)
		}
	}
	return env
}

func accountEnvPairs(harnessID, accDir string) []string {
	if harnessID == "claude" {
		env := []string{
			"CLAUDE_CODE_ENTRYPOINT=apexcode",
		}
		if accDir != "" {
			env = append(env, "CLAUDE_CONFIG_DIR="+accDir)
		}
		return env
	}
	if accDir == "" {
		return nil
	}
	switch harnessID {
	case "codex":
		return []string{"CODEX_HOME=" + accDir}
	case "agy":
		return nil
	case "grok":
		return []string{"GROK_HOME=" + accDir}
	case "vibe":
		return vibeAccountEnv(accDir)
	default:
		return []string{"XDG_CONFIG_HOME=" + accDir}
	}
}

// logoutClaudeAccount runs a bounded best-effort `claude auth logout` for accDir so macOS Keychain
// entries keyed by CLAUDE_CONFIG_DIR are cleaned up when an account is removed.
func (t harnessTools) logoutClaudeAccount(installDir, accDir string) {
	claudePath := t.resolveClaudeCLI(installDir)
	if claudePath == "" || !mayLogout(installDir, claudePath) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claudePath, "auth", "logout")
	hideWindow(cmd)
	cmd.Env = append(t.environ(filepath.Dir(claudePath)), "CLAUDE_CONFIG_DIR="+accDir, "NO_COLOR=1")
	_ = cmd.Run()
}

// mayLogout refuses, in a test, to log out with anything but a managed program inside installDir
// or the exact program that testHostCLI("claude") names.
func mayLogout(installDir, path string) bool {
	if !testing.Testing() {
		return true
	}
	if path == "" {
		return false
	}
	if isWithinResolvedDir(installDir, path) {
		return true
	}
	if testHostCLI != nil {
		allowed, err := testHostCLI("claude")
		if err == nil && allowed != "" && filepath.Clean(path) == filepath.Clean(allowed) {
			return true
		}
	}
	return false
}

func accountArgs(harnessID, accDir string) []string {
	if accDir == "" {
		return nil
	}
	if harnessID == "agy" {
		return []string{
			"--gemini-dir", accDir,
			"--app-data-dir", "antigravity-cli",
		}
	}
	return nil
}

func agySupportsTopLevelLogin(binPath string) bool {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return true
	}
	resolved, err := acp.Resolve(binPath, acp.FallbackDirs())
	if err != nil {
		// Binary isn't resolvable locally yet; default to modern `agy login`.
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, resolved, "login", "--help")
	hideWindow(cmd)
	cmd.Env = append(acp.EnrichedEnviron(filepath.Dir(resolved)), "CI=1", "NO_COLOR=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}
	low := strings.ToLower(string(out))
	return strings.Contains(low, "--status") || strings.Contains(low, "sign in")
}

func buildSignInCommand(spec harnessSpec, installDir, binPath, accDir string) string {
	if runtime.GOOS == "windows" {
		return buildWindowsSignInCommand(spec, installDir, binPath, accDir)
	}
	switch spec.id {
	case "agy":
		bin := binPath
		if bin == "" && installDir != "" {
			bin = resolveManagedBin(installDir, spec.binRelPath)
		}
		if bin == "" {
			if p, err := acp.Resolve("agy", acp.FallbackDirs()); err == nil {
				bin = p
			} else {
				bin = "agy"
			}
		}
		// Modern Antigravity CLI (>= 1.5.28) uses top-level `agy login` for unified Google OAuth;
		// `agy acp --login` refuses while such a session is in the OS keyring (see agyFileStorageEnv).
		if agySupportsTopLevelLogin(bin) {
			if bin == "agy" {
				return "agy login"
			}
			return shellQuote(bin) + " login"
		}
		// Legacy fallback for pre-1.5.28 agy binaries without `agy login`.
		args := []string{shellQuote(bin), "acp"}
		if accDir != "" {
			args = append(args,
				"--gemini-dir", shellQuote(accDir),
				"--app-data-dir", "antigravity-cli",
			)
		}
		args = append(args, "--login")
		return strings.Join(args, " ")

	case "claude":
		// Official Claude Code auth: CLAUDE_CONFIG_DIR=<dir> claude auth login
		cmd := "npx -y @anthropic-ai/claude-code auth login"
		if cli := resolveClaudeCLI(installDir); cli != "" {
			cmd = shellQuote(cli) + " auth login"
		} else if npxPath, err := acp.Resolve("npx", acp.FallbackDirs()); err == nil {
			cmd = shellQuote(npxPath) + " -y @anthropic-ai/claude-code auth login"
		}
		if accDir != "" {
			return fmt.Sprintf("CLAUDE_CONFIG_DIR=%s %s", shellQuote(accDir), cmd)
		}
		return cmd

	case "codex":
		// Official Codex CLI auth: CODEX_HOME=<dir> codex login (preferring the bundled @openai/codex inside managed codex-acp).
		cmd := "npx -y @openai/codex login"
		if cliBin, cliArgs := resolveCodexCLI(installDir); cliBin != "" {
			parts := make([]string, 0, len(cliArgs)+2)
			parts = append(parts, shellQuote(cliBin))
			for _, a := range cliArgs {
				parts = append(parts, shellQuote(a))
			}
			parts = append(parts, "login")
			cmd = strings.Join(parts, " ")
		} else if npxPath, err := acp.Resolve("npx", acp.FallbackDirs()); err == nil {
			cmd = shellQuote(npxPath) + " -y @openai/codex login"
		}
		if accDir != "" {
			return fmt.Sprintf("CODEX_HOME=%s %s", shellQuote(accDir), cmd)
		}
		return cmd

	case "grok":
		return buildEnvSignInCommand(spec, installDir, binPath, accDir)

	default:
		return spec.signInCmd
	}
}

func buildWindowsSignInCommand(spec harnessSpec, installDir, binPath, accDir string) string {
	switch spec.id {
	case "agy":
		bin := binPath
		if bin == "" && installDir != "" {
			bin = resolveManagedBin(installDir, spec.binRelPath)
		}
		if bin == "" {
			if p, err := acp.Resolve("agy", acp.FallbackDirs()); err == nil {
				bin = p
			} else {
				bin = "agy"
			}
		}
		if agySupportsTopLevelLogin(bin) {
			if bin == "agy" {
				return "agy login"
			}
			return "& " + psQuote(bin) + " login"
		}
		args := []string{"&", psQuote(bin), "acp"}
		if accDir != "" {
			args = append(args,
				"--gemini-dir", psQuote(accDir),
				"--app-data-dir", "antigravity-cli",
			)
		}
		args = append(args, "--login")
		return strings.Join(args, " ")

	case "claude":
		cmd := "npx -y @anthropic-ai/claude-code auth login"
		if cli := resolveClaudeCLI(installDir); cli != "" {
			cmd = "& " + psQuote(cli) + " auth login"
		} else if npxPath, err := acp.Resolve("npx", acp.FallbackDirs()); err == nil {
			cmd = "& " + psQuote(npxPath) + " -y @anthropic-ai/claude-code auth login"
		}
		if accDir != "" {
			return fmt.Sprintf("$env:CLAUDE_CONFIG_DIR=%s; %s", psQuote(accDir), cmd)
		}
		return cmd

	case "codex":
		cmd := "npx -y @openai/codex login"
		if cliBin, cliArgs := resolveCodexCLI(installDir); cliBin != "" {
			parts := make([]string, 0, len(cliArgs)+3)
			parts = append(parts, "&", psQuote(cliBin))
			for _, a := range cliArgs {
				parts = append(parts, psQuote(a))
			}
			parts = append(parts, "login")
			cmd = strings.Join(parts, " ")
		} else if npxPath, err := acp.Resolve("npx", acp.FallbackDirs()); err == nil {
			cmd = "& " + psQuote(npxPath) + " -y @openai/codex login"
		}
		if accDir != "" {
			return fmt.Sprintf("$env:CODEX_HOME=%s; %s", psQuote(accDir), cmd)
		}
		return cmd

	case "grok":
		return buildEnvSignInCommand(spec, installDir, binPath, accDir)

	default:
		return spec.signInCmd
	}
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func readAccountEnvFile(accDir string) map[string]string {
	if accDir == "" {
		return nil
	}
	// Guest fallback can reach this read before host account preparation.
	data, err := privatefs.ReadFile(filepath.Join(accDir, "env.json"))
	if err != nil {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil
	}
	return m
}

func accountHasAPIKey(env map[string]string) bool {
	for _, v := range env {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func (m *HarnessManager) defaultProbeAccountAuth(harnessID, accDir string) (bool, string) {
	if accDir == "" {
		return false, ""
	}
	installDir := m.installDir(harnessID)
	var tools harnessTools
	var hostBin string
	if m.daemon && (harnessID == "agy" || harnessID == "claude" || harnessID == "codex") {
		h, _ := m.harnessInstall(harnessID)
		if !h.Installed {
			return false, ""
		}
		hostBin, tools = h.BinPath, m.hostTools()
	}
	switch harnessID {
	case "agy":
		m.mu.Lock()
		recBin := m.installs["agy"].BinPath
		agyAccCount := 0
		for _, a := range m.accounts {
			if a.Harness == "agy" {
				agyAccCount++
			}
		}
		m.mu.Unlock()
		if m.daemon {
			recBin = hostBin
		} else if recBin != "" {
			if st, err := os.Stat(recBin); err != nil || st.IsDir() {
				recBin = ""
			}
		}
		if recBin == "" {
			recBin = resolveManagedBin(installDir, "agy")
		}
		ok, detail, unified := tools.probeAgyAuthDetailed(recBin, accDir)
		if ok && unified && agyAccCount > 1 {
			return true, detail + " (shared Google login)"
		}
		return ok, detail
	case "claude":
		return tools.probeClaudeAuthWithDir(installDir, accDir)
	case "codex":
		return tools.probeCodexAuthWithDir(installDir, accDir)
	case "grok":
		return probeGrokAuth(accDir)
	case "vibe":
		return probeVibeAuth(accDir)
	default:
		return false, ""
	}
}

func probeAgyAuth(accDir string) (bool, string) {
	return probeAgyAuthWithBin("", accDir)
}

func probeAgyAuthWithBin(binPath, accDir string) (bool, string) {
	ok, detail, _ := (harnessTools{}).probeAgyAuthDetailed(binPath, accDir)
	return ok, detail
}

// agyAccountAuth reports a login that `agy acp --login` saved in the account's own directory.
func agyAccountAuth(accDir string) (bool, string) {
	if accDir == "" {
		return false, ""
	}
	statePath := filepath.Join(accDir, "antigravity-cli", "cache", "acp-auth-state.json")
	if data, err := os.ReadFile(statePath); err == nil {
		var st struct {
			MethodID string `json:"methodId"`
		}
		if json.Unmarshal(data, &st) == nil && strings.TrimSpace(st.MethodID) != "" {
			return true, strings.TrimSpace(st.MethodID)
		}
	}
	// Fallback files written by Google OAuth / Antigravity CLI inside --gemini-dir / --app-data-dir.
	for _, p := range []string{
		filepath.Join(accDir, "oauth_creds.json"),
		filepath.Join(accDir, "google_accounts.json"),
		filepath.Join(accDir, "antigravity-cli", "jetski_state.pbtxt"),
	} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Size() > 2 {
			return true, "oauth"
		}
	}
	return false, ""
}

const authProbeTimeout = 3 * time.Second

// runAuthProbe runs a status command of a harness and returns the start of what it prints. Nothing it started is left.
func runAuthProbe(cmd *exec.Cmd, withStderr bool) ([]byte, error) {
	out := &loginOutput{more: make(chan struct{}, 1)}
	cmd.Stdout = out
	if withStderr {
		cmd.Stderr = out
	}
	cmd.WaitDelay = time.Second // for output held open by a descendant
	proc, err := startBgProcess(cmd)
	if err != nil {
		return nil, err
	}
	timer := time.AfterFunc(authProbeTimeout, func() { proc.terminate(true) })
	err = cmd.Wait()
	inTime := timer.Stop()
	proc.finish()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		err = nil // the command itself ended well
	}
	if err == nil && !inTime {
		err = context.DeadlineExceeded // on Windows, a killed tree has exit code 0
	}
	return []byte(out.String()), err
}

func (t harnessTools) probeAgyAuthDetailed(binPath, accDir string) (ok bool, detail string, unified bool) {
	if ok, detail := agyAccountAuth(accDir); ok {
		return true, detail, false
	}
	// Modern Antigravity CLI (>= 1.5.28) stores a unified Google OAuth session in OS keyring;
	// `agy login --status` is the official non-interactive status probe.
	agyPath := strings.TrimSpace(binPath)
	if agyPath == "" && t.trusted == nil {
		if p, err := acp.Resolve("agy", acp.FallbackDirs()); err == nil {
			agyPath = p
		}
	}
	if agyPath != "" {
		cmd := exec.Command(agyPath, "login", "--status")
		cmd.Env = append(t.environ(filepath.Dir(agyPath)), "CI=1", "NO_COLOR=1")
		if out, err := runAuthProbe(cmd, true); err == nil {
			if ok, detail := parseAgyLoginStatus(string(out)); ok {
				return true, detail, true
			}
		}
	}
	return false, "", false
}

func parseAgyLoginStatus(output string) (bool, string) {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		if strings.Contains(low, "not signed in") || strings.Contains(low, "not logged in") {
			return false, ""
		}
		if strings.Contains(low, "signed in") {
			const marker = "signed in as "
			if idx := strings.Index(low, marker); idx >= 0 {
				rest := strings.TrimSpace(line[idx+len(marker):])
				rest = strings.TrimSuffix(rest, ".")
				if paren := strings.Index(rest, " ("); paren > 0 {
					rest = strings.TrimSpace(rest[:paren])
				}
				if rest != "" {
					return true, rest
				}
			}
			return true, "google oauth"
		}
	}
	return false, ""
}

func probeClaudeAuth(accDir string) (bool, string) {
	return probeClaudeAuthWithDir("", accDir)
}

func probeClaudeAuthWithDir(installDir, accDir string) (bool, string) {
	return harnessTools{}.probeClaudeAuthWithDir(installDir, accDir)
}

func (t harnessTools) probeClaudeAuthWithDir(installDir, accDir string) (bool, string) {
	// On macOS, Claude Code stores OAuth tokens in the macOS Keychain keyed by CLAUDE_CONFIG_DIR,
	// so `claude auth status` is the official source of truth.
	if claudePath := t.resolveClaudeCLI(installDir); claudePath != "" {
		cmd := exec.Command(claudePath, "auth", "status")
		cmd.Env = append(t.environ(filepath.Dir(claudePath)), "CLAUDE_CONFIG_DIR="+accDir, "NO_COLOR=1")
		if out, err := runAuthProbe(cmd, false); len(out) > 0 {
			var st map[string]json.RawMessage
			_ = json.Unmarshal(out, &st)
			switch string(st["loggedIn"]) {
			case "true":
				if err != nil {
					break
				}
				for _, key := range []string{"email", "authMethod"} {
					var detail string
					if json.Unmarshal(st[key], &detail) == nil && detail != "" {
						return true, detail
					}
				}
				return true, "oauth"
			case "": // not an answer
			default:
				return false, "" // it knows better than the size of the file; it says so with exit code 1
			}
		}
	}
	// Linux/Windows & fallback file-based credentials.
	credPath := filepath.Join(accDir, ".credentials.json")
	if fi, err := os.Stat(credPath); err == nil && !fi.IsDir() && fi.Size() > 2 {
		return true, claudeFileOnly
	}
	return false, ""
}

// claudeFileOnly is the detail of an account for which claude itself did not say that it is signed in.
const claudeFileOnly = "credentials"

func probeCodexAuth(accDir string) (bool, string) {
	return probeCodexAuthWithDir("", accDir)
}

func probeCodexAuthWithDir(installDir, accDir string) (bool, string) {
	return harnessTools{}.probeCodexAuthWithDir(installDir, accDir)
}

func (t harnessTools) probeCodexAuthWithDir(installDir, accDir string) (bool, string) {
	// Official Codex credentials file at $CODEX_HOME/auth.json.
	authPath := filepath.Join(accDir, "auth.json")
	if data, err := os.ReadFile(authPath); err == nil && len(data) > 2 {
		var st struct {
			OpenAIAPIKey string         `json:"OPENAI_API_KEY"`
			AuthMode     string         `json:"auth_mode"`
			Tokens       map[string]any `json:"tokens"`
		}
		if json.Unmarshal(data, &st) == nil {
			if strings.TrimSpace(st.OpenAIAPIKey) != "" {
				return true, "api key"
			}
			if len(st.Tokens) > 0 {
				if st.AuthMode != "" {
					return true, st.AuthMode
				}
				return true, "chatgpt"
			}
		}
	}
	// Fallback when Codex uses OS keyring storage (`codex login status`), preferring the managed bundled CLI.
	if codexBin, codexPrefix := t.resolveCodexCLI(installDir); codexBin != "" {
		args := append(append([]string(nil), codexPrefix...), "login", "status")
		cmd := exec.Command(codexBin, args...)
		extraDirs := []string{filepath.Dir(codexBin)}
		if nodePath, nErr := t.node(); nErr == nil {
			extraDirs = append(extraDirs, filepath.Dir(nodePath))
		}
		cmd.Env = append(t.environ(extraDirs...), "CODEX_HOME="+accDir, "NO_COLOR=1")
		if out, err := runAuthProbe(cmd, true); err == nil {
			line := strings.TrimSpace(string(out))
			if line != "" && !strings.Contains(strings.ToLower(line), "not logged in") {
				return true, "chatgpt"
			}
		}
	}
	return false, ""
}

func copyExecutableAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func isNodeScriptPath(binPath string) bool {
	check := func(p string) bool {
		switch strings.ToLower(filepath.Ext(p)) {
		case ".js", ".mjs", ".cjs":
			return true
		}
		return false
	}
	if check(binPath) {
		return true
	}
	if target, err := filepath.EvalSymlinks(binPath); err == nil && target != "" {
		return check(target)
	}
	return false
}

func probeBinaryVersion(ctx context.Context, binPath string) string {
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var (
		cmd       *exec.Cmd
		extraDirs []string
	)
	if d := filepath.Dir(binPath); d != "" && d != "." {
		extraDirs = append(extraDirs, d)
	}
	nodePath, nodeErr := acp.Resolve("node", acp.FallbackDirs())
	if nodeErr == nil {
		if nd := filepath.Dir(nodePath); nd != "" && nd != "." {
			extraDirs = append(extraDirs, nd)
		}
	}
	if isNodeScriptPath(binPath) && nodeErr == nil {
		cmd = exec.CommandContext(c, nodePath, binPath, "--version")
	} else {
		cmd = exec.CommandContext(c, binPath, "--version")
	}
	hideWindow(cmd)
	cmd.Env = append(acp.EnrichedEnviron(extraDirs...), "CI=1", "NO_COLOR=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 80 {
				return line[:80]
			}
			return line
		}
	}
	return ""
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// HarnessService is the Wails v3 service exposing managed harness installs and multi-account profiles to the frontend.
type HarnessService struct {
	manager *HarnessManager
}

func NewHarnessService(manager *HarnessManager) *HarnessService {
	return &HarnessService{manager: manager}
}

func (s *HarnessService) ListHarnesses() []ManagedHarnessStatus {
	return s.manager.ListHarnesses()
}

func (s *HarnessService) InstallHarness(id, sourcePath string) (ManagedHarnessStatus, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	return s.manager.InstallHarness(ctx, id, sourcePath)
}

func (s *HarnessService) UninstallHarness(id string) error {
	return s.manager.UninstallHarness(id)
}

func (s *HarnessService) CheckHarnessUpdates() []HarnessUpdateInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return s.manager.CheckHarnessUpdates(ctx)
}

func (s *HarnessService) UpdateHarness(harnessID string) (HarnessUpdateResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	return s.manager.UpdateHarness(ctx, harnessID)
}

func (s *HarnessService) AddAccount(harnessID, label string) (HarnessAccount, error) {
	return s.manager.AddAccount(harnessID, label)
}

func (s *HarnessService) SetActiveAccount(harnessID, accountID string) error {
	return s.manager.SetActiveAccount(harnessID, accountID)
}

func (s *HarnessService) RemoveAccount(harnessID, accountID string) error {
	return s.manager.RemoveAccount(harnessID, accountID)
}

func (s *HarnessService) SetAccountAPIKey(harnessID, accountID, value string) error {
	return s.manager.SetAccountAPIKey(harnessID, accountID, value)
}

func (s *HarnessService) LaunchAccountSignIn(harnessID, accountID string) (SignInResult, error) {
	return s.manager.LaunchAccountSignIn(harnessID, accountID)
}

func (s *HarnessService) ListModels() ModelRepositorySnapshot {
	return s.manager.ListModels()
}

func (s *HarnessService) DiscoverModels(harnessID, accountID string) (ModelRepositorySnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	return s.manager.DiscoverModels(ctx, harnessID, accountID)
}

func (s *HarnessService) SetModelEnabled(harnessID, accountID, modelID string, enabled bool) (ModelRepositorySnapshot, error) {
	return s.manager.SetModelEnabled(harnessID, accountID, modelID, enabled)
}

func (s *HarnessService) AddCustomModel(harnessID, accountID, modelID, name string) (ModelRepositorySnapshot, error) {
	return s.manager.AddCustomModel(harnessID, accountID, modelID, name)
}

func (s *HarnessService) RemoveCustomModel(harnessID, accountID, modelID string) (ModelRepositorySnapshot, error) {
	return s.manager.RemoveCustomModel(harnessID, accountID, modelID)
}

// ServiceShutdown stops the background model discovery timer when the app quits.
func (s *HarnessService) ServiceShutdown() error {
	s.manager.vibeLogins.shutdown()
	s.manager.StopModelDiscovery()
	return nil
}
