package swarmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	block  atomic.Bool
}

func (f *hostTestFactory) Start(ctx context.Context, spec HostSessionSpec, h acp.Handler) (*HostSession, error) {
	c := &hostTestChild{
		spec: spec, h: h, prompts: make(chan string, 16), results: make(chan acp.RequestPermissionResponse, 16),
		settings: make(chan string, 16),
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
	return &HostSession{MemberSession: c, ACPSessionID: id, Loaded: loaded,
		Configure: func(_ context.Context, id, value string) error { c.settings <- id + "=" + value; return nil },
	}, nil
}

type hostTestChild struct {
	spec              HostSessionSpec
	h                 acp.Handler
	prompts, settings chan string
	results           chan acp.RequestPermissionResponse
	closed, cancelled atomic.Bool
}

func (c *hostTestChild) Close()        { c.closed.Store(true); c.spec.OnExit(nil) }
func (c *hostTestChild) Cancel() error { c.cancelled.Store(true); return nil }

func (c *hostTestChild) Prompt(ctx context.Context, text string) (string, error) {
	c.prompts <- text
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
			// RawMessage distinguishes an absent field from an explicit null.
			if result.StructuredContent != nil || len(result.Content) != 1 || result.Content[0].Type != "text" {
				t.Fatalf("expected text only: %s", raw)
			}
			var posts []swarm.BoardPost
			if err := json.Unmarshal([]byte(result.Content[0].Text), &posts); err != nil || posts == nil || len(posts) != len(tc.want) {
				t.Fatalf("expected JSON array of %d posts: %v, %s", len(tc.want), err, raw)
			}
			for i, post := range posts {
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
		select {
		case <-h.f.starts:
			t.Fatal("late report relaunched ACP")
		default:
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

func TestHostJournalRecoveryAfterRestart(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", nil, nil)
	h.rpc("stop", nil, nil)
	before := h.snapshot(0)
	dir := h.d.cfg.StateDir
	path := filepath.Join(h.d.Store().SwarmDir(h.id), hostEventsFile)
	if err := h.d.Close(); err != nil {
		t.Fatal(err)
	}
	prefix, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	restart := func() {
		h.d, h.client, _ = newTestDaemon(t, newFakeFactory(), func(cfg *Config) { cfg.StateDir = dir; cfg.HostSessionFactory = h.f })
	}
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(string(prefix) + `{"seq":`)
	restart()
	restored := h.snapshot(0)
	if restored.LastSeq != before.LastSeq || len(restored.Events) != len(before.Events) {
		t.Fatalf("lost history: %+v", restored)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != string(prefix) {
		t.Fatalf("prefix changed: %v", err)
	}
	h.rpc("start", nil, nil)
	h.rpc("stop", nil, nil)
	after := h.snapshot(before.LastSeq)
	if len(after.Events) == 0 || after.Events[0].Seq != before.LastSeq+1 {
		t.Fatalf("sequence after repair: %+v", after)
	}
	if err := h.d.Close(); err != nil {
		t.Fatal(err)
	}
	restart()
	if got := h.snapshot(0); got.LastSeq != after.LastSeq {
		t.Fatalf("second restore: %+v", got)
	}
	if err := h.d.Close(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"{\"seq\":\n" + string(prefix), string(prefix) + "{invalid"} {
		write(bad)
		restart()
		if err := h.client.Call(t.Context(), "host.session.snapshot", map[string]string{"swarmId": h.id}, nil); err == nil {
			t.Fatal("accepted corrupt journal")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != bad {
			t.Fatalf("modified corrupt journal: %v", err)
		}
		if err := h.d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
