package shell

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/envexec"
	"apex/app/internal/mcpbroker"
	"apex/internal/config"
	"apex/internal/sandbox"
	"apex/internal/swarm"
)

// Thread registry errors; the frontend sees their messages as promise rejections.
var (
	ErrUnknownThread        = errors.New("unknown thread")
	ErrTooManyThreads       = errors.New("too many threads")
	ErrTooManyWorkers       = errors.New("too many live workers for parent thread")
	ErrWorkerCannotDelegate = errors.New("delegated worker threads cannot call delegate_worker")
	ErrShuttingDown         = errors.New("shutting down")
	ErrEmptyTitle           = errors.New("empty title")
)

// maxThreads caps active (non-archived) threads in the roster, stopped threads included.
const maxThreads = 32

// maxArchivedThreads caps retained archived threads alongside 6-month automatic age pruning.
const maxArchivedThreads = 2000

// maxWorkersPerParent caps concurrent live worker threads delegated by a single parent Orchestrator.
const maxWorkersPerParent = 8

// ThreadObserver hears about roster changes that windows follow. WindowManager implements it. SessionManager calls
// it with no lock of its own held (neither regMu nor any thread's locks), so it may call back into the manager.
type ThreadObserver interface {
	ThreadClosed(id string)
	ThreadArchived(id string)
	ThreadRenamed(id, title string)
}

// SessionManager owns every top-level ACP thread, keyed by an app-owned id ("t1", "t2", ...; never reused).
//
// Locking: each thread has its own locks (see thread), so threads never contend with each other. regMu guards only
// the roster (map, order, ids, closed) and the start WaitGroup's Add; it is never held across a thread's locks, a
// Client call or an emit. RemoveWorkspace holds regMu while it takes the workspace registry's mu (regMu -> ws.mu).
// rosterMu serializes EventThreadsChanged so emit order is version order; it is taken with no thread lock held and
// takes regMu (read) and then each thread's mu briefly (rosterMu -> regMu, rosterMu -> thread.mu).
type SessionManager struct {
	emitter    Emitter
	workspaces *WorkspaceRegistry
	lookup          func(id string) (acp.AgentConfig, error)
	agents          func() []acp.AgentConfig
	health          func(ctx context.Context) []acp.HarnessHealth
	branch          func(dir string) string
	now             func() time.Time
	backoff         func(attempt int) time.Duration
	after           func(d time.Duration) <-chan time.Time
	maxCrashRetries int
	crashWindow     time.Duration

	regMu   sync.RWMutex
	threads map[string]*thread
	order   []*thread
	nextID  int
	closed  bool
	starts  sync.WaitGroup // start goroutines; Shutdown waits for them so no child outlives the app

	rosterMu      sync.Mutex
	rosterVersion int64

	observer          ThreadObserver  // guarded by regMu; nil for none
	relocating        map[string]bool // guarded by regMu; workspaces undergoing relocation
	harnesses         *HarnessManager  // guarded by regMu; nil in unit tests using lookup directly
	vault             *VaultManager    // guarded by regMu; nil when vault unavailable
	browser           *BrowserManager  // guarded by regMu; nil when browser unavailable
	env               *envexec.Manager // guarded by regMu; nil when env manager unavailable
	usage             *UsageService    // guarded by regMu; nil when usage tracking unavailable
	swarmSvc          *SwarmService    // guarded by regMu; nil when persistent swarm bridge unavailable
	remotes           remoteThreads    // hosted threads; see remoteThread
	bg                bgCommands       // has its own lock
	store             *StateStore      // guarded by regMu; nil for memory-only
	archiveEnabled    atomic.Bool      // true when a disk-backed StateStore is attached (lock-free read in newThread)
	mcpStore          *MCPStore       // guarded by regMu; global MCP servers injected into all ACP sessions
	apexMCPEnabled    bool            // guarded by regMu; auto-injects role-scoped `apex mcp serve` stdio server
	apexMCPBin        string          // guarded by regMu; optional explicit path to apex binary
	broker            *mcpbroker.Broker
	apex              *ApexService
	parity            *ParityService
	appSvc                 *AppService
	commsInstructions      string // guarded by regMu; injected on first turn of each ACP session
	questionWait           time.Duration // overrides questionWaitFor when positive; set before use, for tests
	autoApprovePermissions bool   // guarded by regMu; runs all ACP sessions in Turbo/Bypass permissions mode

	repoLocksMu sync.Mutex
	repoLocks   map[string]*sync.Mutex

	reaperCancel context.CancelFunc
	reaperDone   chan struct{}

	agyAppDataDirsOverride []string // guarded by regMu; optional override for deterministic tests
}

// SetObserver registers the observer of closes and renames. Call it before the app runs.
func (m *SessionManager) SetObserver(o ThreadObserver) {
	m.regMu.Lock()
	m.observer = o
	m.regMu.Unlock()
}

// SetCommsInstructions sets the cross-ACP communication preamble injected into the first turn of each ACP session.
func (m *SessionManager) SetCommsInstructions(preamble string) {
	m.regMu.Lock()
	m.commsInstructions = strings.TrimSpace(preamble)
	m.regMu.Unlock()
}

// SetAutoApprovePermissions enables or disables Turbo/Bypass permissions across all ACP sessions:
// selects each harness's bypass/turbo ACP mode on session start and auto-approves session/request_permission calls.
// Propagates immediately to all already-registered (including restored) threads as well as future threads.
func (m *SessionManager) SetAutoApprovePermissions(enabled bool) {
	m.regMu.Lock()
	m.autoApprovePermissions = enabled
	threads := make([]*thread, 0, len(m.threads))
	for _, t := range m.threads {
		threads = append(threads, t)
	}
	m.regMu.Unlock()
	for _, t := range threads {
		t.mu.Lock()
		t.autoApprovePermissions = enabled
		t.mu.Unlock()
	}
}

// SetMCPStore attaches the persistent global MCP server store injected into every ACP session.
func (m *SessionManager) SetMCPStore(store *MCPStore) {
	m.regMu.Lock()
	m.mcpStore = store
	m.regMu.Unlock()
}

// SetApexMCP enables or disables automatic role-scoped `apex mcp serve` stdio MCP injection into ACP sessions
// (coordinator role for top-level threads, read-only worker role for delegated workers and subagents).
func (m *SessionManager) SetApexMCP(enabled bool, binPath string) {
	m.regMu.Lock()
	m.apexMCPEnabled = enabled
	m.apexMCPBin = strings.TrimSpace(binPath)
	m.regMu.Unlock()
}

func (m *SessionManager) issueApexMCPServer(threadID string) (acp.McpServer, bool) {
	m.regMu.RLock()
	enabled := m.apexMCPEnabled
	bin := m.apexMCPBin
	t := m.threads[threadID]
	m.regMu.RUnlock()
	if !enabled || t == nil {
		return acp.McpServer{}, false
	}
	if bin == "" {
		resolved, err := acp.Resolve("apex", acp.FallbackDirs())
		if err != nil {
			return acp.McpServer{}, false
		}
		bin = resolved
	}
	t.mu.Lock()
	isChild := t.parentThreadID != "" || t.workerID != ""
	cwd := t.cwd
	if cwd == "" {
		cwd = t.dir
	}
	t.mu.Unlock()
	role := "coordinator"
	if isChild {
		role = "worker"
	}
	args := []string{"mcp", "serve", "--role", role}
	if cwd != "" {
		args = append(args, "--root", cwd)
	}
	return acp.McpServer{
		Type:    "stdio",
		Name:    "apex",
		Command: bin,
		Args:    args,
	}, true
}

func (m *SessionManager) globalMCPServers(supportsHTTP, supportsSSE bool) []acp.McpServer {
	m.regMu.RLock()
	st := m.mcpStore
	m.regMu.RUnlock()
	if st == nil {
		return nil
	}
	return st.ForSession(supportsHTTP, supportsSSE)
}

// ThreadTitle returns a thread's current title; it makes SessionManager a ThreadLookup.
func (m *SessionManager) ThreadTitle(id string) (string, error) {
	t, err := m.get(id)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.title, nil
}

// NewSessionManager makes an empty manager whose threads live in workspaces.
func NewSessionManager(emitter Emitter, workspaces *WorkspaceRegistry) *SessionManager {
	return &SessionManager{
		emitter:         emitter,
		workspaces:      workspaces,
		lookup:          acp.Lookup,
		agents:          acp.Agents,
		health:          func(ctx context.Context) []acp.HarnessHealth { return acp.CheckHealth(ctx) },
		branch:          gitBranch,
		now:             time.Now,
		backoff:         defaultBackoffDuration,
		after:           time.After,
		maxCrashRetries: defaultMaxCrashRetries,
		crashWindow:     defaultCrashWindow,
		threads:         map[string]*thread{},
		relocating:      map[string]bool{},
		repoLocks:       map[string]*sync.Mutex{},
		remotes:         newRemoteThreads(),
	}
}

// AttachStore connects s for persistence and restores any saved threads in stopped state with their scrollback intact,
// advancing nextID past every loaded thread and every transcript file on disk so thread IDs are never reused.
func (m *SessionManager) AttachStore(s *StateStore) {
	if s == nil {
		return
	}
	s.SetSessionProviders(m.persistedThreads, m.persistedTranscript)
	if s.Dir() != "" {
		s.SetArchiveDeltaProvider(m.takeArchiveDelta)
	}
	nextID, loaded, ok := s.LoadThreads()
	pruneCutoff := m.now().UTC().Add(-archiveRetentionDuration)
	var expiredArchivedIDs []string
	diskBacked := s.Dir() != ""
	m.archiveEnabled.Store(diskBacked)

	type readyThread struct {
		t *thread
	}
	var restored []readyThread
	if ok {
		for _, lt := range loaded {
			// Self-prune archived threads older than 6 months (180 days) before restoring.
			if lt.Meta.Archived {
				if ref := persistedArchiveRefTime(lt.Meta); !ref.IsZero() && ref.Before(pruneCutoff) {
					expiredArchivedIDs = append(expiredArchivedIDs, lt.Meta.ThreadID)
					continue
				}
			}
			isProjectless := lt.Meta.Scratch || (strings.TrimSpace(lt.Meta.WorkspaceID) == "" && isManagedProjectlessPath(s.Dir(), lt.Meta.ThreadID, lt.Meta.Cwd))
			wsID := strings.TrimSpace(lt.Meta.WorkspaceID)
			if isProjectless {
				wsID = ""
				if lt.Meta.Cwd == "" && s.Dir() != "" {
					legacyDir := filepath.Join(s.Dir(), "scratch", lt.Meta.ThreadID)
					if info, err := os.Stat(legacyDir); err == nil && info.IsDir() {
						lt.Meta.Cwd = legacyDir
					} else {
						lt.Meta.Cwd = filepath.Join(s.Dir(), "projectless", lt.Meta.ThreadID)
					}
				}
				if lt.Meta.Cwd != "" && isManagedProjectlessPath(s.Dir(), lt.Meta.ThreadID, lt.Meta.Cwd) {
					_ = os.MkdirAll(lt.Meta.Cwd, 0o700)
				}
			} else if !m.workspaces.has(wsID) {
				wsID = m.workspaces.matchWorkspaceForCwd(lt.Meta.Cwd)
				if wsID == "" && !lt.Meta.Archived {
					continue
				}
			}
			title := strings.TrimSpace(lt.Meta.Title)
			if title == "" {
				title = lt.Meta.ThreadID
			}
			t := m.newThread(lt.Meta.ThreadID, wsID, title)
			t.scratch = isProjectless
			t.titleSource = lt.Meta.TitleSource
			if t.titleSource == TitleSourceUser {
				t.userRenamed = true
			}
			if strings.TrimSpace(lt.Meta.CreatedAt) != "" {
				t.createdAt = lt.Meta.CreatedAt
			}
			if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(lt.Meta.LastActiveAt)); err == nil {
				t.lastActiveAt = ts.UTC()
			} else if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(t.createdAt)); err == nil {
				t.lastActiveAt = ts.UTC()
			}
			harness := strings.TrimSpace(lt.Meta.Harness)
			if harness == "" {
				harness = acp.DefaultAgent
			}
			t.harness = harness
			t.accountID = strings.TrimSpace(lt.Meta.AccountID)
			t.requestedModel = strings.TrimSpace(lt.Meta.RequestedModel)
			t.effort = NormalizeEffort(lt.Meta.Effort)
			t.requestedEffort = NormalizeEffort(lt.Meta.RequestedEffort)
			if mStr := strings.TrimSpace(lt.Meta.Model); mStr != "" {
				t.model = mStr
			} else if t.requestedModel != "" {
				t.model = t.requestedModel
			}
			t.archived = lt.Meta.Archived
			t.archivedAt = strings.TrimSpace(lt.Meta.ArchivedAt)
			t.cwd = lt.Meta.Cwd
			t.dir = lt.Meta.Cwd
			t.envTarget = strings.TrimSpace(lt.Meta.EnvTarget)
			t.envSummary = strings.TrimSpace(lt.Meta.EnvSummary)
			t.guestCwd = strings.TrimSpace(lt.Meta.GuestCwd)
			t.sandboxMode = strings.TrimSpace(lt.Meta.SandboxMode)
			t.sandboxBackend = strings.TrimSpace(lt.Meta.SandboxBackend)
			if lt.Meta.Cwd != "" {
				t.branchName = m.branch(lt.Meta.Cwd)
			}
			t.state = StateStopped
			t.sessionID = ""
			t.lastSessionID = lt.Meta.SessionID
			t.parentThreadID = lt.Meta.ParentThreadID
			t.agentStarted = lt.Meta.AgentStarted || t.parentThreadID != "" // older files lack the flag
			t.workerID = lt.Meta.WorkerID
			t.workerRepoPath = lt.Meta.WorkerRepoPath
			t.workerSlug = lt.Meta.WorkerSlug
			t.role = lt.Meta.Role
			t.seq = lt.Meta.LastSeq
			t.archiveEnabled = diskBacked
			if lt.LazyOnDisk {
				t.lazyEvents = true
			} else {
				t.ring.load(lt.Events, false)
				t.hasEarlierHistory = lt.HasEarlierHistory
				t.legacyTruncated = lt.Truncated
			}
			restored = append(restored, readyThread{t: t})
		}
	}

	m.regMu.Lock()
	m.store = s
	if nextID > m.nextID {
		m.nextID = nextID
	}
	activeCount := m.activeThreadCountLocked()
	archivedCount := len(m.order) - activeCount
	liveIDs := make(map[string]bool, len(m.order)+len(restored))
	for _, existing := range m.order {
		if diskBacked && existing.remote == nil {
			existing.mu.Lock()
			existing.archiveEnabled = true
			existing.mu.Unlock()
		}
		liveIDs[existing.id] = true
	}
	for _, rt := range restored {
		if n := parsePrefixedID(rt.t.id, "t"); n > m.nextID {
			m.nextID = n
		}
		if m.threads[rt.t.id] != nil {
			continue
		}
		if rt.t.archived {
			if archivedCount >= maxArchivedThreads {
				continue
			}
			archivedCount++
		} else {
			if activeCount >= maxThreads {
				continue
			}
			activeCount++
		}
		m.threads[rt.t.id] = rt.t
		m.order = append(m.order, rt.t)
		liveIDs[rt.t.id] = true
	}
	m.regMu.Unlock()
	for _, id := range expiredArchivedIDs {
		s.MarkThreadClosed(id)
	}
	s.CleanupOrphanTranscripts(liveIDs)
	if len(expiredArchivedIDs) > 0 {
		s.MarkThreadsDirty()
		_ = s.Flush()
	}
}

func persistedArchiveRefTime(meta persistedThread) time.Time {
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(meta.ArchivedAt)); err == nil {
		return ts.UTC()
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(meta.LastActiveAt)); err == nil {
		return ts.UTC()
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(meta.CreatedAt)); err == nil {
		return ts.UTC()
	}
	return time.Time{}
}

func isManagedProjectlessPath(stateDir, threadID, cwd string) bool {
	if stateDir == "" || threadID == "" || cwd == "" {
		return false
	}
	clean := filepath.Clean(cwd)
	return clean == filepath.Clean(filepath.Join(stateDir, "projectless", threadID)) ||
		clean == filepath.Clean(filepath.Join(stateDir, "scratch", threadID))
}

// CheckHarnessHealth probes every registered harness concurrently with a bounded per-harness timeout.
func (m *SessionManager) CheckHarnessHealth(ctx context.Context) []HarnessHealth {
	res := m.health(ctx)
	out := make([]HarnessHealth, 0, len(res))
	for _, h := range res {
		out = append(out, HarnessHealth{
			ID:      h.ID,
			Name:    h.Name,
			Badge:   h.Badge,
			Status:  HarnessHealthStatus(h.Status),
			Path:    h.Path,
			Version: h.Version,
			Detail:  h.Detail,
		})
	}
	return out
}

// SetHarnessManager attaches the ApexCode-managed harness installer & multi-account manager.
func (m *SessionManager) SetHarnessManager(h *HarnessManager) {
	m.regMu.Lock()
	m.harnesses = h
	m.regMu.Unlock()
}

// SetVaultManager attaches the encrypted Vault manager for per-thread apexcode-vault MCP injection,
// workspace scoping, and opt-in shell environment secret injection.
func (m *SessionManager) SetVaultManager(v *VaultManager) {
	m.regMu.Lock()
	m.vault = v
	m.regMu.Unlock()
	if v != nil {
		v.SetWorkspaceResolver(m.threadWorkspaceID)
		v.SetRunPolicy(m.vaultRunPolicyForThread)
	}
}

func (m *SessionManager) threadWorkspaceID(threadID string) string {
	t, err := m.get(threadID)
	if err != nil {
		return ""
	}
	return t.workspaceID
}

// threadIsolationContext reports whether caller is constrained by an active OS sandbox or non-local environment.
// Fails closed (isolated=true) if workspace config cannot be loaded.
func (m *SessionManager) threadIsolationContext(caller *thread) (isolated bool, isNonLocal bool, workspaceID string, sandboxMode string) {
	if caller == nil {
		return true, false, "", ""
	}
	caller.mu.Lock()
	wsID := strings.TrimSpace(caller.workspaceID)
	envTarget := strings.ToLower(strings.TrimSpace(caller.envTarget))
	sbxMode := strings.ToLower(strings.TrimSpace(caller.sandboxMode))
	caller.mu.Unlock()

	if envTarget != "" && envTarget != config.EnvLocal {
		isNonLocal = true
	}
	if sbxMode == config.SandboxOff {
		sbxMode = ""
	}
	hasSandbox := sbxMode != ""
	configErr := false

	if wsID != "" && m.workspaces != nil {
		spec, err := resolveWorkspaceEnvSpec(m.workspaces, wsID)
		if err != nil {
			configErr = true
		} else {
			target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
			if target != "" && target != config.EnvLocal {
				isNonLocal = true
			}
			if workspaceSandboxActive(spec.Config) {
				hasSandbox = true
				if sbxMode == "" {
					sbxMode = strings.ToLower(strings.TrimSpace(spec.Config.Sandbox.Mode))
				}
			}
		}
	}
	return configErr || isNonLocal || hasSandbox, isNonLocal, wsID, sbxMode
}

func resolveLocalSandboxConfigPath(root, raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	} else if !filepath.IsAbs(p) && root != "" {
		p = filepath.Join(root, p)
	}
	return filepath.Clean(p)
}

func appendExistingDirPath(dst []string, dir string) []string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return dst
	}
	fi, err := os.Stat(clean)
	if err != nil || !fi.IsDir() {
		return dst
	}
	if !slices.Contains(dst, clean) {
		dst = append(dst, clean)
	}
	return dst
}

// vaultRunPolicyForThread enforces isolation on apexcode-vault's vault_run tool:
// - Non-local guest threads (wsl/tart/vm/remote) are always denied host command execution.
// - Local sandboxed threads must keep cwd inside workspace roots and execute inside the workspace's active sandbox.
func (m *SessionManager) vaultRunPolicyForThread(threadID, rawCwd string) (bool, *sandbox.Policy, string) {
	t, err := m.get(threadID)
	if err != nil {
		return false, nil, "vault_run denied: unknown session"
	}
	t.mu.Lock()
	wsID := strings.TrimSpace(t.workspaceID)
	envTarget := strings.ToLower(strings.TrimSpace(t.envTarget))
	sbxMode := strings.ToLower(strings.TrimSpace(t.sandboxMode))
	threadCwd := strings.TrimSpace(t.cwd)
	t.mu.Unlock()
	if sbxMode == config.SandboxOff {
		sbxMode = ""
	}

	if envTarget != "" && envTarget != config.EnvLocal {
		return false, nil, fmt.Sprintf("vault_run is disabled for non-local %s workspace threads to prevent host execution from guests; use vault_http or workspace AutoInjectShell secrets instead", envTarget)
	}
	if wsID == "" {
		if sbxMode != "" {
			return false, nil, "vault_run denied: sandboxed projectless session has no workspace root"
		}
		return true, nil, ""
	}
	if m.workspaces == nil {
		return false, nil, "vault_run denied: workspace registry unavailable"
	}
	spec, err := resolveWorkspaceEnvSpec(m.workspaces, wsID)
	if err != nil {
		return false, nil, fmt.Sprintf("vault_run denied: failed to load workspace config: %v", err)
	}
	target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
	if target != "" && target != config.EnvLocal {
		return false, nil, fmt.Sprintf("vault_run is disabled for non-local %s workspace threads to prevent host execution from guests; use vault_http or workspace AutoInjectShell secrets instead", target)
	}

	if !workspaceSandboxActive(spec.Config) && sbxMode == "" {
		return true, nil, ""
	}

	roots, err := m.workspaces.roots(wsID)
	if err != nil {
		return false, nil, fmt.Sprintf("vault_run denied: workspace roots unavailable: %v", err)
	}
	if strings.TrimSpace(rawCwd) != "" {
		if _, werr := withinRoots(rawCwd, roots); werr != nil {
			return false, nil, fmt.Sprintf("vault_run denied: cwd %q is outside workspace roots", rawCwd)
		}
	}

	policy := sandbox.PolicyFromConfig(spec.RepoRoot, spec.Config, nil)
	if policy.Mode == "" || policy.Mode == config.SandboxOff {
		policy.Mode = sbxMode
	}
	for i, p := range policy.ReadOnlyPaths {
		policy.ReadOnlyPaths[i] = resolveLocalSandboxConfigPath(spec.RepoRoot, p)
	}
	for i, p := range policy.WritablePaths {
		policy.WritablePaths[i] = resolveLocalSandboxConfigPath(spec.RepoRoot, p)
	}
	for i, p := range policy.DenyPaths {
		policy.DenyPaths[i] = resolveLocalSandboxConfigPath(spec.RepoRoot, p)
	}
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		policy.SystemReadOnlyPaths = appendExistingDirPath(policy.SystemReadOnlyPaths, filepath.Join(home, ".local", "bin"))
		policy.SystemReadOnlyPaths = appendExistingDirPath(policy.SystemReadOnlyPaths, filepath.Join(home, ".agents", "skills"))
	}
	policy.SystemReadOnlyPaths = appendExistingDirPath(policy.SystemReadOnlyPaths, spec.ResolvedSkillsDir)
	policy.SystemWritablePaths = appendExistingDirPath(policy.SystemWritablePaths, spec.ResolvedStateDir)
	policy.SystemWritablePaths = appendExistingDirPath(policy.SystemWritablePaths, spec.ResolvedWorkersDir)
	if threadCwd != "" {
		if _, werr := withinRoots(threadCwd, []string{spec.RepoRoot}); werr != nil {
			policy.SystemWritablePaths = appendExistingDirPath(policy.SystemWritablePaths, threadCwd)
		}
	}
	return true, &policy, ""
}

func (m *SessionManager) issueVaultMCPServer(threadID string) (acp.McpServer, bool) {
	m.regMu.RLock()
	v := m.vault
	m.regMu.RUnlock()
	if v == nil {
		return acp.McpServer{}, false
	}
	return v.MCPServerForThread(threadID)
}

func (m *SessionManager) revokeVaultMCPToken(threadID string) {
	m.regMu.RLock()
	v := m.vault
	m.regMu.RUnlock()
	if v != nil {
		v.RevokeThread(threadID)
	}
}

func (m *SessionManager) vaultShellEnv(workspaceID string) []string {
	m.regMu.RLock()
	v := m.vault
	m.regMu.RUnlock()
	if v == nil {
		return nil
	}
	return v.ShellEnvForWorkspace(workspaceID)
}

// SetBrowserManager attaches the Mozilla-engine Agentic Browser manager for per-thread
// apexcode-browser MCP injection and token revocation.
func (m *SessionManager) SetBrowserManager(b *BrowserManager) {
	m.regMu.Lock()
	m.browser = b
	m.regMu.Unlock()
}

// SetEnvManager attaches the workspace environment execution manager for WSL/Tart/VM ACP routing.
func (m *SessionManager) SetEnvManager(e *envexec.Manager) {
	m.regMu.Lock()
	m.env = e
	m.regMu.Unlock()
}

// SetUsageService attaches the cross-provider usage & quota service so ACP usage updates and rate-limit errors are recorded.
func (m *SessionManager) SetUsageService(u *UsageService) {
	m.regMu.Lock()
	m.usage = u
	m.regMu.Unlock()
}

// SetSwarmService attaches the persistent apex-swarmd bridge service and wires back-channel HITL notifications.
func (m *SessionManager) SetSwarmService(s *SwarmService) {
	m.regMu.Lock()
	m.swarmSvc = s
	m.regMu.Unlock()
	if s != nil {
		s.SetSessionManager(m)
	}
}

func (m *SessionManager) usageService() *UsageService {
	m.regMu.RLock()
	u := m.usage
	m.regMu.RUnlock()
	return u
}

func (m *SessionManager) swarmService() *SwarmService {
	m.regMu.RLock()
	s := m.swarmSvc
	m.regMu.RUnlock()
	return s
}

func formatSwarmHITLPrompt(msg swarm.HITLMessage) string {
	var b strings.Builder
	b.WriteString("[Swarm HITL Message]\n")
	fmt.Fprintf(&b, "Swarm: %s\n", msg.SwarmID)
	fmt.Fprintf(&b, "Kind: %s\n", msg.Kind)
	fmt.Fprintf(&b, "From: %s\n", msg.From)
	if fid := strings.TrimSpace(msg.FeatureID); fid != "" {
		fmt.Fprintf(&b, "Feature: %s\n", fid)
	}
	if msg.Seq > 0 {
		fmt.Fprintf(&b, "Seq: %d\n", msg.Seq)
	}
	if summary := strings.TrimSpace(msg.Summary); summary != "" {
		fmt.Fprintf(&b, "Summary: %s\n", summary)
	}
	if body := strings.TrimSpace(msg.Body); body != "" {
		fmt.Fprintf(&b, "\n%s", body)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *SessionManager) postSwarmHITLNotice(rootThreadID string, msg swarm.HITLMessage) bool {
	t, err := m.get(rootThreadID)
	if err != nil {
		return false
	}
	label := msg.Summary
	if label == "" {
		label = msg.Body
	}
	if label == "" {
		label = msg.Kind
	}
	text := fmt.Sprintf("Swarm %s [%s from %s]: %s", msg.SwarmID, msg.Kind, msg.From, label)
	summary := msg.Summary
	if summary == "" {
		summary = label
	}
	ev := SessionEvent{
		Kind:           EvSystem,
		Message:        text,
		SwarmID:        msg.SwarmID,
		SwarmFrom:      msg.From,
		SwarmKind:      msg.Kind,
		SwarmFeatureID: msg.FeatureID,
		SwarmSummary:   summary,
		SwarmBody:      msg.Body,
	}
	return m.deliverOrResume(t, ev, queuedTurn{prompt: formatSwarmHITLPrompt(msg), autoReport: false})
}

// deliverOrResume delivers ev and qt to t, resuming a stopped session that can be resumed. When neither is possible it
// only records ev. It reports whether ev reached the thread.
func (m *SessionManager) deliverOrResume(t *thread, ev SessionEvent, qt queuedTurn) bool {
	_, _, dErr := t.deliverIncoming(ev, qt)
	if dErr == nil {
		return true
	}
	if errors.Is(dErr, ErrThreadClosed) {
		return false
	}
	if errors.Is(dErr, ErrNoSession) {
		t.mu.Lock()
		resumable := !t.closed && !t.archived && t.harness != "" && t.lastSessionID != "" && t.cwd != ""
		wsID := t.workspaceID
		t.mu.Unlock()

		if resumable {
			canResume := false
			m.regMu.RLock()
			if !m.closed && (wsID == "" || !m.relocating[wsID]) {
				m.starts.Add(1)
				canResume = true
			}
			m.regMu.RUnlock()

			if canResume {
				p, rErr := t.beginResume()
				if rErr == nil {
					_, _, qErr := t.deliverIncoming(ev, qt)
					recorded := qErr == nil
					if qErr != nil && !errors.Is(qErr, ErrThreadClosed) {
						t.update(func() []SessionEvent {
							if t.closed {
								return nil
							}
							recorded = true
							return []SessionEvent{ev}
						})
					}
					go func() {
						defer m.starts.Done()
						_, _ = t.finish(p)
					}()
					return recorded
				}
				m.starts.Done()
				if errors.Is(rErr, ErrThreadClosed) {
					return false
				}
				if errors.Is(rErr, ErrSessionActive) {
					_, _, retryErr := t.deliverIncoming(ev, qt)
					if retryErr == nil {
						return true
					}
					if errors.Is(retryErr, ErrThreadClosed) {
						return false
					}
				}
			}
		}
	}

	recorded := false
	t.update(func() []SessionEvent {
		if t.closed {
			return nil
		}
		recorded = true
		return []SessionEvent{ev}
	})
	return recorded
}

func (m *SessionManager) envManager() *envexec.Manager {
	m.regMu.RLock()
	e := m.env
	m.regMu.RUnlock()
	return e
}

func workspaceSandboxActive(env config.EnvironmentConfig) bool {
	if env.Sandbox == nil {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(env.Sandbox.Mode))
	return mode != "" && mode != config.SandboxOff
}

func (m *SessionManager) isNonLocalWorkspace(workspaceID string) bool {
	if strings.TrimSpace(workspaceID) == "" || m.envManager() == nil || m.workspaces == nil {
		return false
	}
	spec, err := resolveWorkspaceEnvSpec(m.workspaces, workspaceID)
	if err != nil {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
	return target != "" && target != config.EnvLocal
}

// workspaceNeedsEnvLaunch reports whether workspaceID must route ACP launches through envexec.Manager
// (either because its target is non-local or because OS sandboxing is enabled on a local workspace).
func (m *SessionManager) workspaceNeedsEnvLaunch(workspaceID string) bool {
	if strings.TrimSpace(workspaceID) == "" || m.envManager() == nil || m.workspaces == nil {
		return false
	}
	spec, err := resolveWorkspaceEnvSpec(m.workspaces, workspaceID)
	if err != nil {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
	if target != "" && target != config.EnvLocal {
		return true
	}
	return workspaceSandboxActive(spec.Config)
}

// shouldInjectHostVaultEnv reports whether workspaceID is a validated local non-sandboxed workspace where
// vault shell secrets may be appended directly to host agent.Env. Fails closed on config errors;
// non-local and local sandboxed workspaces pass vaultShellEnv through envexec.PrepareACPLaunch instead.
func (m *SessionManager) shouldInjectHostVaultEnv(workspaceID string) bool {
	if strings.TrimSpace(workspaceID) == "" || m.envManager() == nil || m.workspaces == nil {
		return true
	}
	spec, err := resolveWorkspaceEnvSpec(m.workspaces, workspaceID)
	if err != nil {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
	if target != "" && target != config.EnvLocal {
		return false
	}
	return !workspaceSandboxActive(spec.Config)
}

// stripHostAccountEnvDirs removes host-filesystem harness config dir variables so they never
// leak macOS/Windows paths into a remote Linux guest environment.
func stripHostAccountEnvDirs(env []string) []string {
	if len(env) == 0 {
		return env
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			switch strings.ToUpper(strings.TrimSpace(k)) {
			case "CLAUDE_CONFIG_DIR", "CODEX_HOME", "XDG_CONFIG_HOME",
				"GROK_HOME", "VIBE_HOME", "VIBE_TOKEN_STORE", "VIBE_TEST_DISABLE_KEYRING":
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

// resolveAgentForWorkspace resolves a harness launch config for workspaceID.
// On non-local environments, it strips host-filesystem account dir env vars and falls back to
// a guest-side AgentConfig for known registry harnesses if the binary is not installed on the host.
func (m *SessionManager) resolveAgentForWorkspace(workspaceID, harnessID, accountID string) (acp.AgentConfig, error) {
	if !m.isNonLocalWorkspace(workspaceID) {
		return m.resolveAgent(harnessID, accountID)
	}
	cfg, err := m.resolveAgent(harnessID, accountID)
	if err == nil {
		cfg.Env = stripHostAccountEnvDirs(cfg.Env)
		return cfg, nil
	}
	if errors.Is(err, errCredentialProtection) || errors.Is(err, acp.ErrUnknownAgent) || errors.Is(err, ErrUnknownHarness) {
		return acp.AgentConfig{}, err
	}
	spec, ok := specByID(strings.TrimSpace(harnessID))
	if !ok {
		return acp.AgentConfig{}, err
	}
	guestCfg := acp.AgentConfig{
		ID:      spec.id,
		Name:    spec.name,
		Badge:   spec.badge,
		Command: spec.id,
		Args:    slices.Clone(spec.defaultArgs),
	}
	if spec.id == "vibe" {
		guestCfg.Command = "vibe-acp"
		guestCfg.OwnProcessTree = true
	}
	m.regMu.RLock()
	h := m.harnesses
	m.regMu.RUnlock()
	if h != nil {
		if accDir := h.resolveAccountDir(spec.id, accountID); accDir != "" {
			if accEnv := readAccountEnvFile(accDir); len(accEnv) > 0 {
				guestCfg.Env = append(guestCfg.Env, "APEXCODE_EXPLICIT_API_KEY=1")
				for k, v := range accEnv {
					guestCfg.Env = append(guestCfg.Env, k+"="+v)
				}
				if spec.id == "agy" {
					if v := strings.TrimSpace(accEnv["ANTIGRAVITY_API_KEY"]); v != "" && strings.TrimSpace(accEnv["GEMINI_API_KEY"]) == "" {
						guestCfg.Env = append(guestCfg.Env, "GEMINI_API_KEY="+v)
					}
				}
			}
		}
	}
	return guestCfg, nil
}

// collectHostMCPPorts gathers listening loopback MCP server ports from the ApexCode broker,
// Vault internal MCP, and Browser internal MCP for safe SSH -R forwarding when ForwardMCP is enabled.
func (m *SessionManager) collectHostMCPPorts() []int {
	urls := []string{m.MCPBrokerURL()}
	m.regMu.RLock()
	v := m.vault
	b := m.browser
	m.regMu.RUnlock()
	if v != nil {
		if st := v.GetVaultMCPStatus(); st.InternalEnabled && st.InternalURL != "" {
			urls = append(urls, st.InternalURL)
		}
	}
	if b != nil {
		if st := b.GetBrowserMCPStatus(); st.InternalEnabled && st.InternalURL != "" {
			urls = append(urls, st.InternalURL)
		}
	}
	seen := make(map[int]bool, len(urls))
	ports := make([]int, 0, len(urls))
	for _, raw := range urls {
		p, ok := extractLoopbackPort(raw)
		if ok && !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	slices.Sort(ports)
	return ports
}

// isGuestDirHostBacked reports whether guestCwd is backed by a shared host filesystem
// (WSL /mnt/<drive> or an explicit configured mount matching guestCwd).
func isGuestDirHostBacked(spec envexec.WorkspaceSpec, guestCwd string) bool {
	cleanGuest := path.Clean(strings.TrimSpace(guestCwd))
	if cleanGuest == "" || cleanGuest == "." {
		return false
	}
	if mounts, err := config.ParseMounts(spec.RepoRoot, spec.Config.Mounts); err == nil {
		for _, m := range mounts {
			gp := path.Clean(m.GuestPath)
			if cleanGuest == gp || strings.HasPrefix(cleanGuest, strings.TrimRight(gp, "/")+"/") {
				return true
			}
		}
	}
	target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
	if target == config.EnvWSL && strings.HasPrefix(cleanGuest, "/mnt/") && len(cleanGuest) >= 7 {
		return true
	}
	return false
}

func extractLoopbackPort(rawURL string) (int, bool) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return 0, false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return 0, false
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		return 0, false
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h != "127.0.0.1" && h != "localhost" && h != "::1" {
		return 0, false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1024 || port > 65535 {
		return 0, false
	}
	return port, true
}

// ActiveThreadsForWorkspace returns all non-archived threads in workspaceID whose ACP process is active.
func (m *SessionManager) ActiveThreadsForWorkspace(workspaceID string) []ThreadInfo {
	wsID := strings.TrimSpace(workspaceID)
	if wsID == "" {
		return nil
	}
	m.regMu.RLock()
	candidates := slices.Clone(m.order)
	m.regMu.RUnlock()
	var active []ThreadInfo
	for _, t := range candidates {
		if t.remote != nil || t.workspaceID != wsID || t.isArchived() {
			continue
		}
		info := t.info()
		switch info.State {
		case StateStarting, StateIdle, StateRunning, StateWaitingPermission:
			active = append(active, info)
		}
	}
	return active
}

// StopWorkspaceThreads stops all non-archived active threads belonging to workspaceID in parallel. Background commands
// end on every local thread of the workspace: an idle-reaped thread is stopped but its commands still run.
func (m *SessionManager) StopWorkspaceThreads(workspaceID string) int {
	wsID := strings.TrimSpace(workspaceID)
	if wsID == "" {
		return 0
	}
	m.regMu.RLock()
	candidates := slices.Clone(m.order)
	m.regMu.RUnlock()
	var ids []string
	for _, t := range candidates {
		if t.remote == nil && t.workspaceID == wsID {
			ids = append(ids, t.id)
		}
	}
	defer m.bg.endThreads(false, ids...)() // before reading states: a wake may be resuming a stopped thread
	var toStop []*thread
	for _, t := range candidates {
		if t.remote != nil || t.workspaceID != wsID || t.isArchived() {
			continue
		}
		info := t.info()
		switch info.State {
		case StateStarting, StateIdle, StateRunning, StateWaitingPermission:
			toStop = append(toStop, t)
		}
	}
	var wg sync.WaitGroup
	for _, t := range toStop {
		wg.Add(1)
		go func(th *thread) {
			defer wg.Done()
			th.Stop()
		}(t)
	}
	wg.Wait()
	return len(toStop)
}

func (m *SessionManager) issueBrowserMCPServer(threadID string) (acp.McpServer, bool) {
	m.regMu.RLock()
	b := m.browser
	m.regMu.RUnlock()
	if b == nil {
		return acp.McpServer{}, false
	}
	return b.MCPServerForThread(threadID)
}

func (m *SessionManager) revokeBrowserMCPToken(threadID string) {
	m.regMu.RLock()
	b := m.browser
	m.regMu.RUnlock()
	if b != nil {
		b.RevokeThread(threadID)
	}
}

func (m *SessionManager) resolveAgent(harnessID, accountID string) (acp.AgentConfig, error) {
	m.regMu.RLock()
	h := m.harnesses
	m.regMu.RUnlock()
	if h != nil {
		return h.ResolveLaunch(harnessID, accountID)
	}
	return m.lookup(harnessID)
}

// Agents lists the registry harnesses and whether each one's binary resolves.
func (m *SessionManager) Agents() []AgentInfo {
	m.regMu.RLock()
	h := m.harnesses
	m.regMu.RUnlock()
	if h != nil {
		return h.AgentInfos()
	}
	var out []AgentInfo
	for _, a := range m.agents() {
		cfg, err := m.lookup(a.ID)
		info := AgentInfo{ID: a.ID, Name: a.Name, Badge: a.Badge, Available: err == nil, Detail: cfg.Command}
		if err != nil {
			info.Detail = err.Error()
		}
		out = append(out, info)
	}
	return out
}

// CreateThread validates the harness, workspace (or scratch dir) and cwd, adds a thread to the roster and starts it in
// the background. It returns at once with the thread starting; a failed start ends in the error state.
func (m *SessionManager) CreateThread(req CreateThreadRequest) (ThreadInfo, error) {
	role := strings.TrimSpace(req.Role)
	switch role {
	case "", RoleOrchestrator, RoleFleetHardwareAgent:
	default:
		return ThreadInfo{}, fmt.Errorf("invalid thread role %q", role)
	}
	wsID := strings.TrimSpace(req.WorkspaceID)
	var cwd string
	if !req.Scratch {
		roots, err := m.workspaces.roots(wsID)
		if err != nil {
			return ThreadInfo{}, err
		}
		cwd, err = withinRoots(req.Cwd, roots)
		if err != nil {
			return ThreadInfo{}, err
		}
		primaryRoot := roots[0]
		if top, ok := gitToplevel(primaryRoot); ok {
			primaryRoot = top
		}
		if repoCfg, _, cfgErr := config.Load(primaryRoot); cfgErr == nil && repoCfg != nil {
			if strings.TrimSpace(req.Harness) == "" && strings.TrimSpace(repoCfg.Defaults.Harness) != "" {
				req.Harness = strings.TrimSpace(repoCfg.Defaults.Harness)
			}
			if strings.TrimSpace(req.Model) == "" && strings.TrimSpace(repoCfg.Defaults.Model) != "" {
				req.Model = strings.TrimSpace(repoCfg.Defaults.Model)
			}
			if strings.TrimSpace(req.Effort) == "" && strings.TrimSpace(repoCfg.Defaults.Effort) != "" {
				req.Effort = defaultEffort(repoCfg.Defaults.Effort)
			}
		}
	} else {
		wsID = ""
	}
	var (
		cfg acp.AgentConfig
		err error
	)
	if req.Scratch {
		cfg, err = m.resolveAgent(req.Harness, req.AccountID)
	} else {
		cfg, err = m.resolveAgentForWorkspace(wsID, req.Harness, req.AccountID)
	}
	if err != nil {
		return ThreadInfo{}, err
	}
	harness := cfg.ID
	if harness == "" {
		harness = req.Harness
	}

	m.regMu.Lock()
	switch {
	case m.closed:
		err = ErrShuttingDown
	case m.activeThreadCountLocked() >= maxThreads:
		err = fmt.Errorf("%w: the limit is %d; archive or close one first", ErrTooManyThreads, maxThreads)
	case !req.Scratch && m.relocating[wsID]:
		err = fmt.Errorf("%w: workspace is being relocated", ErrWorkspaceInUse)
	case !req.Scratch && !m.workspaces.has(wsID): // atomic with RemoveWorkspace, which holds regMu
		err = fmt.Errorf("%w: %q", ErrUnknownWorkspace, wsID)
	}
	if err != nil {
		m.regMu.Unlock()
		return ThreadInfo{}, err
	}
	m.nextID++
	n := strconv.Itoa(m.nextID)
	if req.Scratch {
		projectlessBase := ""
		if m.store != nil && m.store.Dir() != "" {
			projectlessBase = filepath.Join(m.store.Dir(), "projectless", "t"+n)
			if mkErr := os.MkdirAll(projectlessBase, 0o700); mkErr != nil {
				m.regMu.Unlock()
				return ThreadInfo{}, fmt.Errorf("create projectless directory: %w", mkErr)
			}
			cwd = projectlessBase
		} else {
			tmpDir, mkErr := os.MkdirTemp("", "apexcode-projectless-t"+n+"-")
			if mkErr != nil {
				m.regMu.Unlock()
				return ThreadInfo{}, fmt.Errorf("create projectless directory: %w", mkErr)
			}
			cwd = tmpDir
		}
	}
	title := strings.TrimSpace(req.Title)
	titleSource := TitleSourceUser
	if title == "" {
		titleSource = TitleSourceDefault
		if req.Scratch {
			title = "Projectless"
		} else if wsName := strings.TrimSpace(m.workspaces.name(wsID)); wsName != "" {
			title = wsName
		} else {
			title = cfg.Name
		}
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" && m.harnesses != nil {
		accountID = m.harnesses.ActiveAccountID(harness)
	}
	t := m.newThread("t"+n, wsID, title)
	t.scratch = req.Scratch
	t.role = role
	t.titleSource = titleSource
	t.userRenamed = (titleSource == TitleSourceUser)
	t.setAccountID(accountID)
	t.setModelAndEffort(req.Model, req.Effort)
	m.threads[t.id] = t
	m.order = append(m.order, t)
	m.starts.Add(1)
	m.regMu.Unlock()

	p, err := t.begin(StartSessionRequest{Harness: harness, Cwd: cwd})
	if err != nil {
		m.starts.Done()
		if !errors.Is(err, ErrThreadClosed) { // a racing close already removed it
			m.drop(t)
		}
		return ThreadInfo{}, err
	}
	m.notifyThreadCreated(t.id)
	go func() {
		defer m.starts.Done()
		_, _ = t.finish(p) // a failure is reported as the error state
	}()
	return t.info(), nil
}

// ResumeThread starts a stopped or failed thread again in the background while preserving its scrollback history. When
// the thread has a prior sessionId and the agent advertises loadSession, it calls ACP session/load; otherwise it falls
// back cleanly to session/new with an explanatory system event.
func (m *SessionManager) ResumeThread(id string) (ThreadInfo, error) {
	t, err := m.get(id)
	if err != nil {
		return ThreadInfo{}, err
	}
	if t.remote != nil {
		return m.resumeRemote(t, true)
	}
	m.regMu.RLock()
	if m.closed {
		m.regMu.RUnlock()
		return ThreadInfo{}, ErrShuttingDown
	}
	if t.workspaceID != "" && m.relocating[t.workspaceID] {
		m.regMu.RUnlock()
		return ThreadInfo{}, fmt.Errorf("%w: workspace is being relocated", ErrWorkspaceInUse)
	}
	m.starts.Add(1)
	m.regMu.RUnlock()
	p, err := t.beginResume()
	if err != nil {
		m.starts.Done()
		return ThreadInfo{}, err
	}
	go func() {
		defer m.starts.Done()
		_, _ = t.finish(p)
	}()
	return t.info(), nil
}

// RestartThread starts a stopped or failed thread again in the background, with the same id, harness and cwd and
// an empty history.
func (m *SessionManager) RestartThread(id string) (ThreadInfo, error) {
	t, err := m.get(id)
	if err != nil {
		return ThreadInfo{}, err
	}
	if t.remote != nil {
		return m.resumeRemote(t, true)
	}
	m.regMu.RLock()
	if m.closed {
		m.regMu.RUnlock()
		return ThreadInfo{}, ErrShuttingDown
	}
	if t.workspaceID != "" && m.relocating[t.workspaceID] {
		m.regMu.RUnlock()
		return ThreadInfo{}, fmt.Errorf("%w: workspace is being relocated", ErrWorkspaceInUse)
	}
	m.starts.Add(1)
	m.regMu.RUnlock()
	t.mu.Lock()
	req := StartSessionRequest{Harness: t.harness, Cwd: t.cwd}
	t.mu.Unlock()
	p, err := t.begin(req)
	if err != nil {
		m.starts.Done()
		return ThreadInfo{}, err
	}
	go func() {
		defer m.starts.Done()
		_, _ = t.finish(p)
	}()
	return t.info(), nil
}

// StopThread ends a thread's agent; the thread and its history stay in the roster.
func (m *SessionManager) StopThread(id string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		m.stopRemote(t)
		m.revokeMCPToken(id)
		return nil
	}
	defer m.bg.endThreads(false, id)()
	t.Stop()
	return nil
}

// ArchiveThread dismisses a thread from the active sidebar roster: it stops any live agent process and closes any
// detached window without tombstoning the thread ID, while retaining its transcript, metadata, and projectless
// session directory so it can be restored later with UnarchiveThread.
func (m *SessionManager) ArchiveThread(id string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil { // there is no local transcript to archive
		m.detachRemote(t)
		return nil
	}
	release := m.bg.endThreads(false, id)
	changed := t.setArchived(true, m.now().UTC().Format(time.RFC3339))
	t.Stop()
	release()
	m.regMu.RLock()
	obs := m.observer
	st := m.store
	m.regMu.RUnlock()
	if obs != nil {
		obs.ThreadArchived(id)
	}
	if changed {
		if st != nil {
			_ = st.CompressTranscript(id)
			t.evictHotRingForArchive()
			st.MarkThreadsDirty()
		}
		m.emitRoster()
	}
	return nil
}

// UnarchiveThread restores an archived thread back into the active roster in stopped state, with its transcript and
// lastSessionID intact so the user can resume it.
func (m *SessionManager) UnarchiveThread(id string) (ThreadInfo, error) {
	m.regMu.Lock()
	if m.closed {
		m.regMu.Unlock()
		return ThreadInfo{}, ErrShuttingDown
	}
	t := m.threads[id]
	if t == nil {
		m.regMu.Unlock()
		return ThreadInfo{}, fmt.Errorf("%w: %q", ErrUnknownThread, id)
	}
	if !t.isArchived() {
		m.regMu.Unlock()
		return t.info(), nil
	}
	if m.activeThreadCountLocked() >= maxThreads {
		m.regMu.Unlock()
		return ThreadInfo{}, fmt.Errorf("%w: the limit is %d; archive or close one first", ErrTooManyThreads, maxThreads)
	}
	t.setArchived(false, "")
	st := m.store
	m.regMu.Unlock()

	if st != nil {
		st.MarkThreadsDirty()
	}
	m.emitRoster()
	return t.info(), nil
}

// CloseThread stops a thread and permanently removes it from the roster, deleting its transcript while preserving
// any persisted projectless session directory on disk; the observer closes and tombstones any window bound to it.
func (m *SessionManager) CloseThread(id string) error {
	m.regMu.Lock()
	t := m.threads[id]
	if t != nil && t.remote != nil {
		m.regMu.Unlock()
		m.detachRemote(t)
		return nil
	}
	if t != nil {
		m.removeLocked(t)
	}
	obs := m.observer
	m.regMu.Unlock()
	if t == nil {
		return fmt.Errorf("%w: %q", ErrUnknownThread, id)
	}
	if obs != nil {
		obs.ThreadClosed(id)
	}
	m.bg.endThreads(true, id)
	t.close()
	m.notifyThreadClosed(id)
	m.emitRoster()
	return nil
}

// RenameThread retitles a thread.
func (m *SessionManager) RenameThread(id, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return ErrEmptyTitle
	}
	t, err := m.get(id)
	if err != nil {
		return err
	}
	t.setTitle(title)
	m.regMu.RLock()
	obs := m.observer
	st := m.store
	m.regMu.RUnlock()
	if obs != nil {
		obs.ThreadRenamed(id, title)
	}
	if st != nil {
		st.MarkThreadsDirty()
	}
	m.emitRoster()
	return nil
}

// SendPrompt starts a turn on a thread.
func (m *SessionManager) SendPrompt(id, text string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		_, err := m.submitRemote(t, text, nil, PromptDeliverySoft, true)
		return err
	}
	return t.SendPrompt(text)
}

// SendPromptWithFiles starts a turn on a thread with attached workspace file paths.
func (m *SessionManager) SendPromptWithFiles(id, text string, files []string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		_, err := m.submitRemote(t, text, files, PromptDeliverySoft, true)
		return err
	}
	return t.SendPromptWithFiles(text, files)
}

// SubmitPrompt sends a prompt immediately when idle, queues/steers/interrupts when busy, or transparently
// auto-resumes a stopped/errored thread (preserving scrollback and sessionId) and runs the prompt as soon as
// the session is ready.
func (m *SessionManager) SubmitPrompt(id, text string, files []string, mode PromptDeliveryMode) (SubmitPromptResult, error) {
	t, err := m.get(id)
	if err != nil {
		return SubmitPromptResult{}, err
	}
	if t.remote != nil {
		return m.submitRemote(t, text, files, mode, false)
	}
	if strings.TrimSpace(text) == "" {
		return SubmitPromptResult{}, ErrEmptyPrompt
	}
	if _, modeErr := normalizeDeliveryMode(mode); modeErr != nil {
		return SubmitPromptResult{}, modeErr
	}

	info := t.info()
	if !info.Archived && (info.State == StateStopped || info.State == StateError) {
		m.regMu.RLock()
		if m.closed {
			m.regMu.RUnlock()
			return SubmitPromptResult{}, ErrShuttingDown
		}
		if t.workspaceID != "" && m.relocating[t.workspaceID] {
			m.regMu.RUnlock()
			return SubmitPromptResult{}, fmt.Errorf("%w: workspace is being relocated", ErrWorkspaceInUse)
		}
		m.starts.Add(1)
		m.regMu.RUnlock()

		p, rErr := t.beginResume()
		if rErr == nil {
			// Enqueue while StateStarting BEFORE finish(p) launches so there is zero race with
			// fast start completion or failure; finish(p) immediately pops promptQueue as firstTurn.
			res, sErr := t.SubmitPrompt(text, files, mode)
			go func() {
				defer m.starts.Done()
				_, _ = t.finish(p)
			}()
			return res, sErr
		}
		m.starts.Done()
		if !errors.Is(rErr, ErrSessionActive) {
			return SubmitPromptResult{}, rErr
		}
	}

	return t.SubmitPrompt(text, files, mode)
}

// RunShellCommand runs a user-initiated `!` shell command in the thread's current working directory.
func (m *SessionManager) RunShellCommand(id, command string) (ShellCommandResult, error) {
	t, err := m.get(id)
	if err != nil {
		return ShellCommandResult{}, err
	}
	if t.remote != nil {
		return ShellCommandResult{}, fmt.Errorf("shell commands are %w", errRemoteUnsupported)
	}
	return t.RunShellCommand(command)
}

// CancelShellCommand cancels a running `!` shell command (or all running shell commands when toolCallID == "").
func (m *SessionManager) CancelShellCommand(id, toolCallID string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	return t.CancelShellCommand(toolCallID)
}

// UpdateQueuedPrompt changes the delivery mode of a queued user prompt on a thread.
func (m *SessionManager) UpdateQueuedPrompt(id, queueID string, mode PromptDeliveryMode) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		return t.updateQueuedRemote(queueID, mode)
	}
	return t.UpdateQueuedPrompt(queueID, mode)
}

// RemoveQueuedPrompt deletes one queued user prompt from a thread and returns it.
func (m *SessionManager) RemoveQueuedPrompt(id, queueID string) (QueuedPromptItem, error) {
	t, err := m.get(id)
	if err != nil {
		return QueuedPromptItem{}, err
	}
	return t.RemoveQueuedPrompt(queueID)
}

// ClearPromptQueue drops all queued user prompts on a thread.
func (m *SessionManager) ClearPromptQueue(id string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	return t.ClearPromptQueue()
}

// ResumePromptQueue unpauses the prompt queue and immediately launches the next prompt if idle.
func (m *SessionManager) ResumePromptQueue(id string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		return t.resumeQueueRemote()
	}
	return t.ResumePromptQueue()
}

// ListThreadFiles searches workspace files rooted at the thread's cwd for @file autocomplete.
func (m *SessionManager) ListThreadFiles(id, query string) ([]FileMatch, error) {
	t, err := m.get(id)
	if err != nil {
		return nil, err
	}
	if t.remote != nil { // the same path may exist here with other files
		return []FileMatch{}, nil
	}
	return t.ListFiles(query)
}

// CancelTurn cancels a thread's running turn.
func (m *SessionManager) CancelTurn(id string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		return t.cancelRemote()
	}
	return t.CancelTurn()
}

// RespondPermission answers one of a thread's pending permission requests.
func (m *SessionManager) RespondPermission(id string, resp PermissionResponse) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		return t.respondRemote(resp)
	}
	return t.RespondPermission(resp)
}

// SetMode switches an active thread's ACP permission/operation mode.
func (m *SessionManager) SetMode(id, modeID string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		return t.configureRemote(map[string]any{"mode": modeID})
	}
	return t.SetMode(context.Background(), modeID)
}

// SetModel switches an active thread's ACP model.
func (m *SessionManager) SetModel(id, modelID string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		return t.configureRemote(map[string]any{"model": modelID})
	}
	return t.SetModel(context.Background(), modelID)
}

// SetConfigOption updates one ACP session config option (e.g. model, thought_level, mode) on an active thread.
func (m *SessionManager) SetConfigOption(id, configID, value string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	if t.remote != nil {
		return t.configureRemote(map[string]any{"configId": configID, "value": value})
	}
	return t.SetConfigOption(context.Background(), configID, value)
}

// ClearEvents empties a thread's history.
func (m *SessionManager) ClearEvents(id string) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	t.ClearEvents()
	return nil
}

// Snapshot returns a thread's status, pending permissions and compacted history.
// For archived threads kept lazy on disk, it hydrates the hot tail from the compressed archive on demand.
func (m *SessionManager) Snapshot(id string) (SessionSnapshot, error) {
	t, err := m.get(id)
	if err != nil {
		return SessionSnapshot{}, err
	}
	if t.isLazyEvents() {
		m.regMu.RLock()
		st := m.store
		m.regMu.RUnlock()
		if st != nil {
			if evs, legacyTrunc, found, rerr := st.ReadTranscriptArchive(id); rerr == nil && found {
				t.hydrateFromArchive(evs, legacyTrunc)
			}
		}
	}
	return t.Snapshot(), nil
}

// LoadThreadHistory returns one page of older archived events (seq < beforeSeq) for a thread directly from
// its full on-disk archive (.jsonl, .jsonl.gz, or legacy .json), enabling full history rendering without truncation.
func (m *SessionManager) LoadThreadHistory(id string, beforeSeq int64, limit int) (ThreadHistoryPage, error) {
	t, err := m.get(id)
	if err != nil {
		return ThreadHistoryPage{}, err
	}
	m.regMu.RLock()
	st := m.store
	m.regMu.RUnlock()
	if t.remote != nil || st == nil || st.Dir() == "" {
		return sliceHistoryPage(id, t.Snapshot().Events, beforeSeq, limit), nil
	}
	evs, _, found, rerr := st.ReadTranscriptArchive(id)
	if rerr != nil {
		return ThreadHistoryPage{}, rerr
	}
	if !found {
		return sliceHistoryPage(id, t.Snapshot().Events, beforeSeq, limit), nil
	}
	return sliceHistoryPage(id, evs, beforeSeq, limit), nil
}

// Roster returns every thread with the version of the last EventThreadsChanged.
func (m *SessionManager) Roster() ThreadRoster {
	m.rosterMu.Lock()
	defer m.rosterMu.Unlock()
	return m.rosterLocked()
}

// BeginWorkspaceRelocation reserves workspaceID against concurrent thread starts/resumes/restarts, workspace
// removal, and overlapping relocations, and verifies no non-archived thread in workspaceID is currently active.
// The returned release function must be called when relocation completes or aborts.
func (m *SessionManager) BeginWorkspaceRelocation(workspaceID string) (func(), error) {
	m.regMu.Lock()
	if m.relocating == nil {
		m.relocating = map[string]bool{}
	}
	if m.relocating[workspaceID] {
		m.regMu.Unlock()
		return nil, fmt.Errorf("%w: relocation already in progress", ErrWorkspaceInUse)
	}
	m.relocating[workspaceID] = true
	candidates := slices.Clone(m.order)
	m.regMu.Unlock()

	release := sync.OnceFunc(func() {
		m.regMu.Lock()
		delete(m.relocating, workspaceID)
		m.regMu.Unlock()
	})

	for _, t := range candidates {
		if t.remote != nil || t.workspaceID != workspaceID || t.isArchived() {
			continue
		}
		info := t.info()
		switch info.State {
		case StateStarting, StateIdle, StateRunning, StateWaitingPermission:
			release()
			return nil, fmt.Errorf("%w: thread %s is %s; stop active threads before relocating", ErrWorkspaceInUse, info.ThreadID, info.State)
		}
		if m.bg.active(t.id) { // an idle-reaped thread's commands still use the directory
			release()
			return nil, fmt.Errorf("%w: thread %s has a running background command; stop or archive the thread before relocating", ErrWorkspaceInUse, t.id)
		}
	}
	return release, nil
}

// CheckWorkspaceRelocatable returns an error if any non-archived thread in workspaceID has an active ACP process.
func (m *SessionManager) CheckWorkspaceRelocatable(workspaceID string) error {
	m.regMu.RLock()
	if m.relocating[workspaceID] {
		m.regMu.RUnlock()
		return fmt.Errorf("%w: relocation already in progress", ErrWorkspaceInUse)
	}
	candidates := slices.Clone(m.order)
	m.regMu.RUnlock()
	for _, t := range candidates {
		if t.remote != nil || t.workspaceID != workspaceID || t.isArchived() {
			continue
		}
		info := t.info()
		switch info.State {
		case StateStarting, StateIdle, StateRunning, StateWaitingPermission:
			return fmt.Errorf("%w: thread %s is %s; stop active threads before relocating", ErrWorkspaceInUse, info.ThreadID, info.State)
		}
		if m.bg.active(t.id) {
			return fmt.Errorf("%w: thread %s has a running background command; stop or archive the thread before relocating", ErrWorkspaceInUse, t.id)
		}
	}
	return nil
}

// MigrateWorkspaceRoot rewrites cwd, dir, and workerRepoPath prefixes from oldRoot to newRoot for stopped/archived
// threads in workspaceID, marks threads dirty for immediate persistence, and emits a roster change when any changed.
func (m *SessionManager) MigrateWorkspaceRoot(workspaceID, oldRoot, newRoot string) int {
	oldClean := filepath.Clean(strings.TrimSpace(oldRoot))
	newClean := filepath.Clean(strings.TrimSpace(newRoot))
	if oldClean == "" || newClean == "" || oldClean == newClean {
		return 0
	}
	rewrite := func(p string) (string, bool) {
		if strings.TrimSpace(p) == "" {
			return p, false
		}
		clean := filepath.Clean(p)
		rel, err := filepath.Rel(oldClean, clean)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return p, false
		}
		if rel == "." {
			return newClean, true
		}
		return filepath.Join(newClean, rel), true
	}

	m.regMu.RLock()
	candidates := slices.Clone(m.order)
	st := m.store
	m.regMu.RUnlock()

	updated := 0
	for _, t := range candidates {
		if t.remote != nil || t.workspaceID != workspaceID {
			continue
		}
		t.mu.Lock()
		changed := false
		if next, ok := rewrite(t.cwd); ok && next != t.cwd {
			t.cwd = next
			changed = true
		}
		if next, ok := rewrite(t.dir); ok && next != t.dir {
			t.dir = next
			changed = true
		}
		if next, ok := rewrite(t.workerRepoPath); ok && next != t.workerRepoPath {
			t.workerRepoPath = next
			changed = true
		}
		t.mu.Unlock()
		if changed {
			updated++
		}
	}
	if updated > 0 {
		if st != nil {
			st.MarkThreadsDirty()
			st.FlushSoon()
		}
		m.emitRoster()
	}
	return updated
}

// RemoveWorkspace unregisters a workspace that no active (non-archived) thread in the roster belongs to. Holding regMu
// makes the check and the removal atomic with CreateThread.
func (m *SessionManager) RemoveWorkspace(id string) error {
	m.regMu.Lock()
	var err error
	if m.relocating[id] {
		err = fmt.Errorf("%w: workspace is being relocated", ErrWorkspaceInUse)
	} else if slices.ContainsFunc(m.order, func(t *thread) bool { return t.workspaceID == id && !t.isArchived() }) {
		err = fmt.Errorf("%w: archive or close its threads first", ErrWorkspaceInUse)
	} else {
		err = m.workspaces.remove(id)
	}
	m.regMu.Unlock()
	if err == nil {
		m.workspaces.emit()
	}
	return err
}

// StartIdleReaper starts a background goroutine that periodically prunes expired archived threads and, when
// idleTimeout > 0, stops idle ACP subprocesses whose last activity is older than idleTimeout. Passing both
// idleTimeout <= 0 and checkInterval <= 0 is a no-op. Shutdown stops the goroutine cleanly.
func (m *SessionManager) StartIdleReaper(idleTimeout, checkInterval time.Duration) {
	if idleTimeout <= 0 && checkInterval <= 0 {
		return
	}
	if checkInterval <= 0 {
		checkInterval = min(idleTimeout/2, time.Minute)
		if checkInterval <= 0 {
			checkInterval = time.Second
		}
	}
	m.regMu.Lock()
	if m.closed || m.reaperCancel != nil {
		m.regMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.reaperCancel = cancel
	m.reaperDone = done
	m.regMu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()
		lastPrune := m.now().UTC()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if idleTimeout > 0 {
					m.ReapIdle(idleTimeout)
				}
				if now := m.now().UTC(); now.Sub(lastPrune) >= archivePruneInterval {
					lastPrune = now
					m.PruneExpiredArchivedThreads()
				}
			}
		}
	}()
}

// PruneExpiredArchivedThreads permanently removes archived threads whose archive/activity timestamp is older
// than archiveRetentionDuration (6 months = 180 days), along with their compressed transcript archives while
// preserving any persisted projectless session directories on disk. Active (non-archived) threads are never pruned.
func (m *SessionManager) PruneExpiredArchivedThreads() int {
	cutoff := m.now().UTC().Add(-archiveRetentionDuration)
	var expired []*thread
	m.regMu.Lock()
	if m.closed {
		m.regMu.Unlock()
		return 0
	}
	for _, t := range m.order {
		if !t.isArchived() {
			continue
		}
		if ref := t.archiveRefTime(); !ref.IsZero() && ref.Before(cutoff) {
			expired = append(expired, t)
		}
	}
	for _, t := range expired {
		m.removeLocked(t)
	}
	st := m.store
	m.regMu.Unlock()

	if len(expired) == 0 {
		return 0
	}
	for _, t := range expired {
		m.bg.endThreads(true, t.id)
		t.close()
		if st != nil {
			st.MarkThreadClosed(t.id)
		}
	}
	if st != nil {
		st.MarkThreadsDirty()
		st.FlushSoon()
	}
	m.emitRoster()
	return len(expired)
}

// ReapIdle stops every idle thread whose last activity is at or before now - idleTimeout, preserving its transcript
// and lastSessionID so it can resume cleanly. Returns the number of reaped threads.
func (m *SessionManager) ReapIdle(idleTimeout time.Duration) int {
	if idleTimeout <= 0 {
		return 0
	}
	cutoff := m.now().UTC().Add(-idleTimeout)
	m.regMu.RLock()
	if m.closed {
		m.regMu.RUnlock()
		return 0
	}
	candidates := slices.Clone(m.order)
	m.regMu.RUnlock()

	reaped := 0
	for _, t := range candidates {
		if t.isIdleSince(cutoff) {
			t.StopIdle()
			reaped++
		}
	}
	return reaped
}

// Shutdown refuses new starts, revokes all MCP tokens and closes the localhost MCP broker (unblocking any in-flight
// tools/call immediately), kills background commands, stops every thread in parallel and waits for start goroutines, so
// no agent process, command or listener outlives it. Safe to call multiple times.
func (m *SessionManager) Shutdown() {
	m.regMu.Lock()
	alreadyClosed := m.closed
	m.closed = true
	broker := m.broker
	st := m.store
	reaperCancel := m.reaperCancel
	reaperDone := m.reaperDone
	m.reaperCancel = nil
	threads := slices.Clone(m.order)
	m.regMu.Unlock()

	if p, _ := m.parityService(); p != nil {
		p.stopSecrets()
	}
	m.bg.shutdown()
	if reaperCancel != nil {
		reaperCancel()
	}
	if reaperDone != nil {
		<-reaperDone
	}
	if broker != nil {
		_ = broker.Close()
	}
	if alreadyClosed {
		m.starts.Wait()
		if st != nil {
			_ = st.Flush()
		}
		return
	}
	var wg sync.WaitGroup
	for _, t := range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if t.remote != nil {
				t.closeRemote()
				m.releaseRemote(t)
				return
			}
			t.close()
		}()
	}
	wg.Wait()
	m.starts.Wait()
	if st != nil {
		_ = st.Flush()
	}
}

func (m *SessionManager) newThread(id, workspaceID, title string) *thread {
	t := newThread(m.emitter, "")
	now := m.now().UTC()
	t.id, t.workspaceID, t.title = id, workspaceID, title
	t.createdAt = now.Format(time.RFC3339)
	t.lastActiveAt = now
	t.archiveEnabled = m.archiveEnabled.Load()
	t.lookup = func(harnessID string) (acp.AgentConfig, error) {
		var (
			cfg acp.AgentConfig
			err error
		)
		if t.workspaceID == "" {
			cfg, err = m.resolveAgent(harnessID, t.getAccountID())
		} else {
			cfg, err = m.resolveAgentForWorkspace(t.workspaceID, harnessID, t.getAccountID())
		}
		if err != nil {
			return cfg, err
		}
		reqModel, reqEffort := t.getModelAndEffort()
		cfg, _, _ = ApplyModelAndEffort(cfg, reqModel, reqEffort)
		// Only inject host vault shell env directly for local non-sandboxed workspaces.
		// Non-local and local sandboxed workspaces receive vaultShellEnv via envexec.PrepareACPLaunch
		// so guest forwarding and sandbox.BuildScrubbedEnv handle env scrubbing cleanly.
		if !m.workspaceNeedsEnvLaunch(t.workspaceID) && m.shouldInjectHostVaultEnv(t.workspaceID) {
			if vaultEnv := m.vaultShellEnv(t.workspaceID); len(vaultEnv) > 0 {
				cfg.Env = append(slices.Clone(cfg.Env), vaultEnv...)
			}
		}
		return cfg, nil
	}
	if workspaceID != "" {
		t.prepareLaunch = func(ctx context.Context, agent acp.AgentConfig, hostCwd string) (envexec.LaunchSpec, error) {
			t.mu.Lock()
			isScratch := t.scratch
			t.mu.Unlock()
			envMgr := m.envManager()
			if isScratch || envMgr == nil || m.workspaces == nil {
				return envexec.LaunchSpec{
					AgentConfig:  agent,
					HostDir:      hostCwd,
					EnvTarget:    config.EnvLocal,
					MCPForwarded: true,
				}, nil
			}
			spec, err := resolveWorkspaceEnvSpec(m.workspaces, workspaceID)
			if err != nil {
				return envexec.LaunchSpec{}, err
			}
			target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
			isLocal := target == "" || target == config.EnvLocal
			if isLocal && !workspaceSandboxActive(spec.Config) {
				return envexec.LaunchSpec{
					AgentConfig:  agent,
					HostDir:      hostCwd,
					EnvTarget:    config.EnvLocal,
					MCPForwarded: true,
				}, nil
			}
			if !isLocal && spec.Config.AutoStart {
				st := envMgr.Status(ctx, spec)
				if st.State == envexec.StateStopped {
					if _, startErr := envMgr.Start(ctx, spec); startErr != nil {
						return envexec.LaunchSpec{}, fmt.Errorf("auto-start %s environment: %w", target, startErr)
					}
				}
			}
			mcpPorts := m.collectHostMCPPorts()
			vaultEnv := m.vaultShellEnv(workspaceID)
			return envMgr.PrepareACPLaunch(ctx, spec, agent, hostCwd, mcpPorts, vaultEnv)
		}
		t.remoteBranch = func(ctx context.Context, guestCwd string) string {
			envMgr := m.envManager()
			if envMgr == nil || m.workspaces == nil {
				return ""
			}
			spec, err := resolveWorkspaceEnvSpec(m.workspaces, workspaceID)
			if err != nil {
				return ""
			}
			return envMgr.GitBranch(ctx, spec, guestCwd)
		}
		t.remoteFiles = func(ctx context.Context, guestCwd, query string, limit int) ([]FileMatch, bool, error) {
			envMgr := m.envManager()
			if envMgr == nil || m.workspaces == nil {
				return nil, false, nil
			}
			spec, err := resolveWorkspaceEnvSpec(m.workspaces, workspaceID)
			if err != nil {
				return nil, false, nil
			}
			target := strings.ToLower(strings.TrimSpace(spec.Config.Target))
			if target == "" || target == config.EnvLocal {
				return nil, false, nil
			}
			// Prefer fast host search only when guestCwd is backed by a shared host filesystem
			// (WSL or an explicit mount) and maps to an existing host directory; otherwise query guest directly.
			if guestCwd != "" && isGuestDirHostBacked(spec, guestCwd) {
				if hostMapped, ok := envMgr.MapGuestToHost(spec, guestCwd); ok && hostMapped != "" {
					if fi, statErr := os.Stat(hostMapped); statErr == nil && fi.IsDir() {
						matches, lErr := listWorkspaceFiles(hostMapped, query, limit)
						return matches, true, lErr
					}
				}
			}
			paths, listErr := envMgr.ListFiles(ctx, spec, guestCwd, query, limit)
			if listErr != nil {
				return nil, true, listErr
			}
			return fileMatchesFromRemotePaths(paths, query, limit), true, nil
		}
		t.remoteReadFile = func(ctx context.Context, guestCwd, cleanRel string, maxBytes int64) (string, []byte, bool, error) {
			envMgr := m.envManager()
			if envMgr == nil || m.workspaces == nil {
				return "", nil, false, errors.New("environment manager unavailable")
			}
			spec, err := resolveWorkspaceEnvSpec(m.workspaces, workspaceID)
			if err != nil {
				return "", nil, false, err
			}
			baseDir := path.Clean(strings.TrimSpace(guestCwd))
			if !strings.HasPrefix(baseDir, "/") {
				return "", nil, false, fmt.Errorf("invalid guest cwd %q", guestCwd)
			}
			guestAbs := path.Clean(path.Join(baseDir, cleanRel))
			prefix := strings.TrimRight(baseDir, "/") + "/"
			if !strings.HasPrefix(guestAbs, prefix) {
				return "", nil, false, fmt.Errorf("file %q escapes guest workspace", cleanRel)
			}
			rf, readErr := envMgr.ReadFile(ctx, spec, guestAbs, maxBytes)
			if readErr != nil {
				return "", nil, false, readErr
			}
			return rf.Path, rf.Data, rf.Truncated, nil
		}
	}
	t.branch, t.now = m.branch, m.now
	t.backoff, t.after = m.backoff, m.after
	t.maxCrashRetries, t.crashWindow = m.maxCrashRetries, m.crashWindow
	t.onState = m.emitRoster
	t.onTitle = func(newTitle string) {
		m.regMu.RLock()
		obs := m.observer
		st := m.store
		m.regMu.RUnlock()
		if st != nil {
			st.MarkThreadsDirty()
		}
		m.emitRoster()
		if obs != nil {
			obs.ThreadRenamed(id, newTitle)
		}
	}
	t.onPersist = func(transcriptChanged bool) {
		m.regMu.RLock()
		st := m.store
		m.regMu.RUnlock()
		if st == nil {
			return
		}
		if transcriptChanged {
			st.MarkThreadTranscriptDirty(id)
		} else {
			st.MarkThreadsDirty()
		}
	}
	t.brokerMCP = func(gen uint64, issue bool) (*acp.McpServer, error) {
		return m.changeMCPToken(t.id, t, gen, issue)
	}
	t.vaultMCP = m.issueVaultMCPServer
	t.browserMCP = m.issueBrowserMCPServer
	t.apexMCP = m.issueApexMCPServer
	t.globalMCP = m.globalMCPServers
	t.revokeVaultMCP = m.revokeVaultMCPToken
	t.revokeBrowserMCP = m.revokeBrowserMCPToken
	t.onTurnDone = m.onThreadTurnDone
	t.onUsage = func(harness, accountID, model string, inputTok, outputTok int64, costUSD float64) {
		if u := m.usageService(); u != nil {
			u.RecordUsage(harness, accountID, model, inputTok, outputTok, costUSD)
		}
	}
	t.onRateLimit = func(harness, accountID, model string, retryAfter time.Duration, reason string) {
		if u := m.usageService(); u != nil {
			u.RecordRateLimit(harness, accountID, model, retryAfter, reason)
		}
	}
	t.onLimits = func(harness, accountID string, limits []acp.AccountLimit) {
		if u := m.usageService(); u != nil {
			u.RecordAccountLimits(harness, accountID, limits)
		}
	}
	t.commsPreamble = m.commsInstructions
	t.autoApprovePermissions = m.autoApprovePermissions
	return t
}

func (m *SessionManager) notifyThreadCreated(id string) {
	m.regMu.RLock()
	st := m.store
	m.regMu.RUnlock()
	if st != nil {
		st.MarkThreadCreated(id)
	}
}

func (m *SessionManager) notifyThreadClosed(id string) {
	m.revokeMCPToken(id)
	m.regMu.RLock()
	st := m.store
	m.regMu.RUnlock()
	if st != nil {
		st.MarkThreadClosed(id)
	}
}

func (m *SessionManager) persistedThreads() threadsFile {
	m.regMu.RLock()
	nextID := m.nextID
	threads := slices.Clone(m.order)
	m.regMu.RUnlock()
	out := threadsFile{
		Version: stateFileVersion,
		NextID:  nextID,
		Threads: make([]persistedThread, 0, len(threads)),
	}
	for _, t := range threads {
		if t.remote == nil {
			out.Threads = append(out.Threads, t.persistedMeta())
		}
	}
	return out
}

func (m *SessionManager) persistedTranscript(id string) (transcriptFile, bool) {
	t, err := m.get(id)
	if err != nil || t.remote != nil {
		return transcriptFile{}, false
	}
	return t.persistedTranscript(), true
}

func (m *SessionManager) takeArchiveDelta(id string) (archiveDelta, bool) {
	t, err := m.get(id)
	if err != nil || t.remote != nil {
		return archiveDelta{}, false
	}
	return t.takeArchiveDelta(), true
}

func (m *SessionManager) get(id string) (*thread, error) {
	m.regMu.RLock()
	defer m.regMu.RUnlock()
	if t := m.threads[id]; t != nil {
		return t, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrUnknownThread, id)
}

// drop removes a thread whose start failed validation and closes it.
func (m *SessionManager) drop(t *thread) {
	m.regMu.Lock()
	m.removeLocked(t)
	obs := m.observer
	m.regMu.Unlock()
	if obs != nil {
		obs.ThreadClosed(t.id)
	}
	m.bg.endThreads(true, t.id)
	t.close()
	m.removeEmptyProjectlessDirForThread(t)
	m.notifyThreadClosed(t.id)
	m.emitRoster()
}

func (m *SessionManager) activeThreadCountLocked() int {
	n := 0
	for _, t := range m.order {
		if !t.isArchived() {
			n++
		}
	}
	return n
}

func (m *SessionManager) removeEmptyProjectlessDirForThread(t *thread) {
	t.mu.Lock()
	isProjectless := t.scratch
	cwd := t.cwd
	t.mu.Unlock()
	if t.remote != nil || !isProjectless || cwd == "" { // a hosted thread's cwd is a path on another machine
		return
	}
	// Only remove an empty directory on failed start; never delete user files.
	_ = os.Remove(cwd)
}

func (m *SessionManager) removeLocked(t *thread) {
	if m.threads[t.id] != t {
		return
	}
	delete(m.threads, t.id)
	m.order = slices.DeleteFunc(m.order, func(x *thread) bool { return x == t })
}

// emitRoster sends the roster under a new version.
func (m *SessionManager) emitRoster() {
	m.rosterMu.Lock()
	defer m.rosterMu.Unlock()
	m.rosterVersion++
	m.emitter.Emit(EventThreadsChanged, m.rosterLocked())
}

func (m *SessionManager) rosterLocked() ThreadRoster {
	m.regMu.RLock()
	threads := slices.Clone(m.order)
	m.regMu.RUnlock()
	infos := make([]ThreadInfo, 0, len(threads))
	for _, t := range threads {
		infos = append(infos, t.info())
	}
	return ThreadRoster{Version: m.rosterVersion, Threads: infos}
}
