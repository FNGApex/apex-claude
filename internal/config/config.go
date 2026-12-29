// Package config loads, validates, saves, and resolves static per-repo Apex configuration (.apex/config.json or
// repo-root apex.config.json), including offloaded state, workers, and skills directories.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	"apex/internal/exit"
	"apex/internal/store"
)

const (
	CurrentVersion   = 1
	CanonicalRelPath = ".apex/config.json"
	RootRelPath      = "apex.config.json"
	MaxConfigBytes   = 64 << 10

	WorkflowT3       = "t3"
	WorkflowApexCode = "apexcode"
	// Legacy workflow values accepted on read for backwards-compatible repo/app loading.
	WorkflowMonoHarness  = "mono-harness"
	WorkflowMultiHarness = "multi-harness"
	WorkflowMultiAgent   = "multi-agent"

	EnvLocal  = "local"
	EnvWSL    = "wsl"
	EnvTart   = "tart"
	EnvVM     = "vm"
	EnvRemote = "remote"

	HostKeyAcceptNew = "accept-new"
	HostKeyStrict    = "strict"
	HostKeyPinned    = "pinned"

	SandboxOff       = "off"
	SandboxWorkspace = "workspace"
	SandboxStrict    = "strict"

	NetworkAllow    = "allow"
	NetworkLoopback = "loopback"
	NetworkDeny     = "deny"

	HelperModeAuto     = "auto"
	HelperModeRequired = "required"
	HelperModeOff      = "off"

	OrchestrationDirect = "direct"
	OrchestrationSwarm  = "swarm"
)

var (
	envVarNameRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hostFingerprintRe = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/=]{32,64}$`)
	profileNameRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	poolNameRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

	blockedEnvVars = map[string]struct{}{
		"ANTHROPIC_API_KEY":     {},
		"ANTHROPIC_AUTH_TOKEN":  {},
		"OPENAI_API_KEY":        {},
		"CODEX_API_KEY":         {},
		"GEMINI_API_KEY":        {},
		"GOOGLE_API_KEY":        {},
		"GOOGLE_GENAI_API_KEY":  {},
		"CLAUDE_API_KEY":        {},
		"ANTIGRAVITY_API_KEY":   {},
		"XAI_API_KEY":           {},
		"GROK_CODE_XAI_API_KEY": {},
		"MISTRAL_API_KEY":       {},
		"OPENROUTER_API_KEY":    {},
		"AWS_ACCESS_KEY_ID":     {},
		"AWS_SECRET_ACCESS_KEY": {},
		"AWS_SESSION_TOKEN":     {},
		"GITHUB_TOKEN":          {},
		"GH_TOKEN":              {},
		"NPM_TOKEN":             {},
		"SSH_AUTH_SOCK":         {},
		"SSH_AGENT_PID":         {},
		"SSH_ASKPASS":           {},
		"SSH_ASKPASS_REQUIRE":   {},
		"GIT_ASKPASS":           {},
		"GIT_SSH_COMMAND":       {},
		"BASH_ENV":              {},
		"ENV":                   {},
		"PROMPT_COMMAND":        {},
		"LD_PRELOAD":            {},
		"LD_LIBRARY_PATH":       {},
		"DYLD_INSERT_LIBRARIES": {},
		"DYLD_LIBRARY_PATH":     {},
		"DYLD_FRAMEWORK_PATH":   {},
		"WSLENV":                {},
	}
)

// Config is the static per-repo configuration document stored at .apex/config.json or apex.config.json.
type Config struct {
	Version     int               `json:"version"`
	Project     ProjectMeta       `json:"project,omitempty"`
	Directories DirectoriesConfig `json:"directories,omitempty"`
	Defaults    DefaultsConfig    `json:"defaults,omitempty"`
	Environment EnvironmentConfig `json:"environment,omitempty"`
	Worktrees   *WorktreesConfig  `json:"worktrees,omitempty"`
	Leases        *LeasesConfig        `json:"leases,omitempty"`
	Checks        *ChecksConfig        `json:"checks,omitempty"`
	Doctor        *DoctorConfig        `json:"doctor,omitempty"`
	Toolbox       *ToolboxConfig       `json:"toolbox,omitempty"`
	Orchestration *OrchestrationConfig `json:"orchestration,omitempty"`
}

// ToolboxConfig configures a project's connection and optional version pin to the Central Toolbox store.
type ToolboxConfig struct {
	Path string `json:"path,omitempty"`
	Pin  string `json:"pin,omitempty"`
}

// OrchestrationConfig configures opt-in Swarm Mode orchestration defaults for the repository.
type OrchestrationConfig struct {
	Mode                 string              `json:"mode,omitempty"` // "" | "direct" | "swarm" (default "direct")
	MaxParallelFeatures  int                 `json:"maxParallelFeatures,omitempty"`
	MaxWorkersPerFeature int                 `json:"maxWorkersPerFeature,omitempty"`
	Watchdog             *WatchdogConfig     `json:"watchdog,omitempty"`
	QuotaRouting         *QuotaRoutingConfig `json:"quotaRouting,omitempty"`
}

// WatchdogConfig overrides hardware resource gating thresholds for Swarm Mode's deterministic watchdog.
type WatchdogConfig struct {
	MinFreeDiskGB float64 `json:"minFreeDiskGb,omitempty"`
	MaxRAMPercent float64 `json:"maxRamPercent,omitempty"`
	MaxLoadPerCPU float64 `json:"maxLoadPerCpu,omitempty"`
}

// QuotaRoutingConfig configures per-provider quota awareness and account selection for Swarm Mode.
type QuotaRoutingConfig struct {
	Enabled         *bool  `json:"enabled,omitempty"`
	PreferHarness   string `json:"preferHarness,omitempty"`
	FailoverEnabled *bool  `json:"failoverEnabled,omitempty"`
}

// WorktreesConfig holds repo-specific worktree safety, audit/reap, concurrency, and sparse-checkout settings.
type WorktreesConfig struct {
	IntegrationRefs        []string            `json:"integrationRefs,omitempty"`
	ProtectedBranches      []string            `json:"protectedBranches,omitempty"`
	IgnoredAllowlist       []string            `json:"ignoredAllowlist,omitempty"`
	ParentDirs             []string            `json:"parentDirs,omitempty"`
	ReapMinAgeHours        int                 `json:"reapMinAgeHours,omitempty"`
	MaxConcurrentCheckouts int                 `json:"maxConcurrentCheckouts,omitempty"`
	SparseProfiles         map[string][]string `json:"sparseProfiles,omitempty"`
}

// LeasePoolConfig defines capacity, TTL, runtime, and hardware headroom thresholds for a lease pool.
type LeasePoolConfig struct {
	Max           int     `json:"max,omitempty"`
	DefaultTTLSec int     `json:"defaultTtlSec,omitempty"`
	MaxRuntimeSec int     `json:"maxRuntimeSec,omitempty"`
	MinFreeRAMGB  float64 `json:"minFreeRamGb,omitempty"`
	MinFreeVRAMMB int     `json:"minFreeVramMb,omitempty"`
}

// LeasesConfig configures repo-specific hardware lease pools and optional stateDir/enforcement overrides.
type LeasesConfig struct {
	StateDir          string                     `json:"stateDir,omitempty"`
	EnforceMaxRuntime *bool                      `json:"enforceMaxRuntime,omitempty"`
	Pools             map[string]LeasePoolConfig `json:"pools,omitempty"`
}

// CheckRoute maps changed path globs/prefixes to check commands for inner-loop vs merge-gate verification.
type CheckRoute struct {
	Name          string   `json:"name"`
	WhenChanged   []string `json:"whenChanged,omitempty"`
	Commands      []string `json:"commands,omitempty"`
	MergeGateOnly bool     `json:"mergeGateOnly,omitempty"`
	SkipChecks    bool     `json:"skipChecks,omitempty"`
}

// ChecksConfig configures precommit scope guardrails and path-scoped check routing.
type ChecksConfig struct {
	ProtectedPaths []string     `json:"protectedPaths,omitempty"`
	Routing        []CheckRoute `json:"routing,omitempty"`
}

// DoctorConfig overrides pipeline health warning/critical thresholds for `apex doctor`.
type DoctorConfig struct {
	LooseWarn      int     `json:"looseWarn,omitempty"`
	LooseCrit      int     `json:"looseCrit,omitempty"`
	MinFreeDiskGB  float64 `json:"minFreeDiskGb,omitempty"`
	MinFreeDiskPct float64 `json:"minFreeDiskPct,omitempty"`
	MaxWorktrees   int     `json:"maxWorktrees,omitempty"`
}

type ProjectMeta struct {
	Name        string   `json:"name,omitempty"`
	Description string   `json:"description,omitempty"`
	Workflow    string   `json:"workflow,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

type DirectoriesConfig struct {
	ProjectDir string `json:"projectDir,omitempty"`
	StateDir   string `json:"stateDir,omitempty"`
	WorkersDir string `json:"workersDir,omitempty"`
	SkillsDir  string `json:"skillsDir,omitempty"`
}

type DefaultsConfig struct {
	Harness string            `json:"harness,omitempty"`
	Model   string            `json:"model,omitempty"`
	Effort  string            `json:"effort,omitempty"`
	Tiers   map[string]string `json:"tiers,omitempty"`
}

// SandboxConfig configures OS-level sandboxing for commands and agents executed in an environment.
type SandboxConfig struct {
	Mode          string   `json:"mode,omitempty"`          // "" | "off" | "workspace" | "strict"
	Network       string   `json:"network,omitempty"`       // "" | "allow" | "loopback" | "deny"
	ReadOnlyPaths []string `json:"readOnlyPaths,omitempty"` // extra read-only paths
	WritablePaths []string `json:"writablePaths,omitempty"` // extra writable paths (strictly checked against IsSensitiveHostPath!)
	DenyPaths     []string `json:"denyPaths,omitempty"`     // extra denied paths
	ScrubEnv      *bool    `json:"scrubEnv,omitempty"`      // default true when sandbox active
	AllowFallback bool     `json:"allowFallback,omitempty"` // fail-closed by default (false) if OS sandbox tool unavailable
}

type EnvironmentConfig struct {
	Target           string            `json:"target,omitempty"`
	Distro           string            `json:"distro,omitempty"`
	VMName           string            `json:"vmName,omitempty"`
	Host             string            `json:"host,omitempty"`
	User             string            `json:"user,omitempty"`
	Port             int               `json:"port,omitempty"`
	WorkDir          string            `json:"workDir,omitempty"`
	Mounts           []string          `json:"mounts,omitempty"`
	CredentialID     string            `json:"credentialId,omitempty"`
	HostKeyPolicy    string            `json:"hostKeyPolicy,omitempty"`
	KnownHostsPath   string            `json:"knownHostsPath,omitempty"`
	HostFingerprint  string            `json:"hostFingerprint,omitempty"`
	ForwardMCP       *bool             `json:"forwardMcp,omitempty"`
	AutoStart        bool              `json:"autoStart,omitempty"`
	Headless         *bool             `json:"headless,omitempty"`
	EnvAllowlist     []string          `json:"envAllowlist,omitempty"`
	Sandbox          *SandboxConfig    `json:"sandbox,omitempty"`
	HelperMode       string            `json:"helperMode,omitempty"`       // "" | "auto" | "required" | "off"
	HelperPath       string            `json:"helperPath,omitempty"`       // optional guest absolute POSIX path to apex-remote
	RemoteDaemonAddr string            `json:"remoteDaemonAddr,omitempty"` // optional direct mTLS daemon host:port
	RemoteTLSCACert  string            `json:"remoteTlsCaCert,omitempty"`  // optional CA cert file path for mTLS daemon
	Metadata         map[string]string `json:"metadata,omitempty"`
}

type OffloadOptions struct {
	StateDir   string
	WorkersDir string
	CopyOnly   bool
	RootFile   bool
}

type OffloadResult struct {
	ConfigPath    string `json:"configPath"`
	OldStateDir   string `json:"oldStateDir"`
	NewStateDir   string `json:"newStateDir"`
	OldWorkersDir string `json:"oldWorkersDir,omitempty"`
	NewWorkersDir string `json:"newWorkersDir,omitempty"`
	CopiedFiles   int    `json:"copiedFiles"`
	CopyOnly      bool   `json:"copyOnly"`
}

// ValidIntegration reports whether w is empty or one of the two supported multi-ACP frontend integrations.
func ValidIntegration(w string) bool {
	switch w {
	case "", WorkflowT3, WorkflowApexCode:
		return true
	default:
		return false
	}
}

// ValidWorkflow reports whether w is empty, a supported integration workflow, or a legacy workflow kept for read compatibility.
func ValidWorkflow(w string) bool {
	switch w {
	case "", WorkflowT3, WorkflowApexCode, WorkflowMonoHarness, WorkflowMultiHarness, WorkflowMultiAgent:
		return true
	default:
		return false
	}
}

// ValidEnvTarget reports whether t is empty or a supported environment target.
func ValidEnvTarget(t string) bool {
	switch t {
	case "", EnvLocal, EnvWSL, EnvTart, EnvVM, EnvRemote:
		return true
	default:
		return false
	}
}

// ValidHostKeyPolicy reports whether p is empty or a supported SSH host-key verification policy.
func ValidHostKeyPolicy(p string) bool {
	switch p {
	case "", HostKeyAcceptNew, HostKeyStrict, HostKeyPinned:
		return true
	default:
		return false
	}
}

// ValidSandboxMode reports whether m is empty or a supported sandbox mode.
func ValidSandboxMode(m string) bool {
	switch m {
	case "", SandboxOff, SandboxWorkspace, SandboxStrict:
		return true
	default:
		return false
	}
}

// ValidSandboxNetwork reports whether n is empty or a supported sandbox network policy.
func ValidSandboxNetwork(n string) bool {
	switch n {
	case "", NetworkAllow, NetworkLoopback, NetworkDeny:
		return true
	default:
		return false
	}
}

// ValidHelperMode reports whether m is empty or a supported remote helper mode.
func ValidHelperMode(m string) bool {
	switch m {
	case "", HelperModeAuto, HelperModeRequired, HelperModeOff:
		return true
	default:
		return false
	}
}

// ValidOrchestrationMode reports whether m is empty or a supported orchestration mode.
func ValidOrchestrationMode(m string) bool {
	switch m {
	case "", OrchestrationDirect, OrchestrationSwarm:
		return true
	default:
		return false
	}
}

// ValidateHelperPath validates an optional guest absolute POSIX path to the apex-remote binary.
func ValidateHelperPath(val string) error {
	if val == "" {
		return nil
	}
	if err := checkSingleLine("environment.helperPath", val); err != nil {
		return err
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%w: environment.helperPath must not start with '-'", exit.Corrupt)
	}
	if !strings.HasPrefix(val, "/") {
		return fmt.Errorf("%w: environment.helperPath %q must be an absolute POSIX path starting with '/'", exit.Corrupt, val)
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '.', '_', '/', '+', '@', '-':
			continue
		}
		return fmt.Errorf("%w: environment.helperPath contains disallowed character %q", exit.Corrupt, c)
	}
	for _, seg := range strings.Split(val, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: environment.helperPath %q must not contain '..' segments", exit.Corrupt, val)
		}
	}
	if path.Clean(val) == "/" {
		return fmt.Errorf("%w: environment.helperPath %q must not be bare '/'", exit.Corrupt, val)
	}
	return nil
}

// ValidateRemoteDaemonAddr validates an optional direct mTLS remote daemon host:port address.
func ValidateRemoteDaemonAddr(val string) error {
	if val == "" {
		return nil
	}
	if err := checkSingleLine("environment.remoteDaemonAddr", val); err != nil {
		return err
	}
	host, portStr, err := net.SplitHostPort(val)
	if err != nil {
		return fmt.Errorf("%w: invalid environment.remoteDaemonAddr %q: %v", exit.Corrupt, val, err)
	}
	if host == "" {
		return fmt.Errorf("%w: environment.remoteDaemonAddr %q must include a host", exit.Corrupt, val)
	}
	if err := ValidateEnvIdentifier("environment.remoteDaemonAddr", host); err != nil {
		return err
	}
	if strings.ContainsAny(host, "@ /+~") {
		return fmt.Errorf("%w: environment.remoteDaemonAddr host %q contains disallowed character", exit.Corrupt, host)
	}
	if strings.Contains(host, ":") {
		if ip := net.ParseIP(host); ip == nil {
			return fmt.Errorf("%w: environment.remoteDaemonAddr host %q is not a valid IPv6 address", exit.Corrupt, host)
		}
	}
	if portStr == "" {
		return fmt.Errorf("%w: environment.remoteDaemonAddr %q must include a port", exit.Corrupt, val)
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return fmt.Errorf("%w: environment.remoteDaemonAddr port %q must be numeric", exit.Corrupt, portStr)
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("%w: invalid environment.remoteDaemonAddr port %q (want 1..65535)", exit.Corrupt, portStr)
	}
	return nil
}

// ValidateTLSFilePath validates a TLS CA/cert file path (empty allowed).
// It rejects control characters, leading '-', '"', trailing '\', '..' escaping root, dangling symlinks,
// filesystem root, bare $HOME, sensitive dotfiles, and sensitive host credential directories.
func ValidateTLSFilePath(root, field, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if err := checkSingleLine(field, raw); err != nil {
		return "", err
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: %s must not be blank", exit.Corrupt, field)
	}
	if strings.HasPrefix(s, "-") {
		return "", fmt.Errorf("%w: %s must not start with '-'", exit.Corrupt, field)
	}
	if strings.Contains(s, `"`) {
		return "", fmt.Errorf("%w: %s must not contain double quotes", exit.Corrupt, field)
	}
	if strings.HasSuffix(s, `\`) {
		return "", fmt.Errorf("%w: %s must not end with backslash", exit.Corrupt, field)
	}
	if s == "~" || s == "~/" || s == `~\` {
		return "", fmt.Errorf("%w: %s must not be bare home directory", exit.Corrupt, field)
	}
	if !filepath.IsAbs(s) && !isForeignWindowsPath(s) && !isForeignPOSIXPath(s) && !strings.HasPrefix(s, "~/") && !strings.HasPrefix(s, `~\`) {
		relClean := path.Clean(strings.ReplaceAll(s, `\`, "/"))
		if relClean == ".." || strings.HasPrefix(relClean, "../") {
			return "", fmt.Errorf("%w: %s %q escapes repository root", exit.Corrupt, field, raw)
		}
	}
	if isForeignWindowsPath(s) {
		if isWindowsFSRoot(s) {
			return "", fmt.Errorf("%w: %s must not be filesystem root", exit.Corrupt, field)
		}
		if isSensitiveWindowsPath(s) {
			return "", fmt.Errorf("%w: %s %q points to a sensitive path", exit.Corrupt, field, raw)
		}
		if isSensitiveDotfile(strings.ReplaceAll(s[2:], `\`, "/")) {
			return "", fmt.Errorf("%w: %s %q points to a sensitive dotfile", exit.Corrupt, field, raw)
		}
		return s, nil
	}
	if isForeignPOSIXPath(s) {
		clean := path.Clean(s)
		if clean == "/" {
			return "", fmt.Errorf("%w: %s must not be filesystem root", exit.Corrupt, field)
		}
		if isSensitivePOSIXPath(clean) {
			return "", fmt.Errorf("%w: %s %q points to a sensitive path", exit.Corrupt, field, raw)
		}
		if isSensitiveDotfile(clean) {
			return "", fmt.Errorf("%w: %s %q points to a sensitive dotfile", exit.Corrupt, field, raw)
		}
		return clean, nil
	}

	resolved, err := resolveMountHostPath(root, s)
	if err != nil {
		return "", fmt.Errorf("%w: invalid %s: %v", exit.Corrupt, field, err)
	}
	if isSensitiveDotfile(resolved) {
		return "", fmt.Errorf("%w: %s %q points to a sensitive dotfile", exit.Corrupt, field, raw)
	}
	if !filepath.IsAbs(resolved) {
		return resolved, nil
	}
	if err := checkNoDanglingSymlinks(resolved); err != nil {
		return "", fmt.Errorf("%w: invalid %s: %v", exit.Corrupt, field, err)
	}
	canon := canonicalPath(resolved)
	if isSensitiveDotfile(canon) {
		return "", fmt.Errorf("%w: %s %q resolves to sensitive dotfile %q", exit.Corrupt, field, raw, canon)
	}
	if IsSensitiveHostPath(resolved) || IsSensitiveHostPath(canon) {
		return "", fmt.Errorf("%w: %s %q points to a sensitive path", exit.Corrupt, field, raw)
	}
	return resolved, nil
}

// ValidateEnvIdentifier validates distro, vmName, host, and user fields against leading flags, control characters,
// whitespace, NUL bytes, '..' segments, and shell metacharacters. Host fields reject '@', '/', '~', '+' and only
// allow '[' and ']' as an outer pair wrapping a valid IPv6 literal. Distro and vmName fields also reject '@'.
func ValidateEnvIdentifier(field, val string) error {
	if val == "" {
		return nil
	}
	if err := checkSingleLine(field, val); err != nil {
		return err
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%w: %s must not start with '-'", exit.Corrupt, field)
	}
	if strings.Contains(val, "..") {
		return fmt.Errorf("%w: %s must not contain '..'", exit.Corrupt, field)
	}
	isHost := field == "environment.host" || field == "host" || strings.HasSuffix(strings.ToLower(field), "host")
	isDistroOrVM := field == "environment.distro" || field == "distro" ||
		field == "environment.vmName" || field == "vmName" ||
		strings.HasSuffix(strings.ToLower(field), "distro") ||
		strings.HasSuffix(strings.ToLower(field), "vmname") ||
		strings.HasSuffix(strings.ToLower(field), "-vm")

	if isHost && strings.ContainsAny(val, "[]") {
		if !strings.HasPrefix(val, "[") || !strings.HasSuffix(val, "]") {
			return fmt.Errorf("%w: %s brackets must wrap a single IPv6 literal", exit.Corrupt, field)
		}
		inner := val[1 : len(val)-1]
		if strings.ContainsAny(inner, "[]") {
			return fmt.Errorf("%w: %s contains invalid IPv6 brackets", exit.Corrupt, field)
		}
		ip := net.ParseIP(inner)
		if ip == nil || !strings.Contains(inner, ":") {
			return fmt.Errorf("%w: %s bracketed value %q is not a valid IPv6 literal", exit.Corrupt, field, val)
		}
		return nil
	}

	for i := 0; i < len(val); i++ {
		c := val[i]
		if c == 0 || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			return fmt.Errorf("%w: %s contains whitespace or control character", exit.Corrupt, field)
		}
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '.', '_', ':', '-':
			continue
		case '@':
			if !isHost && !isDistroOrVM {
				continue
			}
		case '/', '+', '~':
			if !isHost {
				continue
			}
		}
		return fmt.Errorf("%w: %s contains disallowed character %q", exit.Corrupt, field, c)
	}
	return nil
}

// ValidateGuestWorkDir validates an absolute POSIX guest path (empty allowed).
func ValidateGuestWorkDir(val string) error {
	if val == "" {
		return nil
	}
	if err := checkSingleLine("environment.workDir", val); err != nil {
		return err
	}
	if !strings.HasPrefix(val, "/") {
		return fmt.Errorf("%w: guest path %q must be an absolute POSIX path starting with '/'", exit.Corrupt, val)
	}
	for _, seg := range strings.Split(val, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: guest path %q must not contain '..' segments", exit.Corrupt, val)
		}
	}
	if path.Clean(val) == "/" {
		return fmt.Errorf("%w: guest path %q must not be bare '/'", exit.Corrupt, val)
	}
	return nil
}

// ValidateEnvVarAllowlistEntry validates a forwarded environment variable name and rejects credential/injection vars.
func ValidateEnvVarAllowlistEntry(name string) error {
	if !envVarNameRe.MatchString(name) {
		return fmt.Errorf("%w: invalid environment variable name %q", exit.Corrupt, name)
	}
	if _, blocked := blockedEnvVars[strings.ToUpper(name)]; blocked {
		return fmt.Errorf("%w: environment variable %q is blocked for security reasons", exit.Corrupt, name)
	}
	return nil
}

// Find checks <root>/.apex/config.json first, then <root>/apex.config.json. It returns any existing entry
// (including directories or dangling symlinks) so Load reports non-regular files as exit.Corrupt.
func Find(root string) (string, bool) {
	for _, rel := range []string{CanonicalRelPath, RootRelPath} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Lstat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// Parse decodes and validates a static config JSON document strictly.
func Parse(data []byte) (*Config, error) {
	if len(data) > MaxConfigBytes {
		return nil, fmt.Errorf("%w: config exceeds %d bytes", exit.Corrupt, MaxConfigBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: config must be a JSON object", exit.Corrupt)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%w: invalid config JSON: %v", exit.Corrupt, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: config must contain a single JSON object", exit.Corrupt)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Load finds, reads (bounded to MaxConfigBytes), parses, and validates the repo's static config.
// If no config file exists, it returns (nil, "", nil).
func Load(root string) (*Config, string, error) {
	p, ok := Find(root)
	if !ok {
		return nil, "", nil
	}
	info, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, p, fmt.Errorf("%w: config %s target does not exist: %v", exit.Corrupt, p, err)
		}
		return nil, p, err
	}
	if !info.Mode().IsRegular() {
		return nil, p, fmt.Errorf("%w: config %s is not a regular file", exit.Corrupt, p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, p, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxConfigBytes+1))
	if err != nil {
		return nil, p, err
	}
	if len(data) > MaxConfigBytes {
		return nil, p, fmt.Errorf("%w: config %s exceeds %d bytes", exit.Corrupt, p, MaxConfigBytes)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, p, fmt.Errorf("%s: %w", p, err)
	}
	if err := cfg.validateDirsForRoot(root); err != nil {
		return nil, p, fmt.Errorf("%s: %w", p, err)
	}
	return cfg, p, nil
}

// Validate checks version, enums, port range, printable single-line strings, and directory paths.
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("%w: config is nil", exit.Corrupt)
	}
	if c.Version != CurrentVersion {
		return fmt.Errorf("%w: unsupported config version %d (want %d)", exit.Corrupt, c.Version, CurrentVersion)
	}
	if !ValidWorkflow(c.Project.Workflow) {
		return fmt.Errorf("%w: invalid project.workflow %q", exit.Corrupt, c.Project.Workflow)
	}
	if !ValidEnvTarget(c.Environment.Target) {
		return fmt.Errorf("%w: invalid environment.target %q", exit.Corrupt, c.Environment.Target)
	}
	if !ValidHostKeyPolicy(c.Environment.HostKeyPolicy) {
		return fmt.Errorf("%w: invalid environment.hostKeyPolicy %q", exit.Corrupt, c.Environment.HostKeyPolicy)
	}
	if c.Environment.HostKeyPolicy == HostKeyPinned && c.Environment.HostFingerprint == "" {
		return fmt.Errorf("%w: environment.hostFingerprint is required when hostKeyPolicy is %q", exit.Corrupt, HostKeyPinned)
	}
	if c.Environment.HostFingerprint != "" {
		if err := checkSingleLine("environment.hostFingerprint", c.Environment.HostFingerprint); err != nil {
			return err
		}
		if !hostFingerprintRe.MatchString(c.Environment.HostFingerprint) {
			return fmt.Errorf("%w: invalid environment.hostFingerprint %q (want SHA256:<base64>)", exit.Corrupt, c.Environment.HostFingerprint)
		}
	}
	if c.Environment.Port < 0 || c.Environment.Port > 65535 {
		return fmt.Errorf("%w: invalid environment.port %d (want 0..65535)", exit.Corrupt, c.Environment.Port)
	}
	for _, f := range []struct {
		name string
		val  string
	}{
		{"project.name", c.Project.Name},
		{"project.description", c.Project.Description},
		{"defaults.harness", c.Defaults.Harness},
		{"defaults.model", c.Defaults.Model},
		{"defaults.effort", c.Defaults.Effort},
	} {
		if err := checkSingleLine(f.name, f.val); err != nil {
			return err
		}
	}
	for _, id := range []struct {
		name string
		val  string
	}{
		{"environment.distro", c.Environment.Distro},
		{"environment.vmName", c.Environment.VMName},
		{"environment.host", c.Environment.Host},
		{"environment.user", c.Environment.User},
	} {
		if err := ValidateEnvIdentifier(id.name, id.val); err != nil {
			return err
		}
	}
	if err := ValidateGuestWorkDir(c.Environment.WorkDir); err != nil {
		return err
	}
	if c.Environment.CredentialID != "" {
		if err := checkSingleLine("environment.credentialId", c.Environment.CredentialID); err != nil {
			return err
		}
		if strings.ContainsFunc(c.Environment.CredentialID, unicode.IsSpace) {
			return fmt.Errorf("%w: environment.credentialId must not contain whitespace", exit.Corrupt)
		}
		if strings.Contains(strings.ToUpper(c.Environment.CredentialID), "-----BEGIN") {
			return fmt.Errorf("%w: environment.credentialId must not contain raw PEM key material", exit.Corrupt)
		}
	}
	if c.Environment.KnownHostsPath != "" {
		if _, err := ValidateKnownHostsPath("", c.Environment.KnownHostsPath); err != nil {
			return err
		}
	}
	if !ValidHelperMode(c.Environment.HelperMode) {
		return fmt.Errorf("%w: invalid environment.helperMode %q", exit.Corrupt, c.Environment.HelperMode)
	}
	if err := ValidateHelperPath(c.Environment.HelperPath); err != nil {
		return err
	}
	if err := ValidateRemoteDaemonAddr(c.Environment.RemoteDaemonAddr); err != nil {
		return err
	}
	if c.Environment.RemoteTLSCACert != "" {
		if _, err := ValidateTLSFilePath("", "environment.remoteTlsCaCert", c.Environment.RemoteTLSCACert); err != nil {
			return err
		}
	}
	if c.Environment.Sandbox != nil {
		if err := validateSandboxConfig("", c.Environment.Sandbox); err != nil {
			return err
		}
		if c.Environment.Target != "" && c.Environment.Target != EnvLocal &&
			c.Environment.HelperMode == HelperModeOff &&
			(c.Environment.Sandbox.Mode == SandboxWorkspace || c.Environment.Sandbox.Mode == SandboxStrict) {
			return fmt.Errorf("%w: environment.helperMode %q is incompatible with active sandbox mode %q on target %q",
				exit.Corrupt, c.Environment.HelperMode, c.Environment.Sandbox.Mode, c.Environment.Target)
		}
	}
	for i, tag := range c.Project.Tags {
		if err := checkSingleLine(fmt.Sprintf("project.tags[%d]", i), tag); err != nil {
			return err
		}
	}
	for k, v := range c.Defaults.Tiers {
		if k == "" {
			return fmt.Errorf("%w: defaults.tiers key must not be empty", exit.Corrupt)
		}
		if err := checkSingleLine("defaults.tiers key", k); err != nil {
			return err
		}
		if err := checkSingleLine("defaults.tiers."+k, v); err != nil {
			return err
		}
	}
	if _, err := ParseMounts("", c.Environment.Mounts); err != nil {
		return err
	}
	for i, name := range c.Environment.EnvAllowlist {
		if err := ValidateEnvVarAllowlistEntry(name); err != nil {
			return fmt.Errorf("environment.envAllowlist[%d]: %w", i, err)
		}
	}
	for k, v := range c.Environment.Metadata {
		if k == "" {
			return fmt.Errorf("%w: environment.metadata key must not be empty", exit.Corrupt)
		}
		if err := checkSingleLine("environment.metadata key", k); err != nil {
			return err
		}
		if err := checkSingleLine("environment.metadata."+k, v); err != nil {
			return err
		}
	}
	for _, d := range []struct {
		name string
		val  string
	}{
		{"directories.projectDir", c.Directories.ProjectDir},
		{"directories.stateDir", c.Directories.StateDir},
		{"directories.workersDir", c.Directories.WorkersDir},
		{"directories.skillsDir", c.Directories.SkillsDir},
	} {
		if d.val == "" {
			continue
		}
		if err := validateDirField(d.name, d.val); err != nil {
			return err
		}
	}
	if c.Worktrees != nil {
		if err := validateWorktreesConfig(c.Worktrees); err != nil {
			return err
		}
	}
	if c.Leases != nil {
		if err := validateLeasesConfig(c.Leases); err != nil {
			return err
		}
	}
	if c.Checks != nil {
		if err := validateChecksConfig(c.Checks); err != nil {
			return err
		}
	}
	if c.Doctor != nil {
		if err := validateDoctorConfig(c.Doctor); err != nil {
			return err
		}
	}
	if c.Orchestration != nil {
		if err := validateOrchestrationConfig(c.Orchestration); err != nil {
			return err
		}
	}
	return nil
}

func validateOrchestrationConfig(o *OrchestrationConfig) error {
	if !ValidOrchestrationMode(o.Mode) {
		return fmt.Errorf("%w: invalid orchestration.mode %q (want %q or %q)", exit.Corrupt, o.Mode, OrchestrationDirect, OrchestrationSwarm)
	}
	if o.MaxParallelFeatures < 0 || o.MaxParallelFeatures > 16 {
		return fmt.Errorf("%w: orchestration.maxParallelFeatures must be 0..16", exit.Corrupt)
	}
	if o.MaxWorkersPerFeature < 0 || o.MaxWorkersPerFeature > 16 {
		return fmt.Errorf("%w: orchestration.maxWorkersPerFeature must be 0..16", exit.Corrupt)
	}
	if o.Watchdog != nil {
		w := o.Watchdog
		if math.IsNaN(w.MinFreeDiskGB) || math.IsInf(w.MinFreeDiskGB, 0) || w.MinFreeDiskGB < 0 {
			return fmt.Errorf("%w: orchestration.watchdog.minFreeDiskGb must be >= 0", exit.Corrupt)
		}
		if math.IsNaN(w.MaxRAMPercent) || math.IsInf(w.MaxRAMPercent, 0) || w.MaxRAMPercent < 0 || w.MaxRAMPercent > 100 {
			return fmt.Errorf("%w: orchestration.watchdog.maxRamPercent must be 0..100", exit.Corrupt)
		}
		if math.IsNaN(w.MaxLoadPerCPU) || math.IsInf(w.MaxLoadPerCPU, 0) || w.MaxLoadPerCPU < 0 {
			return fmt.Errorf("%w: orchestration.watchdog.maxLoadPerCpu must be >= 0", exit.Corrupt)
		}
	}
	if o.QuotaRouting != nil && o.QuotaRouting.PreferHarness != "" {
		h := o.QuotaRouting.PreferHarness
		if err := checkSingleLine("orchestration.quotaRouting.preferHarness", h); err != nil {
			return err
		}
		switch h {
		case "claude", "agy", "codex", "grok", "vibe":
		default:
			return fmt.Errorf("%w: invalid orchestration.quotaRouting.preferHarness %q (want claude, agy, codex, grok, or vibe)", exit.Corrupt, h)
		}
	}
	return nil
}

func validateWorktreesConfig(w *WorktreesConfig) error {
	if w.ReapMinAgeHours < 0 {
		return fmt.Errorf("%w: worktrees.reapMinAgeHours must be >= 0", exit.Corrupt)
	}
	if w.MaxConcurrentCheckouts < 0 || w.MaxConcurrentCheckouts > 32 {
		return fmt.Errorf("%w: worktrees.maxConcurrentCheckouts must be 0..32", exit.Corrupt)
	}
	for i, ref := range w.IntegrationRefs {
		if err := validateRefPattern(fmt.Sprintf("worktrees.integrationRefs[%d]", i), ref, false); err != nil {
			return err
		}
	}
	for i, br := range w.ProtectedBranches {
		if err := validateRefPattern(fmt.Sprintf("worktrees.protectedBranches[%d]", i), br, true); err != nil {
			return err
		}
	}
	for i, p := range w.IgnoredAllowlist {
		if err := validateRelPattern(fmt.Sprintf("worktrees.ignoredAllowlist[%d]", i), p); err != nil {
			return err
		}
	}
	for i, dir := range w.ParentDirs {
		if err := validateDirField(fmt.Sprintf("worktrees.parentDirs[%d]", i), dir); err != nil {
			return err
		}
	}
	for name, patterns := range w.SparseProfiles {
		if !profileNameRe.MatchString(name) {
			return fmt.Errorf("%w: worktrees.sparseProfiles key %q must match %s", exit.Corrupt, name, profileNameRe)
		}
		if len(patterns) == 0 {
			return fmt.Errorf("%w: worktrees.sparseProfiles.%s must list at least one pattern", exit.Corrupt, name)
		}
		for i, pat := range patterns {
			if err := checkSingleLine(fmt.Sprintf("worktrees.sparseProfiles.%s[%d]", name, i), pat); err != nil {
				return err
			}
			s := strings.TrimSpace(pat)
			if s == "" {
				return fmt.Errorf("%w: worktrees.sparseProfiles.%s[%d] must not be blank", exit.Corrupt, name, i)
			}
			for _, seg := range strings.FieldsFunc(strings.TrimPrefix(s, "!"), func(r rune) bool { return r == '/' || r == '\\' }) {
				if seg == ".." {
					return fmt.Errorf("%w: worktrees.sparseProfiles.%s[%d] %q must not contain '..'", exit.Corrupt, name, i, pat)
				}
			}
		}
	}
	return nil
}

func validateRefPattern(field, raw string, allowGlob bool) error {
	if err := checkSingleLine(field, raw); err != nil {
		return err
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("%w: %s must not be blank", exit.Corrupt, field)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%w: %s must not start with '-'", exit.Corrupt, field)
	}
	if strings.Contains(s, "..") {
		return fmt.Errorf("%w: %s must not contain '..'", exit.Corrupt, field)
	}
	if strings.ContainsFunc(s, unicode.IsSpace) {
		return fmt.Errorf("%w: %s must not contain whitespace", exit.Corrupt, field)
	}
	if !allowGlob && strings.ContainsAny(s, "*?[") {
		return fmt.Errorf("%w: %s %q must be a concrete ref, not a glob", exit.Corrupt, field, raw)
	}
	return nil
}

func validateRelPattern(field, raw string) error {
	if err := checkSingleLine(field, raw); err != nil {
		return err
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("%w: %s must not be blank", exit.Corrupt, field)
	}
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return fmt.Errorf("%w: %s %q must not contain '..'", exit.Corrupt, field, raw)
		}
	}
	return nil
}

func validateLeasePools(prefix string, pools map[string]LeasePoolConfig) error {
	for name, pc := range pools {
		if !poolNameRe.MatchString(name) {
			return fmt.Errorf("%w: %s key %q must match %s", exit.Corrupt, prefix, name, poolNameRe)
		}
		if pc.Max < 0 {
			return fmt.Errorf("%w: %s.%s.max must be >= 0", exit.Corrupt, prefix, name)
		}
		if pc.DefaultTTLSec < 0 {
			return fmt.Errorf("%w: %s.%s.defaultTtlSec must be >= 0", exit.Corrupt, prefix, name)
		}
		if pc.MaxRuntimeSec < 0 {
			return fmt.Errorf("%w: %s.%s.maxRuntimeSec must be >= 0", exit.Corrupt, prefix, name)
		}
		if pc.MinFreeRAMGB < 0 {
			return fmt.Errorf("%w: %s.%s.minFreeRamGb must be >= 0", exit.Corrupt, prefix, name)
		}
		if pc.MinFreeVRAMMB < 0 {
			return fmt.Errorf("%w: %s.%s.minFreeVramMb must be >= 0", exit.Corrupt, prefix, name)
		}
	}
	return nil
}

func validateLeasesConfig(l *LeasesConfig) error {
	if l.StateDir != "" {
		if err := validateDirField("leases.stateDir", l.StateDir); err != nil {
			return err
		}
	}
	return validateLeasePools("leases.pools", l.Pools)
}

func validateChecksConfig(ch *ChecksConfig) error {
	for i, p := range ch.ProtectedPaths {
		if err := validateRelPattern(fmt.Sprintf("checks.protectedPaths[%d]", i), p); err != nil {
			return err
		}
	}
	for i, r := range ch.Routing {
		if err := checkSingleLine(fmt.Sprintf("checks.routing[%d].name", i), r.Name); err != nil {
			return err
		}
		if strings.TrimSpace(r.Name) == "" {
			return fmt.Errorf("%w: checks.routing[%d].name must not be blank", exit.Corrupt, i)
		}
		for j, pat := range r.WhenChanged {
			if err := validateRelPattern(fmt.Sprintf("checks.routing[%d].whenChanged[%d]", i, j), pat); err != nil {
				return err
			}
		}
		for j, cmd := range r.Commands {
			if err := checkSingleLine(fmt.Sprintf("checks.routing[%d].commands[%d]", i, j), cmd); err != nil {
				return err
			}
			if strings.TrimSpace(cmd) == "" {
				return fmt.Errorf("%w: checks.routing[%d].commands[%d] must not be blank", exit.Corrupt, i, j)
			}
		}
	}
	return nil
}

func validateDoctorConfig(d *DoctorConfig) error {
	if d.LooseWarn < 0 || d.LooseCrit < 0 || d.MaxWorktrees < 0 {
		return fmt.Errorf("%w: doctor integer thresholds must be >= 0", exit.Corrupt)
	}
	if d.LooseWarn > 0 && d.LooseCrit > 0 && d.LooseCrit < d.LooseWarn {
		return fmt.Errorf("%w: doctor.looseCrit (%d) must be >= doctor.looseWarn (%d)", exit.Corrupt, d.LooseCrit, d.LooseWarn)
	}
	if d.MinFreeDiskGB < 0 {
		return fmt.Errorf("%w: doctor.minFreeDiskGb must be >= 0", exit.Corrupt)
	}
	if d.MinFreeDiskPct < 0 || d.MinFreeDiskPct > 100 {
		return fmt.Errorf("%w: doctor.minFreeDiskPct must be 0..100", exit.Corrupt)
	}
	return nil
}

func (c *Config) validateDirsForRoot(root string) error {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	for _, d := range []struct {
		name string
		val  string
	}{
		{"directories.projectDir", c.Directories.ProjectDir},
		{"directories.stateDir", c.Directories.StateDir},
		{"directories.workersDir", c.Directories.WorkersDir},
		{"directories.skillsDir", c.Directories.SkillsDir},
	} {
		if d.val == "" {
			continue
		}
		if _, err := ResolvePath(root, d.val); err != nil {
			return fmt.Errorf("%w: invalid %s: %v", exit.Corrupt, d.name, err)
		}
	}
	if c.Environment.KnownHostsPath != "" {
		if _, err := ValidateKnownHostsPath(root, c.Environment.KnownHostsPath); err != nil {
			return err
		}
	}
	if c.Environment.RemoteTLSCACert != "" {
		if _, err := ValidateTLSFilePath(root, "environment.remoteTlsCaCert", c.Environment.RemoteTLSCACert); err != nil {
			return err
		}
	}
	if c.Environment.Sandbox != nil {
		if err := validateSandboxConfig(root, c.Environment.Sandbox); err != nil {
			return err
		}
	}
	if _, err := ParseMounts(root, c.Environment.Mounts); err != nil {
		return err
	}
	if c.Worktrees != nil {
		for i, dir := range c.Worktrees.ParentDirs {
			if _, err := ResolvePath(root, dir); err != nil {
				return fmt.Errorf("%w: invalid worktrees.parentDirs[%d]: %v", exit.Corrupt, i, err)
			}
		}
	}
	if c.Leases != nil && c.Leases.StateDir != "" {
		if _, err := ResolvePath(root, c.Leases.StateDir); err != nil {
			return fmt.Errorf("%w: invalid leases.stateDir: %v", exit.Corrupt, err)
		}
	}
	return nil
}

func validateSandboxConfig(root string, sb *SandboxConfig) error {
	if !ValidSandboxMode(sb.Mode) {
		return fmt.Errorf("%w: invalid environment.sandbox.mode %q", exit.Corrupt, sb.Mode)
	}
	if !ValidSandboxNetwork(sb.Network) {
		return fmt.Errorf("%w: invalid environment.sandbox.network %q", exit.Corrupt, sb.Network)
	}
	for i, raw := range sb.ReadOnlyPaths {
		field := fmt.Sprintf("environment.sandbox.readOnlyPaths[%d]", i)
		if err := validateSandboxPath(root, field, raw, true, false); err != nil {
			return err
		}
	}
	for i, raw := range sb.WritablePaths {
		field := fmt.Sprintf("environment.sandbox.writablePaths[%d]", i)
		if err := validateSandboxPath(root, field, raw, true, true); err != nil {
			return err
		}
	}
	for i, raw := range sb.DenyPaths {
		field := fmt.Sprintf("environment.sandbox.denyPaths[%d]", i)
		if err := validateSandboxPath(root, field, raw, false, false); err != nil {
			return err
		}
	}
	return nil
}

var (
	sandboxDotfiles = []string{
		".zshrc",
		".zshenv",
		".zprofile",
		".zlogin",
		".bashrc",
		".bash_profile",
		".bash_login",
		".profile",
		".gitconfig",
	}
	sandboxUserPersistenceDirs = []string{
		filepath.Join("Library", "LaunchAgents"),
		filepath.Join(".config", "systemd"),
		filepath.Join(".local", "share", "systemd"),
		filepath.Join(".config", "autostart"),
	}
	sandboxSystemPersistenceDirs = []string{
		"/Library/LaunchAgents",
		"/Library/LaunchDaemons",
		"/System/Library/LaunchAgents",
		"/System/Library/LaunchDaemons",
	}
)

func isWindowsPersistenceOrDotfilePath(s string) bool {
	stripped := stripWindowsExtendedPrefix(s)
	if !isWindowsDrivePrefix(stripped) {
		return false
	}
	norm := strings.ToLower(path.Clean(strings.ReplaceAll(stripped[2:], `\`, "/")))
	parts := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	if len(parts) >= 3 && parts[0] == "users" {
		joined := strings.Join(parts[2:], "/")
		for _, f := range sandboxDotfiles {
			if joined == f || strings.HasPrefix(joined, f+"/") {
				return true
			}
		}
		for _, d := range []string{"library/launchagents", ".config/systemd", ".local/share/systemd", ".config/autostart"} {
			if joined == d || strings.HasPrefix(joined, d+"/") || strings.HasPrefix(d, joined+"/") {
				return true
			}
		}
	}
	return false
}

func isPersistenceOrDotfilePath(resolved string) bool {
	s := strings.TrimSpace(resolved)
	if s == "" {
		return false
	}
	if isForeignWindowsPath(s) {
		return isWindowsPersistenceOrDotfilePath(s)
	}
	if isForeignPOSIXPath(s) {
		clean := path.Clean(s)
		for _, sys := range sandboxSystemPersistenceDirs {
			if posixPathsOverlap(sys, clean) {
				return true
			}
		}
		return false
	}
	if !filepath.IsAbs(s) {
		return false
	}
	clean := filepath.Clean(s)
	canon := canonicalPath(clean)
	if isWindowsPersistenceOrDotfilePath(clean) || isWindowsPersistenceOrDotfilePath(canon) {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homeClean := filepath.Clean(home)
		for _, f := range sandboxDotfiles {
			pClean := filepath.Join(homeClean, f)
			pCanon := canonicalPath(pClean)
			if pathsOverlap(pClean, clean) || pathsOverlap(pCanon, canon) {
				return true
			}
		}
		for _, rel := range sandboxUserPersistenceDirs {
			pClean := filepath.Join(homeClean, rel)
			pCanon := canonicalPath(pClean)
			if pathsOverlap(pClean, clean) || pathsOverlap(pCanon, canon) {
				return true
			}
		}
	}
	if runtime.GOOS != "windows" {
		for _, sys := range sandboxSystemPersistenceDirs {
			pClean := filepath.Clean(sys)
			pCanon := canonicalPath(pClean)
			if pathsOverlap(pClean, clean) || pathsOverlap(pCanon, canon) {
				return true
			}
		}
	}
	return false
}

func validateSandboxPath(root, field, raw string, checkSensitive, checkPersistence bool) error {
	if err := checkSingleLine(field, raw); err != nil {
		return err
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("%w: %s must not be blank", exit.Corrupt, field)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%w: %s must not start with '-'", exit.Corrupt, field)
	}
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return fmt.Errorf("%w: %s %q must not contain '..' traversal segments", exit.Corrupt, field, raw)
		}
	}
	if isWindowsFSRoot(s) || isPOSIXFSRoot(s) || path.Clean(strings.ReplaceAll(s, `\`, "/")) == "/" {
		return fmt.Errorf("%w: %s %q must not be filesystem root", exit.Corrupt, field, raw)
	}
	if !checkSensitive {
		if filepath.IsAbs(s) && isFSRoot(filepath.Clean(s)) {
			return fmt.Errorf("%w: %s %q must not be filesystem root", exit.Corrupt, field, raw)
		}
		return nil
	}
	resolved, err := resolveMountHostPath(root, s)
	if err != nil {
		return fmt.Errorf("%w: invalid %s: %v", exit.Corrupt, field, err)
	}
	if !isForeignWindowsPath(resolved) && !isForeignPOSIXPath(resolved) && filepath.IsAbs(resolved) {
		if err := checkNoDanglingSymlinks(resolved); err != nil {
			return fmt.Errorf("%w: invalid %s: %v", exit.Corrupt, field, err)
		}
	}
	if IsSensitiveHostPath(resolved) {
		return fmt.Errorf("%w: %s %q exposes sensitive host path %q", exit.Corrupt, field, raw, resolved)
	}
	if checkPersistence && isPersistenceOrDotfilePath(resolved) {
		return fmt.Errorf("%w: %s %q targets protected dotfile or persistence path %q", exit.Corrupt, field, raw, resolved)
	}
	if !isForeignWindowsPath(resolved) && !isForeignPOSIXPath(resolved) && filepath.IsAbs(resolved) {
		canon := canonicalPath(resolved)
		if IsSensitiveHostPath(canon) {
			return fmt.Errorf("%w: %s %q resolves via symlink to sensitive host path %q", exit.Corrupt, field, raw, canon)
		}
		if checkPersistence && isPersistenceOrDotfilePath(canon) {
			return fmt.Errorf("%w: %s %q resolves via symlink to protected dotfile or persistence path %q", exit.Corrupt, field, raw, canon)
		}
	}
	return nil
}

func checkSingleLine(name, val string) error {
	if strings.ContainsFunc(val, unicode.IsControl) {
		return fmt.Errorf("%w: %s contains control characters", exit.Corrupt, name)
	}
	return nil
}

func validateDirField(name, raw string) error {
	if err := checkSingleLine(name, raw); err != nil {
		return err
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("%w: %s must not be blank", exit.Corrupt, name)
	}
	if s == "~" || s == "~/" || s == `~\` {
		return fmt.Errorf("%w: %s must not be bare home directory", exit.Corrupt, name)
	}
	if strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return fmt.Errorf("%w: %s cannot expand home directory", exit.Corrupt, name)
		}
		s = filepath.Join(home, s[2:])
	}
	if isPOSIXFSRoot(s) || isWindowsFSRoot(s) {
		return fmt.Errorf("%w: %s must not be filesystem root", exit.Corrupt, name)
	}
	if isDriveRelativeBackslashPath(s) || (runtime.GOOS == "windows" && filepath.VolumeName(s) != "" && !filepath.IsAbs(s)) {
		return fmt.Errorf("%w: %s must not be a drive-relative path", exit.Corrupt, name)
	}
	if filepath.IsAbs(s) {
		clean := filepath.Clean(s)
		if isFSRoot(clean) || isWindowsFSRoot(clean) {
			return fmt.Errorf("%w: %s must not be filesystem root", exit.Corrupt, name)
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" && samePath(canonicalPath(clean), canonicalPath(home)) {
			return fmt.Errorf("%w: %s must not be bare home directory", exit.Corrupt, name)
		}
	}
	return nil
}

// Save validates cfg (defaulting Version 0 to CurrentVersion) and writes it atomically to apex.config.json (if
// rootFile) or .apex/config.json.
func Save(root string, cfg *Config, rootFile bool) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("%w: config is nil", exit.Corrupt)
	}
	copyCfg := *cfg
	if copyCfg.Version == 0 {
		copyCfg.Version = CurrentVersion
	}
	if err := copyCfg.Validate(); err != nil {
		return "", err
	}
	if err := copyCfg.validateDirsForRoot(root); err != nil {
		return "", err
	}
	cfg.Version = copyCfg.Version
	data, err := json.MarshalIndent(&copyCfg, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	if len(data) > MaxConfigBytes {
		return "", fmt.Errorf("%w: config exceeds %d bytes", exit.Corrupt, MaxConfigBytes)
	}
	rel := CanonicalRelPath
	if rootFile {
		rel = RootRelPath
	}
	path := filepath.Join(root, filepath.FromSlash(rel))
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := store.Write(dir, filepath.Base(path), data, os.Rename); err != nil {
		return "", err
	}
	return path, nil
}

// ResolvePath expands ~ / ~/..., resolves relative paths against root, cleans the path, and rejects empty strings,
// control characters, filesystem roots, and bare $HOME.
func ResolvePath(root, raw string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", fmt.Errorf("%w: path contains control characters", exit.Usage)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: path must not be empty", exit.Usage)
	}
	home, homeErr := os.UserHomeDir()
	if s == "~" || s == "~/" || s == `~\` {
		return "", fmt.Errorf("%w: path must not be bare home directory", exit.Usage)
	}
	if strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`) {
		if homeErr != nil || home == "" {
			return "", fmt.Errorf("cannot expand home directory: %w", homeErr)
		}
		s = filepath.Join(home, s[2:])
	}
	if isPOSIXFSRoot(s) || isWindowsFSRoot(s) {
		return "", fmt.Errorf("%w: path %q must not be filesystem root", exit.Usage, raw)
	}
	if isForeignPOSIXPath(s) {
		return path.Clean(s), nil
	}
	if isDriveRelativeBackslashPath(s) || (runtime.GOOS == "windows" && filepath.VolumeName(s) != "" && !filepath.IsAbs(s)) {
		return "", fmt.Errorf("%w: drive-relative path %q is not allowed", exit.Usage, raw)
	}
	if !filepath.IsAbs(s) {
		if strings.TrimSpace(root) == "" {
			return "", fmt.Errorf("%w: relative path %q requires repository root", exit.Usage, raw)
		}
		s = filepath.Join(root, s)
	}
	s = filepath.Clean(s)
	if isFSRoot(s) || isWindowsFSRoot(s) {
		return "", fmt.Errorf("%w: path %q must not be filesystem root", exit.Usage, raw)
	}
	if homeErr == nil && home != "" && samePath(canonicalPath(s), canonicalPath(home)) {
		return "", fmt.Errorf("%w: path %q must not be bare home directory", exit.Usage, raw)
	}
	return s, nil
}

// ResolvedStateDir returns the resolved configured stateDir, or <root>/.apex when unset.
func ResolvedStateDir(root string, cfg *Config) (string, error) {
	if cfg != nil && strings.TrimSpace(cfg.Directories.StateDir) != "" {
		return ResolvePath(root, cfg.Directories.StateDir)
	}
	return filepath.Join(root, ".apex"), nil
}

// ResolvedWorkersDir returns the resolved configured workersDir, or <root>/.apex/workers when unset.
// Keeping workers inside <root>/.apex/workers by default when stateDir is offloaded ensures full git worktrees
// never land inside an offloaded/synced state directory or vault unless explicitly requested via workersDir.
func ResolvedWorkersDir(root string, cfg *Config) (string, error) {
	if cfg != nil && strings.TrimSpace(cfg.Directories.WorkersDir) != "" {
		return ResolvePath(root, cfg.Directories.WorkersDir)
	}
	return filepath.Join(root, ".apex", "workers"), nil
}

// ResolvedSkillsDir returns the resolved configured skillsDir, or <root>/.agents/skills when unset.
func ResolvedSkillsDir(root string, cfg *Config) (string, error) {
	if cfg != nil && strings.TrimSpace(cfg.Directories.SkillsDir) != "" {
		return ResolvePath(root, cfg.Directories.SkillsDir)
	}
	return filepath.Join(root, ".agents", "skills"), nil
}

// IsOffloaded reports whether the resolved stateDir differs from <root>/.apex or an explicit workersDir differs from
// <root>/.apex/workers.
func IsOffloaded(root string, cfg *Config) bool {
	if cfg == nil {
		return false
	}
	defaultState := canonicalPath(filepath.Join(root, ".apex"))
	if stateDir, err := ResolvedStateDir(root, cfg); err == nil && !samePath(canonicalPath(stateDir), defaultState) {
		return true
	}
	if strings.TrimSpace(cfg.Directories.WorkersDir) != "" {
		defaultWorkers := canonicalPath(filepath.Join(root, ".apex", "workers"))
		if workersDir, err := ResolvedWorkersDir(root, cfg); err == nil && !samePath(canonicalPath(workersDir), defaultWorkers) {
			return true
		}
	}
	return false
}

// OffloadState safely copies (and optionally moves) Apex state and optional workers directory to new locations and
// persists the updated static config pointer.
func OffloadState(root string, opts OffloadOptions) (OffloadResult, error) {
	if strings.TrimSpace(opts.StateDir) == "" {
		return OffloadResult{}, fmt.Errorf("%w: target stateDir is required", exit.Usage)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return OffloadResult{}, err
	}
	absRoot = filepath.Clean(absRoot)

	cfg, existingCfgPath, err := Load(absRoot)
	if err != nil {
		return OffloadResult{}, err
	}
	oldStateDir, err := ResolvedStateDir(absRoot, cfg)
	if err != nil {
		return OffloadResult{}, err
	}
	oldWorkersDir, err := ResolvedWorkersDir(absRoot, cfg)
	if err != nil {
		return OffloadResult{}, err
	}
	newStateDir, err := ResolvePath(absRoot, opts.StateDir)
	if err != nil {
		return OffloadResult{}, err
	}

	oldStateCanon := canonicalPath(oldStateDir)
	newStateCanon := canonicalPath(newStateDir)
	oldWorkersCanon := canonicalPath(oldWorkersDir)
	defaultOldWorkersCanon := canonicalPath(filepath.Join(oldStateDir, "workers"))
	separateOldWorkers := cfg != nil && strings.TrimSpace(cfg.Directories.WorkersDir) != "" && !samePath(oldWorkersCanon, defaultOldWorkersCanon)

	canonicalCfgPath := filepath.Join(absRoot, filepath.FromSlash(CanonicalRelPath))
	canonicalCfgCanon := canonicalPath(canonicalCfgPath)
	defaultApexCanon := canonicalPath(filepath.Join(absRoot, ".apex"))
	defaultWorkersCanon := canonicalPath(filepath.Join(absRoot, ".apex", "workers"))
	allowOnlyNames := []string{}
	if samePath(newStateCanon, defaultApexCanon) {
		allowOnlyNames = append(allowOnlyNames, "config.json")
		if samePath(oldWorkersCanon, defaultWorkersCanon) {
			allowOnlyNames = append(allowOnlyNames, "workers")
		}
	}

	if samePath(oldStateCanon, newStateCanon) {
		return OffloadResult{}, fmt.Errorf("%w: target stateDir equals current stateDir (%s)", exit.Usage, newStateDir)
	}
	if pathsOverlap(oldStateCanon, newStateCanon) {
		return OffloadResult{}, fmt.Errorf("%w: target stateDir (%s) overlaps current stateDir (%s)", exit.Usage, newStateDir, oldStateDir)
	}
	if err := ensureEmptyOrAbsentDirAllowing(newStateDir, "stateDir", allowOnlyNames); err != nil {
		return OffloadResult{}, err
	}

	var newWorkersDir string
	moveWorkersSeparately := false
	keepWorkersInPlace := false
	if strings.TrimSpace(opts.WorkersDir) != "" {
		newWorkersDir, err = ResolvePath(absRoot, opts.WorkersDir)
		if err != nil {
			return OffloadResult{}, err
		}
		newWorkersCanon := canonicalPath(newWorkersDir)
		if samePath(newWorkersCanon, oldWorkersCanon) {
			return OffloadResult{}, fmt.Errorf("%w: target workersDir equals current workersDir (%s)", exit.Usage, newWorkersDir)
		}
		if pathsOverlap(oldWorkersCanon, newWorkersCanon) {
			return OffloadResult{}, fmt.Errorf("%w: target workersDir (%s) overlaps current workersDir (%s)", exit.Usage, newWorkersDir, oldWorkersDir)
		}
		if pathsOverlap(oldStateCanon, newWorkersCanon) {
			return OffloadResult{}, fmt.Errorf("%w: target workersDir (%s) overlaps current stateDir (%s)", exit.Usage, newWorkersDir, oldStateDir)
		}
		if pathsOverlap(newStateCanon, newWorkersCanon) && !samePath(newWorkersCanon, canonicalPath(filepath.Join(newStateDir, "workers"))) {
			return OffloadResult{}, fmt.Errorf("%w: target workersDir (%s) overlaps target stateDir (%s)", exit.Usage, newWorkersDir, newStateDir)
		}
		if err := ensureEmptyOrAbsentDir(newWorkersDir, "workersDir", ""); err != nil {
			return OffloadResult{}, err
		}
		moveWorkersSeparately = true
	} else {
		// Keep workers outside the offloaded stateDir by default so worktree checkouts never pollute synced state.
		newWorkersDir = oldWorkersDir
		keepWorkersInPlace = true
	}

	// Refuse offloading if a separate existing workersDir would collide with the new stateDir.
	if separateOldWorkers && !moveWorkersSeparately && pathsOverlap(oldWorkersCanon, newStateCanon) {
		return OffloadResult{}, fmt.Errorf("%w: target stateDir (%s) overlaps existing workersDir (%s)", exit.Usage, newStateDir, oldWorkersDir)
	}

	stateSkip := func(absPath string, _ os.DirEntry) bool {
		c := canonicalPath(absPath)
		if samePath(c, canonicalCfgCanon) {
			return true
		}
		if (moveWorkersSeparately || separateOldWorkers || keepWorkersInPlace) && samePath(c, oldWorkersCanon) {
			return true
		}
		return false
	}

	stateCopy, err := copyDirTree(oldStateDir, newStateDir, stateSkip)
	if err != nil {
		stateCopy.rollback()
		return OffloadResult{}, err
	}

	var workersCopy copyRecord
	if moveWorkersSeparately {
		workersCopy, err = copyDirTree(oldWorkersDir, newWorkersDir, nil)
		if err != nil {
			workersCopy.rollback()
			stateCopy.rollback()
			return OffloadResult{}, err
		}
	}

	var nextCfg Config
	if cfg != nil {
		nextCfg = *cfg
	} else {
		nextCfg = Config{Version: CurrentVersion}
	}
	nextCfg.Version = CurrentVersion
	nextCfg.Directories.StateDir = newStateDir
	if moveWorkersSeparately {
		nextCfg.Directories.WorkersDir = newWorkersDir
	} else if !separateOldWorkers {
		nextCfg.Directories.WorkersDir = ""
	}

	newCfgPath, err := Save(absRoot, &nextCfg, opts.RootFile)
	if err != nil {
		workersCopy.rollback()
		stateCopy.rollback()
		return OffloadResult{}, err
	}

	if existingCfgPath != "" && !samePath(canonicalPath(existingCfgPath), canonicalPath(newCfgPath)) {
		if err := os.Remove(existingCfgPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return OffloadResult{}, fmt.Errorf("remove old config %s: %w", existingCfgPath, err)
		}
	}

	if !opts.CopyOnly {
		for _, p := range stateCopy.srcTopEntries {
			if err := os.RemoveAll(p); err != nil {
				return OffloadResult{}, fmt.Errorf("remove migrated state %s: %w", p, err)
			}
		}
		if moveWorkersSeparately {
			for _, p := range workersCopy.srcTopEntries {
				if err := os.RemoveAll(p); err != nil {
					return OffloadResult{}, fmt.Errorf("remove migrated worker state %s: %w", p, err)
				}
			}
			// Remove empty old workers dir if it is safe to do so.
			_ = os.Remove(oldWorkersDir)
		}
		// Remove empty old state dir if it no longer holds anything (e.g., config.json stays in .apex/).
		_ = os.Remove(oldStateDir)
	}

	res := OffloadResult{
		ConfigPath:    newCfgPath,
		OldStateDir:   oldStateDir,
		NewStateDir:   newStateDir,
		OldWorkersDir: oldWorkersDir,
		NewWorkersDir: newWorkersDir,
		CopiedFiles:   stateCopy.copiedFiles + workersCopy.copiedFiles,
		CopyOnly:      opts.CopyOnly,
	}
	return res, nil
}

func ensureEmptyOrAbsentDir(dir, label, allowOnlyRegularFile string) error {
	var allow []string
	if allowOnlyRegularFile != "" {
		allow = []string{allowOnlyRegularFile}
	}
	return ensureEmptyOrAbsentDirAllowing(dir, label, allow)
}

func ensureEmptyOrAbsentDirAllowing(dir, label string, allowNames []string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: target %s (%s) must not be a symlink", exit.Usage, label, dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: target %s (%s) exists and is not a directory", exit.Usage, label, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	allowed := map[string]bool{}
	for _, n := range allowNames {
		allowed[n] = true
	}
	for _, e := range entries {
		if !allowed[e.Name()] {
			return fmt.Errorf("%w: target %s (%s) is not empty", exit.Usage, label, dir)
		}
		eInfo, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err != nil || eInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: target %s (%s) is not empty", exit.Usage, label, dir)
		}
		if e.Name() == "config.json" && !eInfo.Mode().IsRegular() {
			return fmt.Errorf("%w: target %s (%s) is not empty", exit.Usage, label, dir)
		}
		if e.Name() == "workers" && !eInfo.IsDir() {
			return fmt.Errorf("%w: target %s (%s) is not empty", exit.Usage, label, dir)
		}
	}
	return nil
}

type copyRecord struct {
	dstRoot        string
	createdDstRoot bool
	createdEntries []string
	srcTopEntries  []string
	copiedFiles    int
}

func (r copyRecord) rollback() {
	if r.dstRoot == "" {
		return
	}
	if r.createdDstRoot {
		_ = os.RemoveAll(r.dstRoot)
		return
	}
	for _, p := range r.createdEntries {
		_ = os.RemoveAll(p)
	}
}

func copyDirTree(srcRoot, dstRoot string, skip func(absPath string, d os.DirEntry) bool) (copyRecord, error) {
	rec := copyRecord{dstRoot: dstRoot}
	srcInfo, err := os.Lstat(srcRoot)
	if errors.Is(err, fs.ErrNotExist) {
		if _, derr := os.Lstat(dstRoot); errors.Is(derr, fs.ErrNotExist) {
			if mkErr := os.MkdirAll(dstRoot, 0o755); mkErr != nil {
				return rec, mkErr
			}
			rec.createdDstRoot = true
		}
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return rec, fmt.Errorf("%w: source %s is not a real directory", exit.Corrupt, srcRoot)
	}

	if _, derr := os.Lstat(dstRoot); errors.Is(derr, fs.ErrNotExist) {
		if mkErr := os.MkdirAll(dstRoot, 0o755); mkErr != nil {
			return rec, mkErr
		}
		rec.createdDstRoot = true
	}

	srcCanon := canonicalPath(srcRoot)
	var walk func(srcDir, dstDir string, depth int) error
	walk = func(srcDir, dstDir string, depth int) error {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			srcPath := filepath.Join(srcDir, entry.Name())
			if skip != nil && skip(srcPath, entry) {
				continue
			}
			dstPath := filepath.Join(dstDir, entry.Name())
			info, err := os.Lstat(srcPath)
			if err != nil {
				return err
			}
			if depth == 0 {
				rec.srcTopEntries = append(rec.srcTopEntries, srcPath)
				rec.createdEntries = append(rec.createdEntries, dstPath)
			}
			mode := info.Mode()
			switch {
			case mode&os.ModeSymlink != 0:
				target, err := os.Readlink(srcPath)
				if err != nil {
					return err
				}
				resolvedCanon, err := resolveSymlinkWithin(srcRoot, srcCanon, srcDir, srcPath, target)
				if err != nil {
					return err
				}
				linkTarget := target
				if filepath.IsAbs(target) {
					rel, err := filepath.Rel(canonicalPath(srcDir), resolvedCanon)
					if err != nil {
						return fmt.Errorf("%w: cannot relocate symlink %s: %v", exit.Corrupt, srcPath, err)
					}
					linkTarget = rel
				}
				if err := os.Symlink(linkTarget, dstPath); err != nil {
					return err
				}
				rec.copiedFiles++
			case info.IsDir():
				if err := os.MkdirAll(dstPath, mode.Perm()|0o700); err != nil {
					return err
				}
				if err := walk(srcPath, dstPath, depth+1); err != nil {
					return err
				}
				if err := os.Chmod(dstPath, mode.Perm()); err != nil {
					return err
				}
			case mode.IsRegular():
				if err := copyFile(srcPath, dstPath, mode.Perm()); err != nil {
					return err
				}
				rec.copiedFiles++
			default:
				return fmt.Errorf("%w: refusing to copy special file %s", exit.Corrupt, srcPath)
			}
		}
		return nil
	}
	if err := walk(srcRoot, dstRoot, 0); err != nil {
		return rec, err
	}
	return rec, nil
}

func copyFile(srcPath, dstPath string, perm fs.FileMode) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	if syncErr := dst.Sync(); copyErr == nil {
		copyErr = syncErr
	}
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return copyErr
	}
	return nil
}

const maxSymlinkHops = 40

// resolveSymlinkWithin resolves a symlink target component-by-component using Lstat/Readlink, rejecting cycles
// (> maxSymlinkHops or revisited symlink) and any intermediate or final hop outside srcCanon (even if dangling).
func resolveSymlinkWithin(srcRoot, srcCanon, srcDir, linkPath, initialTarget string) (string, error) {
	if initialTarget == "" {
		return "", fmt.Errorf("%w: refusing to copy empty symlink %s", exit.Corrupt, linkPath)
	}
	srcRootClean := filepath.Clean(srcRoot)
	srcDirCanon := canonicalPath(srcDir)
	linkCanon := filepath.Join(srcDirCanon, filepath.Base(linkPath))

	hops := 0
	visited := map[string]bool{pathKey(linkCanon): true}

	cur := srcDirCanon
	var queue []string
	if filepath.IsAbs(initialTarget) {
		rest, ok := rebaseToSrcCanon(initialTarget, srcCanon, srcRootClean)
		if !ok {
			return "", fmt.Errorf("%w: refusing to copy symlink %s escaping %s", exit.Corrupt, linkPath, srcRoot)
		}
		cur = srcCanon
		queue = rest
	} else {
		queue = splitPathComponents(initialTarget)
	}

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			if !isWithin(srcCanon, cur) {
				return "", fmt.Errorf("%w: refusing to copy symlink %s escaping %s", exit.Corrupt, linkPath, srcRoot)
			}
			continue
		}

		next := filepath.Join(cur, comp)
		if !isWithin(srcCanon, next) {
			return "", fmt.Errorf("%w: refusing to copy symlink %s escaping %s", exit.Corrupt, linkPath, srcRoot)
		}
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			cur = next
			continue
		}
		if err != nil {
			return "", fmt.Errorf("%w: cannot inspect symlink target %s from %s: %v", exit.Corrupt, next, linkPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", fmt.Errorf("%w: refusing to copy symlink %s: too many levels of symbolic links", exit.Corrupt, linkPath)
			}
			key := pathKey(next)
			if visited[key] {
				return "", fmt.Errorf("%w: refusing to copy circular symlink %s", exit.Corrupt, linkPath)
			}
			visited[key] = true

			subTarget, err := os.Readlink(next)
			if err != nil {
				return "", fmt.Errorf("%w: cannot read symlink %s: %v", exit.Corrupt, next, err)
			}
			if subTarget == "" {
				return "", fmt.Errorf("%w: refusing to copy empty symlink %s", exit.Corrupt, next)
			}
			if filepath.IsAbs(subTarget) {
				rest, ok := rebaseToSrcCanon(subTarget, srcCanon, srcRootClean)
				if !ok {
					return "", fmt.Errorf("%w: refusing to copy symlink %s escaping %s", exit.Corrupt, linkPath, srcRoot)
				}
				cur = srcCanon
				queue = append(rest, queue...)
			} else {
				queue = append(splitPathComponents(subTarget), queue...)
			}
			continue
		}
		cur = next
	}
	return cur, nil
}

func rebaseToSrcCanon(absTarget, srcCanon, srcRootClean string) ([]string, bool) {
	tRoot, tParts := splitAbsComponents(absTarget)
	for _, base := range []string{srcCanon, srcRootClean} {
		bRoot, bParts := splitAbsComponents(base)
		if !samePath(tRoot, bRoot) || len(tParts) < len(bParts) {
			continue
		}
		matched := true
		for i := range bParts {
			if pathKey(tParts[i]) != pathKey(bParts[i]) {
				matched = false
				break
			}
		}
		if matched {
			return append([]string(nil), tParts[len(bParts):]...), true
		}
	}
	return nil, false
}

func splitAbsComponents(p string) (string, []string) {
	vol := filepath.VolumeName(p)
	root := vol + string(filepath.Separator)
	rest := strings.TrimPrefix(p, vol)
	return root, splitPathComponents(rest)
}

func splitPathComponents(p string) []string {
	var parts []string
	for _, part := range strings.FieldsFunc(p, func(r rune) bool {
		return r == filepath.Separator || r == '/' || r == '\\'
	}) {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

func pathKey(p string) string {
	c := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(c)
	}
	return c
}

func isFSRoot(clean string) bool {
	return filepath.Dir(clean) == clean
}

func canonicalPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
	}
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func isWithin(parent, child string) bool {
	p := filepath.Clean(parent)
	c := filepath.Clean(child)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
		c = strings.ToLower(c)
	}
	rel, err := filepath.Rel(p, c)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func pathsOverlap(a, b string) bool {
	return isWithin(a, b) || isWithin(b, a)
}
