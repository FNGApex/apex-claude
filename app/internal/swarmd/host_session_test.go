package swarmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
	"apex/internal/swarm"
)

type hostTestFactory struct {
	starts chan *hostTestChild
	load   bool
	notice string
	block  atomic.Bool
}

func (f *hostTestFactory) Start(ctx context.Context, spec HostSessionSpec, h acp.Handler) (*HostSession, error) {
	c := &hostTestChild{
		spec: spec, h: h, prompts: make(chan string, 16), results: make(chan acp.RequestPermissionResponse, 16),
		settings: make(chan string, 16), finish: make(chan string), dead: make(chan struct{}),
	}
	f.starts <- c
	if f.block.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	loaded := f.load && spec.ACPSessionID != ""
	id := "acp-" + shortRandHex(4)
	if loaded {
		id = spec.ACPSessionID
	}
	return &HostSession{MemberSession: c, ACPSessionID: id, Loaded: loaded, Notice: f.notice,
		Configure: func(_ context.Context, id, value string) error { c.settings <- id + "=" + value; return nil },
	}, nil
}

type hostTestChild struct {
	spec              HostSessionSpec
	h                 acp.Handler
	prompts, settings chan string
	results           chan acp.RequestPermissionResponse
	closed, cancelled atomic.Bool

	finish     chan string   // ends a "work" turn with this stop reason
	dead       chan struct{} // closed when the process exits
	exit       sync.Once
	closeDelay time.Duration
	cancels    atomic.Int32
	cancel     func() error
}

func (c *hostTestChild) die() { c.exit.Do(func() { close(c.dead) }) }

func (c *hostTestChild) Close() {
	time.Sleep(c.closeDelay)
	c.closed.Store(true)
	c.die()
	c.spec.OnExit(nil)
}

func (c *hostTestChild) Cancel() error {
	c.cancelled.Store(true)
	c.cancels.Add(1)
	if c.cancel != nil {
		return c.cancel()
	}
	return nil
}

func (c *hostTestChild) chunk(text string) {
	b := acp.TextBlock(text)
	c.h.SessionUpdate(acp.SessionNotification{Update: acp.SessionUpdate{Kind: acp.UpdateAgentMessageChunk, Chunk: &b}})
}

// ask requests a permission the way a connection does: its context is not tied to the turn.
func (c *hostTestChild) ask(t *testing.T) string {
	t.Helper()
	res, err := c.h.RequestPermission(context.Background(), acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallID: "late"},
		Options:  []acp.PermissionOption{{OptionID: "yes", Kind: acp.OptionAllowOnce}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Outcome.Outcome
}

// Prompt mirrors acp.Conn.Call for a "work" turn: it returns as soon as ctx ends, but the agent, played by the test,
// goes on until it sends finish.
func (c *hostTestChild) Prompt(ctx context.Context, text string) (string, error) {
	c.prompts <- text
	if strings.HasSuffix(text, "work") {
		select {
		case reason := <-c.finish:
			return reason, nil
		case <-ctx.Done():
			return "", ctx.Err()
		case <-c.dead:
			return "", fmt.Errorf("session/prompt: %w", acp.ErrClosed)
		}
	}
	if !strings.HasSuffix(text, "ask permission") {
		return "end_turn", nil
	}
	title, status := "read file", "completed"
	msg, thought := acp.TextBlock("streamed"), acp.TextBlock("thinking")
	for _, u := range []acp.SessionUpdate{
		{Kind: acp.UpdateAgentMessageChunk, Chunk: &msg},
		{Kind: acp.UpdateAgentThoughtChunk, Chunk: &thought},
		{Kind: acp.UpdateToolCall, ToolCall: &acp.ToolCallUpdate{ToolCallID: "tc", Title: &title, RawInput: json.RawMessage(`{"file":"a"}`)}},
		{Kind: acp.UpdateToolCallUpdate, ToolCall: &acp.ToolCallUpdate{ToolCallID: "tc", Status: &status, RawOutput: json.RawMessage(`"ok"`)}},
		{Kind: acp.UpdateUsage, Usage: &acp.UsageUpdate{Used: 33, Size: 100, Cost: &acp.UsageCost{Amount: 0.05, Currency: "USD"}}},
	} {
		c.h.SessionUpdate(acp.SessionNotification{Update: u})
	}
	result, err := c.h.RequestPermission(ctx, acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallID: "tc", Title: &title},
		Options: []acp.PermissionOption{
			{OptionID: "no", Kind: acp.OptionRejectOnce},
			{OptionID: "always", Kind: acp.OptionAllowAlways},
			{OptionID: "yes", Kind: acp.OptionAllowOnce},
		},
	})
	c.results <- result
	return "end_turn", err
}

func hostReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("host callback timeout")
		var zero T
		return zero
	}
}

type hostFixture struct {
	t        *testing.T
	d        *Daemon
	client   *swarm.Client
	f        *hostTestFactory
	id, lock string
}

func newHostFixture(t *testing.T) *hostFixture {
	t.Helper()
	f := &hostTestFactory{starts: make(chan *hostTestChild, 10)}
	d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) { cfg.HostSessionFactory = f })
	var snap swarm.SwarmSnapshot
	if err := client.Call(t.Context(), "swarm.create", map[string]string{"title": "host test"}, &snap); err != nil {
		t.Fatal(err)
	}
	return &hostFixture{t: t, d: d, client: client, f: f, id: snap.SwarmID}
}

func (h *hostFixture) rpc(method string, p map[string]any, out any) {
	h.t.Helper()
	if p == nil {
		p = map[string]any{}
	}
	p["swarmId"], p["lockId"] = h.id, h.lock
	if err := h.client.Call(h.t.Context(), "host.session."+method, p, out); err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
}

func (h *hostFixture) snapshot(since int64) swarm.HostSessionSnapshot {
	h.t.Helper()
	var snap swarm.HostSessionSnapshot
	h.rpc("snapshot", map[string]any{"sinceSeq": since}, &snap)
	return snap
}

func (h *hostFixture) pending() swarm.HostSessionSnapshot {
	h.t.Helper()
	var snap swarm.HostSessionSnapshot
	waitFor(h.t, 5*time.Second, "permission request", func() bool {
		snap = h.snapshot(0)
		return len(snap.PendingPermissions) == 1
	})
	if !h.d.hostSessions.Busy(h.id) || snap.State != swarm.HostSessionBusy {
		h.t.Fatal("permission did not keep session busy")
	}
	return snap
}

// running waits for everything already queued on the session.
func (h *hostFixture) running() bool {
	h.t.Helper()
	s, err := h.d.hostSessions.session(h.id)
	if err != nil {
		h.t.Fatal(err)
	}
	var running bool
	_ = s.call(func() error { running = s.run != nil; return nil })
	return running
}

// restart closes the daemon, lets edit change the session's files, and starts another one on the same state.
func (h *hostFixture) restart(edit func(dir string)) {
	h.t.Helper()
	if err := h.d.Close(); err != nil {
		h.t.Fatal(err)
	}
	if edit != nil {
		edit(h.d.Store().SwarmDir(h.id))
	}
	dir := h.d.cfg.StateDir
	h.d, h.client, _ = newTestDaemon(h.t, newFakeFactory(), func(cfg *Config) { cfg.StateDir = dir; cfg.HostSessionFactory = h.f })
}

func (h *hostFixture) dir() string { return h.d.Store().SwarmDir(h.id) }

func (h *hostFixture) idle() {
	h.t.Helper()
	waitFor(h.t, 5*time.Second, "host idle", func() bool {
		snap := h.snapshot(0)
		return snap.State == swarm.HostSessionIdle && len(snap.PendingPermissions) == 0
	})
}

func (h *hostFixture) prompt(text string, wake bool) int64 {
	h.t.Helper()
	var result struct {
		Accepted, WakeTriggered bool
		Seq                     int64
	}
	h.rpc("prompt", map[string]any{"text": text}, &result)
	if !result.Accepted || result.WakeTriggered != wake || result.Seq <= 0 {
		h.t.Fatalf("prompt reply %+v", result)
	}
	return result.Seq
}

func TestHostSessionLifecycleWithLockAndMCP(t *testing.T) {
	h := newHostFixture(t)
	ctx := t.Context()
	lock, err := h.client.AcquireLock(ctx, h.id, "first", "first", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	h.lock = lock.LockID
	var start swarm.HostSessionSnapshot
	cwd := t.TempDir()
	h.rpc("start", map[string]any{"harness": "codex", "accountId": "work", "cwd": cwd, "model": "a", "effort": "low"}, &start)
	child := hostReceive(t, h.f.starts)
	if start.State != swarm.HostSessionIdle || start.ACPSessionID == "" || start.SessionID == "" || start.Cwd != cwd || child.spec.AccountID != "work" {
		t.Fatalf("start: %+v", start)
	}
	if child.spec.MCPURL != h.d.MCPURL() || child.spec.MCPToken == "" {
		t.Fatal("missing host MCP credentials")
	}
	id, ok := h.d.Runner().LookupToken("Bearer " + child.spec.MCPToken)
	if !ok || id.Role != swarm.RoleHITL || id.SwarmID != h.id {
		t.Fatalf("token identity %+v", id)
	}
	raw, rpcErr, status := mcpCall(t, child.spec.MCPURL, child.spec.MCPToken, "tools/list", map[string]any{})
	var list struct{ Tools []mcpToolDef }
	if status != http.StatusOK || rpcErr != nil || json.Unmarshal(raw, &list) != nil {
		t.Fatalf("MCP list: %d %s %v", status, raw, rpcErr)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	for _, name := range []string{"swarm_request", "swarm_status", "swarm_post", "swarm_read", "swarm_sleep", "swarm_wake", "swarm_conclude", "quota_status", "quota_select"} {
		if !slices.Contains(names, name) {
			t.Errorf("missing %s: %v", name, names)
		}
	}
	for _, name := range []string{"swarm_member_add", "swarm_merge_verdict", "swarm_report_hitl"} {
		if slices.Contains(names, name) {
			t.Errorf("unexpected %s", name)
		}
	}
	if res := mcpCallTool(t, child.spec.MCPURL, child.spec.MCPToken, "swarm_post", map[string]any{"text": "host attached"}); res.IsError {
		t.Fatalf("HITL post under lock: %+v", res)
	}
	other, err := h.d.Store().CreateSwarm(swarm.CreateSwarmOpts{Title: "second swarm"})
	if err != nil {
		t.Fatal(err)
	}
	// Reject an untrusted swarmId or ignore it and use the authenticated one.
	_, _, _ = mcpCall(t, child.spec.MCPURL, child.spec.MCPToken, "tools/call", map[string]any{
		"name": "swarm_post", "arguments": map[string]any{"swarmId": other.SwarmID, "text": "cross swarm"},
	})
	if posts, err := h.d.Store().ReadBoard(other.SwarmID, 0, 10, nil); err != nil || len(posts) != 0 {
		t.Fatalf("foreign board: %v, %v", posts, err)
	}
	seq := h.prompt("ask permission", false)
	_ = hostReceive(t, child.prompts)
	waiting := h.pending()
	if waiting.ContextUsed != 33 || waiting.ContextSize != 100 || waiting.CostAmount != 0.05 || waiting.CostCurrency != "USD" {
		t.Fatalf("usage: %+v", waiting)
	}
	delta := h.snapshot(seq)
	var kinds []string
	for i, e := range delta.Events {
		if e.Seq != seq+int64(i)+1 {
			t.Fatalf("bad sequence: %+v", e)
		}
		kinds = append(kinds, e.Kind)
	}
	if !slices.Equal(kinds, []string{"agent_chunk", "thought_chunk", "tool_call", "tool_call", "usage", "permission"}) {
		t.Fatalf("stream: %v", kinds)
	}
	request := waiting.PendingPermissions[0]
	if request.ToolCallID != "tc" || request.Title != "read file" || len(request.Options) != 3 {
		t.Fatalf("permission %+v", request)
	}
	if err := h.client.Call(ctx, "host.session.permission", map[string]any{"swarmId": h.id, "lockId": h.lock, "requestId": request.RequestID, "optionId": "invalid"}, nil); err == nil {
		t.Fatal("accepted invalid option")
	}
	tok, ok := h.d.Runner().MemberToken(h.id, "swarm-orch")
	if !ok {
		t.Fatal("missing swarm-orch")
	}
	if res := mcpCallTool(t, h.d.MCPURL(), tok, "swarm_report_hitl", map[string]any{"kind": swarm.HITLKindCompleted, "summary": "offline report", "body": "details"}); res.IsError {
		t.Fatalf("report: %+v", res)
	}
	waitFor(t, 5*time.Second, "buffered system event", func() bool {
		return slices.ContainsFunc(h.snapshot(waiting.LastSeq).Events, func(e swarm.HostSessionEvent) bool {
			return e.Kind == "system" && strings.Contains(e.Text, "offline report")
		})
	})
	select {
	case <-child.prompts:
		t.Fatal("overlapping report prompt")
	default:
	}
	h.rpc("permission", map[string]any{"requestId": request.RequestID, "optionId": "yes"}, nil)
	if got := hostReceive(t, child.results); got.Outcome.OptionID != "yes" {
		t.Fatalf("decision: %+v", got)
	}
	if got := hostReceive(t, child.prompts); !strings.Contains(got, "offline report") {
		t.Fatalf("report: %q", got)
	}
	h.idle()
	var cfg swarm.HostSessionSnapshot
	h.rpc("config", map[string]any{"model": "b", "mode": "plan", "effort": "high", "configId": "extra", "value": "value", "autoApprove": true}, &cfg)
	for _, want := range []string{"model=b", "mode=plan", "effort=high", "extra=value"} {
		if got := hostReceive(t, child.settings); got != want {
			t.Fatalf("configuration %s != %s", got, want)
		}
	}
	if _, err = h.client.SleepSwarm(ctx, h.id, "break", h.lock); err != nil {
		t.Fatal(err)
	}
	asleep := h.snapshot(0)
	if !child.closed.Load() || asleep.State != swarm.HostSessionSleeping || asleep.ACPSessionID != start.ACPSessionID || asleep.LastSeq < cfg.LastSeq || !h.d.hostSessions.ShouldResume(h.id) {
		t.Fatalf("sleep: %+v", asleep)
	}
	if _, _, status := mcpCall(t, h.d.MCPURL(), child.spec.MCPToken, "tools/list", nil); status != http.StatusUnauthorized {
		t.Fatalf("revoked MCP status %d", status)
	}
	next, err := h.client.AcquireLock(ctx, h.id, "next", "next", "", 60, true)
	if err != nil {
		t.Fatal(err)
	}
	if next.FencingToken <= lock.FencingToken {
		t.Fatal("force takeover failed")
	}
	for _, method := range []string{"start", "config", "cancel", "permission", "stop", "prompt"} {
		err = h.client.Call(ctx, "host.session."+method, map[string]any{"swarmId": h.id, "lockId": h.lock, "text": "stale"}, nil)
		var rpc *swarm.RPCError
		if !errors.As(err, &rpc) || rpc.Code != -32001 {
			t.Fatalf("stale %s: %v", method, err)
		}
	}
	h.lock = next.LockID
	h.prompt("ask permission", true)
	resumed := hostReceive(t, h.f.starts)
	if resumed.spec.ACPSessionID != start.ACPSessionID || resumed.spec.MCPToken == child.spec.MCPToken || resumed.spec.Model != "b" || resumed.spec.Mode != "plan" || resumed.spec.Effort != "high" || !resumed.spec.AutoApprovePermissions {
		t.Fatal("lost saved session settings or reused token")
	}
	if got := hostReceive(t, resumed.prompts); !strings.Contains(got, "streamed") {
		t.Fatalf("missing resume context %q", got)
	}
	if got := hostReceive(t, resumed.results); got.Outcome.OptionID != "yes" {
		t.Fatalf("auto approval: %+v", got)
	}
	h.idle()
	if meta, err := h.d.Store().LoadSwarm(h.id); err != nil || meta.PowerState != swarm.PowerStateAwake || meta.HostSessionID != start.SessionID {
		t.Fatalf("auto-wake: %+v %v", meta, err)
	}
	h.rpc("stop", nil, nil)
	if _, ok := h.d.Runner().LookupToken("Bearer " + resumed.spec.MCPToken); ok {
		t.Fatal("stop leaked token")
	}
	if !resumed.closed.Load() || h.d.hostSessions.ShouldResume(h.id) {
		t.Fatal("stop did not detach")
	}
}

func TestHostRestartAndCancellation(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex", "model": "one"}, nil)
	c := hostReceive(t, h.f.starts)
	h.prompt("ask permission", false)
	waiting := h.pending()
	h.rpc("cancel", nil, nil)
	// The agent must learn of the cancellation before its permission request is answered.
	if got := hostReceive(t, c.results); got.Outcome.Outcome != acp.OutcomeCancelled || !c.cancelled.Load() {
		t.Fatalf("cancel: %+v", got)
	}
	h.idle()
	h.prompt("ask permission", false)
	h.pending()
	if err := h.d.Close(); err != nil {
		t.Fatal(err)
	}
	if got := hostReceive(t, c.results); got.Outcome.Outcome != acp.OutcomeCancelled || !c.closed.Load() {
		t.Fatalf("shutdown: %+v", got)
	}
	stateDir := h.d.cfg.StateDir
	for _, name := range []string{hostMetaFile, hostEventsFile} {
		b, err := os.ReadFile(filepath.Join(h.d.Store().SwarmDir(h.id), name))
		if err != nil || len(b) == 0 || strings.Contains(string(b), c.spec.MCPToken) {
			t.Fatalf("invalid %s: %v", name, err)
		}
	}
	f := &hostTestFactory{starts: make(chan *hostTestChild, 2), load: true}
	h.d, h.client, _ = newTestDaemon(t, newFakeFactory(), func(cfg *Config) { cfg.StateDir = stateDir; cfg.HostSessionFactory = f })
	restored := h.snapshot(0)
	if restored.State != swarm.HostSessionSleeping || restored.SessionID != waiting.SessionID || len(restored.PendingPermissions) != 0 || restored.LastSeq <= waiting.LastSeq || restored.Model != "one" || !h.d.hostSessions.ShouldResume(h.id) {
		t.Fatalf("restore: %+v", restored)
	}
	for i, e := range restored.Events {
		if e.Seq != int64(i+1) {
			t.Fatalf("sequence after restart: %d at %d", e.Seq, i)
		}
	}
	if _, err := h.client.WakeSwarm(t.Context(), h.id, ""); err != nil {
		t.Fatal(err)
	}
	loaded := hostReceive(t, f.starts)
	if loaded.spec.ACPSessionID != waiting.ACPSessionID {
		t.Fatal("lost ACP id")
	}
	if seq := h.prompt("hello", false); seq <= restored.LastSeq {
		t.Fatal("sequence reset")
	}
	if got := hostReceive(t, loaded.prompts); got != "hello" {
		t.Fatalf("extra transcript on loaded session: %q", got)
	}
	h.idle()
	h.d.hostSessions.Notify(h.id, "idle notification")
	if got := hostReceive(t, loaded.prompts); !strings.Contains(got, "idle notification") {
		t.Fatalf("notification: %q", got)
	}
	h.idle()
	h.prompt("ask permission", false)
	h.pending()
	if _, err := h.client.SleepSwarm(t.Context(), h.id, "pause", ""); err != nil {
		t.Fatal(err)
	}
	if got := hostReceive(t, loaded.results); got.Outcome.Outcome != acp.OutcomeCancelled {
		t.Fatalf("sleep decision: %+v", got)
	}
	late := acp.TextBlock("late output")
	loaded.h.SessionUpdate(acp.SessionNotification{Update: acp.SessionUpdate{Kind: acp.UpdateAgentMessageChunk, Chunk: &late}})
	after := h.snapshot(restored.LastSeq)
	if after.State != swarm.HostSessionSleeping || len(after.PendingPermissions) != 0 || slices.ContainsFunc(after.Events, func(e swarm.HostSessionEvent) bool { return e.Text == "late output" }) {
		t.Fatalf("stale callback: %+v", after)
	}
}

func TestHostCancelWhileStarting(t *testing.T) {
	h := newHostFixture(t)
	h.f.block.Store(true)
	done := make(chan error, 1)
	go func() {
		done <- h.d.hostSessions.Wake(h.id)
	}()
	c := hostReceive(t, h.f.starts)
	if !h.d.hostSessions.Busy(h.id) {
		t.Fatal("starting child not busy")
	}
	params, _ := json.Marshal(map[string]string{"swarmId": h.id})
	if _, err := h.d.hostSessions.RPC(t.Context(), "host.session.cancel", params); err != nil {
		t.Fatal(err)
	}
	if err := hostReceive(t, done); err == nil {
		t.Fatal("cancelled startup succeeded")
	}
	if _, ok := h.d.Runner().LookupToken("Bearer " + c.spec.MCPToken); ok {
		t.Fatal("startup leaked MCP token")
	}
	if h.d.hostSessions.Busy(h.id) || h.snapshot(0).State != swarm.HostSessionStopped {
		t.Fatal("startup left busy state")
	}
}

func TestHostSessionPathsAndAbsentSleep(t *testing.T) {
	h := newHostFixture(t)
	m := h.d.hostSessions
	for _, id := range []string{"", "..", "../escape", `..\escape`, "C:escape", "swarm.", "a/b"} {
		raw, _ := json.Marshal(map[string]string{"swarmId": id})
		if _, err := m.RPC(t.Context(), "host.session.snapshot", raw); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	m.Notify(h.id, "no session")
	if err := m.Sleep(h.id, "noop"); err != nil || m.ShouldResume(h.id) || m.Busy(h.id) {
		t.Fatalf("sleep absent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.d.Store().SwarmDir(h.id), hostMetaFile)); !os.IsNotExist(err) {
		t.Fatalf("unexpected metadata: %v", err)
	}
	if err := m.Wake(h.id); err != nil {
		t.Fatal(err)
	}
	c := hostReceive(t, h.f.starts)
	if c.spec.Harness == "" || c.spec.Cwd == "" {
		t.Fatal("missing launch defaults")
	}
	c.spec.OnExit(errors.New("child died"))
	waitFor(t, 5*time.Second, "exit", func() bool { return h.snapshot(0).State == swarm.HostSessionError })
	if _, ok := h.d.Runner().LookupToken("Bearer " + c.spec.MCPToken); ok {
		t.Fatal("exit leaked MCP token")
	}
}

func TestMain(m *testing.M) {
	acptest.Intercept()
	os.Exit(m.Run())
}

func TestHostACPResumeWithLoopbackMCP(t *testing.T) {
	var launches atomic.Int32
	d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) {
		cfg.SessionFactory = ACPSessionFactory{ResolveLaunch: func(harness, account string) (acp.AgentConfig, error) {
			if harness != "script" || account != "acct" {
				return acp.AgentConfig{}, errors.New("wrong launch profile")
			}
			env := []string{acptest.EnvLoadSession + "=1", acptest.EnvLoadSessionReplay + "=1"}
			if launches.Add(1) > 1 {
				env = append(env, acptest.EnvNewSessionID+"=replacement")
			}
			return acp.AgentConfig{ID: "script", Command: acptest.Command(), Args: acptest.Args(), Env: acptest.Env(env...)}, nil
		}}
	})
	meta, err := d.Store().CreateSwarm(swarm.CreateSwarmOpts{Title: "ACP wire"})
	if err != nil {
		t.Fatal(err)
	}
	h := hostFixture{t: t, d: d, client: client, id: meta.SwarmID}
	h.rpc("start", map[string]any{"harness": "script", "accountId": "acct", "cwd": t.TempDir()}, nil)
	h.prompt("first turn", false)
	h.idle()
	h.rpc("stop", nil, nil)
	seq := h.snapshot(0).LastSeq
	h.prompt(acptest.PromptMCPHandshake, true)
	h.idle()
	snap := h.snapshot(seq)
	if snap.ACPSessionID != acptest.SessionID || launches.Load() != 2 {
		t.Fatalf("failed to load: %+v", snap)
	}
	var tools bool
	for _, e := range snap.Events {
		if strings.Contains(e.Text, "replayed") || e.ToolCallID == "replay-tc" {
			t.Fatal("duplicated replay")
		}
		if e.Kind == "agent_chunk" && strings.Contains(e.Text, "swarm_request") {
			tools = true
		}
	}
	if !tools {
		t.Fatalf("missing HITL tools after session/load: %+v", snap.Events)
	}
}

func TestHostMCPReadBoardWireFormat(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", nil, nil)
	spec := hostReceive(t, h.f.starts).spec
	var seqs []int
	for _, text := range []string{"first", "second", "third"} {
		result := mcpCallTool(t, spec.MCPURL, spec.MCPToken, "swarm_post", map[string]any{"text": text})
		var post swarm.PostResult
		if result.IsError || len(result.Content) != 1 || json.Unmarshal([]byte(result.Content[0].Text), &post) != nil || post.Post.Text != text {
			t.Fatalf("post %q: %+v", text, result)
		}
		seqs = append(seqs, post.Post.Seq)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
		want []int
	}{
		{"seqs", map[string]any{"seqs": []int{seqs[0], seqs[2]}}, []int{seqs[0], seqs[2]}},
		{"since", map[string]any{"since": seqs[0]}, seqs[1:]},
		{"empty", map[string]any{"since": seqs[2]}, []int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, rpcErr, status := mcpCall(t, spec.MCPURL, spec.MCPToken, "tools/call", map[string]any{"name": "swarm_read", "arguments": tc.args})
			var result struct {
				Content           []mcpTextContent
				StructuredContent json.RawMessage
				IsError           bool
			}
			if status != http.StatusOK || rpcErr != nil || json.Unmarshal(raw, &result) != nil || result.IsError {
				t.Fatalf("swarm_read: HTTP %d, %v, %s", status, rpcErr, raw)
			}
			if len(result.Content) != 1 || result.Content[0].Type != "text" || string(result.StructuredContent) != result.Content[0].Text {
				t.Fatalf("expected matching structured and text content: %s", raw)
			}
			var read swarm.BoardReadResult
			if err := json.Unmarshal(result.StructuredContent, &read); err != nil || read.Posts == nil || read.Count != len(tc.want) || len(read.Posts) != read.Count {
				t.Fatalf("expected object with %d posts: %v, %s", len(tc.want), err, raw)
			}
			for i, post := range read.Posts {
				if post.Seq != tc.want[i] {
					t.Fatalf("post %d: seq %d, want %d", i, post.Seq, tc.want[i])
				}
			}
		})
	}
}

func TestHostReportsRespectSleepAndStop(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"autoApprove": true}, nil)
	_ = hostReceive(t, h.f.starts)
	assertLogged := func(state, text string) {
		t.Helper()
		since := h.snapshot(0).LastSeq
		h.d.hostSessions.Notify(h.id, text)
		snap := h.snapshot(since)
		if snap.State != state || !snap.AutoApprovePermissions || len(snap.Events) != 1 || snap.Events[0].Kind != "system" || snap.Events[0].Text != text {
			t.Fatalf("late report changed session: %+v", snap)
		}
		// The snapshot ran after the report on the session's queue, so a relaunch would have begun.
		if h.running() {
			t.Fatal("late report relaunched ACP")
		}
	}
	if _, err := h.client.SleepSwarm(t.Context(), h.id, "pause", ""); err != nil {
		t.Fatal(err)
	}
	assertLogged(swarm.HostSessionSleeping, "deferred report")
	if _, err := h.client.WakeSwarm(t.Context(), h.id, ""); err != nil {
		t.Fatal(err)
	}
	c := hostReceive(t, h.f.starts)
	if got := hostReceive(t, c.prompts); !strings.Contains(got, "deferred report") {
		t.Fatalf("lost deferred report: %q", got)
	}
	h.idle()
	if _, err := h.client.SleepSwarm(t.Context(), h.id, "pause", ""); err != nil {
		t.Fatal(err)
	}
	assertLogged(swarm.HostSessionSleeping, "another report")
	h.prompt("user first", true)
	c = hostReceive(t, h.f.starts)
	if got := hostReceive(t, c.prompts); !strings.HasSuffix(got, "user first") {
		t.Fatalf("report displaced prompt: %q", got)
	}
	if got := hostReceive(t, c.prompts); !strings.Contains(got, "another report") {
		t.Fatalf("lost report: %q", got)
	}
	h.idle()
	h.rpc("stop", nil, nil)
	assertLogged(swarm.HostSessionStopped, "logged only")
}

func TestHostCancelKeepsTurnUntilAgentStops(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex", "autoApprove": true}, nil)
	c := hostReceive(t, h.f.starts)
	h.prompt("work", false)
	hostReceive(t, c.prompts)
	if got := c.ask(t); got != acp.OutcomeSelected {
		t.Fatalf("auto-approval before the cancellation: %s", got)
	}
	h.rpc("cancel", nil, nil)
	c.chunk("late output")
	if got := c.ask(t); got != acp.OutcomeCancelled {
		t.Fatalf("cancelled turn got permission: %s", got)
	}
	h.rpc("cancel", nil, nil)
	if c.cancels.Load() != 1 {
		t.Fatalf("%d cancellations sent", c.cancels.Load())
	}
	if err := h.client.Call(t.Context(), "host.session.prompt", map[string]any{"swarmId": h.id, "text": "next"}, nil); err == nil || !strings.Contains(err.Error(), "host session busy") {
		t.Fatalf("prompt during cancellation: %v", err)
	}
	h.d.hostSessions.Notify(h.id, "held report")
	if snap := h.snapshot(0); snap.State != swarm.HostSessionBusy || !h.d.hostSessions.Busy(h.id) {
		t.Fatalf("cancelling session is %s", snap.State)
	}
	if len(c.prompts) != 0 {
		t.Fatal("prompt reached a cancelled turn")
	}
	c.finish <- "cancelled"
	if got := hostReceive(t, c.prompts); !strings.Contains(got, "held report") {
		t.Fatalf("report: %q", got)
	}
	h.idle()
	events := h.snapshot(0).Events
	late := slices.IndexFunc(events, func(e swarm.HostSessionEvent) bool { return e.Text == "late output" })
	done := slices.IndexFunc(events, func(e swarm.HostSessionEvent) bool { return e.Kind == "turn_done" })
	if late < 0 || done < late || events[done].Text != "cancelled" {
		t.Fatalf("late output at %d, turn end at %d: %+v", late, done, events)
	}
	if c.closed.Load() {
		t.Fatal("cooperative agent was closed")
	}
}

func TestHostCancelResolvesPendingPermission(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	h.prompt("work", false)
	hostReceive(t, c.prompts)
	release := make(chan struct{})
	c.cancel = func() error { <-release; return nil }
	answer := make(chan string, 1)
	go func() { answer <- c.ask(t) }()
	request := h.pending().PendingPermissions[0].RequestID
	done := make(chan error, 1)
	params, _ := json.Marshal(map[string]string{"swarmId": h.id})
	go func() {
		_, err := h.d.hostSessions.RPC(context.Background(), "host.session.cancel", params)
		done <- err
	}()
	waitFor(t, 5*time.Second, "cancel", func() bool { return c.cancels.Load() == 1 })
	// An approval that crosses the cancellation must not be granted.
	h.rpc("permission", map[string]any{"requestId": request, "optionId": "yes"}, nil)
	if got := hostReceive(t, answer); got != acp.OutcomeCancelled {
		t.Fatalf("approval during cancellation: %s", got)
	}
	close(release)
	if err := hostReceive(t, done); err != nil {
		t.Fatal(err)
	}
	c.finish <- "cancelled"
	h.idle()
}

func TestHostCancelClosesStuckAgent(t *testing.T) {
	blocked := make(chan struct{})
	defer close(blocked)
	for name, cancel := range map[string]func() error{
		"ignored": nil,
		"failed":  func() error { return errors.New("broken pipe") },
		"blocked": func() error { <-blocked; return nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHostFixture(t)
			h.d.hostSessions.cancelGrace = 100 * time.Millisecond
			h.f.load = true
			var start swarm.HostSessionSnapshot
			h.rpc("start", map[string]any{"harness": "codex", "autoApprove": true}, &start)
			old := hostReceive(t, h.f.starts)
			old.cancel, old.closeDelay = cancel, 100*time.Millisecond
			h.prompt("work", false)
			hostReceive(t, old.prompts)
			h.rpc("cancel", nil, nil)
			h.idle()
			if _, ok := h.d.Runner().LookupToken("Bearer " + old.spec.MCPToken); ok {
				t.Fatal("closed agent kept its token")
			}
			old.chunk("stray output")
			h.prompt("work", true)
			c := hostReceive(t, h.f.starts)
			if !old.closed.Load() {
				t.Fatal("two processes share an ACP session")
			}
			if c.spec.ACPSessionID != start.ACPSessionID {
				t.Fatal("lost the ACP session")
			}
			hostReceive(t, c.prompts)
			old.chunk("stray output")
			if got := old.ask(t); got != acp.OutcomeCancelled {
				t.Fatalf("old agent got permission: %s", got)
			}
			c.finish <- "end_turn"
			h.idle()
			if slices.ContainsFunc(h.snapshot(0).Events, func(e swarm.HostSessionEvent) bool { return e.Text == "stray output" }) {
				t.Fatal("old output reached the transcript")
			}

			// Reports held during a forced cancellation restart the agent themselves.
			h.prompt("work", false)
			hostReceive(t, c.prompts)
			c.cancel = cancel
			h.rpc("cancel", nil, nil)
			h.d.hostSessions.Notify(h.id, "held report")
			if got := hostReceive(t, hostReceive(t, h.f.starts).prompts); !strings.Contains(got, "held report") {
				t.Fatalf("report: %q", got)
			}
			h.idle()
		})
	}
}

func TestHostTeardownWhileCancelling(t *testing.T) {
	for name, end := range map[string]struct {
		do    func(h *hostFixture, c *hostTestChild)
		state string
	}{
		"stop":   {func(h *hostFixture, _ *hostTestChild) { h.rpc("stop", nil, nil) }, swarm.HostSessionStopped},
		"sleep":  {func(h *hostFixture, _ *hostTestChild) { _, _ = h.client.SleepSwarm(h.t.Context(), h.id, "", "") }, swarm.HostSessionSleeping},
		"close":  {func(h *hostFixture, _ *hostTestChild) { h.restart(nil) }, swarm.HostSessionSleeping},
		"exit":   {func(_ *hostFixture, c *hostTestChild) { c.die() }, swarm.HostSessionIdle},
		"onexit": {func(_ *hostFixture, c *hostTestChild) { c.spec.OnExit(errors.New("killed")) }, swarm.HostSessionIdle},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHostFixture(t)
			h.d.hostSessions.cancelGrace = time.Hour
			h.rpc("start", map[string]any{"harness": "codex"}, nil)
			c := hostReceive(t, h.f.starts)
			h.prompt("work", false)
			hostReceive(t, c.prompts)
			h.rpc("cancel", nil, nil)
			begun := time.Now()
			end.do(h, c)
			waitFor(t, 5*time.Second, end.state, func() bool { return h.snapshot(0).State == end.state })
			waitFor(t, 5*time.Second, "close", c.closed.Load)
			if h.running() || h.d.hostSessions.Busy(h.id) || time.Since(begun) > 5*time.Second {
				t.Fatal("teardown left the session busy")
			}
			if _, ok := h.d.Runner().LookupToken("Bearer " + c.spec.MCPToken); ok {
				t.Fatal("teardown leaked the token")
			}
		})
	}
}

// faultyJournal fails writes halfway, and truncations while stuck is set.
type faultyJournal struct {
	hostJournal
	fail, stuck *atomic.Bool
}

func (j faultyJournal) WriteAt(p []byte, off int64) (int, error) {
	if !j.fail.Load() {
		return j.hostJournal.WriteAt(p, off)
	}
	n, _ := j.hostJournal.WriteAt(p[:len(p)/2], off)
	return n, errors.New("disk full")
}

func (j faultyJournal) Truncate(size int64) error {
	if j.stuck.Load() {
		return errors.New("truncate failed")
	}
	return j.hostJournal.Truncate(size)
}

func (h *hostFixture) breakJournal() (fail, stuck *atomic.Bool) {
	fail, stuck = new(atomic.Bool), new(atomic.Bool)
	h.d.hostSessions.openJournal = func(path string) (hostJournal, error) {
		f, err := openHostJournal(path)
		return faultyJournal{f, fail, stuck}, err
	}
	return fail, stuck
}

func TestHostJournalFailedAppend(t *testing.T) {
	h := newHostFixture(t)
	fail, stuck := h.breakJournal()
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	path := filepath.Join(h.dir(), hostEventsFile)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	prompt := func() {
		t.Helper()
		if err := h.client.Call(t.Context(), "host.session.prompt", map[string]any{"swarmId": h.id, "text": "lost"}, nil); err == nil {
			t.Fatal("unrecorded prompt accepted")
		}
		if snap := h.snapshot(0); snap.State != swarm.HostSessionIdle || snap.Error == "" {
			t.Fatalf("after a failed append: %+v", snap)
		}
	}
	fail.Store(true)
	prompt()
	if data, _ := os.ReadFile(path); string(data) != string(before) {
		t.Fatalf("partial append left behind: %q", data[len(before):])
	}
	stuck.Store(true)
	prompt()
	damaged, _ := os.ReadFile(path)
	if len(damaged) <= len(before) {
		t.Fatal("no damage to repair")
	}
	fail.Store(false)
	prompt() // still not repaired
	if data, _ := os.ReadFile(path); string(data) != string(damaged) {
		t.Fatal("appended after the damage")
	}
	stuck.Store(false)
	h.prompt("hello", false)
	hostReceive(t, c.prompts)
	h.idle()
	if len(c.prompts) != 0 {
		t.Fatal("a refused prompt reached the agent")
	}
	want := h.snapshot(0)
	h.restart(nil)
	got := h.snapshot(0)
	if len(got.Events) != len(want.Events)+1 { // plus the shutdown
		t.Fatalf("%d events after restart, had %d", len(got.Events), len(want.Events))
	}
	for i, e := range got.Events {
		if e.Seq != int64(i+1) {
			t.Fatalf("sequence %d at %d", e.Seq, i)
		}
	}
}

func hostQuarantine(t *testing.T, dir, name string) []byte {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, name+".corrupt-*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("quarantine of %s: %v %v", name, files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestHostJournalRecovery(t *testing.T) {
	nul := strings.Repeat("\x00", 300)
	const unterminated = `{"seq":99,"time":"","kind":"system","text":"whole"}`
	for _, tc := range []struct {
		name string
		edit func(journal string) string
		bad  func(journal string) string // the quarantined bytes; nil if nothing is damaged
		lost int
		text string
	}{
		{name: "partial", edit: func(j string) string { return j + `{"seq":` }, bad: func(string) string { return `{"seq":` }},
		{name: "NUL", edit: func(j string) string { return j + nul }, bad: func(string) string { return nul }},
		{name: "garbage", edit: func(j string) string { return j + "{x\ny\n" }, bad: func(string) string { return "{x\ny\n" }},
		{name: "middle", edit: func(j string) string { return strings.Replace(j, `{"seq":2,`, `{"seq":2;`, 1) },
			bad: func(j string) string { return strings.Replace(j, `{"seq":2,`, `{"seq":2;`, 1) }, lost: 1},
		{name: "middle and tail", edit: func(j string) string { return "?\n" + j + nul }, bad: func(j string) string { return "?\n" + j + nul }},
		{name: "everything", edit: func(string) string { return nul }, bad: func(string) string { return nul }, lost: -1},
		{name: "no newline", edit: func(j string) string { return j + unterminated }, text: "whole"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostFixture(t)
			h.rpc("start", map[string]any{"harness": "codex"}, nil)
			h.rpc("stop", nil, nil)
			before := h.snapshot(0)
			var journal string
			h.restart(func(dir string) {
				path := filepath.Join(dir, hostEventsFile)
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				journal = string(data)
				if err := os.WriteFile(path, []byte(tc.edit(journal)), 0600); err != nil {
					t.Fatal(err)
				}
			})
			got := h.snapshot(0)
			last := got.Events[len(got.Events)-1]
			if tc.bad == nil {
				if len(got.Events) != len(before.Events)+1 || last.Text != tc.text || got.LastSeq != 99 {
					t.Fatalf("unterminated event: %+v", got)
				}
			} else {
				if tc.lost < 0 {
					tc.lost = len(before.Events)
				}
				if got.State != swarm.HostSessionStopped || len(got.Events) != len(before.Events)-tc.lost+1 {
					t.Fatalf("restored %+v from %+v", got, before)
				}
				if last.Kind != "system" || !strings.Contains(last.Text, "damaged") || last.Seq != before.LastSeq+1 || got.LastSeq != last.Seq {
					t.Fatalf("warning: %+v", last)
				}
				if data := hostQuarantine(t, h.dir(), hostEventsFile); string(data) != tc.bad(journal) {
					t.Fatalf("quarantined %q", data)
				}
			}
			h.rpc("start", nil, nil)
			after := h.snapshot(got.LastSeq)
			if len(after.Events) == 0 || after.Events[0].Seq != got.LastSeq+1 {
				t.Fatalf("sequence after repair: %+v", after)
			}
			want := h.snapshot(0)
			h.restart(nil)
			if again := h.snapshot(0); len(again.Events) != len(want.Events)+1 || again.LastSeq != want.LastSeq+1 {
				t.Fatalf("second restore: %+v, had %+v", again, want)
			}
		})
	}
}

func TestHostRepairWaitsForQuarantine(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	h.rpc("stop", nil, nil)
	path := filepath.Join(h.dir(), hostEventsFile)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &hostSessionState{m: h.d.hostSessions, dir: h.dir()}
	bad := string(good) + "junk"
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	s.loadJournal([]byte(bad), filepath.Join(h.dir(), "missing", "quarantine"))
	if err := s.record(swarm.HostSessionEvent{Kind: "system"}); err == nil {
		t.Fatal("appended after unrepaired damage")
	}
	if data, _ := os.ReadFile(path); string(data) != bad {
		t.Fatal("damaged bytes dropped without a copy")
	}
}

// Damaged files must not keep a swarm from being put to sleep, stopped or concluded.
func TestHostDamageDoesNotBlockTeardown(t *testing.T) {
	damage := map[string]func(t *testing.T, dir string){
		"NUL tail": func(t *testing.T, dir string) {
			f, err := os.OpenFile(filepath.Join(dir, hostEventsFile), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.Write(make([]byte, 4096))
			if err := errors.Join(err, f.Close()); err != nil {
				t.Fatal(err)
			}
		},
		"middle": func(t *testing.T, dir string) {
			path := filepath.Join(dir, hostEventsFile)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data[1] = 0
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
		},
		"checkpoint": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, hostMetaFile), []byte(`{"swarmId":"`), 0600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, edit := range damage {
		for _, method := range []string{"swarm.sleep", "host.session.stop", "swarm.conclude"} {
			t.Run(name+"/"+method, func(t *testing.T) {
				h := newHostFixture(t)
				h.rpc("start", map[string]any{"harness": "script"}, nil)
				before := h.snapshot(0)
				h.restart(func(dir string) { edit(t, dir) })
				if err := h.client.Call(t.Context(), method, map[string]string{"swarmId": h.id}, nil); err != nil {
					t.Fatal(err)
				}
				if method == "swarm.conclude" {
					return
				}
				got := h.snapshot(0)
				want := swarm.HostSessionSleeping
				if method == "host.session.stop" {
					want = swarm.HostSessionStopped
				}
				if got.State != want || got.SessionID != before.SessionID || got.LastSeq <= before.LastSeq ||
					!slices.ContainsFunc(got.Events, func(e swarm.HostSessionEvent) bool {
						return e.Kind == "system" && strings.Contains(e.Text, "damaged")
					}) {
					t.Fatalf("%s: %+v", method, got)
				}
				if name == "checkpoint" {
					hostQuarantine(t, h.dir(), hostMetaFile)
				}
				h.restart(nil)
				if again := h.snapshot(0); again.State != want || again.SessionID != before.SessionID {
					t.Fatalf("not durable: %+v", again)
				}
			})
		}
	}
}

func TestHostDamagedCheckpointWaitsForUser(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "script"}, nil)
	hostReceive(t, h.f.starts)
	h.restart(func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, hostMetaFile), make([]byte, 512), 0600); err != nil {
			t.Fatal(err)
		}
	})
	h.d.hostSessions.Notify(h.id, "a report")
	if h.running() {
		t.Fatal("a report picked a harness")
	}
	if snap := h.snapshot(0); snap.State != swarm.HostSessionError || snap.Error == "" {
		t.Fatalf("restored: %+v", snap)
	}
	h.rpc("start", map[string]any{"harness": "script"}, nil)
	if got := hostReceive(t, hostReceive(t, h.f.starts).prompts); !strings.Contains(got, "a report") {
		t.Fatalf("report: %q", got)
	}
}

func TestHostStopWithFailingDisk(t *testing.T) {
	h := newHostFixture(t)
	fail, _ := h.breakJournal()
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	fail.Store(true)
	// A directory in its place makes the checkpoint unwritable on every platform.
	meta := filepath.Join(h.dir(), hostMetaFile)
	if err := errors.Join(os.Remove(meta), os.MkdirAll(filepath.Join(meta, "x"), 0700)); err != nil {
		t.Fatal(err)
	}
	stop := func() error {
		return h.client.Call(t.Context(), "host.session.stop", map[string]string{"swarmId": h.id}, nil)
	}
	if err := stop(); err == nil {
		t.Fatal("an unsaved stop reported success")
	}
	if _, ok := h.d.Runner().LookupToken("Bearer " + c.spec.MCPToken); ok || !c.closed.Load() || h.running() {
		t.Fatal("failed write kept the session alive")
	}
	if err := os.RemoveAll(meta); err != nil {
		t.Fatal(err)
	}
	// The journal is still broken, but the checkpoint is enough.
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	h.restart(nil)
	if snap := h.snapshot(0); snap.State != swarm.HostSessionStopped {
		t.Fatalf("stop was lost: %+v", snap)
	}
}

func TestHostCheckpointFailureKeepsPromptAndApproval(t *testing.T) {
	h := newHostFixture(t)
	h.d.hostSessions.saveRetry = 20 * time.Millisecond
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	meta := filepath.Join(h.dir(), hostMetaFile)
	if err := errors.Join(os.Remove(meta), os.MkdirAll(filepath.Join(meta, "x"), 0700)); err != nil {
		t.Fatal(err)
	}
	h.prompt("ask permission", false)
	hostReceive(t, c.prompts)
	snap := h.pending()
	if !strings.Contains(snap.Error, "checkpoint") {
		t.Fatalf("hidden checkpoint failure: %+v", snap)
	}
	h.rpc("permission", map[string]any{"requestId": snap.PendingPermissions[0].RequestID, "optionId": "yes"}, nil)
	if got := hostReceive(t, c.results); got.Outcome.OptionID != "yes" {
		t.Fatalf("approval became %+v", got)
	}
	h.idle()
	if err := os.RemoveAll(meta); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "checkpoint retry", func() bool {
		var saved hostCheckpoint
		data, err := os.ReadFile(meta)
		return err == nil && json.Unmarshal(data, &saved) == nil && saved.State == swarm.HostSessionIdle
	})
	if snap := h.snapshot(0); snap.Error != "" {
		t.Fatalf("stale error: %s", snap.Error)
	}
}

func TestHostCheckpointHeldOpen(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses to replace an open file")
	}
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	f, err := os.Open(filepath.Join(h.dir(), hostMetaFile))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(40*time.Millisecond, func() { _ = f.Close() })
	h.prompt("hello", false)
	if got := hostReceive(t, c.prompts); !strings.HasSuffix(got, "hello") {
		t.Fatalf("prompt: %q", got)
	}
	h.idle()
	if snap := h.snapshot(0); snap.Error != "" {
		t.Fatalf("checkpoint: %s", snap.Error)
	}
}

func TestHostReportsResumeAfterRestart(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	h.prompt("work", false)
	hostReceive(t, c.prompts)
	h.d.hostSessions.Notify(h.id, "before restart")
	h.restart(nil)
	if snap := h.snapshot(0); snap.State != swarm.HostSessionSleeping || h.running() {
		t.Fatalf("restored: %+v", snap)
	}
	h.d.hostSessions.Notify(h.id, "after restart")
	c = hostReceive(t, h.f.starts)
	if got := hostReceive(t, c.prompts); !strings.Contains(got, "before restart\nafter restart") {
		t.Fatalf("reports: %q", got)
	}
	h.idle()

	if _, err := h.client.SleepSwarm(t.Context(), h.id, "", ""); err != nil {
		t.Fatal(err)
	}
	h.restart(nil)
	h.d.hostSessions.Notify(h.id, "asleep")
	if h.running() {
		t.Fatal("a report woke a sleeping swarm")
	}
	// A prompt wakes the swarm before it resumes the session. A report in between must not take the first turn.
	if _, err := h.d.Store().WakeSwarm(h.id); err != nil {
		t.Fatal(err)
	}
	h.d.hostSessions.Notify(h.id, "early")
	if h.running() {
		t.Fatal("a report resumed an explicitly slept session")
	}
	if _, err := h.client.WakeSwarm(t.Context(), h.id, ""); err != nil {
		t.Fatal(err)
	}
	c = hostReceive(t, h.f.starts)
	if got := hostReceive(t, c.prompts); !strings.Contains(got, "asleep\nearly") {
		t.Fatalf("report: %q", got)
	}
	h.idle()

	h.rpc("stop", nil, nil)
	h.restart(nil)
	h.d.hostSessions.Notify(h.id, "stopped")
	if h.running() || h.snapshot(0).State != swarm.HostSessionStopped {
		t.Fatal("a report started a stopped session")
	}
}

func TestHostSnapshotPages(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	h.prompt("work", false)
	hostReceive(t, c.prompts)
	base := h.snapshot(0).LastSeq
	const chunks = 100
	for i := range chunks {
		c.chunk(fmt.Sprintf("%03d", i) + strings.Repeat("x", 100<<10))
	}
	huge := json.RawMessage(`"` + strings.Repeat(`\"`, 9<<20) + `"`) // 18 MiB, over the client's limit
	c.h.SessionUpdate(acp.SessionNotification{Update: acp.SessionUpdate{Kind: acp.UpdateToolCallUpdate,
		ToolCall: &acp.ToolCallUpdate{ToolCallID: "huge", RawOutput: huge}}})

	page := func(p map[string]any) swarm.HostSessionSnapshot {
		t.Helper()
		var snap swarm.HostSessionSnapshot
		h.rpc("snapshot", p, &snap)
		raw, _ := json.Marshal(snap.Events)
		if len(raw) > hostPageBytes+64<<10 || snap.LastSeq != base+chunks+1 {
			t.Fatalf("page of %d bytes, last seq %d", len(raw), snap.LastSeq)
		}
		return snap
	}
	snap := page(nil)
	last := snap.Events[len(snap.Events)-1]
	if !snap.Truncated || last.Seq != snap.LastSeq || last.ToolCallID != "huge" || len(last.RawOutput) > 1<<20 || len(snap.Events) < 20 {
		t.Fatalf("newest page: %d events, truncated %v", len(snap.Events), snap.Truncated)
	}
	want := snap.LastSeq
	for pages := 0; ; pages++ {
		for i := len(snap.Events) - 1; i >= 0; i-- {
			if snap.Events[i].Seq != want {
				t.Fatalf("got event %d, want %d", snap.Events[i].Seq, want)
			}
			want--
		}
		if !snap.Truncated {
			break
		}
		if pages > 10 {
			t.Fatal("paging does not end")
		}
		snap = page(map[string]any{"beforeSeq": snap.Events[0].Seq})
	}
	if want != 0 {
		t.Fatalf("stopped before event %d", want)
	}
	if snap = page(map[string]any{"sinceSeq": base, "beforeSeq": base + 10, "limit": 4}); !snap.Truncated || len(snap.Events) != 4 || snap.Events[0].Seq != base+6 {
		t.Fatalf("limited page: %+v", snap.Truncated)
	}
	if snap = page(map[string]any{"sinceSeq": base + chunks}); snap.Truncated || len(snap.Events) != 1 {
		t.Fatalf("one oversized event: %d, %v", len(snap.Events), snap.Truncated)
	}
	if snap = page(map[string]any{"sinceSeq": base + chunks + 1}); snap.Truncated || snap.Events == nil || len(snap.Events) != 0 {
		t.Fatalf("nothing new: %d, %v", len(snap.Events), snap.Truncated)
	}
	c.finish <- "end_turn"
	h.idle()
	var start swarm.HostSessionSnapshot
	h.rpc("start", nil, &start)
	if !start.Truncated {
		t.Fatal("start returned an unbounded transcript")
	}
	h.rpc("config", map[string]any{"model": "m"}, &start)
	if !start.Truncated {
		t.Fatal("config returned an unbounded transcript")
	}
}

func TestHostSnapshotCountCap(t *testing.T) {
	s := &hostSessionState{}
	for i := range hostPageEvents + 5 {
		s.history = append(s.history, hostRecord{swarm.HostSessionEvent{Seq: int64(i + 1)}, 1})
	}
	if events, truncated := s.page(hostParams{Limit: 1 << 30}); len(events) != hostPageEvents || !truncated || events[0].Seq != 6 {
		t.Fatalf("%d events, truncated %v", len(events), truncated)
	}
}

func TestHostSnapshotsRedactLock(t *testing.T) {
	h := newHostFixture(t)
	events := make(chan swarm.DaemonEvent, 64)
	go func() {
		_ = h.client.StreamEvents(t.Context(), func(ev swarm.DaemonEvent) {
			if ev.Type == "host_session.state" {
				select {
				case events <- ev:
				default:
				}
			}
		})
	}()
	waitFor(t, 5*time.Second, "event stream", func() bool {
		h.d.sseMu.Lock()
		defer h.d.sseMu.Unlock()
		return len(h.d.sseClients) == 1
	})
	lock, err := h.client.AcquireLock(t.Context(), h.id, "me", "me", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	h.lock = lock.LockID
	for _, method := range []string{"start", "config", "snapshot"} {
		var snap swarm.HostSessionSnapshot
		h.rpc(method, map[string]any{"autoApprove": true}, &snap)
		if snap.Lock == nil || snap.Lock.LockID != "" || snap.Lock.ClientID != "me" || snap.Lock.FencingToken != lock.FencingToken {
			t.Fatalf("%s lock: %+v", method, snap.Lock)
		}
	}
	var state struct {
		Lock        *swarm.SwarmLock
		LockOmitted bool
		State       string
	}
	ev := hostReceive(t, events)
	if err := json.Unmarshal(ev.Data, &state); err != nil || state.Lock != nil || !state.LockOmitted || state.State == "" {
		t.Fatalf("state event %s: %v", ev.Data, err)
	}
}

func TestHostStartOnRunningSession(t *testing.T) {
	h := newHostFixture(t)
	cwd := t.TempDir()
	h.rpc("start", map[string]any{"harness": "codex", "cwd": cwd, "autoApprove": true}, nil)
	c := hostReceive(t, h.f.starts)
	for name, value := range map[string]string{"harness": "other", "accountId": "other", "cwd": t.TempDir()} {
		err := h.client.Call(t.Context(), "host.session.start", map[string]any{"swarmId": h.id, name: value, "autoApprove": false}, nil)
		if err == nil || !strings.Contains(err.Error(), "already runs") {
			t.Fatalf("conflicting %s: %v", name, err)
		}
	}
	if !h.snapshot(0).AutoApprovePermissions {
		t.Fatal("a refused start changed the session")
	}
	var snap swarm.HostSessionSnapshot
	h.rpc("start", map[string]any{"harness": "codex", "accountId": "default", "cwd": cwd + string(filepath.Separator), "autoApprove": false}, &snap)
	if snap.AutoApprovePermissions || snap.State != swarm.HostSessionIdle || c.closed.Load() {
		t.Fatalf("start on a running session: %+v", snap)
	}
	h.rpc("start", nil, &snap)
	if snap.AutoApprovePermissions {
		t.Fatal("a plain start changed auto-approval")
	}
}

func TestHostStopIgnoresCorruptLock(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	h.restart(func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "lock.json"), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
	})
	if !c.closed.Load() {
		t.Fatal("daemon left the agent running")
	}
	params, _ := json.Marshal(map[string]string{"swarmId": h.id})
	if err := h.d.hostSessions.Sleep(h.id, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.d.hostSessions.RPC(t.Context(), "host.session.stop", params); err != nil {
		t.Fatal(err)
	}
}

func TestHostForget(t *testing.T) {
	h := newHostFixture(t)
	m := h.d.hostSessions
	m.Forget("unknown")
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	c := hostReceive(t, h.f.starts)
	m.Forget(h.id)
	m.mu.Lock()
	left := len(m.sessions)
	m.mu.Unlock()
	if left != 0 {
		t.Fatal("entry kept")
	}
	waitFor(t, 5*time.Second, "close", c.closed.Load)
	if _, ok := h.d.Runner().LookupToken("Bearer " + c.spec.MCPToken); ok {
		t.Fatal("forgotten session kept its token")
	}
}

func TestHostRepeatedStopSkipsStuckProcess(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex"}, nil)
	h.rpc("stop", nil, nil)
	s, err := h.d.hostSessions.session(h.id)
	if err != nil {
		t.Fatal(err)
	}
	stuck := make(chan struct{})
	_ = s.call(func() error { s.exited = stuck; return nil })
	defer close(stuck)
	begun := time.Now()
	h.rpc("stop", nil, nil)
	if time.Since(begun) > hostCloseWait/2 {
		t.Fatal("waited again for a process that does not exit")
	}
}
