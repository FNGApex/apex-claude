// Package swarmd implements the persistent, TUI-agnostic helper daemon
// (apex-swarmd) that hosts cross-ACP swarms, enforces server-side MCP RBAC,
// manages git worktrees under Hardware Watchdog admission control, and routes
// models across providers using live quota headroom.
package swarmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"apex/app/internal/acp"
	"apex/internal/quota"
	"apex/internal/swarm"
)

const (
	maxMemberLogEntries = 100
	tokenEntropyBytes   = 32               // 256-bit random bearer token
	defaultTurnIdle     = 15 * time.Minute // a turn without any log or usage event for this long is cancelled
	defaultCancelGrace  = 20 * time.Second // for a cancelled turn to end; longer than the Claude bridge needs to abort
	defaultCooldownDur  = 60 * time.Second
)

// MemberLogEntry is one ring-buffered activity entry for a swarm member.
// Field names match AgySwarmLogEntry / SwarmPane display expectations.
type MemberLogEntry struct {
	Seq      int    `json:"seq"`
	Kind     string `json:"kind"`
	Time     string `json:"time"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
	ToolName string `json:"toolName,omitempty"`
	Status   string `json:"status,omitempty"`
}

// MemberIdentity is the authenticated identity bound to a per-member MCP Bearer token.
type MemberIdentity struct {
	SwarmID    string
	MemberName string
	Role       string
}

// MemberSpec describes everything needed to start a MemberSession.
type MemberSpec struct {
	SwarmID      string
	Name         string
	Role         string
	Brief        string
	Harness      string
	AccountID    string
	Model        string
	Effort       string
	Tier         string
	RepoPath     string
	FeatureID    string
	Branch       string
	WorktreePath string
	MCPURL       string
	MCPToken     string
	Cwd          string
}

// SessionCallbacks receives asynchronous events from a running MemberSession.
type SessionCallbacks struct {
	OnLog       func(MemberLogEntry)
	OnUsage     func(inputTok, outputTok int64, costUSD float64)
	OnRateLimit func(retryAfter time.Duration, reason string)
	OnExit      func(err error)
}

// MemberSession is the pluggable ACP session interface managed by Runner.
// Production uses acpSession (real ACP child subprocesses via apex/app/internal/acp);
// tests inject a deterministic in-process fake.
type MemberSession interface {
	Prompt(ctx context.Context, text string) (stopReason string, err error)
	Cancel() error
	Close()
}

// SessionFactory creates MemberSession instances for swarm members and diagnostic subagents.
type SessionFactory interface {
	Start(ctx context.Context, spec MemberSpec, cb SessionCallbacks) (MemberSession, error)
}

// ACPSessionFactory spawns real ACP subprocesses using apex/app/internal/acp.
// When ResolveLaunch is provided (e.g., from shell.HarnessManager), managed harness
// binaries and active account profiles are resolved before falling back to acp.Lookup.
type ACPSessionFactory struct {
	ResolveLaunch func(harnessID, accountID string) (acp.AgentConfig, error)
}

// NewACPSessionFactory returns the default production SessionFactory.
func NewACPSessionFactory() SessionFactory {
	return ACPSessionFactory{}
}

// Start resolves the harness CLI, launches the ACP child, performs initialize +
// session/new with the member's role-bound MCP Bearer token, and configures
// optional model/effort overrides.
func (f ACPSessionFactory) Start(ctx context.Context, spec MemberSpec, cb SessionCallbacks) (MemberSession, error) {
	cfg, err := resolveLaunchConfig(f.ResolveLaunch, spec.Harness, spec.AccountID)
	if err != nil {
		return nil, err
	}
	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" {
		cwd = strings.TrimSpace(spec.RepoPath)
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	h := &acpEventHandler{cb: cb}
	client, err := acp.Start(cfg, cwd, h)
	if err != nil {
		return nil, err
	}

	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if _, err := client.Initialize(initCtx, acp.Implementation{
		Name:    "apex-swarmd",
		Title:   "ApexCode Swarm Daemon",
		Version: defaultVersion,
	}); err != nil {
		client.Close()
		return nil, err
	}

	var mcpServers []acp.McpServer
	if spec.MCPURL != "" && spec.MCPToken != "" {
		mcpServers = append(mcpServers, acp.McpServer{
			Type: "http",
			Name: "apex-swarmd",
			URL:  spec.MCPURL,
			Headers: []acp.HTTPHeader{
				{Name: "Authorization", Value: "Bearer " + spec.MCPToken},
			},
		})
	}

	newResp, err := client.NewSession(initCtx, cwd, mcpServers...)
	if err != nil {
		client.Close()
		return nil, err
	}

	applySwarmSessionConfig(initCtx, client, &newResp, spec.Model, spec.Effort)

	sess := &acpSession{
		client:    client,
		sessionID: newResp.SessionID,
		cb:        cb,
	}
	go func() {
		<-client.Done()
		if cb.OnExit != nil {
			cb.OnExit(client.ExitErr())
		}
	}()
	return sess, nil
}

// resolveLaunchConfig finds the command for a member or host session: resolve first when set, then acp.Lookup.
func resolveLaunchConfig(resolve func(harnessID, accountID string) (acp.AgentConfig, error), harness, accountID string) (acp.AgentConfig, error) {
	var err error
	if resolve != nil {
		account := strings.TrimSpace(accountID)
		if strings.EqualFold(account, quota.DefaultAccountID) {
			account = ""
		}
		var cfg acp.AgentConfig
		if cfg, err = resolve(harness, account); err == nil {
			return cfg, nil
		}
	}
	cfg, lookupErr := acp.Lookup(harness)
	if lookupErr != nil {
		if err != nil {
			return acp.AgentConfig{}, fmt.Errorf("resolve harness %q: %w (fallback lookup: %v)", harness, err, lookupErr)
		}
		return acp.AgentConfig{}, fmt.Errorf("lookup harness %q: %w", harness, lookupErr)
	}
	return cfg, nil
}

type acpSession struct {
	client    *acp.Client
	sessionID string
	cb        SessionCallbacks
}

func (s *acpSession) Prompt(ctx context.Context, text string) (string, error) {
	reason, err := s.client.Prompt(ctx, s.sessionID, []acp.ContentBlock{acp.TextBlock(text)})
	if err != nil && isRateLimitError(err) && s.cb.OnRateLimit != nil {
		s.cb.OnRateLimit(defaultCooldownDur, err.Error())
	}
	return string(reason), err
}

func (s *acpSession) Cancel() error {
	return s.client.Cancel(s.sessionID)
}

func (s *acpSession) Close() {
	s.client.Close()
}

type acpEventHandler struct {
	cb         SessionCallbacks
	mu         sync.Mutex
	lastUsed   int64
	lastCost   float64
	textBuf    strings.Builder
	thoughtBuf strings.Builder
}

func (h *acpEventHandler) SessionUpdate(n acp.SessionNotification) {
	u := n.Update
	switch u.Kind {
	case acp.UpdateAgentMessageChunk:
		if u.Chunk != nil {
			t := u.Chunk.Display()
			if t != "" {
				h.mu.Lock()
				h.textBuf.WriteString(t)
				bufLen := h.textBuf.Len()
				h.mu.Unlock()
				if h.cb.OnLog != nil && bufLen > 0 {
					h.cb.OnLog(MemberLogEntry{
						Kind:    "message",
						Summary: truncateLog(t, 120),
						Detail:  t,
					})
				}
			}
		}
	case acp.UpdateAgentThoughtChunk:
		if u.Chunk != nil {
			t := u.Chunk.Display()
			if t != "" {
				h.mu.Lock()
				h.thoughtBuf.WriteString(t)
				h.mu.Unlock()
				if h.cb.OnLog != nil {
					h.cb.OnLog(MemberLogEntry{
						Kind:    "thought",
						Summary: truncateLog(t, 120),
						Detail:  t,
					})
				}
			}
		}
	case acp.UpdateToolCall, acp.UpdateToolCallUpdate:
		if u.ToolCall != nil && h.cb.OnLog != nil {
			title := ""
			if u.ToolCall.Title != nil {
				title = *u.ToolCall.Title
			}
			status := ""
			if u.ToolCall.Status != nil {
				status = *u.ToolCall.Status
			}
			kind := ""
			if u.ToolCall.Kind != nil {
				kind = *u.ToolCall.Kind
			}
			summary := title
			if summary == "" {
				summary = kind
			}
			if summary == "" {
				summary = u.ToolCall.ToolCallID
			}
			h.cb.OnLog(MemberLogEntry{
				Kind:     "tool_call",
				Summary:  truncateLog(summary, 120),
				Detail:   string(u.ToolCall.RawInput),
				ToolName: title,
				Status:   status,
			})
		}
	case acp.UpdateUsage:
		if u.Usage != nil && h.cb.OnUsage != nil {
			h.mu.Lock()
			var deltaTok int64
			if u.Usage.Used > h.lastUsed {
				deltaTok = u.Usage.Used - h.lastUsed
				h.lastUsed = u.Usage.Used
			}
			var deltaCost float64
			if u.Usage.Cost != nil && u.Usage.Cost.Amount > h.lastCost {
				deltaCost = u.Usage.Cost.Amount - h.lastCost
				h.lastCost = u.Usage.Cost.Amount
			}
			h.mu.Unlock()
			if deltaTok > 0 || deltaCost > 0 {
				h.cb.OnUsage(deltaTok, 0, deltaCost)
			}
		}
	}
}

func (h *acpEventHandler) RequestPermission(_ context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	// Headless swarm workers operate inside isolated worktrees with strict server-side MCP RBAC.
	for _, want := range []string{acp.OptionAllowOnce, acp.OptionAllowAlways} {
		for _, opt := range req.Options {
			if opt.Kind == want {
				return acp.Selected(opt.OptionID), nil
			}
		}
	}
	if len(req.Options) > 0 {
		return acp.Selected(req.Options[0].OptionID), nil
	}
	return acp.Cancelled(), nil
}

// SpawnMemberOpts configures Runner.SpawnMember.
type SpawnMemberOpts struct {
	SwarmID          string
	Name             string
	Role             string
	Brief            string
	Harness          string
	AccountID        string
	Model            string
	Effort           string
	Tier             string
	PreferredHarness string
	RepoPath         string
	FeatureID        string
	Branch           string
	Worktree         *bool // nil = default by role (true for worker/feature-orch when in git repo)
	Lazy             bool  // register member in store & wait without launching ACP subprocess until first wake
}

type tokenRecord struct {
	hash     [32]byte
	identity MemberIdentity
}

type memberRuntime struct {
	key             string
	swarmID         string
	name            string
	role            string
	repoPath        string
	worktreePath    string
	managedWorktree bool
	token           string
	tokenHash       [32]byte

	startMu sync.Mutex
	mu      sync.Mutex
	spec    MemberSpec
	session MemberSession
	started bool
	primed  bool
	stopped bool
	// discarded: the session crashed or ignored a cancel, so it gets no more turns.
	discarded  bool
	busy       bool
	pending    []wakePrompt // accepted, not yet sent
	inflight   []wakePrompt // sent in the running turn; kept when the session ends before the turn does
	lastActive time.Time
	// prev is the runtime this one replaces. Its session must be closed before this one starts.
	prev     *memberRuntime
	logSeq   int
	logs     []MemberLogEntry
	cancelFn context.CancelFunc
	wakeCh   chan struct{}
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

// wakePrompt is one accepted wake. It follows the member to a replacement session until a turn completes it.
type wakePrompt struct {
	text    string
	crashes int // sessions lost while holding it
}

// maxPromptCrashes stops a prompt that kills its session from doing so on every later wake.
const maxPromptCrashes = 2

func isFreshPrompt(p wakePrompt) bool { return p.crashes == 0 }

func joinPrompts(prompts []wakePrompt) string {
	texts := make([]string, len(prompts))
	for i, p := range prompts {
		texts[i] = p.text
	}
	return strings.Join(texts, "\n\n---\n\n")
}

func newMemberRuntime(spec MemberSpec, managedWorktree bool) *memberRuntime {
	tok := generateToken()
	return &memberRuntime{
		key:             memberKey(spec.SwarmID, spec.Name),
		swarmID:         spec.SwarmID,
		name:            spec.Name,
		role:            spec.Role,
		repoPath:        spec.RepoPath,
		worktreePath:    spec.WorktreePath,
		managedWorktree: managedWorktree,
		token:           tok,
		tokenHash:       sha256.Sum256([]byte(tok)),
		spec:            spec,
		wakeCh:          make(chan struct{}, 1),
		stopCh:          make(chan struct{}),
		doneCh:          make(chan struct{}),
	}
}

func (mr *memberRuntime) appendLog(entry MemberLogEntry) {
	mr.mu.Lock()
	if mr.stopped {
		mr.mu.Unlock()
		return
	}
	mr.logSeq++
	entry.Seq = mr.logSeq
	if entry.Time == "" {
		entry.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	mr.logs = append(mr.logs, entry)
	if len(mr.logs) > maxMemberLogEntries {
		mr.logs = append([]MemberLogEntry(nil), mr.logs[len(mr.logs)-maxMemberLogEntries:]...)
	}
	mr.mu.Unlock()
}

func (mr *memberRuntime) getLogs(limit int) []MemberLogEntry {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if len(mr.logs) == 0 {
		return []MemberLogEntry{}
	}
	if limit <= 0 || limit >= len(mr.logs) {
		out := make([]MemberLogEntry, len(mr.logs))
		copy(out, mr.logs)
		return out
	}
	out := make([]MemberLogEntry, limit)
	copy(out, mr.logs[len(mr.logs)-limit:])
	return out
}

// enqueueWake queues prompt for the delivery loop. It reports false once the runtime has stopped.
func (mr *memberRuntime) enqueueWake(prompt string) bool {
	mr.mu.Lock()
	if mr.stopped {
		mr.mu.Unlock()
		return false
	}
	if strings.TrimSpace(prompt) != "" {
		mr.pending = append(mr.pending, wakePrompt{text: prompt})
	}
	mr.mu.Unlock()
	select {
	case mr.wakeCh <- struct{}{}:
	default:
	}
	return true
}

// takeUndelivered moves the prompts a stopped runtime never completed to its replacement.
func (mr *memberRuntime) takeUndelivered() []wakePrompt {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	var out []wakePrompt
	for _, p := range slices.Concat(mr.inflight, mr.pending) {
		if mr.discarded {
			p.crashes++
		}
		if p.crashes < maxPromptCrashes {
			out = append(out, p)
		}
	}
	mr.inflight, mr.pending = nil, nil
	return out
}

func (mr *memberRuntime) markActive() {
	mr.mu.Lock()
	mr.lastActive = time.Now()
	mr.mu.Unlock()
}

func (mr *memberRuntime) idleFor() time.Duration {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	return time.Since(mr.lastActive)
}

// Runner manages active member runtimes, MCP bearer tokens, git worktrees,
// quota-aware tier routing, and zero-token wake delivery.
type Runner struct {
	store          *swarm.Store
	quota          *quota.Store
	watchdog       *swarm.Watchdog
	factory        SessionFactory
	mcpURLFn       func() string
	onSwarmChanged func(swarmID string)
	onQuotaChanged func()

	// Turn limits; tests shorten them before the first member starts.
	turnIdle    time.Duration
	cancelGrace time.Duration

	mu      sync.RWMutex
	members map[string]*memberRuntime
	tokens  map[string]tokenRecord // keyed by memberKey
}

// NewRunner constructs a Runner bound to store, quota, watchdog, and SessionFactory.
func NewRunner(
	st *swarm.Store,
	qs *quota.Store,
	wd *swarm.Watchdog,
	factory SessionFactory,
	mcpURLFn func() string,
	onSwarmChanged func(swarmID string),
) *Runner {
	if factory == nil {
		factory = NewACPSessionFactory()
	}
	return &Runner{
		store:          st,
		quota:          qs,
		watchdog:       wd,
		factory:        factory,
		mcpURLFn:       mcpURLFn,
		onSwarmChanged: onSwarmChanged,
		turnIdle:       defaultTurnIdle,
		cancelGrace:    defaultCancelGrace,
		members:        make(map[string]*memberRuntime),
		tokens:         make(map[string]tokenRecord),
	}
}

func memberKey(swarmID, name string) string {
	return swarmID + "\x00" + name
}

// IssueHITLToken binds a host session to one swarm without creating a member.
// Each session has its own key, so a late revoke cannot invalidate its successor.
func (r *Runner) IssueHITLToken(swarmID string) (token string, revoke func()) {
	token = generateToken()
	hash := sha256.Sum256([]byte(token))
	key := memberKey(swarmID, "\x00hitl:"+hex.EncodeToString(hash[:]))
	r.mu.Lock()
	r.tokens[key] = tokenRecord{
		hash:     hash,
		identity: MemberIdentity{SwarmID: swarmID, MemberName: swarm.RoleHITL, Role: swarm.RoleHITL},
	}
	r.mu.Unlock()
	return token, func() {
		r.mu.Lock()
		delete(r.tokens, key)
		r.mu.Unlock()
	}
}

// LookupToken validates a Bearer Authorization header in constant time against active member tokens.
func (r *Runner) LookupToken(authHeader string) (MemberIdentity, bool) {
	raw, ok := parseBearerToken(authHeader)
	if !ok || raw == "" {
		return MemberIdentity{}, false
	}
	got := sha256.Sum256([]byte(raw))

	r.mu.RLock()
	defer r.mu.RUnlock()
	var matched MemberIdentity
	found := false
	for _, rec := range r.tokens {
		if subtle.ConstantTimeCompare(got[:], rec.hash[:]) == 1 {
			matched = rec.identity
			found = true
		}
	}
	return matched, found
}

// MemberToken returns the active MCP bearer token for (swarmID, name), if registered.
func (r *Runner) MemberToken(swarmID, name string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	key := memberKey(swarmID, name)
	mr, ok := r.members[key]
	if _, active := r.tokens[key]; !ok || !active {
		return "", false
	}
	return mr.token, true
}

// GetMemberLog returns the ring-buffered activity log for (swarmID, name).
func (r *Runner) GetMemberLog(swarmID, name string, limit int) []MemberLogEntry {
	r.mu.RLock()
	mr, ok := r.members[memberKey(swarmID, name)]
	r.mu.RUnlock()
	if !ok {
		return []MemberLogEntry{}
	}
	return mr.getLogs(limit)
}

// SnapshotSwarmLogs captures all in-memory member conversation logs for swarmID as JSONL-ready
// raw entries so ConcludeSwarmWithLogs can persist them into the swarm archive before StopSwarm.
func (r *Runner) SnapshotSwarmLogs(swarmID string) map[string][]json.RawMessage {
	prefix := swarmID + "\x00"
	r.mu.RLock()
	runtimes := make([]*memberRuntime, 0)
	for k, mr := range r.members {
		if strings.HasPrefix(k, prefix) {
			runtimes = append(runtimes, mr)
		}
	}
	r.mu.RUnlock()

	if len(runtimes) == 0 {
		return nil
	}
	out := make(map[string][]json.RawMessage, len(runtimes))
	for _, mr := range runtimes {
		entries := mr.getLogs(0)
		if len(entries) == 0 {
			continue
		}
		raws := make([]json.RawMessage, 0, len(entries))
		for _, entry := range entries {
			if b, err := json.Marshal(entry); err == nil {
				raws = append(raws, b)
			}
		}
		if len(raws) > 0 {
			out[mr.name] = raws
		}
	}
	return out
}

// ResetIdleCoreSessions closes idle/waiting long-lived core ACP sessions (swarm-orchestrator,
// merge-resolver, hardware-watchdog) for swarmID so their next wake starts a fresh context window
// after wave checkpoint archiving. Busy sessions or those with queued wakes are left untouched.
func (r *Runner) ResetIdleCoreSessions(swarmID string) int {
	prefix := swarmID + "\x00"
	var toReset []*memberRuntime

	r.mu.Lock()
	for k, mr := range r.members {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		switch mr.role {
		case swarm.RoleSwarmOrchestrator, swarm.RoleMergeResolver, swarm.RoleHardwareWatchdog:
		default:
			continue
		}
		mr.mu.Lock()
		idle := !mr.busy && len(mr.pending) == 0 && !mr.stopped
		mr.mu.Unlock()
		if !idle {
			continue
		}
		delete(r.members, k)
		delete(r.tokens, k)
		toReset = append(toReset, mr)
	}
	r.mu.Unlock()

	for _, mr := range toReset {
		r.stopRuntime(mr)
	}
	return len(toReset)
}

// IsMemberBusy reports whether (swarmID, name) is currently executing a prompt turn.
func (r *Runner) IsMemberBusy(swarmID, name string) bool {
	r.mu.RLock()
	mr, ok := r.members[memberKey(swarmID, name)]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	mr.mu.Lock()
	busy := mr.busy
	mr.mu.Unlock()
	return busy
}

// resolveRouting chooses concrete harness/account/model/effort using quota.Store.SelectForTier
// whenever tier is specified or harness+model are empty.
func (r *Runner) resolveRouting(tier, preferredHarness, harness, accountID, model, effort string) (quota.TierCandidate, error) {
	h := strings.TrimSpace(harness)
	m := strings.TrimSpace(model)
	t := strings.ToLower(strings.TrimSpace(tier))
	eff := strings.TrimSpace(effort)
	acc := strings.TrimSpace(accountID)

	if t != "" || (h == "" && m == "") {
		if t == "" {
			t = "standard"
		}
		targetH := h
		if targetH == "" {
			targetH = preferredHarness
		}
		decision, err := r.quota.SelectForTier(quota.RouteRequest{
			Tier:             t,
			Effort:           eff,
			Harness:          targetH,
			PreferredHarness: targetH,
		})
		if err != nil {
			return quota.TierCandidate{}, err
		}
		sel := decision.Selected
		if acc != "" {
			sel.AccountID = acc
		}
		if eff != "" {
			sel.Effort = eff
		}
		return sel, nil
	}

	normH := quota.NormalizeHarness(h)
	if normH == "" {
		normH = h
	}
	if acc == "" {
		acc = quota.DefaultAccountID
	}
	return quota.TierCandidate{
		Harness:     normH,
		AccountID:   acc,
		Model:       m,
		ModelFamily: quota.NormalizeModelFamily(normH, m),
		Effort:      eff,
		Available:   true,
	}, nil
}

// SpawnMember registers a member in the swarm store (applying quota routing and
// Hardware Watchdog worktree admission) and launches its ACP session unless Lazy is true.
func (r *Runner) SpawnMember(ctx context.Context, opts SpawnMemberOpts) (swarm.Member, error) {
	if !swarm.ValidRole(opts.Role) || opts.Role == swarm.RoleHITL {
		return swarm.Member{}, fmt.Errorf("invalid role %q", opts.Role)
	}
	repoPath := strings.TrimSpace(opts.RepoPath)
	if repoPath != "" {
		repoPath = filepath.Clean(repoPath)
	}

	tier := strings.ToLower(strings.TrimSpace(opts.Tier))
	if tier == "" && strings.TrimSpace(opts.Harness) == "" && strings.TrimSpace(opts.Model) == "" {
		tier = defaultTierForRole(opts.Role)
	}
	cand, err := r.resolveRouting(tier, opts.PreferredHarness, opts.Harness, opts.AccountID, opts.Model, opts.Effort)
	if err != nil {
		return swarm.Member{}, err
	}

	wtPath, branch, managed, err := r.prepareWorktree(opts, repoPath)
	if err != nil {
		return swarm.Member{}, err
	}

	state := swarm.MemberStateWaiting
	member := swarm.Member{
		Name:         strings.TrimSpace(opts.Name),
		Role:         opts.Role,
		Availability: swarm.RoleAvailability(opts.Role),
		Harness:      cand.Harness,
		AccountID:    cand.AccountID,
		Model:        cand.Model,
		Effort:       cand.Effort,
		Tier:         tier,
		RepoPath:     repoPath,
		FeatureID:    strings.TrimSpace(opts.FeatureID),
		WorktreePath: wtPath,
		Branch:       branch,
		State:        state,
		MentionsOnly: opts.Lazy,
		Task:         strings.TrimSpace(opts.Brief),
	}

	// Serialize admission and registration with StopSwarm. Never hold the
	// runner lock while launching a subprocess or preparing a worktree.
	r.mu.Lock()
	snap, err := r.store.LoadSwarm(opts.SwarmID)
	if err == nil && (!snap.Live || snap.PowerState == swarm.PowerStateSleeping) {
		err = errors.New("cannot spawn in a sleeping or concluded swarm")
	}
	var persisted swarm.Member
	if err == nil {
		persisted, err = r.store.AddMember(opts.SwarmID, member)
	}
	if err != nil {
		r.mu.Unlock()
		r.cleanupWorktree(repoPath, wtPath, managed)
		return swarm.Member{}, err
	}

	cwd := wtPath
	if cwd == "" {
		cwd = repoPath
	}
	spec := MemberSpec{
		SwarmID:      opts.SwarmID,
		Name:         persisted.Name,
		Role:         persisted.Role,
		Brief:        opts.Brief,
		Harness:      persisted.Harness,
		AccountID:    persisted.AccountID,
		Model:        persisted.Model,
		Effort:       persisted.Effort,
		Tier:         persisted.Tier,
		RepoPath:     persisted.RepoPath,
		FeatureID:    persisted.FeatureID,
		Branch:       persisted.Branch,
		WorktreePath: persisted.WorktreePath,
		MCPURL:       r.mcpURL(),
		Cwd:          cwd,
	}

	mr := newMemberRuntime(spec, managed)
	mr.spec.MCPToken = mr.token

	r.registerRuntimeLocked(mr)
	r.mu.Unlock()

	if !opts.Lazy {
		if strings.TrimSpace(opts.Brief) != "" {
			mr.enqueueWake(opts.Brief)
		}
		if err := r.ensureStarted(ctx, mr); err != nil {
			// Sleep or retirement may have interrupted startup. Never remove
			// a preserved worktree or unregister a replacement session.
			r.mu.Lock()
			if _, active := r.tokens[mr.key]; !active || r.members[mr.key] != mr {
				r.mu.Unlock()
				return swarm.Member{}, err
			}
			if snap, loadErr := r.store.LoadSwarm(opts.SwarmID); loadErr != nil || !snap.Live || snap.PowerState == swarm.PowerStateSleeping {
				r.mu.Unlock()
				return swarm.Member{}, err
			}
			delete(r.members, mr.key)
			delete(r.tokens, mr.key)
			_, _ = r.store.RetireMember(opts.SwarmID, persisted.Name, "")
			r.mu.Unlock()
			r.cleanupWorktree(repoPath, wtPath, managed)
			return swarm.Member{}, err
		}
	}

	r.notifySwarm(opts.SwarmID)
	return persisted, nil
}

// RegisterLazyMember ensures a member exists in store (without starting its ACP session).
// Useful for auto-seeded HA swarm-orchestrator, hardware-watchdog, and merge-resolver members.
func (r *Runner) RegisterLazyMember(swarmID, name, role, repoPath, preferredHarness string) (swarm.Member, bool, error) {
	snap, err := r.store.LoadSwarm(swarmID)
	if err != nil {
		return swarm.Member{}, false, err
	}
	for _, m := range snap.Members {
		if m.Name == name && !m.Killed {
			return m, false, nil
		}
	}
	noWT := false
	m, err := r.SpawnMember(context.Background(), SpawnMemberOpts{
		SwarmID:          swarmID,
		Name:             name,
		Role:             role,
		Tier:             defaultTierForRole(role),
		PreferredHarness: preferredHarness,
		RepoPath:         repoPath,
		Worktree:         &noWT,
		Lazy:             true,
	})
	if err != nil {
		return swarm.Member{}, false, err
	}
	return m, true, nil
}

// WakeMember delivers prompt to a waiting or busy member, lazily launching its ACP session
// if the member was seeded lazily or recovered after daemon restart.
func (r *Runner) WakeMember(swarmID, name, prompt string) error {
	for {
		mr, err := r.runtimeForWake(swarmID, name)
		if err != nil {
			return err
		}
		// Queue first, so a start that fails or is interrupted keeps the prompt for the next wake.
		if !mr.enqueueWake(prompt) {
			continue // stopped since the lookup, so already unregistered: look again
		}
		if err := r.ensureStarted(context.Background(), mr); err != nil {
			mr.appendLog(MemberLogEntry{
				Kind:    "error",
				Summary: "failed to start session",
				Detail:  err.Error(),
				Status:  "failed",
			})
			r.updateRuntimeState(mr, swarm.MemberStateStopped)
			return err
		}
		return nil
	}
}

// A delayed board wake must not resurrect a sleeping or archived swarm.
// Registration and the power check share a lock with StopSwarm.
func (r *Runner) runtimeForWake(swarmID, name string) (*memberRuntime, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap, err := r.store.LoadSwarm(swarmID)
	if err != nil {
		return nil, err
	}
	if !snap.Live || snap.PowerState == swarm.PowerStateSleeping {
		return nil, errors.New("cannot wake a member of a sleeping or concluded swarm")
	}
	key := memberKey(swarmID, name)
	var found *swarm.Member
	for i := range snap.Members {
		if snap.Members[i].Name == name {
			found = &snap.Members[i]
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("member %q not found in swarm %q", name, swarmID)
	}
	if found.Killed || found.Role == swarm.RoleHITL {
		return nil, fmt.Errorf("cannot wake member %q", name)
	}
	if found.State == swarm.MemberStateStopped {
		// A failed lazy launch can leave a stopped member in an awake swarm.
		if err := r.moveMemberState(swarmID, name, swarm.MemberStateStopped, swarm.MemberStateWaiting); err != nil {
			return nil, err
		}
	}
	if _, active := r.tokens[key]; active {
		return r.members[key], nil
	}
	cwd := found.WorktreePath
	if cwd == "" {
		cwd = found.RepoPath
	}
	spec := MemberSpec{
		SwarmID:      swarmID,
		Name:         found.Name,
		Role:         found.Role,
		Brief:        found.Task,
		Harness:      found.Harness,
		AccountID:    found.AccountID,
		Model:        found.Model,
		Effort:       found.Effort,
		Tier:         found.Tier,
		RepoPath:     found.RepoPath,
		FeatureID:    found.FeatureID,
		Branch:       found.Branch,
		WorktreePath: found.WorktreePath,
		MCPURL:       r.mcpURL(),
		Cwd:          cwd,
	}
	mr := newMemberRuntime(spec, false)
	mr.spec.MCPToken = mr.token
	if prior := r.members[key]; prior != nil {
		mr.prev = prior
		mr.pending = prior.takeUndelivered()
		mr.managedWorktree = prior.managedWorktree
		mr.logs = prior.getLogs(0)
		if len(mr.logs) > 0 {
			mr.logSeq = mr.logs[len(mr.logs)-1].Seq
		}
	}
	r.registerRuntimeLocked(mr)
	return mr, nil
}

// SpawnDiagnosticSubagent launches an ephemeral diagnostic child session on behalf of
// a Merge Resolver (no worktree, no swarm-management MCP token) and runs brief synchronously.
func (r *Runner) SpawnDiagnosticSubagent(ctx context.Context, swarmID, parentName, repoPath, brief, tier, preferredHarness, harness, model, effort string) (map[string]any, error) {
	if tier == "" && strings.TrimSpace(harness) == "" && strings.TrimSpace(model) == "" {
		tier = "fast"
	}
	cand, err := r.resolveRouting(tier, preferredHarness, harness, "", model, effort)
	if err != nil {
		return nil, err
	}
	subID := fmt.Sprintf("%s-diag-%s", parentName, shortRandHex(3))
	spec := MemberSpec{
		SwarmID:   swarmID,
		Name:      subID,
		Role:      swarm.RoleSwarmWorker,
		Brief:     brief,
		Harness:   cand.Harness,
		AccountID: cand.AccountID,
		Model:     cand.Model,
		Effort:    cand.Effort,
		Tier:      tier,
		RepoPath:  repoPath,
		Cwd:       repoPath,
	}

	var outputBuf strings.Builder
	var outMu sync.Mutex
	cb := SessionCallbacks{
		OnLog: func(entry MemberLogEntry) {
			if entry.Kind == "message" && entry.Detail != "" {
				outMu.Lock()
				outputBuf.WriteString(entry.Detail)
				outMu.Unlock()
			}
		},
		OnUsage: func(inTok, outTok int64, cost float64) {
			r.quota.RecordUsage(cand.Harness, cand.AccountID, cand.Model, inTok, outTok, cost)
		},
		OnRateLimit: func(retryAfter time.Duration, reason string) {
			r.quota.RecordRateLimit(cand.Harness, cand.AccountID, cand.Model, retryAfter, reason)
		},
	}

	sess, err := r.factory.Start(ctx, spec, cb)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	stopReason, pErr := sess.Prompt(ctx, brief)
	if pErr != nil {
		if isRateLimitError(pErr) {
			r.quota.RecordRateLimit(cand.Harness, cand.AccountID, cand.Model, defaultCooldownDur, pErr.Error())
		}
		return nil, pErr
	}

	outMu.Lock()
	summary := strings.TrimSpace(outputBuf.String())
	outMu.Unlock()
	if summary == "" {
		summary = "diagnostic completed (" + stopReason + ")"
	}
	return map[string]any{
		"subagentId": subID,
		"parent":     parentName,
		"harness":    cand.Harness,
		"model":      cand.Model,
		"stopReason": stopReason,
		"summary":    summary,
	}, nil
}

// StopMember stops a member's ACP session, revokes its MCP token, and removes its
// managed git worktree (if any).
func (r *Runner) StopMember(swarmID, name string) {
	key := memberKey(swarmID, name)
	mr := r.unregisterRuntime(key)
	if mr == nil {
		return
	}
	r.stopRuntime(mr)
	r.cleanupWorktree(mr.repoPath, mr.worktreePath, mr.managedWorktree)
}

// StopSwarm revokes all sessions but keeps member logs and worktree ownership
// until the next wake, explicit retirement, or successful archival.
func (r *Runner) StopSwarm(swarmID string) {
	r.stopSwarm(swarmID, false)
}

// ForgetSwarm releases the retained logs once the swarm has been archived.
func (r *Runner) ForgetSwarm(swarmID string) {
	r.stopSwarm(swarmID, true)
}

func (r *Runner) stopSwarm(swarmID string, forget bool) {
	r.mu.Lock()
	var toStop []*memberRuntime
	for k, mr := range r.members {
		if mr.swarmID == swarmID {
			toStop = append(toStop, mr)
			if forget {
				delete(r.members, k)
			}
		}
	}
	for k, rec := range r.tokens {
		if rec.identity.SwarmID == swarmID {
			delete(r.tokens, k)
		}
	}
	r.mu.Unlock()

	// An admission or retry already in progress when sleep was persisted can
	// have written a waiting member between the store transition and revocation.
	if !forget && len(toStop) != 0 {
		if snap, err := r.store.LoadSwarm(swarmID); err == nil && snap.PowerState == swarm.PowerStateSleeping {
			for _, m := range snap.Members {
				if !m.Killed && m.State != swarm.MemberStateStopped {
					_ = r.moveMemberState(swarmID, m.Name, m.State, swarm.MemberStateStopped)
				}
			}
		}
	}
	for _, mr := range toStop {
		r.stopRuntime(mr)
	}
}

// StopAll cleanly shuts down all active member runtimes across every swarm.
func (r *Runner) StopAll() {
	r.mu.Lock()
	toStop := make([]*memberRuntime, 0, len(r.members))
	for k, mr := range r.members {
		toStop = append(toStop, mr)
		delete(r.members, k)
	}
	clear(r.tokens)
	r.mu.Unlock()

	var wg sync.WaitGroup
	for _, mr := range toStop {
		wg.Add(1)
		go func(m *memberRuntime) {
			defer wg.Done()
			r.stopRuntime(m)
		}(mr)
	}
	wg.Wait()
}

func (r *Runner) registerRuntimeLocked(mr *memberRuntime) {
	r.members[mr.key] = mr
	r.tokens[mr.key] = tokenRecord{
		hash: mr.tokenHash,
		identity: MemberIdentity{
			SwarmID:    mr.swarmID,
			MemberName: mr.name,
			Role:       mr.role,
		},
	}
}

func (r *Runner) unregisterRuntime(key string) *memberRuntime {
	r.mu.Lock()
	defer r.mu.Unlock()
	mr := r.members[key]
	delete(r.members, key)
	delete(r.tokens, key)
	return mr
}

func (r *Runner) runtimeActive(mr *memberRuntime) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, active := r.tokens[mr.key]
	return active && r.members[mr.key] == mr
}

// moveMemberState changes only the state. WaitSince and MentionsOnly belong to the member's last swarm_wait and must
// survive sleep, wake and a lost session.
func (r *Runner) moveMemberState(swarmID, name, from, to string) error {
	_, err := r.store.UpdateMember(swarmID, name, func(m *swarm.Member) error {
		if !m.Killed && m.State == from {
			m.State = to
		}
		return nil
	})
	return err
}

// Fence callbacks from old sessions against revocation and replacement.
// The store mutation checks the member again under its own lock: sleep
// may have already moved it to stopped before StopSwarm runs.
func (r *Runner) updateRuntimeState(mr *memberRuntime, state string) bool {
	r.mu.RLock()
	if _, active := r.tokens[mr.key]; !active || r.members[mr.key] != mr {
		r.mu.RUnlock()
		return false
	}
	_, err := r.store.UpdateMember(mr.swarmID, mr.name, func(m *swarm.Member) error {
		if m.Killed || (state == swarm.MemberStateWaiting && m.State != swarm.MemberStateWorking) ||
			(state == swarm.MemberStateWorking && m.State == swarm.MemberStateStopped) {
			return errors.New("member no longer active")
		}
		m.State = state
		if state == swarm.MemberStateWorking {
			m.WaitSince, m.MentionsOnly = 0, false
		}
		return nil
	})
	r.mu.RUnlock()
	if err == nil {
		r.notifySwarm(mr.swarmID)
	}
	return err == nil
}

func (r *Runner) ensureStarted(ctx context.Context, mr *memberRuntime) error {
	mr.startMu.Lock()
	defer mr.startMu.Unlock()
	if mr.prev != nil {
		r.stopRuntime(mr.prev) // returns once the old session is closed
		mr.prev = nil
	}
	mr.mu.Lock()
	if mr.stopped {
		mr.mu.Unlock()
		return errors.New("member runtime stopped")
	}
	if mr.started {
		mr.mu.Unlock()
		return nil
	}
	spec := mr.spec
	if spec.MCPURL == "" {
		spec.MCPURL = r.mcpURL()
		mr.spec.MCPURL = spec.MCPURL
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mr.cancelFn = cancel
	mr.mu.Unlock()

	cb := SessionCallbacks{
		OnLog: func(entry MemberLogEntry) {
			mr.markActive()
			mr.appendLog(entry)
		},
		OnUsage: func(inTok, outTok int64, cost float64) {
			mr.markActive()
			if !r.runtimeActive(mr) {
				return
			}
			r.quota.RecordUsage(spec.Harness, spec.AccountID, spec.Model, inTok, outTok, cost)
			if r.onQuotaChanged != nil {
				r.onQuotaChanged()
			}
		},
		OnRateLimit: func(retryAfter time.Duration, reason string) {
			if !r.runtimeActive(mr) {
				return
			}
			r.quota.RecordRateLimit(spec.Harness, spec.AccountID, spec.Model, retryAfter, reason)
			if r.onQuotaChanged != nil {
				r.onQuotaChanged()
			}
		},
		OnExit: func(exitErr error) {
			mr.mu.Lock()
			wasStopped := mr.stopped
			mr.mu.Unlock()
			if !wasStopped {
				detail := "exited"
				if exitErr != nil {
					detail = exitErr.Error()
				}
				mr.appendLog(MemberLogEntry{
					Kind:    "exit",
					Summary: "session exited",
					Detail:  detail,
					Status:  "stopped",
				})
				r.updateRuntimeState(mr, swarm.MemberStateStopped)
			}
		},
	}

	sess, err := r.factory.Start(ctx, spec, cb)
	mr.mu.Lock()
	mr.cancelFn = nil
	if err != nil {
		mr.mu.Unlock()
		return err
	}
	if mr.stopped {
		mr.mu.Unlock()
		sess.Close()
		return errors.New("member runtime stopped during startup")
	}
	mr.session = sess
	mr.started = true
	mr.mu.Unlock()

	mr.appendLog(MemberLogEntry{
		Kind:    "start",
		Summary: fmt.Sprintf("started %s (%s/%s)", spec.Role, spec.Harness, spec.Model),
		Status:  "started",
	})
	go r.runDeliveryLoop(mr)
	return nil
}

func (r *Runner) runDeliveryLoop(mr *memberRuntime) {
	defer close(mr.doneCh)
	for {
		select {
		case <-mr.stopCh:
			return
		case <-mr.wakeCh:
		}
		for r.runTurn(mr) {
		}
	}
}

// runTurn sends all pending prompts as one turn and parks the member when it ends. It reports whether the session can
// take another turn right away.
func (r *Runner) runTurn(mr *memberRuntime) bool {
	mr.mu.Lock()
	if mr.stopped || mr.discarded || len(mr.pending) == 0 {
		mr.mu.Unlock()
		return false
	}
	sess, spec := mr.session, mr.spec
	mr.inflight, mr.pending = mr.pending, nil
	prompt := joinPrompts(mr.inflight)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mr.cancelFn = cancel
	mr.busy = true
	mr.mu.Unlock()

	if !r.updateRuntimeState(mr, swarm.MemberStateWorking) {
		// Asleep, stopped or not writable: nothing was sent, so keep the prompts for the next wake.
		mr.mu.Lock()
		mr.inflight, mr.pending = nil, append(mr.inflight, mr.pending...)
		mr.cancelFn = nil
		mr.busy = false
		mr.mu.Unlock()
		return false
	}

	mr.appendLog(MemberLogEntry{
		Kind:    "wake",
		Summary: truncateLog(prompt, 120),
		Detail:  prompt,
		Status:  "running",
	})

	turnPrompt := prompt
	if !mr.primed {
		mr.primed = true
		turnPrompt = formatRolePreamble(spec) + "\n\n" + prompt
	}
	stopReason, timedOut, ended, err := r.awaitTurn(ctx, mr, sess, turnPrompt)

	mr.mu.Lock()
	if mr.stopped {
		mr.mu.Unlock()
		return false
	}
	if !ended {
		mr.discarded = true
		mr.mu.Unlock()
		go r.discardSession(mr, MemberLogEntry{
			Kind:    "error",
			Summary: "session closed: it ignored the cancel of an idle turn",
			Detail:  fmt.Sprintf("no activity for %s, then no reply within %s of the cancel", r.turnIdle, r.cancelGrace),
			Status:  "failed",
		})
		return false
	}
	mr.inflight = nil
	mr.mu.Unlock()

	if isRateLimitError(err) {
		r.quota.RecordRateLimit(spec.Harness, spec.AccountID, spec.Model, defaultCooldownDur, err.Error())
	}
	switch {
	case timedOut:
		mr.appendLog(MemberLogEntry{
			Kind:    "error",
			Summary: fmt.Sprintf("turn cancelled after %s without activity", r.turnIdle),
			Status:  "failed",
		})
	case err != nil:
		mr.appendLog(MemberLogEntry{
			Kind:    "error",
			Summary: truncateLog(err.Error(), 120),
			Detail:  err.Error(),
			Status:  "failed",
		})
	default:
		mr.appendLog(MemberLogEntry{
			Kind:    "turn_done",
			Summary: fmt.Sprintf("turn finished (%s)", stopReason),
			Status:  "done",
		})
	}

	r.updateRuntimeState(mr, swarm.MemberStateWaiting)
	mr.mu.Lock()
	mr.cancelFn = nil
	mr.busy = false
	mr.mu.Unlock()
	return true
}

// awaitTurn runs one prompt and cancels it after turnIdle without activity. Ending the prompt's context would only stop
// the wait, not the child's turn, so ended is false whenever the turn may still be running: the caller must then close
// the session instead of starting another turn.
func (r *Runner) awaitTurn(ctx context.Context, mr *memberRuntime, sess MemberSession, prompt string) (stopReason string, timedOut, ended bool, err error) {
	type result struct {
		stopReason string
		err        error
	}
	done := make(chan result, 1)
	mr.markActive()
	go func() {
		reason, err := sess.Prompt(ctx, prompt)
		done <- result{reason, err}
	}()

	timer := time.NewTimer(r.turnIdle)
	defer timer.Stop()
	for !timedOut {
		select {
		case res := <-done:
			return res.stopReason, false, true, res.err
		case <-mr.stopCh:
			return "", false, false, nil
		case <-timer.C:
			if left := r.turnIdle - mr.idleFor(); left > 0 {
				timer.Reset(left)
			} else {
				timedOut = true
			}
		}
	}

	go func() { _ = sess.Cancel() }() // a child that stopped reading can block the write
	timer.Reset(r.cancelGrace)
	select {
	case res := <-done:
		return res.stopReason, true, true, res.err
	case <-mr.stopCh:
	case <-timer.C:
	}
	return "", true, false, nil
}

// discardSession drops a session that can no longer be used. Logs, worktree and undelivered prompts stay with the
// member, and the next wake starts a new process. Only wakes that were accepted but never sent restart it now, once.
func (r *Runner) discardSession(mr *memberRuntime, entry MemberLogEntry) {
	r.mu.Lock()
	if _, active := r.tokens[mr.key]; !active || r.members[mr.key] != mr {
		r.mu.Unlock()
		return // already stopped or replaced
	}
	delete(r.tokens, mr.key)
	mr.appendLog(entry)
	r.mu.Unlock()

	r.stopRuntime(mr)

	mr.mu.Lock()
	rewake := slices.ContainsFunc(mr.pending, isFreshPrompt)
	mr.mu.Unlock()
	// Waiting, not stopped: board posts only wake waiting members.
	r.mu.RLock()
	if r.members[mr.key] == mr {
		_ = r.moveMemberState(mr.swarmID, mr.name, swarm.MemberStateWorking, swarm.MemberStateWaiting)
	}
	r.mu.RUnlock()
	r.notifySwarm(mr.swarmID)
	if rewake {
		_ = r.WakeMember(mr.swarmID, mr.name, "")
	}
}

func (r *Runner) stopRuntime(mr *memberRuntime) {
	mr.stopOnce.Do(func() {
		mr.mu.Lock()
		mr.stopped = true
		cancel := mr.cancelFn
		sess := mr.session
		started := mr.started
		mr.session = nil
		mr.busy = false
		mr.token = ""
		mr.spec.MCPToken = ""
		mr.mu.Unlock()

		close(mr.stopCh)
		if cancel != nil {
			cancel()
		}
		if sess != nil {
			_ = sess.Cancel()
			sess.Close()
		}
		if started {
			select {
			case <-mr.doneCh:
			case <-time.After(3 * time.Second):
			}
		}
	})
}

func (r *Runner) prepareWorktree(opts SpawnMemberOpts, repoPath string) (wtPath, branch string, managed bool, err error) {
	wantWT := false
	if opts.Worktree != nil {
		wantWT = *opts.Worktree
	} else {
		wantWT = opts.Role == swarm.RoleSwarmWorker || opts.Role == swarm.RoleFeatureOrchestrator
	}
	if !wantWT || repoPath == "" {
		return repoPath, strings.TrimSpace(opts.Branch), false, nil
	}
	if !isGitRepo(repoPath) {
		return repoPath, strings.TrimSpace(opts.Branch), false, nil
	}

	admitted, reason, _ := r.watchdog.Admit("checkout", repoPath)
	if !admitted {
		return "", "", false, fmt.Errorf("watchdog denied checkout for %s: %s", opts.Name, reason)
	}
	r.watchdog.AcquireCheckout()
	defer r.watchdog.ReleaseCheckout()

	branch = strings.TrimSpace(opts.Branch)
	if branch == "" {
		fid := strings.TrimSpace(opts.FeatureID)
		if fid == "" {
			fid = opts.SwarmID
		}
		if opts.Role == swarm.RoleFeatureOrchestrator {
			branch = "swarm/" + sanitizeBranchPart(fid)
		} else {
			// Use "--" instead of "/" so git's file-based refs allow the Feature Orchestrator
			// comb (refs/heads/swarm/<featureId>) and worker branches to coexist without a D/F conflict.
			branch = "swarm/" + sanitizeBranchPart(fid) + "--" + sanitizeBranchPart(opts.Name)
		}
	}

	wtDir := filepath.Join(r.store.SwarmDir(opts.SwarmID), "worktrees", opts.Name)
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		return "", "", false, err
	}

	baseRef := "HEAD"
	if opts.Role == swarm.RoleSwarmWorker && strings.TrimSpace(opts.FeatureID) != "" {
		featBranch := "swarm/" + sanitizeBranchPart(opts.FeatureID)
		if gitRefExists(repoPath, "refs/heads/"+featBranch) {
			baseRef = featBranch
		}
	}

	var cmd *exec.Cmd
	if gitRefExists(repoPath, "refs/heads/"+branch) {
		cmd = exec.Command("git", "-C", repoPath, "worktree", "add", wtDir, branch)
	} else {
		cmd = exec.Command("git", "-C", repoPath, "worktree", "add", "-b", branch, wtDir, baseRef)
	}
	hideWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", "", false, fmt.Errorf("git worktree add %s (%s): %v: %s", wtDir, branch, err, strings.TrimSpace(stderr.String()))
	}
	return wtDir, branch, true, nil
}

func (r *Runner) cleanupWorktree(repoPath, wtPath string, managed bool) {
	if !managed || wtPath == "" {
		return
	}
	if repoPath != "" && isGitRepo(repoPath) {
		cmd := exec.Command("git", "-C", repoPath, "worktree", "remove", "--force", wtPath)
		hideWindow(cmd)
		_ = cmd.Run()
	}
	_ = os.RemoveAll(wtPath)
}

func (r *Runner) mcpURL() string {
	if r.mcpURLFn == nil {
		return ""
	}
	return r.mcpURLFn()
}

func (r *Runner) notifySwarm(swarmID string) {
	if r.onSwarmChanged != nil {
		r.onSwarmChanged(swarmID)
	}
}

func defaultTierForRole(role string) string {
	switch role {
	case swarm.RoleSwarmOrchestrator, swarm.RoleFeatureOrchestrator:
		return "deep"
	case swarm.RoleMergeResolver:
		return "standard"
	case swarm.RoleHardwareWatchdog:
		return "fast"
	case swarm.RoleSwarmWorker:
		return "standard"
	default:
		return "standard"
	}
}

var branchSanitizeRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitizeBranchPart(s string) string {
	s = strings.TrimSpace(s)
	s = branchSanitizeRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-./")
	if s == "" {
		return "work"
	}
	return s
}

func isGitRepo(dir string) bool {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--git-dir")
	hideWindow(cmd)
	return cmd.Run() == nil
}

func gitRefExists(repoPath, ref string) bool {
	cmd := exec.Command("git", "-C", repoPath, "show-ref", "--verify", "--quiet", ref)
	hideWindow(cmd)
	return cmd.Run() == nil
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, needle := range []string{
		"429",
		"rate limit",
		"rate_limit",
		"ratelimit",
		"too many requests",
		"overloaded",
		"quota exceeded",
		"capacity",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func parseBearerToken(header string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(header))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") {
		return "", false
	}
	return fields[1], true
}

func generateToken() string {
	b := make([]byte, tokenEntropyBytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func shortRandHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func truncateLog(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}

// applySwarmSessionConfig resolves display names and model/effort aliases against
// the session's advertised ACP ConfigOptions and legacy Models list.
func applySwarmSessionConfig(ctx context.Context, client *acp.Client, resp *acp.NewSessionResponse, requestedModel, requestedEffort string) {
	if client == nil || resp == nil {
		return
	}
	opts := resp.ConfigOptions
	reqModel := strings.TrimSpace(requestedModel)
	reqEffort := strings.ToLower(strings.TrimSpace(requestedEffort))

	if reqModel != "" {
		if opt := findSwarmConfigOption(opts, "model"); opt != nil {
			target := matchSwarmConfigOptionValue(opt, reqModel)
			if target == "" {
				target = reqModel
			}
			if !strings.EqualFold(opt.CurrentValue, target) {
				if next, err := client.SetConfigOption(ctx, resp.SessionID, opt.ID, target); err == nil && len(next) > 0 {
					opts = next
				}
			}
		} else {
			target := matchSwarmLegacyModelID(resp.Models, reqModel)
			if target != "" && (resp.Models == nil || !strings.EqualFold(resp.Models.CurrentModelID, target)) {
				_ = client.SetModel(ctx, resp.SessionID, target)
			}
		}
	}

	if reqEffort != "" {
		if opt := findSwarmConfigOption(opts, "thought_level", "effort"); opt != nil {
			target := matchSwarmConfigOptionValue(opt, reqEffort)
			if target == "" {
				target = reqEffort
			}
			if !strings.EqualFold(opt.CurrentValue, target) {
				_, _ = client.SetConfigOption(ctx, resp.SessionID, opt.ID, target)
			}
		}
	}
}

func findSwarmConfigOption(opts []acp.ConfigOption, names ...string) *acp.ConfigOption {
	for _, want := range names {
		for i := range opts {
			if strings.EqualFold(opts[i].Category, want) || strings.EqualFold(opts[i].ID, want) {
				return &opts[i]
			}
		}
	}
	return nil
}

func matchSwarmConfigOptionValue(opt *acp.ConfigOption, requested string) string {
	if opt == nil || strings.TrimSpace(requested) == "" {
		return ""
	}
	req := strings.TrimSpace(requested)
	for _, v := range opt.Options {
		if strings.EqualFold(v.Value, req) || strings.EqualFold(v.Name, req) {
			return v.Value
		}
	}
	// Strip parenthesized effort suffix (e.g. "Gemini Neon (High)" -> "Gemini Neon").
	base := req
	if open := strings.LastIndex(base, "("); open > 0 && strings.HasSuffix(base, ")") {
		base = strings.TrimSpace(base[:open])
	}
	if base != "" && !strings.EqualFold(base, req) {
		for _, v := range opt.Options {
			vBase := v.Name
			if open := strings.LastIndex(vBase, "("); open > 0 && strings.HasSuffix(vBase, ")") {
				vBase = strings.TrimSpace(vBase[:open])
			}
			if strings.EqualFold(v.Value, base) || strings.EqualFold(v.Name, base) || strings.EqualFold(vBase, base) {
				return v.Value
			}
		}
	}
	return ""
}

func matchSwarmLegacyModelID(models *acp.SessionModelState, requested string) string {
	req := strings.TrimSpace(requested)
	if models == nil || req == "" {
		return req
	}
	for _, m := range models.AvailableModels {
		if strings.EqualFold(m.ModelID, req) || strings.EqualFold(m.Name, req) {
			return m.ModelID
		}
	}
	return req
}

func formatRolePreamble(spec MemberSpec) string {
	var b strings.Builder
	b.WriteString("<apex_swarm_role>\n")
	fmt.Fprintf(&b, "You are swarm member %q with role %q in ApexCode swarm %q.\n", spec.Name, spec.Role, spec.SwarmID)
	if spec.RepoPath != "" {
		fmt.Fprintf(&b, "Repository: %s\n", spec.RepoPath)
	}
	if spec.WorktreePath != "" {
		fmt.Fprintf(&b, "Worktree: %s\n", spec.WorktreePath)
	}
	if spec.Branch != "" {
		fmt.Fprintf(&b, "Branch: %s\n", spec.Branch)
	}
	if spec.FeatureID != "" {
		fmt.Fprintf(&b, "Feature ID: %s\n", spec.FeatureID)
	}
	fmt.Fprintf(&b, "Connected MCP server: apex-swarmd. Allowed tools for your role: %s.\n", strings.Join(roleAllowedTools(spec.Role), ", "))

	switch spec.Role {
	case swarm.RoleSwarmOrchestrator:
		b.WriteString("Role protocol (High-Availability Swarm Orchestrator):\n")
		b.WriteString("- Never edit project source files directly. Orchestrate via apex-swarmd MCP tools.\n")
		b.WriteString("- On a new HITL feature request: inspect swarm_status, spawn a feature-orchestrator via swarm_member_add(name, role:\"feature-orchestrator\", featureId, repoPath, brief) with clear goal, scope, target base branch, and verification criteria, then post a brief status via swarm_post and park with swarm_wait(since, mentionsOnly:true).\n")
		b.WriteString("- When a feature completes after merge approval: verify its summary & reflection ID, retire the feature-orchestrator via swarm_member_retire, and report concisely to the operator via swarm_report_hitl(kind, summary, body, featureId). Never auto-conclude the swarm.\n")
	case swarm.RoleFeatureOrchestrator:
		b.WriteString("Role protocol (Medium-Availability Feature Orchestrator):\n")
		b.WriteString("- You own mainline comb branch " + spec.Branch + " in your worktree. Never merge directly into the repository's base branch.\n")
		b.WriteString("- Inspect the repo read-only, partition work into disjoint file scopes, and spawn 1-3 swarm-worker members via swarm_member_add(name, role:\"swarm-worker\", featureId, repoPath, brief) with exact goal, owned files, and verification commands. Then park with swarm_wait(since, mentionsOnly:true).\n")
		b.WriteString("- When workers report completion via @" + spec.Name + ", integrate their commits onto your comb branch (" + spec.Branch + "), run verification checks on the combined branch, retire finished workers via swarm_member_retire, and submit to the repo's Merge Resolver via swarm_merge_submit(featureId, repoPath, branch, baseBranch).\n")
		b.WriteString("- On reject: dispatch a scoped fix and re-submit. On approve: write a sign-off reflection via swarm_reflect, call swarm_feature_complete(featureId, summary, reflectionId), notify @swarm-orch via swarm_post, and finish.\n")
	case swarm.RoleMergeResolver:
		b.WriteString("Role protocol (Sequential DevOps Repo Merge Resolver):\n")
		b.WriteString("- Act strictly as a DevOps gatekeeper, never as a feature SWE. Process one merge request at a time.\n")
		b.WriteString("- Verify clean mergeability, scope boundaries, and tests/build (use swarm_spawn_subagent for read-only diagnostics if needed). If clean and verified, perform a --no-ff merge into baseBranch in the main repository, then record your decision via swarm_merge_verdict(mrId, status:\"approved\"|\"rejected\", reason, mergeCommit).\n")
	case swarm.RoleSwarmWorker:
		b.WriteString("Role protocol (Implementation Swarm Worker):\n")
		b.WriteString("- Work strictly inside your assigned git worktree on branch " + spec.Branch + ". Never use subagents, never touch .apex/ state, and stay strictly within your assigned file scope.\n")
		b.WriteString("- Implement your slice cleanly, run the requested verification checks, commit by explicit path on " + spec.Branch + ", record a sign-off reflection via swarm_reflect, and report completion (commit SHA, verification summary, reflection ID) tagging your Feature Orchestrator via swarm_post.\n")
	case swarm.RoleHardwareWatchdog:
		b.WriteString("Role protocol (High-Availability Hardware Watchdog):\n")
		b.WriteString("- Monitor host resources via swarm_watchdog_status and approve/deny hardware-intensive tool requests via swarm_watchdog_decide. Never perform feature development.\n")
	}
	b.WriteString("</apex_swarm_role>")
	return b.String()
}
