package shell

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"apex/app/internal/acp"
	"apex/app/internal/mcpbroker"
	"apex/internal/config"
	"apex/internal/layout"
	"apex/internal/quota"
	"apex/internal/repo"
	"apex/internal/swarm"
	"apex/internal/worker"
)

// ErrWorkerCannotManageSwarm is returned when a delegated worker attempts to start, request, or conclude a swarm.
var ErrWorkerCannotManageSwarm = errors.New("delegated worker threads cannot start, request, or conclude swarms")

// SetApex attaches ApexService so DelegateWorker shares per-repo git locks, refreshes the .apex watcher, and emits
// EventApexChanged for the sidebar drawers.
func (m *SessionManager) SetApex(a *ApexService) {
	m.regMu.Lock()
	m.apex = a
	m.regMu.Unlock()
}

// StartMCPBroker starts the in-process localhost Streamable HTTP MCP server if not already running.
func (m *SessionManager) StartMCPBroker() error {
	m.regMu.Lock()
	defer m.regMu.Unlock()
	if m.closed {
		return ErrShuttingDown
	}
	if m.broker != nil {
		return nil
	}
	b, err := mcpbroker.Start(m)
	if err != nil {
		return err
	}
	m.broker = b
	return nil
}

// MCPBrokerAddr returns the localhost "127.0.0.1:<port>" of the running MCP broker, or "" if none was started.
func (m *SessionManager) MCPBrokerAddr() string {
	m.regMu.RLock()
	b := m.broker
	m.regMu.RUnlock()
	if b == nil {
		return ""
	}
	return b.Addr()
}

// MCPBrokerURL returns the full "http://127.0.0.1:<port>/mcp" URL of the running MCP broker, or "" if none was started.
func (m *SessionManager) MCPBrokerURL() string {
	m.regMu.RLock()
	b := m.broker
	m.regMu.RUnlock()
	if b == nil {
		return ""
	}
	return b.URL()
}

func (m *SessionManager) issueMCPServer(threadID string) (*acp.McpServer, error) {
	return m.changeMCPToken(threadID, nil, 0, true)
}

func (m *SessionManager) revokeMCPToken(threadID string) {
	_, _ = m.changeMCPToken(threadID, nil, 0, false)
}

// changeMCPToken checks the generation inside endSecrets so a stale operation
// skips both the broker mutation and cleanup. Hold t.mu only for the broker
// call, never during file removal or synchronous event callbacks.
func (m *SessionManager) changeMCPToken(threadID string, t *thread, gen uint64, issue bool) (*acp.McpServer, error) {
	m.regMu.RLock()
	b, p := m.broker, m.parity
	m.regMu.RUnlock()
	if issue && b == nil {
		return nil, nil
	}
	var tok string
	change := func() error {
		if t != nil {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.gen != gen {
				return ErrStartAborted
			}
		}
		if !issue {
			if b != nil {
				b.RevokeThread(threadID)
			}
			return nil
		}
		var err error
		tok, err = b.IssueToken(threadID)
		return err
	}
	var err error
	if p != nil {
		err = p.endSecrets(threadID, false, change)
	} else {
		err = change()
	}
	if err != nil || !issue {
		return nil, err
	}
	return &acp.McpServer{
		Type: "http",
		Name: "apexcode",
		URL:  b.URL(),
		Headers: []acp.HTTPHeader{
			{Name: "Authorization", Value: "Bearer " + tok},
		},
	}, nil
}

func (t *thread) currentMCPGeneration(gen uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gen == gen
}

func (t *thread) configureBroker(gen uint64, issue bool) (*acp.McpServer, error) {
	var srv *acp.McpServer
	var err error
	if t.brokerMCP != nil {
		srv, err = t.brokerMCP(gen, issue)
	} else if issue && t.mcpServer != nil {
		srv, err = t.mcpServer(t.id)
	}
	// A synchronous secret notification can itself stop or restart the thread.
	if !t.currentMCPGeneration(gen) {
		return nil, ErrStartAborted
	}
	return srv, err
}

func (t *thread) revokeAllMCP(gen uint64) {
	if _, err := t.configureBroker(gen, false); err != nil {
		return
	}
	if t.revokeVaultMCP != nil {
		t.revokeVaultMCP(t.id)
	}
	if t.revokeBrowserMCP != nil && t.currentMCPGeneration(gen) {
		t.revokeBrowserMCP(t.id)
	}
}

// DrainSteerNudge implements mcpbroker.SteerNudgeDrainer: when an apexcode MCP tool call completes for a running
// thread that has pending Steer prompt(s), all pending Steer messages are drained at once and appended to the tool
// response as a <user_steer_nudge> block without cancelling the active turn.
func (m *SessionManager) DrainSteerNudge(threadID string) []string {
	t, err := m.get(threadID)
	if err != nil {
		return nil
	}
	return t.drainSteerNudge()
}

// ListSessions implements mcpbroker.Backend.
func (m *SessionManager) ListSessions(_ context.Context, callerThreadID string, args mcpbroker.ListSessionsArgs) (mcpbroker.ListSessionsResult, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return mcpbroker.ListSessionsResult{}, err
	}
	m.regMu.RLock()
	threads := slices.Clone(m.order)
	m.regMu.RUnlock()

	wsFilter := strings.TrimSpace(args.WorkspaceID)
	out := make([]mcpbroker.SessionSummary, 0, len(threads))
	for _, t := range threads {
		info := t.info()
		if wsFilter != "" && info.WorkspaceID != wsFilter {
			continue
		}
		if !args.IncludeStopped && info.State == StateStopped {
			continue
		}
		out = append(out, mcpbroker.SessionSummary{
			ThreadID:       info.ThreadID,
			Title:          info.Title,
			WorkspaceID:    info.WorkspaceID,
			Harness:        info.Harness,
			State:          string(info.State),
			Role:           info.Role,
			ParentThreadID: info.ParentThreadID,
			WorkerID:       info.WorkerID,
			Cwd:            info.Cwd,
		})
	}
	return mcpbroker.ListSessionsResult{
		CallerThreadID: callerThreadID,
		Sessions:       out,
	}, nil
}

// SendMessage implements mcpbroker.Backend.
//
// Locking: target.deliverIncoming completes and releases target's locks before caller.recordOutgoing acquires caller's
// locks, so two threads calling send_message to each other simultaneously can never deadlock. Turns triggered by
// send_message carry autoReport:false so a parent messaging a worker never triggers an auto-report ping-pong loop.
func (m *SessionManager) SendMessage(_ context.Context, callerThreadID string, args mcpbroker.SendMessageArgs) (mcpbroker.SendMessageResult, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return mcpbroker.SendMessageResult{}, err
	}
	to := strings.TrimSpace(args.To)
	if to == "" {
		return mcpbroker.SendMessageResult{}, errors.New("send_message requires non-empty target 'to'")
	}
	if strings.TrimSpace(args.Body) == "" {
		return mcpbroker.SendMessageResult{}, errors.New("send_message requires non-empty 'body'")
	}
	if args.Delivery != "" && args.Delivery != "queue" && args.Delivery != "steer" {
		return mcpbroker.SendMessageResult{}, fmt.Errorf("send_message delivery must be \"steer\" or \"queue\", got %q", args.Delivery)
	}

	target, err := m.resolveTargetThread(to)
	if err != nil {
		return mcpbroker.SendMessageResult{}, err
	}
	if target.id == caller.id {
		return mcpbroker.SendMessageResult{}, fmt.Errorf("cannot send_message to self (%s)", caller.id)
	}
	if parentID := caller.info().ParentThreadID; parentID != "" && target.id != parentID {
		return mcpbroker.SendMessageResult{}, fmt.Errorf("subagent/worker %s can only send_message to its parent thread (%s), not %s", caller.id, parentID, target.id)
	}
	if err := m.checkPeerTarget(caller, target); err != nil {
		return mcpbroker.SendMessageResult{}, fmt.Errorf("send_message %w", err)
	}

	callerLabel := caller.displayLabel()
	targetLabel := target.displayLabel()
	summary := deriveA2ASummary(args.Summary, args.Body)
	prompt := formatA2APrompt(callerLabel, caller.id, summary, args.Body)

	ev := SessionEvent{
		A2AFrom:         callerLabel,
		A2AFromThreadID: caller.id,
		A2ATo:           targetLabel,
		A2AToThreadID:   target.id,
		A2ASummary:      summary,
		A2ABody:         args.Body,
	}

	deliver := target.deliverSteer
	if args.Delivery == "queue" {
		deliver = target.deliverIncoming
	}
	delivery, depth, err := deliver(ev, queuedTurn{prompt: prompt, autoReport: false})
	if err != nil {
		return mcpbroker.SendMessageResult{}, err
	}
	caller.recordOutgoing(ev, target.id)

	return mcpbroker.SendMessageResult{
		Delivered:    true,
		Delivery:     delivery,
		FromThreadID: caller.id,
		ToThreadID:   target.id,
		ToTitle:      targetLabel,
		QueueDepth:   depth,
	}, nil
}

// checkPeerTarget keeps a sandboxed or non-local caller inside its own workspace and sandbox.
func (m *SessionManager) checkPeerTarget(caller, target *thread) error {
	isolated, _, callerWS, callerSbx := m.threadIsolationContext(caller)
	if !isolated {
		return nil
	}
	targetInfo := target.info()
	if callerWS == "" || strings.TrimSpace(targetInfo.WorkspaceID) != callerWS {
		return errors.New("cannot target a thread in another workspace from a sandboxed or non-local thread")
	}
	if callerSbx != "" && strings.TrimSpace(targetInfo.SandboxMode) == "" {
		return errors.New("cannot target an unsandboxed thread from a sandboxed thread")
	}
	return nil
}

func (m *SessionManager) resolveTargetThread(to string) (*thread, error) {
	m.regMu.RLock()
	if direct := m.threads[to]; direct != nil {
		m.regMu.RUnlock()
		return direct, nil
	}
	threads := slices.Clone(m.order)
	m.regMu.RUnlock()

	var exact, folded []*thread
	for _, t := range threads {
		title := t.displayLabel()
		if title == to {
			exact = append(exact, t)
		} else if strings.EqualFold(title, to) {
			folded = append(folded, t)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = folded
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("%w: %q", ErrUnknownThread, to)
	case 1:
		return matches[0], nil
	default:
		ids := make([]string, 0, len(matches))
		for _, t := range matches {
			ids = append(ids, t.id)
		}
		return nil, fmt.Errorf("ambiguous target title %q matches multiple threads (%s); specify threadId",
			to, strings.Join(ids, ", "))
	}
}

// LaunchThread implements mcpbroker.Backend. It creates and starts a new independent top-level ACP thread
// (parentThreadId == "") on any configured harness, optionally delivering an initial prompt with autoReport:false.
func (m *SessionManager) LaunchThread(ctx context.Context, callerThreadID string, args mcpbroker.LaunchThreadArgs) (mcpbroker.LaunchThreadResult, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return mcpbroker.LaunchThreadResult{}, err
	}

	caller.mu.Lock()
	callerWS := caller.workspaceID
	callerCwd := caller.cwd
	callerHarness := caller.harness
	callerClosed := caller.closed
	caller.mu.Unlock()
	if callerClosed {
		return mcpbroker.LaunchThreadResult{}, ErrThreadClosed
	}

	workspaceID := strings.TrimSpace(args.WorkspaceID)
	if isolated, _, _, _ := m.threadIsolationContext(caller); isolated {
		if callerWS == "" {
			return mcpbroker.LaunchThreadResult{}, errors.New("launch_thread denied for isolated thread without workspace")
		}
		if workspaceID != "" && workspaceID != callerWS {
			return mcpbroker.LaunchThreadResult{}, errors.New("launch_thread cannot target a different workspace from a sandboxed or non-local thread")
		}
		workspaceID = callerWS
	} else if workspaceID == "" {
		workspaceID = callerWS
	}
	cwd, err := m.resolveSessionCwd(workspaceID, callerCwd, args.Cwd)
	if err != nil {
		return mcpbroker.LaunchThreadResult{}, err
	}

	reqHarness := strings.TrimSpace(args.Harness)
	if reqHarness == "" {
		reqHarness = callerHarness
	}
	var cfg acp.AgentConfig
	if workspaceID == "" {
		cfg, err = m.resolveAgent(reqHarness, "")
	} else {
		cfg, err = m.resolveAgentForWorkspace(workspaceID, reqHarness, "")
	}
	if err != nil {
		return mcpbroker.LaunchThreadResult{}, err
	}
	harness := cfg.ID
	if harness == "" {
		harness = reqHarness
	}
	accountID, err := m.resolveAccountID(harness, args.AccountID)
	if err != nil {
		return mcpbroker.LaunchThreadResult{}, err
	}
	model, effort, err := agentModelAndEffort(harness, args.Model, args.Effort)
	if err != nil {
		return mcpbroker.LaunchThreadResult{}, err
	}

	title := strings.TrimSpace(args.Title)
	if title == "" {
		title = fmt.Sprintf("thread (%s)", harness)
	}

	m.regMu.Lock()
	var capErr error
	switch {
	case m.closed:
		capErr = ErrShuttingDown
	case len(m.order) >= maxThreads:
		capErr = fmt.Errorf("%w: the limit is %d; close one first", ErrTooManyThreads, maxThreads)
	case workspaceID != "" && !m.workspaces.has(workspaceID):
		capErr = fmt.Errorf("%w: %q", ErrUnknownWorkspace, workspaceID)
	}
	if capErr != nil {
		m.regMu.Unlock()
		return mcpbroker.LaunchThreadResult{}, capErr
	}
	m.nextID++
	n := strconv.Itoa(m.nextID)
	child := m.newThread("t"+n, workspaceID, title)
	if strings.TrimSpace(args.Title) != "" {
		child.titleSource = TitleSourceUser
	}
	child.setAccountID(accountID)
	child.agentStarted = true
	child.setModelAndEffort(model, effort)
	m.threads[child.id] = child
	m.order = append(m.order, child)
	m.starts.Add(1)
	m.regMu.Unlock()

	p, err := child.begin(StartSessionRequest{
		Harness: harness,
		Cwd:     cwd,
	})
	if err != nil {
		m.starts.Done()
		m.drop(child)
		return mcpbroker.LaunchThreadResult{}, fmt.Errorf("launch_thread: ACP session failed to begin: %w", err)
	}

	handshakeCh := make(chan error, 1)
	go func() {
		defer m.starts.Done()
		_, fErr := child.finish(p)
		handshakeCh <- fErr
	}()

	select {
	case fErr := <-handshakeCh:
		if fErr != nil {
			m.drop(child)
			return mcpbroker.LaunchThreadResult{}, fmt.Errorf("launch_thread: ACP session failed to start: %w", fErr)
		}
	case <-ctx.Done():
		m.drop(child)
		<-handshakeCh
		return mcpbroker.LaunchThreadResult{}, fmt.Errorf("launch_thread: ACP handshake cancelled: %w", ctx.Err())
	}

	initialPrompt := prependSkillsPrompt(args.Skills, args.Prompt)
	if initialPrompt != "" {
		summary := deriveA2ASummary(fmt.Sprintf("launched thread: %s", title), initialPrompt)
		ev := SessionEvent{
			A2AFrom:         caller.displayLabel(),
			A2AFromThreadID: caller.id,
			A2ATo:           child.displayLabel(),
			A2AToThreadID:   child.id,
			A2ASummary:      summary,
			A2ABody:         initialPrompt,
		}
		if _, _, dErr := child.deliverIncoming(ev, queuedTurn{prompt: initialPrompt, autoReport: false}); dErr != nil {
			m.drop(child)
			return mcpbroker.LaunchThreadResult{}, fmt.Errorf("launch_thread: initial prompt delivery failed: %w", dErr)
		}
		caller.recordOutgoing(ev, child.id)
	}

	m.notifyThreadCreated(child.id)
	m.emitRoster()

	snap := child.Snapshot()
	return mcpbroker.LaunchThreadResult{
		ThreadID:    child.id,
		Title:       snap.Title,
		WorkspaceID: workspaceID,
		Harness:     harness,
		AccountID:   accountID,
		Model:       snap.Model,
		Effort:      snap.Effort,
		Cwd:         cwd,
		State:       string(snap.State),
	}, nil
}

// SpawnSubagent implements mcpbroker.Backend. It launches a cross-ACP child subagent thread nested under the caller
// on any configured harness (can differ from caller's harness) and automatically reports completion back to the caller.
func (m *SessionManager) SpawnSubagent(ctx context.Context, callerThreadID string, args mcpbroker.SpawnSubagentArgs) (mcpbroker.SpawnSubagentResult, error) {
	return m.spawnSubagent(ctx, callerThreadID, args, false)
}

// SpawnInternalSubagent implements mcpbroker.Backend. It launches a same-harness internal child subagent nested under
// the caller (locked to the caller's current ACP harness) and automatically reports completion back to the caller.
func (m *SessionManager) SpawnInternalSubagent(ctx context.Context, callerThreadID string, args mcpbroker.SpawnSubagentArgs) (mcpbroker.SpawnSubagentResult, error) {
	return m.spawnSubagent(ctx, callerThreadID, args, true)
}

func (m *SessionManager) spawnSubagent(ctx context.Context, callerThreadID string, args mcpbroker.SpawnSubagentArgs, internal bool) (mcpbroker.SpawnSubagentResult, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return mcpbroker.SpawnSubagentResult{}, err
	}

	caller.mu.Lock()
	workspaceID := caller.workspaceID
	callerCwd := caller.cwd
	callerHarness := caller.harness
	callerRole := caller.role
	callerParent := caller.parentThreadID
	callerClosed := caller.closed
	caller.mu.Unlock()

	if callerClosed {
		return mcpbroker.SpawnSubagentResult{}, ErrThreadClosed
	}
	if callerRole == RoleWorker || callerRole == RoleSubagent || callerParent != "" {
		return mcpbroker.SpawnSubagentResult{}, ErrWorkerCannotDelegate
	}
	if strings.TrimSpace(args.Brief) == "" {
		return mcpbroker.SpawnSubagentResult{}, ErrEmptyPrompt
	}

	reqHarness := strings.TrimSpace(args.Harness)
	mode := "cross-acp"
	if internal {
		mode = "internal"
		reqHarness = callerHarness
	} else if reqHarness == "" {
		reqHarness = callerHarness
	}
	var cfg acp.AgentConfig
	if workspaceID == "" {
		cfg, err = m.resolveAgent(reqHarness, "")
	} else {
		cfg, err = m.resolveAgentForWorkspace(workspaceID, reqHarness, "")
	}
	if err != nil {
		return mcpbroker.SpawnSubagentResult{}, err
	}
	harness := cfg.ID
	if harness == "" {
		harness = reqHarness
	}
	accountID, err := m.resolveAccountID(harness, args.AccountID)
	if err != nil {
		return mcpbroker.SpawnSubagentResult{}, err
	}
	model, effort, err := agentModelAndEffort(harness, args.Model, args.Effort)
	if err != nil {
		return mcpbroker.SpawnSubagentResult{}, err
	}

	if err := m.checkDelegateCapacity(caller.id); err != nil {
		return mcpbroker.SpawnSubagentResult{}, err
	}

	cwd, err := m.resolveSessionCwd(workspaceID, callerCwd, args.Cwd)
	if err != nil {
		return mcpbroker.SpawnSubagentResult{}, err
	}

	roleLabel := strings.TrimSpace(args.Role)
	childTitle := strings.TrimSpace(args.Title)
	if childTitle == "" {
		if roleLabel != "" {
			childTitle = fmt.Sprintf("%s (%s)", roleLabel, harness)
		} else if internal {
			childTitle = fmt.Sprintf("subagent (%s)", harness)
		} else {
			childTitle = fmt.Sprintf("cross-acp subagent (%s)", harness)
		}
	}

	m.regMu.Lock()
	var capErr error
	switch {
	case m.closed:
		capErr = ErrShuttingDown
	case len(m.order) >= maxThreads:
		capErr = fmt.Errorf("%w: the limit is %d; close one first", ErrTooManyThreads, maxThreads)
	case workspaceID != "" && !m.workspaces.has(workspaceID):
		capErr = fmt.Errorf("%w: %q", ErrUnknownWorkspace, workspaceID)
	case m.liveWorkerCountLocked(caller.id) >= maxWorkersPerParent:
		capErr = fmt.Errorf("%w: limit is %d live children per parent", ErrTooManyWorkers, maxWorkersPerParent)
	}
	if capErr != nil {
		m.regMu.Unlock()
		return mcpbroker.SpawnSubagentResult{}, capErr
	}
	m.nextID++
	n := strconv.Itoa(m.nextID)
	child := m.newThread("t"+n, workspaceID, childTitle)
	child.parentThreadID = caller.id
	child.role = RoleSubagent
	child.titleSource = TitleSourceUser
	child.setAccountID(accountID)
	child.agentStarted = true
	child.setModelAndEffort(model, effort)
	m.threads[child.id] = child
	m.order = append(m.order, child)
	m.starts.Add(1)
	m.regMu.Unlock()

	p, err := child.begin(StartSessionRequest{
		Harness: harness,
		Cwd:     cwd,
	})
	if err != nil {
		m.starts.Done()
		m.drop(child)
		return mcpbroker.SpawnSubagentResult{}, fmt.Errorf("spawn subagent: ACP session failed to begin: %w", err)
	}

	handshakeCh := make(chan error, 1)
	go func() {
		defer m.starts.Done()
		_, fErr := child.finish(p)
		handshakeCh <- fErr
	}()

	select {
	case fErr := <-handshakeCh:
		if fErr != nil {
			m.drop(child)
			return mcpbroker.SpawnSubagentResult{}, fmt.Errorf("spawn subagent: ACP session failed to start: %w", fErr)
		}
	case <-ctx.Done():
		m.drop(child)
		<-handshakeCh
		return mcpbroker.SpawnSubagentResult{}, fmt.Errorf("spawn subagent: ACP handshake cancelled: %w", ctx.Err())
	}

	caller.promoteOrchestrator()

	briefPrompt := prependSkillsPrompt(args.Skills, args.Brief)
	briefSummary := deriveA2ASummary(fmt.Sprintf("%s brief: %s", mode, childTitle), briefPrompt)
	briefEv := SessionEvent{
		A2AFrom:         caller.displayLabel(),
		A2AFromThreadID: caller.id,
		A2ATo:           child.displayLabel(),
		A2AToThreadID:   child.id,
		A2ASummary:      briefSummary,
		A2ABody:         briefPrompt,
	}
	if _, _, dErr := child.deliverIncoming(briefEv, queuedTurn{prompt: briefPrompt, autoReport: true}); dErr != nil {
		m.drop(child)
		return mcpbroker.SpawnSubagentResult{}, fmt.Errorf("spawn subagent: initial brief delivery failed: %w", dErr)
	}
	caller.recordOutgoing(briefEv, child.id)
	m.notifyThreadCreated(child.id)
	m.emitRoster()

	snap := child.Snapshot()
	return mcpbroker.SpawnSubagentResult{
		ThreadID:       child.id,
		ParentThreadID: caller.id,
		Title:          childTitle,
		Harness:        harness,
		AccountID:      accountID,
		Model:          snap.Model,
		Effort:         snap.Effort,
		Cwd:            cwd,
		Mode:           mode,
		State:          string(snap.State),
	}, nil
}

// resolveAccountID maps an account id or case-insensitive label to a canonical account ID for harnessID.
func (m *SessionManager) resolveAccountID(harnessID, rawAccount string) (string, error) {
	q := strings.TrimSpace(rawAccount)
	if q == "" {
		return "", nil
	}
	m.regMu.RLock()
	hm := m.harnesses
	m.regMu.RUnlock()
	if hm == nil {
		return q, nil
	}
	for _, h := range hm.ListHarnesses() {
		if !strings.EqualFold(h.ID, harnessID) {
			continue
		}
		var available []string
		for _, acc := range h.Accounts {
			available = append(available, fmt.Sprintf("%s (%s)", acc.ID, acc.Label))
			if acc.ID == q || strings.EqualFold(acc.Label, q) {
				return acc.ID, nil
			}
		}
		return "", fmt.Errorf("unknown account %q for harness %q (available: %s)", q, harnessID, strings.Join(available, ", "))
	}
	return q, nil
}

func prependSkillsPrompt(skills []string, prompt string) string {
	var prefixes []string
	for _, sk := range skills {
		name := strings.TrimSpace(strings.TrimPrefix(sk, "/"))
		if name != "" {
			prefixes = append(prefixes, "/"+name)
		}
	}
	body := strings.TrimSpace(prompt)
	if len(prefixes) == 0 {
		return body
	}
	if body == "" {
		return strings.Join(prefixes, " ")
	}
	return strings.Join(prefixes, " ") + "\n" + body
}

func (m *SessionManager) resolveSessionCwd(workspaceID, callerCwd, reqCwd string) (string, error) {
	if workspaceID == "" {
		c := strings.TrimSpace(reqCwd)
		if c == "" {
			return callerCwd, nil
		}
		if strings.TrimSpace(callerCwd) == "" {
			return "", apexErr(CodeOutsideWorkspace, "projectless thread cannot specify cwd %q without a caller root", c)
		}
		canonCaller, err := canonicalDir(callerCwd)
		if err != nil {
			return "", &ApexError{Code: CodeNotFound, Err: err}
		}
		if !filepath.IsAbs(c) {
			return "", apexErr(CodeUsage, "cwd %q is not an absolute path", c)
		}
		dir, err := canonicalDir(c)
		if err != nil {
			return "", &ApexError{Code: CodeNotFound, Err: err}
		}
		if _, err := withinRoots(dir, []string{canonCaller}); err != nil {
			return "", apexErr(CodeOutsideWorkspace, "%s is outside projectless thread root %s", c, canonCaller)
		}
		return dir, nil
	}
	wsRoots, err := m.workspaces.roots(workspaceID)
	if err != nil {
		return "", err
	}
	var canonRoots []string
	for _, r := range wsRoots {
		if d, err := canonicalDir(r); err == nil {
			canonRoots = append(canonRoots, d)
		}
	}
	if len(canonRoots) == 0 {
		return "", apexErr(CodeNotFound, "workspace %s has no accessible root directories", workspaceID)
	}
	candidate := strings.TrimSpace(reqCwd)
	if candidate == "" {
		if callerCwd != "" {
			if d, err := canonicalDir(callerCwd); err == nil {
				if _, err := withinRoots(d, canonRoots); err == nil {
					return d, nil
				}
			}
		}
		return canonRoots[0], nil
	}
	if !filepath.IsAbs(candidate) {
		return "", apexErr(CodeUsage, "cwd %q is not an absolute path", candidate)
	}
	dir, err := canonicalDir(candidate)
	if err != nil {
		return "", &ApexError{Code: CodeNotFound, Err: err}
	}
	if _, err := withinRoots(dir, canonRoots); err != nil {
		return "", apexErr(CodeOutsideWorkspace, "%s is not inside workspace %s", candidate, workspaceID)
	}
	return dir, nil
}

// DelegateWorker implements mcpbroker.Backend.
func (m *SessionManager) DelegateWorker(ctx context.Context, callerThreadID string, args mcpbroker.DelegateWorkerArgs) (mcpbroker.DelegateWorkerResult, error) {
	return m.delegateWorker(ctx, callerThreadID, args, "", "")
}

// delegateWorker is DelegateWorker plus the child's model and effort, which only delegate_task exposes.
func (m *SessionManager) delegateWorker(ctx context.Context, callerThreadID string, args mcpbroker.DelegateWorkerArgs, model, effort string) (mcpbroker.DelegateWorkerResult, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return mcpbroker.DelegateWorkerResult{}, err
	}

	caller.mu.Lock()
	workspaceID := caller.workspaceID
	callerCwd := caller.cwd
	callerRole := caller.role
	callerParent := caller.parentThreadID
	callerClosed := caller.closed
	callerHarness := caller.harness
	callerAccount := caller.accountID
	caller.mu.Unlock()

	if callerClosed {
		return mcpbroker.DelegateWorkerResult{}, ErrThreadClosed
	}
	if callerRole == RoleWorker || callerParent != "" {
		return mcpbroker.DelegateWorkerResult{}, ErrWorkerCannotDelegate
	}
	if _, isNonLocal, _, _ := m.threadIsolationContext(caller); isNonLocal {
		return mcpbroker.DelegateWorkerResult{}, errors.New("delegate_worker is not supported on non-local environments")
	}

	slug := strings.TrimSpace(args.Slug)
	if err := worker.CheckSlug(slug); err != nil {
		return mcpbroker.DelegateWorkerResult{}, coded(err)
	}
	if strings.TrimSpace(args.Brief) == "" {
		return mcpbroker.DelegateWorkerResult{}, ErrEmptyPrompt
	}
	if err := worker.CheckItem(args.Item); err != nil {
		return mcpbroker.DelegateWorkerResult{}, coded(err)
	}
	if strings.ContainsFunc(args.Base, unicode.IsControl) {
		return mcpbroker.DelegateWorkerResult{}, apexErr(CodeUsage, "base must be one line, got %q", args.Base)
	}
	skillList := make([]string, 0, len(args.Skills))
	for _, sk := range args.Skills {
		parsed, sErr := worker.ParseSkills(sk)
		if sErr != nil {
			return mcpbroker.DelegateWorkerResult{}, coded(sErr)
		}
		if len(parsed) != 1 {
			return mcpbroker.DelegateWorkerResult{}, apexErr(CodeUsage, "skill must be one name, got %q", sk)
		}
		skillList = append(skillList, parsed[0])
	}

	accountID := ""
	if args.Harness == "" || args.Harness == callerHarness {
		accountID = callerAccount
	}
	cfg, err := m.resolveAgent(args.Harness, accountID)
	if err != nil {
		return mcpbroker.DelegateWorkerResult{}, err
	}
	harness := cfg.ID
	if harness == "" {
		harness = args.Harness
	}
	if model, effort, err = agentModelAndEffort(harness, model, effort); err != nil {
		return mcpbroker.DelegateWorkerResult{}, err
	}

	if err := m.checkDelegateCapacity(caller.id); err != nil {
		return mcpbroker.DelegateWorkerResult{}, err
	}

	// Validate repoPath strictly inside the caller's workspace roots and enforce the mono-harness guard before ANY
	// filesystem write or worker.New call.
	root, err := m.resolveWorkerRepoRoot(workspaceID, callerCwd, args.RepoPath)
	if err != nil {
		return mcpbroker.DelegateWorkerResult{}, err
	}
	if !layout.WorkersEnabled(root) {
		return mcpbroker.DelegateWorkerResult{}, apexErr(CodeWorkersDisabled,
			"worker tracking is not enabled in %s (no %s)", root, layout.Workers(root))
	}

	mf, worktreePath, err := m.spawnWorkerWorktree(root, slug, strings.TrimSpace(args.Base), args.SparseProfile, skillList, args.Item)
	if err != nil {
		return mcpbroker.DelegateWorkerResult{}, err
	}

	childTitle := strings.TrimSpace(args.Title)
	if childTitle == "" {
		childTitle = fmt.Sprintf("worker %s (%s)", mf.ID, mf.Slug)
	}

	m.regMu.Lock()
	var capErr error
	switch {
	case m.closed:
		capErr = ErrShuttingDown
	case len(m.order) >= maxThreads:
		capErr = fmt.Errorf("%w: the limit is %d; close one first", ErrTooManyThreads, maxThreads)
	case !m.workspaces.has(workspaceID):
		capErr = fmt.Errorf("%w: %q", ErrUnknownWorkspace, workspaceID)
	case m.liveWorkerCountLocked(caller.id) >= maxWorkersPerParent:
		capErr = fmt.Errorf("%w: limit is %d live workers per parent", ErrTooManyWorkers, maxWorkersPerParent)
	}
	if capErr != nil {
		m.regMu.Unlock()
		return mcpbroker.DelegateWorkerResult{}, fmt.Errorf("worker %s (%s) spawned at %s, but thread creation refused: %w",
			mf.ID, mf.Branch, worktreePath, capErr)
	}
	m.nextID++
	n := strconv.Itoa(m.nextID)
	child := m.newThread("t"+n, workspaceID, childTitle)
	child.parentThreadID = caller.id
	child.workerID = mf.ID
	child.workerRepoPath = root
	child.workerSlug = mf.Slug
	child.role = RoleWorker
	child.agentStarted = true
	child.setModelAndEffort(model, effort)
	m.threads[child.id] = child
	m.order = append(m.order, child)
	m.starts.Add(1)
	m.regMu.Unlock()

	p, err := child.begin(StartSessionRequest{Harness: harness, Cwd: worktreePath})
	if err != nil {
		m.starts.Done()
		m.drop(child)
		return mcpbroker.DelegateWorkerResult{}, fmt.Errorf("worker %s (%s) spawned at %s, but ACP session failed to begin: %w",
			mf.ID, mf.Branch, worktreePath, err)
	}

	handshakeCh := make(chan error, 1)
	go func() {
		defer m.starts.Done()
		_, fErr := child.finish(p)
		handshakeCh <- fErr
	}()

	select {
	case fErr := <-handshakeCh:
		if fErr != nil {
			m.drop(child)
			return mcpbroker.DelegateWorkerResult{}, fmt.Errorf("worker %s (%s) spawned at %s, but ACP session failed to start: %w",
				mf.ID, mf.Branch, worktreePath, fErr)
		}
	case <-ctx.Done():
		m.drop(child)
		<-handshakeCh
		return mcpbroker.DelegateWorkerResult{}, fmt.Errorf("worker %s (%s) spawned at %s, but ACP handshake cancelled: %w",
			mf.ID, mf.Branch, worktreePath, ctx.Err())
	}

	caller.promoteOrchestrator()

	briefSummary := deriveA2ASummary(fmt.Sprintf("delegated brief: %s (worker %s)", mf.Slug, mf.ID), args.Brief)
	briefEv := SessionEvent{
		A2AFrom:         caller.displayLabel(),
		A2AFromThreadID: caller.id,
		A2ATo:           child.displayLabel(),
		A2AToThreadID:   child.id,
		A2ASummary:      briefSummary,
		A2ABody:         args.Brief,
	}
	if _, _, dErr := child.deliverIncoming(briefEv, queuedTurn{prompt: args.Brief, autoReport: true}); dErr != nil {
		m.drop(child)
		return mcpbroker.DelegateWorkerResult{}, fmt.Errorf("worker %s (%s) spawned at %s, but initial brief delivery failed: %w",
			mf.ID, mf.Branch, worktreePath, dErr)
	}
	caller.recordOutgoing(briefEv, child.id)
	m.notifyThreadCreated(child.id)
	m.emitRoster()

	snap := child.Snapshot()
	return mcpbroker.DelegateWorkerResult{
		WorkerID:       mf.ID,
		ThreadID:       child.id,
		ParentThreadID: caller.id,
		Title:          childTitle,
		Harness:        harness,
		Branch:         mf.Branch,
		Base:           mf.Base,
		WorktreePath:   worktreePath,
		RepoPath:       root,
		State:          string(snap.State),
	}, nil
}

// WorkerStatus implements mcpbroker.Backend.
func (m *SessionManager) WorkerStatus(_ context.Context, callerThreadID string, args mcpbroker.WorkerStatusArgs) (mcpbroker.WorkerStatusResult, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return mcpbroker.WorkerStatusResult{}, err
	}
	filter := strings.TrimSpace(args.WorkerID)
	normalizedID := filter
	if filter != "" {
		if n, err := worker.ParseID(filter); err == nil {
			normalizedID = fmt.Sprintf("%03d", n)
		}
	}

	m.regMu.RLock()
	threads := slices.Clone(m.order)
	m.regMu.RUnlock()

	workers := make([]mcpbroker.DelegatedWorkerStatus, 0)
	for _, t := range threads {
		t.mu.Lock()
		parentID := t.parentThreadID
		wID := t.workerID
		repoPath := t.workerRepoPath
		title := t.title
		harness := t.harness
		state := t.state
		branch := t.branchName
		cwd := t.cwd
		lastOut := t.lastOutput
		t.mu.Unlock()

		if parentID != callerThreadID {
			continue
		}
		if filter != "" && t.id != filter && wID != filter && wID != normalizedID {
			continue
		}

		workerState := worker.StateActive
		ahead, dirty := 0, 0
		wtPath := cwd
		if repoPath != "" && wID != "" && layout.WorkersEnabled(repoPath) {
			if n, err := worker.ParseID(wID); err == nil {
				wm := worker.New(repoPath)
				if mf, err := wm.Get(n); err == nil {
					workerState = mf.State
					if mf.Branch != "" {
						branch = mf.Branch
					}
					if p := wm.WorktreePath(mf); p != "" {
						wtPath = p
					}
					if mf.State != worker.StateRemoved {
						if lv, err := wm.Live(mf); err == nil {
							ahead, dirty = lv.Ahead, lv.Dirty
						}
					}
				}
			}
		}

		workers = append(workers, mcpbroker.DelegatedWorkerStatus{
			WorkerID:     wID,
			ThreadID:     t.id,
			Title:        title,
			Harness:      harness,
			State:        string(state),
			WorkerState:  workerState,
			Branch:       branch,
			WorktreePath: wtPath,
			Ahead:        ahead,
			Dirty:        dirty,
			LastOutput:   lastOut,
		})
	}
	return mcpbroker.WorkerStatusResult{Workers: workers}, nil
}

// onThreadTurnDone delivers an automatic completion summary from a delegated worker back to its parent Orchestrator,
// waking the parent immediately via session/prompt when idle or queueing in FIFO order when busy.
//
// Anti-ping-pong & safety invariants:
//  1. autoReport is true ONLY on the initial brief turn dispatched by delegate_worker; subsequent send_message turns
//     have autoReport:false so a parent messaging a worker cannot cause an unbounded worker<->parent wakeup loop.
//  2. sentToParent suppression: if the worker already called send_message targeting parentThreadID during the turn,
//     auto-report is suppressed so the parent is not woken twice for one turn.
//  3. Stopped/closed workers never auto-report.
//  4. Cancelled turns and pure no-op turns (no assistant output, 0 commits ahead, 0 dirty files, no error) never
//     auto-report.
func (m *SessionManager) onThreadTurnDone(w *thread, outcome turnOutcome) {
	if !outcome.autoReport || outcome.sentToParent {
		return
	}
	w.mu.Lock()
	stopped := w.closed || w.state == StateStopped
	parentID := w.parentThreadID
	role := w.role
	wID := w.workerID
	repoPath := w.workerRepoPath
	slug := w.workerSlug
	branch := w.branchName
	harness := w.harness
	w.mu.Unlock()

	if stopped || parentID == "" || (wID == "" && role != RoleSubagent) {
		return
	}
	if outcome.turnErr == nil && outcome.stopReason == acp.StopCancelled {
		return
	}

	outText := strings.TrimSpace(outcome.output)
	var summary, body string
	if wID != "" {
		ahead, dirty, liveBranch := m.workerGitLive(repoPath, wID)
		if liveBranch != "" {
			branch = liveBranch
		}
		if outcome.turnErr == nil && outText == "" && ahead == 0 && dirty == 0 {
			return
		}
		var header string
		if outcome.turnErr != nil {
			summary = deriveA2ASummary(fmt.Sprintf("worker %s (%s) failed", wID, slug), outcome.turnErr.Error())
			header = fmt.Sprintf("Worker %s (%s) failed: %v", wID, slug, outcome.turnErr)
		} else {
			summary = deriveA2ASummary(fmt.Sprintf("worker %s (%s) completed", wID, slug), outText)
			header = fmt.Sprintf("Worker %s (%s) completed (%s).", wID, slug, outcome.stopReason)
		}
		body = fmt.Sprintf("%s\nBranch: %s (ahead %d, dirty %d)", header, branch, ahead, dirty)
		if outText != "" {
			body += "\n\n" + outText
		}
	} else {
		if outcome.turnErr == nil && outText == "" {
			return
		}
		label := w.displayLabel()
		var header string
		if outcome.turnErr != nil {
			summary = deriveA2ASummary(fmt.Sprintf("subagent %s failed", label), outcome.turnErr.Error())
			header = fmt.Sprintf("Subagent %s (%s) failed: %v", label, harness, outcome.turnErr)
		} else {
			summary = deriveA2ASummary(fmt.Sprintf("subagent %s completed", label), outText)
			header = fmt.Sprintf("Subagent %s (%s) completed (%s).", label, harness, outcome.stopReason)
		}
		body = header
		if outText != "" {
			body += "\n\n" + outText
		}
	}

	parent, err := m.get(parentID)
	if err != nil {
		return // parent thread was closed; orphan child stays quiet
	}

	wLabel := w.displayLabel()
	pLabel := parent.displayLabel()

	prompt := formatA2APrompt(wLabel, w.id, summary, body)
	ev := SessionEvent{
		A2AFrom:         wLabel,
		A2AFromThreadID: w.id,
		A2ATo:           pLabel,
		A2AToThreadID:   parent.id,
		A2ASummary:      summary,
		A2ABody:         body,
	}
	if _, _, err := parent.deliverIncoming(ev, queuedTurn{prompt: prompt, autoReport: false}); err == nil {
		w.recordOutgoing(ev, parent.id)
	}
}

func (m *SessionManager) checkDelegateCapacity(parentID string) error {
	m.regMu.RLock()
	defer m.regMu.RUnlock()
	if m.closed {
		return ErrShuttingDown
	}
	if len(m.order) >= maxThreads {
		return fmt.Errorf("%w: the limit is %d; close one first", ErrTooManyThreads, maxThreads)
	}
	if m.liveWorkerCountLocked(parentID) >= maxWorkersPerParent {
		return fmt.Errorf("%w: limit is %d live workers per parent", ErrTooManyWorkers, maxWorkersPerParent)
	}
	return nil
}

func (m *SessionManager) liveWorkerCountLocked(parentID string) int {
	n := 0
	for _, t := range m.order {
		t.mu.Lock()
		isLiveChild := t.parentThreadID == parentID && !t.closed &&
			(t.recovering || (t.state != StateStopped && t.state != StateError))
		t.mu.Unlock()
		if isLiveChild {
			n++
		}
	}
	return n
}

func (m *SessionManager) resolveWorkerRepoRoot(workspaceID, callerCwd, reqRepoPath string) (string, error) {
	wsRoots, err := m.workspaces.roots(workspaceID)
	if err != nil {
		return "", err
	}
	var canonRoots []string
	for _, r := range wsRoots {
		if c, cErr := canonicalDir(r); cErr == nil {
			canonRoots = append(canonRoots, c)
		}
	}
	if len(canonRoots) == 0 {
		return "", ErrNoRoots
	}

	candidate := strings.TrimSpace(reqRepoPath)
	if candidate == "" {
		candidate = callerCwd
	}
	if strings.TrimSpace(candidate) == "" {
		candidate = canonRoots[0]
	}
	if !filepath.IsAbs(candidate) {
		return "", apexErr(CodeUsage, "repoPath %q is not an absolute path", candidate)
	}
	dir, err := canonicalDir(candidate)
	if err != nil {
		return "", &ApexError{Code: CodeNotFound, Err: err}
	}
	if _, err := withinRoots(dir, canonRoots); err != nil {
		return "", apexErr(CodeOutsideWorkspace, "%s is not inside workspace %s", candidate, workspaceID)
	}
	if _, isGit := gitToplevel(dir); !isGit {
		return "", apexErr(CodeNotGit, "%s is not inside a git repository", dir)
	}
	root, err := repo.Main(dir)
	if err != nil {
		return "", &ApexError{Code: CodeEnv, Err: err}
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	if _, err := withinRoots(root, canonRoots); err != nil {
		return "", apexErr(CodeOutsideWorkspace, "main checkout %s is outside workspace %s", root, workspaceID)
	}
	return root, nil
}

func (m *SessionManager) repoMutex(root string) *sync.Mutex {
	m.regMu.RLock()
	apexSvc := m.apex
	m.regMu.RUnlock()
	if apexSvc != nil {
		return apexSvc.lock(root)
	}
	m.repoLocksMu.Lock()
	defer m.repoLocksMu.Unlock()
	mu, ok := m.repoLocks[root]
	if !ok {
		mu = &sync.Mutex{}
		m.repoLocks[root] = mu
	}
	return mu
}

func (m *SessionManager) spawnWorkerWorktree(root, slug, base, sparseProfile string, skills []string, item string) (worker.Manifest, string, error) {
	m.regMu.RLock()
	apexSvc := m.apex
	m.regMu.RUnlock()
	// ApexService owns the repo lock, checkout semaphore, sparse profile lookup, watcher refresh and event.
	if apexSvc != nil {
		info, err := apexSvc.SpawnWorker(SpawnWorkerRequest{
			RepoPath: root, Slug: slug, Base: base, Skills: skills, Item: item, SparseProfile: sparseProfile,
		})
		if err != nil {
			return worker.Manifest{}, "", err
		}
		mf := worker.Manifest{ID: info.ID, Slug: info.Slug, Branch: info.Branch, Base: info.Base}
		return mf, worker.New(root).Worktree(info.ID), nil
	}

	profile := strings.TrimSpace(sparseProfile)
	var patterns []string
	if profile != "" {
		cfg, _, err := config.Load(root)
		if err != nil {
			return worker.Manifest{}, "", coded(err)
		}
		if cfg != nil && cfg.Worktrees != nil {
			patterns = cfg.Worktrees.SparseProfiles[profile]
		}
		if len(patterns) == 0 {
			return worker.Manifest{}, "", apexErr(CodeNotFound, "sparse profile %q is not defined in .apex/config.json worktrees.sparseProfiles", profile)
		}
	}
	mu := m.repoMutex(root)
	mu.Lock()
	wm := worker.New(root)
	mf, err := wm.SpawnSparse(root, slug, base, profile, patterns, skills, item)
	mu.Unlock()
	if err != nil {
		return worker.Manifest{}, "", coded(err)
	}
	m.emitter.Emit(EventApexChanged, ApexChangedEvent{RepoPath: root, Scope: ScopeWorkers})
	return mf, wm.Worktree(mf.ID), nil
}

func (m *SessionManager) workerGitLive(repoPath, workerID string) (ahead, dirty int, branch string) {
	if repoPath == "" || workerID == "" || !layout.WorkersEnabled(repoPath) {
		return 0, 0, ""
	}
	n, err := worker.ParseID(workerID)
	if err != nil {
		return 0, 0, ""
	}
	wm := worker.New(repoPath)
	mf, err := wm.Get(n)
	if err != nil {
		return 0, 0, ""
	}
	if mf.State == worker.StateRemoved {
		return 0, 0, mf.Branch
	}
	lv, err := wm.Live(mf)
	if err != nil {
		return 0, 0, mf.Branch
	}
	return lv.Ahead, lv.Dirty, mf.Branch
}

func (t *thread) displayLabel() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if strings.TrimSpace(t.title) != "" {
		return t.title
	}
	return t.id
}

func (t *thread) promoteOrchestrator() {
	t.mu.Lock()
	if t.role == "" {
		t.role = RoleOrchestrator
	}
	t.mu.Unlock()
}

// deriveA2ASummary picks a compact single-line summary (at most 72 runes) from summary, falling back to the first
// non-empty line of body.
func deriveA2ASummary(summary, body string) string {
	if s := collapseWhitespace(summary); s != "" {
		return truncateRunes(s, 72)
	}
	for _, line := range strings.Split(body, "\n") {
		if s := collapseWhitespace(line); s != "" {
			return truncateRunes(s, 72)
		}
	}
	return "message"
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatA2APrompt(fromLabel, fromID, summary, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[A2A message from %s (threadId: %s)]\n", fromLabel, fromID)
	if summary != "" {
		fmt.Fprintf(&b, "Summary: %s\n", summary)
	}
	b.WriteString("\n")
	b.WriteString(body)
	return b.String()
}

// SwarmQuotaEnabled implements mcpbroker.SwarmQuotaBackend.
// Tools are advertised only when at least one of SwarmService or UsageService is attached.
func (m *SessionManager) SwarmQuotaEnabled() bool {
	return m.swarmService() != nil || m.usageService() != nil
}

func (m *SessionManager) FleetTelemetryEnabled(id string) bool {
	t, err := m.get(id)
	if err != nil || m.swarmService() == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.closed && t.parentThreadID == "" && t.workerID == "" &&
		(t.role == "" || t.role == RoleOrchestrator || t.role == RoleFleetHardwareAgent)
}

func (m *SessionManager) FleetTelemetry(ctx context.Context, id string) (any, error) {
	svc := m.swarmService()
	if svc == nil || !m.FleetTelemetryEnabled(id) {
		return nil, errors.New("fleet telemetry unavailable")
	}
	return fleetForMCP(svc.fleetTelemetry(ctx)), nil
}

// FleetSelectHost implements mcpbroker.FleetSelectBackend.
func (m *SessionManager) FleetSelectHost(ctx context.Context, id string, args mcpbroker.FleetSelectHostArgs) (any, error) {
	svc := m.swarmService()
	if svc == nil || !m.FleetTelemetryEnabled(id) {
		return nil, errors.New("fleet host selection unavailable")
	}
	decision, err := svc.selectFleetHost(ctx, swarm.PlacementRequest{
		WorkloadClass:      swarm.WorkloadClass(strings.TrimSpace(args.WorkloadClass)),
		RequiredHarness:    strings.TrimSpace(args.RequiredHarness),
		MinRAMFreeGB:       args.MinRAMFreeGB,
		MinVRAMFreeMB:      args.MinVRAMFreeMB,
		RequiredTags:       args.RequiredTags,
		PreferredTags:      args.PreferredTags,
		ExcludeHostIDs:     args.ExcludeHostIDs,
		AllowLocalFallback: args.AllowLocalFallback,
	})
	if err != nil {
		return nil, sanitizeSwarmErrorForMCP(err, svc.currentRedactor(), svc.stateDir)
	}
	return fleetSelectionForMCP(decision), nil
}

// SwarmStart implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) SwarmStart(ctx context.Context, callerThreadID string, args mcpbroker.SwarmStartArgs) (any, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	caller.mu.Lock()
	role := caller.role
	cwd := caller.cwd
	caller.mu.Unlock()
	if role == RoleWorker {
		return nil, ErrWorkerCannotManageSwarm
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	if strings.EqualFold(strings.TrimSpace(args.HostPolicy), "auto") && !m.FleetTelemetryEnabled(callerThreadID) {
		return nil, errors.New("auto fleet placement unavailable for this thread")
	}
	repos := args.RepoPaths
	if len(repos) == 0 && cwd != "" {
		repos = []string{cwd}
	}
	var gitDir, commonDir string
	if args.SyncBranch {
		if strings.TrimSpace(args.HostPolicy) != "auto" || len(repos) != 1 {
			return nil, errors.New("syncBranch requires auto placement and one local repository")
		}
		var root string
		root, gitDir, commonDir, err = m.authorizeFleetSyncRepo(ctx, callerThreadID, repos[0])
		if err != nil {
			return nil, err
		}
		repos = []string{root}
	}
	localPaths := make([]string, 0, len(repos)+2)
	if cwd != "" {
		localPaths = append(localPaths, cwd)
	}
	if svc.stateDir != "" {
		localPaths = append(localPaths, svc.stateDir)
	}
	localPaths = append(localPaths, repos...)

	snap, err := svc.CreateSwarm(CreateSwarmRequest{
		Title:            args.Title,
		RootThreadID:     callerThreadID,
		RepoPaths:        repos,
		PreferredHarness: args.PreferredHarness,
		HostPolicy:       args.HostPolicy,
		WorkloadClass:    args.WorkloadClass,
		SyncBranch:       args.SyncBranch,
		fleetGitDir:      gitDir,
		fleetCommonDir:   commonDir,
	})
	if err != nil {
		return nil, sanitizeSwarmErrorForMCP(err, svc.currentRedactor(), localPaths...)
	}
	return sanitizeSwarmSnapshotForMCP(snap, svc.currentRedactor()), nil
}

// SwarmRequest implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) SwarmRequest(ctx context.Context, callerThreadID string, args mcpbroker.SwarmRequestArgs) (any, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	caller.mu.Lock()
	role := caller.role
	cwd := caller.cwd
	caller.mu.Unlock()
	if role == RoleWorker {
		return nil, ErrWorkerCannotManageSwarm
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	repoPath := strings.TrimSpace(args.RepoPath)
	if repoPath == "" {
		hostID := svc.SwarmHostID(args.SwarmID)
		if hostID == "" {
			if hid, _, ok, _ := svc.remoteHostForSwarm(ctx, args.SwarmID); ok {
				hostID = hid
			}
		}
		if hostID == "" || hostID == localSwarmHostID {
			repoPath = cwd
		}
	}
	ft, err := svc.SubmitRequest(SwarmFeatureRequest{
		SwarmID:          args.SwarmID,
		Prompt:           args.Prompt,
		Title:            args.Title,
		RepoPath:         repoPath,
		Tier:             args.Tier,
		PreferredHarness: args.PreferredHarness,
	})
	if err != nil {
		return nil, sanitizeSwarmErrorForMCP(err, svc.currentRedactor(), cwd, svc.stateDir)
	}
	return sanitizeFeatureTaskForMCP(ft, svc.currentRedactor()), nil
}

// SwarmStatus implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) SwarmStatus(_ context.Context, callerThreadID string, args mcpbroker.SwarmStatusArgs) (any, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return nil, err
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	redact := svc.currentRedactor()
	opts := swarm.StatusOptions{
		Compact: args.Compact, IncludePosts: args.IncludePosts,
		IncludeKilled: args.IncludeKilled, PostLimit: args.PostLimit,
	}
	status := func(snap swarm.SwarmSnapshot) swarm.SwarmSnapshot {
		snap = sanitizeSwarmSnapshotForMCP(snap, redact)
		if redact != nil {
			snap.ToolRequests = slices.Clone(snap.ToolRequests)
			for i := range snap.ToolRequests {
				r := &snap.ToolRequests[i]
				r.ID = redact(r.ID)
				r.RequestedBy = redact(r.RequestedBy)
				r.ToolName = redact(r.ToolName)
				r.Pool = redact(r.Pool)
				r.CommitSHA = redact(r.CommitSHA)
				r.ExpiresAt = redact(r.ExpiresAt)
				r.Status = redact(r.Status)
				r.CreatedAt = redact(r.CreatedAt)
				r.DecidedAt = redact(r.DecidedAt)
			}
			for i := range snap.MergeQueue {
				mr := &snap.MergeQueue[i]
				mr.HoldReason = redact(mr.HoldReason)
				mr.ReviewedCommitSHA = redact(mr.ReviewedCommitSHA)
				mr.ReviewedTreeSHA = redact(mr.ReviewedTreeSHA)
				mr.ReviewedBy = redact(mr.ReviewedBy)
			}
		}
		return snap.Status(opts)
	}
	if id := strings.TrimSpace(args.SwarmID); id != "" {
		snap, err := svc.GetSwarm(id)
		if err != nil {
			return nil, sanitizeSwarmErrorForMCP(err, redact, svc.stateDir)
		}
		return status(snap), nil
	}
	snaps, err := svc.ListAllSwarms()
	if err != nil {
		return nil, sanitizeSwarmErrorForMCP(err, redact, svc.stateDir)
	}
	for i := range snaps {
		snaps[i] = status(snaps[i])
	}
	return snaps, nil
}

// SwarmPost implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) SwarmPost(_ context.Context, callerThreadID string, args mcpbroker.SwarmPostArgs) (any, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	agent := caller.displayLabel()
	if agent == "" {
		agent = callerThreadID
	}
	res, err := svc.PostBoard(args.SwarmID, agent, args.Text, args.Channel)
	if err != nil {
		return nil, sanitizeSwarmErrorForMCP(err, svc.currentRedactor(), svc.stateDir)
	}
	return sanitizePostResultForMCP(res, svc.currentRedactor()), nil
}

// SwarmRead implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) SwarmRead(_ context.Context, callerThreadID string, args mcpbroker.SwarmReadArgs) (any, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return nil, err
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	posts, err := svc.ReadBoard(args.SwarmID, args.Since, args.Limit, args.Seqs)
	if err != nil {
		return nil, sanitizeSwarmErrorForMCP(err, svc.currentRedactor(), svc.stateDir)
	}
	return swarm.NewBoardReadResult(sanitizeBoardPostsForMCP(posts, svc.currentRedactor())), nil
}

// SwarmConclude implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) SwarmConclude(_ context.Context, callerThreadID string, args mcpbroker.SwarmConcludeArgs) (any, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	caller.mu.Lock()
	role := caller.role
	caller.mu.Unlock()
	if role == RoleWorker {
		return nil, ErrWorkerCannotManageSwarm
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	meta, err := svc.ConcludeSwarm(args.SwarmID, args.ReflectionID)
	if err != nil {
		return nil, sanitizeSwarmErrorForMCP(err, svc.currentRedactor(), svc.stateDir)
	}
	return sanitizeSwarmMetaForMCP(meta, svc.currentRedactor()), nil
}

// QuotaStatus implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) QuotaStatus(_ context.Context, callerThreadID string) (any, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return nil, err
	}
	u := m.usageService()
	if u == nil {
		return nil, errors.New("usage service unavailable")
	}
	return u.GetUsageSnapshot(), nil
}

// QuotaSelect implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) QuotaSelect(_ context.Context, callerThreadID string, args mcpbroker.QuotaSelectArgs) (any, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	u := m.usageService()
	if u == nil {
		return nil, errors.New("usage service unavailable")
	}
	accountID := strings.TrimSpace(args.AccountID)
	if accountID == "" {
		caller.mu.Lock()
		callerHarness := quota.NormalizeHarness(caller.harness)
		callerAcc := strings.TrimSpace(caller.accountID)
		caller.mu.Unlock()
		targetHarness := quota.NormalizeHarness(args.PreferredHarness)
		if callerAcc != "" && (targetHarness == "" || targetHarness == callerHarness) {
			accountID = callerAcc
		}
	}
	return u.SelectForTier(quota.RouteRequest{
		Tier:             args.Tier,
		Effort:           args.Effort,
		AccountID:        accountID,
		PreferredHarness: args.PreferredHarness,
		ExcludeHarnesses: args.ExcludeHarnesses,
		RequireHealthy:   args.RequireHealthy,
	})
}

// ReflectionList implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) ReflectionList(_ context.Context, callerThreadID string, args mcpbroker.ReflectionFilterArgs) (any, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	repoPath := strings.TrimSpace(args.RepoPath)
	if repoPath == "" {
		caller.mu.Lock()
		repoPath = caller.cwd
		caller.mu.Unlock()
	}
	return svc.ListReflections(repoPath, args.Status, args.SwarmID)
}

// ReflectionDigest implements mcpbroker.SwarmQuotaBackend.
func (m *SessionManager) ReflectionDigest(_ context.Context, callerThreadID string, args mcpbroker.ReflectionFilterArgs) (any, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	svc := m.swarmService()
	if svc == nil {
		return nil, errors.New("swarm service unavailable")
	}
	repoPath := strings.TrimSpace(args.RepoPath)
	if repoPath == "" {
		caller.mu.Lock()
		repoPath = caller.cwd
		caller.mu.Unlock()
	}
	return svc.GetReflectionDigest(repoPath, args.Status, args.SwarmID)
}

// RunBackgroundCommand implements mcpbroker.BackgroundCommandBackend.
func (m *SessionManager) RunBackgroundCommand(ctx context.Context, callerThreadID string, args mcpbroker.RunBackgroundCommandArgs) (mcpbroker.RunBackgroundCommandResult, error) {
	epoch := m.bg.epoch(callerThreadID) // before the lookup; see bgCommands.epoch
	caller, err := m.get(callerThreadID)
	if err != nil {
		return mcpbroker.RunBackgroundCommandResult{}, err
	}
	c, err := m.newBgCommand(caller, args)
	if err != nil {
		return mcpbroker.RunBackgroundCommandResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return mcpbroker.RunBackgroundCommandResult{}, err
	}
	if err := m.startBgCommand(c, caller.workspaceID, epoch); err != nil {
		return mcpbroker.RunBackgroundCommandResult{}, err
	}
	info := c.info(0, 0)
	return mcpbroker.RunBackgroundCommandResult{
		ID:        info.ID,
		Label:     info.Label,
		Command:   info.Command,
		Cwd:       info.Cwd,
		PID:       info.PID,
		Status:    mcpbroker.BgStatusRunning,
		LogPath:   info.LogPath,
		StartedAt: info.StartedAt,
	}, nil
}

// BgCommandStatus implements mcpbroker.BackgroundCommandBackend.
func (m *SessionManager) BgCommandStatus(_ context.Context, callerThreadID string, args mcpbroker.BgCommandStatusArgs) (any, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return nil, err
	}
	return m.bgCommandStatus(callerThreadID, args)
}

// BgCommandOutput implements mcpbroker.BackgroundCommandBackend.
func (m *SessionManager) BgCommandOutput(_ context.Context, callerThreadID string, args mcpbroker.BgCommandOutputArgs) (mcpbroker.BgCommandOutputResult, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return mcpbroker.BgCommandOutputResult{}, err
	}
	return m.bgCommandOutput(callerThreadID, args)
}

// BgCommandStop implements mcpbroker.BackgroundCommandBackend.
func (m *SessionManager) BgCommandStop(ctx context.Context, callerThreadID string, args mcpbroker.BgCommandStopArgs) (mcpbroker.BgCommandStopResult, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return mcpbroker.BgCommandStopResult{}, err
	}
	return m.bgCommandStop(ctx, callerThreadID, args)
}
