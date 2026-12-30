package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/swarmd"
	"apex/internal/swarm"
)

// fakeSwarmHost is a JSON-RPC swarm host with one swarm, plus the SwarmService half that would talk to it. Its event
// stream goes straight to the SessionManager.
type fakeSwarmHost struct {
	t      *testing.T
	m      *SessionManager
	client *swarm.Client
	closed chan struct{}

	streamMu sync.Mutex // keeps the stream in seq order

	mu      sync.Mutex
	dead    bool
	power   string
	snap    swarm.HostSessionSnapshot
	events  []swarm.HostSessionEvent
	holder  *swarm.SwarmLock // the lock on the host
	tracked *swarm.SwarmLock // the lock this frontend believes it has
	locks   int
	calls   []string
	prompts []string
	before  map[string]func() error              // runs before a method; an error is its result
	after   map[string]func()                    // runs after a method took effect, before its reply
	drop    func(kind string, isEvent bool) bool // loses stream messages
}

const fakeHostID, fakeSwarmID = "host-1", "sw-1"

func newHostedTest(t *testing.T) (*SessionManager, *fakeSwarmHost, *recorder) {
	t.Helper()
	m, _, rec := newTestSessions(t)
	m.lookup = func(id string) (acp.AgentConfig, error) {
		t.Errorf("local harness %q looked up for a hosted thread", id)
		return acp.AgentConfig{}, errors.New("no local child")
	}
	h := &fakeSwarmHost{
		t: t, m: m, closed: make(chan struct{}), power: swarm.PowerStateAwake,
		snap:   swarm.HostSessionSnapshot{SwarmID: fakeSwarmID, State: swarm.HostSessionStopped},
		before: map[string]func() error{}, after: map[string]func(){},
	}
	srv := httptest.NewServer(http.HandlerFunc(h.serve)) // 127.0.0.1
	h.client = swarm.NewClient(swarm.DaemonInfo{URL: srv.URL})
	t.Cleanup(func() { m.Shutdown(); close(h.closed); srv.Close() })
	m.remotes.svc = h
	m.remotes.timing = remoteTiming{
		busyPoll: 10 * time.Millisecond, idlePoll: 40 * time.Millisecond, rpc: 5 * time.Second,
		release: 200 * time.Millisecond, busyRetry: 5 * time.Millisecond,
	}
	return m, h, rec
}

func (h *fakeSwarmHost) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if h.isDead() {
		select {
		case <-r.Context().Done():
		case <-h.closed:
		}
		return
	}
	h.mu.Lock()
	h.calls = append(h.calls, req.Method)
	before, after := h.before[req.Method], h.after[req.Method]
	h.mu.Unlock()
	var out any
	var err error
	if before != nil {
		err = before()
	}
	if err == nil {
		out, err = h.handle(req.Method, req.Params)
	}
	if after != nil {
		after()
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if err != nil {
		var rpcErr *swarm.RPCError
		if !errors.As(err, &rpcErr) {
			rpcErr = &swarm.RPCError{Code: -32000, Message: err.Error()}
		}
		resp["error"] = rpcErr
	} else {
		resp["result"] = out
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *fakeSwarmHost) handle(method string, p map[string]any) (any, error) {
	str := func(k string) string { s, _ := p[k].(string); return s }
	h.mu.Lock()
	state, power := h.snap.State, h.power
	locked := h.holder != nil && h.holder.LockID == str("lockId")
	h.mu.Unlock()
	switch method {
	case "swarm.get":
		return map[string]any{"swarmId": fakeSwarmID, "title": "hosted swarm", "live": true, "powerState": power}, nil
	case "swarm.lock.status":
		h.mu.Lock()
		defer h.mu.Unlock()
		return redactedLock(h.holder), nil
	case "host.session.snapshot":
		since, _ := p["sinceSeq"].(float64)
		return h.snapshot(int64(since)), nil
	}
	if !locked {
		return nil, &swarm.RPCError{Code: -32001, Message: "swarm is locked"}
	}
	ready := func() {
		h.setPower(swarm.PowerStateAwake)
		if state != swarm.HostSessionIdle {
			h.state(swarm.HostSessionStarting)
			h.state(swarm.HostSessionIdle)
		}
	}
	switch method {
	case "host.session.start":
		ready()
		return h.snapshot(0), nil
	case "host.session.prompt":
		if state == swarm.HostSessionBusy {
			return nil, errors.New("host session busy")
		}
		ready()
		h.mu.Lock()
		h.prompts = append(h.prompts, str("text"))
		h.mu.Unlock()
		seq := h.emit(swarm.HostSessionEvent{Kind: "user_message", Text: str("text")}, func(s *swarm.HostSessionSnapshot) { s.State = swarm.HostSessionBusy })
		return map[string]any{"accepted": true, "seq": seq}, nil
	case "host.session.cancel":
		if state == swarm.HostSessionBusy {
			h.finish("cancelled")
		}
	case "host.session.permission":
		h.mu.Lock()
		i := slices.IndexFunc(h.snap.PendingPermissions, func(x swarm.HostPendingPermission) bool { return x.RequestID == str("requestId") })
		h.mu.Unlock()
		if i < 0 {
			return nil, errors.New("unknown host permission request")
		}
		h.emit(swarm.HostSessionEvent{Kind: "permission_resolved", Permission: &swarm.HostPendingPermission{RequestID: str("requestId")}, Text: str("optionId")},
			func(s *swarm.HostSessionSnapshot) { s.PendingPermissions = nil })
	case "host.session.config":
		h.emit(swarm.HostSessionEvent{Kind: "state", Text: state}, func(s *swarm.HostSessionSnapshot) {
			switch {
			case str("model") != "":
				s.Model = str("model")
			case str("mode") != "":
				s.Mode = str("mode")
			case str("configId") == "effort":
				s.Effort = str("value")
			}
		})
		return h.snapshot(0), nil
	default:
		h.t.Errorf("unexpected host call %s", method)
		return nil, errors.New("unexpected")
	}
	return map[string]bool{"ok": true}, nil
}

// redactedLock is a lock as a host shows it: only acquire and heartbeat return the secret lockId.
func redactedLock(lock *swarm.SwarmLock) *swarm.SwarmLock {
	if lock == nil {
		return nil
	}
	l := *lock
	l.LockID = ""
	return &l
}

func (h *fakeSwarmHost) snapshot(since int64) swarm.HostSessionSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.snap
	s.PendingPermissions = slices.Clone(s.PendingPermissions)
	s.Lock = redactedLock(h.holder)
	s.Events = []swarm.HostSessionEvent{}
	for _, ev := range h.events {
		if ev.Seq > since {
			s.Events = append(s.Events, ev)
		}
	}
	return s
}

// emit journals an event and streams it with the state after it, as the daemon does.
func (h *fakeSwarmHost) emit(ev swarm.HostSessionEvent, change func(*swarm.HostSessionSnapshot)) int64 {
	h.streamMu.Lock()
	defer h.streamMu.Unlock()
	h.mu.Lock()
	if change != nil {
		change(&h.snap)
	}
	h.snap.SessionID = "host-session"
	h.snap.LastSeq++
	ev.Seq, ev.Time = h.snap.LastSeq, "2026-01-02T03:04:05Z"
	h.events = append(h.events, ev)
	snap, drop := h.snap, h.drop
	snap.PendingPermissions = slices.Clone(snap.PendingPermissions)
	h.mu.Unlock()
	if drop == nil || !drop(ev.Kind, true) {
		h.m.remoteSessionEvent(fakeHostID, fakeSwarmID, ev)
	}
	if drop == nil || !drop(ev.Kind, false) {
		h.m.remoteSessionState(fakeHostID, snap)
	}
	return ev.Seq
}

func (h *fakeSwarmHost) state(state string) {
	h.emit(swarm.HostSessionEvent{Kind: "state", Text: state}, func(s *swarm.HostSessionSnapshot) { s.State = state })
}

func (h *fakeSwarmHost) chunk(text string) {
	h.emit(swarm.HostSessionEvent{Kind: "agent_chunk", Text: text}, nil)
}

func (h *fakeSwarmHost) finish(reason string) {
	h.emit(swarm.HostSessionEvent{Kind: "turn_done", Text: reason}, func(s *swarm.HostSessionSnapshot) {
		s.State, s.PendingPermissions = swarm.HostSessionIdle, nil
	})
}

func (h *fakeSwarmHost) askPermission(id string) {
	p := swarm.HostPendingPermission{RequestID: id, ToolCallID: "tc", Title: "rm", Options: []swarm.HostPermissionOption{
		{OptionID: "yes", Name: "Yes", Kind: "allow_once"}, {OptionID: "no", Name: "No", Kind: "reject_once"}}}
	h.emit(swarm.HostSessionEvent{Kind: "permission", Permission: &p}, func(s *swarm.HostSessionSnapshot) {
		s.PendingPermissions = append(s.PendingPermissions, p)
	})
}

func (h *fakeSwarmHost) setPower(power string) {
	h.mu.Lock()
	changed := h.power != power
	h.power = power
	h.mu.Unlock()
	if changed {
		h.m.remotePowerChanged(fakeHostID, fakeSwarmID, power)
	}
}

func (h *fakeSwarmHost) sleep() {
	h.setPower(swarm.PowerStateSleeping)
	h.emit(swarm.HostSessionEvent{Kind: "state", Text: "manual"}, func(s *swarm.HostSessionSnapshot) {
		s.State, s.PendingPermissions = swarm.HostSessionSleeping, nil
	})
}

func (h *fakeSwarmHost) set(fn func()) { h.mu.Lock(); defer h.mu.Unlock(); fn() }

func (h *fakeSwarmHost) isDead() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.dead }

func (h *fakeSwarmHost) sent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.prompts)
}

func (h *fakeSwarmHost) count(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (h *fakeSwarmHost) lockedBy() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holder == nil {
		return ""
	}
	return h.holder.ClientID
}

func (h *fakeSwarmHost) newLock(client string) *swarm.SwarmLock {
	h.locks++
	return &swarm.SwarmLock{
		LockID: fmt.Sprintf("lock-%d", h.locks), SwarmID: fakeSwarmID, ClientID: client, ClientLabel: client + " label",
		ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano), TTLSeconds: 60, FencingToken: int64(h.locks),
	}
}

// takeOver gives the lock to another client.
func (h *fakeSwarmHost) takeOver(client string) {
	h.set(func() { h.holder = h.newLock(client) })
}

// The SwarmService half.

func (h *fakeSwarmHost) hostClient(hostID string) (*swarm.Client, SwarmHostProfile, error) {
	if hostID != fakeHostID {
		return nil, SwarmHostProfile{}, fmt.Errorf("unknown host %q", hostID)
	}
	return h.client, SwarmHostProfile{ID: fakeHostID, Name: "Big Box", Mode: "lan"}, nil
}

func (h *fakeSwarmHost) acquireHostLock(ctx context.Context, _, _ string, force bool) (swarm.SwarmLock, error) {
	if h.isDead() {
		<-ctx.Done()
		return swarm.SwarmLock{}, ctx.Err()
	}
	h.mu.Lock()
	if h.holder != nil && h.holder.ClientID != "me" && !force {
		defer h.mu.Unlock()
		return swarm.SwarmLock{}, &swarm.LockedError{Current: *h.holder}
	}
	if h.holder == nil || h.holder.ClientID != "me" {
		h.holder = h.newLock("me")
	}
	h.tracked = h.holder
	lock := *h.holder
	h.mu.Unlock()
	h.m.remoteLockChanged(fakeHostID, fakeSwarmID, &lock, true)
	return lock, nil
}

func (h *fakeSwarmHost) releaseHostLock(ctx context.Context, _, _ string) error {
	h.mu.Lock()
	lock, dead := h.tracked, h.dead
	h.tracked = nil
	h.mu.Unlock()
	if lock == nil {
		return nil
	}
	if dead {
		<-ctx.Done()
		return ctx.Err()
	}
	h.mu.Lock()
	if h.holder != nil && h.holder.LockID == lock.LockID {
		h.holder = nil
	}
	current := h.holder
	h.mu.Unlock()
	h.m.remoteLockChanged(fakeHostID, fakeSwarmID, current, false)
	return nil
}

func (h *fakeSwarmHost) ownedHostLock(string, string) (swarm.SwarmLock, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tracked == nil {
		return swarm.SwarmLock{}, false
	}
	return *h.tracked, true
}

func (h *fakeSwarmHost) hostLockRejected(_, _, lockID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tracked != nil && h.tracked.LockID == lockID {
		h.tracked = nil
	}
}

func attachHosted(t *testing.T, m *SessionManager, force bool) SessionSnapshot {
	t.Helper()
	snap, err := m.AttachHostSession(AttachHostSessionRequest{HostID: fakeHostID, SwarmID: fakeSwarmID, ForceTakeover: force, Harness: "codex", Cwd: "/remote/repo"})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// transcript renders the recorded events, or a snapshot's, with adjacent chunks joined.
func transcript(evs []SessionEvent) string {
	var b strings.Builder
	last := EventKind("")
	for _, ev := range evs {
		switch ev.Kind {
		case EvState:
			continue
		case EvAgentChunk, EvThoughtChunk:
			if ev.Kind != last {
				b.WriteString("|" + string(ev.Kind) + ":")
			}
			b.WriteString(ev.Text)
		default:
			fmt.Fprintf(&b, "|%s:%s%s%s%s%s", ev.Kind, ev.Text, ev.Message, ev.ToolCallID, ev.StopReason, ev.OptionID)
		}
		last = ev.Kind
	}
	return b.String()
}

func waitTranscript(t *testing.T, m *SessionManager, rec *recorder, id, want string) {
	t.Helper()
	var got string
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := m.Snapshot(id)
		if err != nil {
			t.Fatal(err)
		}
		if got = transcript(s.Events); got == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("transcript\n got %s\nwant %s", got, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if live := transcript(rec.threadEvents(id)); live != want {
		t.Fatalf("live stream\n got %s\nwant %s", live, want)
	}
}

func queueTexts(s SessionSnapshot) string {
	var out []string
	for _, q := range s.QueuedPrompts {
		out = append(out, q.Text)
	}
	return strings.Join(out, ",")
}

func waitHosted(t *testing.T, m *SessionManager, id, what string, cond func(SessionSnapshot) bool) SessionSnapshot {
	t.Helper()
	var snap SessionSnapshot
	waitUntil(t, what, func() bool {
		var err error
		if snap, err = m.Snapshot(id); err != nil {
			t.Fatal(err)
		}
		return cond(snap)
	})
	return snap
}

func TestHostedAttachMirrorsAndStarts(t *testing.T) {
	m, h, rec := newHostedTest(t)
	h.emit(swarm.HostSessionEvent{Kind: "user_message", Text: "earlier"}, nil)
	h.chunk("rep")
	h.chunk("ly")
	h.finish("end_turn")
	h.set(func() { h.snap.State = swarm.HostSessionStopped })

	s := attachHosted(t, m, false)
	if s.State != StateIdle || !s.LockOwned || s.SwarmLock == nil || s.LockHolderLabel != "" || s.Title != "hosted swarm" ||
		s.RemoteHostID != fakeHostID || s.RemoteHostName != "Big Box" || s.RemoteSwarmID != fakeSwarmID ||
		s.RemoteNetworkMode != "lan" || s.SwarmPowerState != "awake" || s.SessionID != "host-session" {
		t.Fatalf("attached %+v", s)
	}
	if h.count("host.session.start") != 1 {
		t.Fatal("host session not started")
	}
	waitTranscript(t, m, rec, s.ThreadID, "|user_message:earlier|agent_chunk:reply|turn_complete:end_turn")
	if s.Events[0].Timestamp != "2026-01-02T03:04:05Z" {
		t.Fatalf("host time lost: %s", s.Events[0].Timestamp)
	}
	rosters := rec.allRosters()
	info := rosters[len(rosters)-1].Threads[0]
	if !info.LockOwned || info.RemoteSwarmID != fakeSwarmID || info.SwarmLock == nil {
		t.Fatalf("roster %+v", info)
	}
	// A renewal changes only the expiry, and must reach the roster.
	before := len(rec.allRosters())
	lock, _ := h.ownedHostLock("", "")
	m.remoteLockChanged(fakeHostID, fakeSwarmID, &lock, true)
	if len(rec.allRosters()) != before+1 {
		t.Fatal("renewal not published")
	}
}

func TestHostedAttachViewOnlyThenTakeover(t *testing.T) {
	m, h, _ := newHostedTest(t)
	h.takeOver("other")
	s := attachHosted(t, m, false)
	if s.LockOwned || s.SwarmLock == nil || s.LockHolderLabel != "other label" || s.State != StateStopped {
		t.Fatalf("view-only %+v", s)
	}
	if h.count("host.session.start") != 0 {
		t.Fatal("started without the lock")
	}
	id := s.ThreadID
	_, submitErr := m.SubmitPrompt(id, "x", nil, PromptDeliverySoft)
	for name, err := range map[string]error{
		"prompt": m.SendPrompt(id, "x"), "submit": submitErr, "cancel": m.CancelTurn(id), "model": m.SetModel(id, "m"),
		"mode": m.SetMode(id, "m"), "config": m.SetConfigOption(id, "effort", "low"), "resume queue": m.ResumePromptQueue(id),
		"permission": m.RespondPermission(id, PermissionResponse{RequestID: "p", OptionID: "yes"}),
	} {
		if !errors.Is(err, swarm.ErrSwarmLocked) {
			t.Errorf("%s: %v", name, err)
		}
	}
	h.chunk("still mirrored")
	waitHosted(t, m, id, "mirrored chunk", func(s SessionSnapshot) bool { return strings.Contains(transcript(s.Events), "still mirrored") })

	s = attachHosted(t, m, true)
	if s.ThreadID != id || !s.LockOwned || s.LockHolderLabel != "" || h.lockedBy() != "me" || s.State != StateIdle {
		t.Fatalf("takeover %+v", s)
	}
}

func TestHostedAttachFailureLeavesNothing(t *testing.T) {
	m, h, _ := newHostedTest(t)
	h.before["host.session.snapshot"] = func() error { return errors.New("broken journal") }
	if _, err := m.AttachHostSession(AttachHostSessionRequest{HostID: fakeHostID, SwarmID: fakeSwarmID}); err == nil || !strings.Contains(err.Error(), "broken journal") {
		t.Fatalf("err = %v", err)
	}
	if n := len(m.Roster().Threads); n != 0 || h.lockedBy() != "" {
		t.Fatalf("%d threads left, locked by %q", n, h.lockedBy())
	}
	if _, err := m.AttachHostSession(AttachHostSessionRequest{HostID: "nope", SwarmID: fakeSwarmID}); err == nil {
		t.Fatal("attached to an unknown host")
	}
}

func TestHostedAttachStartFailureStaysAttached(t *testing.T) {
	m, h, _ := newHostedTest(t)
	h.before["host.session.start"] = func() error { return errors.New("no such harness") }
	s := attachHosted(t, m, false)
	if s.State != StateError || !strings.Contains(s.Error, "no such harness") || !s.LockOwned {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestHostedConcurrentAttach(t *testing.T) {
	m, h, _ := newHostedTest(t)
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			s, err := m.AttachHostSession(AttachHostSessionRequest{HostID: fakeHostID, SwarmID: fakeSwarmID, ForceTakeover: i%2 == 0})
			if err != nil {
				t.Error(err)
			}
			ids[i] = s.ThreadID
		})
	}
	wg.Wait()
	if len(slices.Compact(ids)) != 1 || len(m.Roster().Threads) != 1 || h.count("host.session.start") != 1 {
		t.Fatalf("ids %v, %d threads, %d starts", ids, len(m.Roster().Threads), h.count("host.session.start"))
	}
}

func TestHostedSleepingSwarmStaysAsleepUntilPrompt(t *testing.T) {
	m, h, _ := newHostedTest(t)
	h.sleep()
	s := attachHosted(t, m, false)
	if s.SwarmPowerState != "sleeping" || s.State != StateStopped || h.count("host.session.start") != 0 {
		t.Fatalf("woken by attach: %+v", s)
	}
	res, err := m.SubmitPrompt(s.ThreadID, "wake up", nil, PromptDeliverySoft)
	if err != nil || res.Delivery != "sent" {
		t.Fatalf("submit: %+v, %v", res, err)
	}
	waitHosted(t, m, s.ThreadID, "awake and running", func(s SessionSnapshot) bool { return s.SwarmPowerState == "awake" && s.State == StateRunning })
	h.finish("end_turn")
	waitThreadState(t, m, s.ThreadID, StateIdle)
	h.sleep()
	waitHosted(t, m, s.ThreadID, "asleep", func(s SessionSnapshot) bool { return s.SwarmPowerState == "sleeping" && s.State == StateStopped })
}

func TestHostedStreamGapsDuplicatesAndStaleStates(t *testing.T) {
	m, h, rec := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	if err := m.SendPrompt(id, "go"); err != nil {
		t.Fatal(err)
	}
	// Lose two of every three messages.
	var n atomic.Int64
	h.set(func() { h.drop = func(string, bool) bool { return n.Add(1)%3 != 0 } })
	want := "|user_message:go|agent_chunk:"
	for i := range 200 {
		h.chunk(fmt.Sprintf("%d,", i))
		want += fmt.Sprintf("%d,", i)
	}
	h.set(func() { h.drop = nil })
	h.mu.Lock()
	old := slices.Clone(h.events)
	h.mu.Unlock()
	for _, ev := range old { // a replay
		m.remoteSessionEvent(fakeHostID, fakeSwarmID, ev)
	}
	m.remoteSessionState(fakeHostID, swarm.HostSessionSnapshot{SwarmID: fakeSwarmID, State: swarm.HostSessionIdle, Model: "stale", LastSeq: 1})
	if s, _ := m.Snapshot(id); s.State != StateRunning || s.Model == "stale" {
		t.Fatalf("stale state applied: %+v", s)
	}
	for _, status := range []string{"pending", "completed"} {
		h.emit(swarm.HostSessionEvent{Kind: "tool_call", ToolCallID: "tc", ToolTitle: "ls", ToolStatus: status}, nil)
	}
	h.emit(swarm.HostSessionEvent{Kind: "from_the_future"}, nil)
	h.emit(swarm.HostSessionEvent{Kind: "usage", ContextUsed: 7, ContextSize: 100}, func(s *swarm.HostSessionSnapshot) { s.ContextUsed, s.ContextSize = 7, 100 })
	h.finish("end_turn")
	s := waitThreadState(t, m, id, StateIdle)
	if s.ContextUsed != 7 {
		t.Fatalf("usage %d", s.ContextUsed)
	}
	if got, all := transcript(s.Events), want+"|tool_call:tc|turn_complete:end_turn"; got != all {
		t.Fatalf("transcript\n got %s\nwant %s", got, all)
	}
	if got, all := transcript(rec.threadEvents(id)), want+"|tool_call:tc|tool_update:tc|turn_complete:end_turn"; got != all {
		t.Fatalf("live stream\n got %s\nwant %s", got, all)
	}
}

func TestHostedLostFinalEventIsPolled(t *testing.T) {
	m, h, rec := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	if err := m.SendPrompt(id, "go"); err != nil {
		t.Fatal(err)
	}
	h.set(func() { h.drop = func(string, bool) bool { return true } })
	h.finish("end_turn")
	waitThreadState(t, m, id, StateIdle)
	waitTranscript(t, m, rec, id, "|user_message:go|turn_complete:end_turn")
}

func TestHostedReconnectResyncs(t *testing.T) {
	m, h, rec := newHostedTest(t)
	m.remotes.timing.busyPoll, m.remotes.timing.idlePoll = time.Hour, time.Hour
	id := attachHosted(t, m, false).ThreadID
	h.set(func() { h.drop = func(string, bool) bool { return true }; h.power = "sleeping" })
	h.chunk("missed")
	m.remoteHostConnected(fakeHostID)
	waitTranscript(t, m, rec, id, "|agent_chunk:missed")
	waitHosted(t, m, id, "power refresh", func(s SessionSnapshot) bool { return s.SwarmPowerState == "sleeping" })
}

func TestHostedJournalReplaced(t *testing.T) {
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	for range 5 {
		h.chunk("old")
	}
	h.set(func() { h.events, h.snap.LastSeq = nil, 0 })
	h.chunk("new")
	waitHosted(t, m, id, "the new journal", func(s SessionSnapshot) bool { return transcript(s.Events) == "|agent_chunk:new" })
}

func TestHostedPermissionRoundTrip(t *testing.T) {
	m, h, _ := newHostedTest(t)
	// A request that died with its host process: journaled, never resolved, and not in the snapshot.
	h.askPermission("dead")
	h.set(func() { h.snap.PendingPermissions = nil })
	s := attachHosted(t, m, false)
	id := s.ThreadID
	if len(s.PendingPermissions) != 0 {
		t.Fatalf("dead request pending: %+v", s.PendingPermissions)
	}
	if err := m.SendPrompt(id, "go"); err != nil {
		t.Fatal(err)
	}
	h.askPermission("r1")
	s = waitThreadState(t, m, id, StateWaitingPermission)
	if len(s.PendingPermissions) != 1 || s.PendingPermissions[0].RequestID != "r1" || len(s.PendingPermissions[0].Options) != 2 {
		t.Fatalf("pending %+v", s.PendingPermissions)
	}
	if err := m.RespondPermission(id, PermissionResponse{RequestID: "r1", OptionID: "maybe"}); !errors.Is(err, ErrUnknownOption) {
		t.Fatalf("bad option: %v", err)
	}
	if err := m.RespondPermission(id, PermissionResponse{RequestID: "dead", OptionID: "yes"}); !errors.Is(err, ErrUnknownPermission) {
		t.Fatalf("dead request: %v", err)
	}
	if err := m.RespondPermission(id, PermissionResponse{RequestID: "r1", OptionID: "yes", Outcome: "selected"}); err != nil {
		t.Fatal(err)
	}
	s = waitThreadState(t, m, id, StateRunning)
	last := s.Events[len(s.Events)-1]
	if len(s.PendingPermissions) != 0 || last.Kind != EvPermissionResolved || last.OptionID != "yes" || last.Outcome != "selected" {
		t.Fatalf("resolved %+v", last)
	}
}

func TestHostedQueueModes(t *testing.T) {
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	submit := func(text string, mode PromptDeliveryMode, want string) SubmitPromptResult {
		t.Helper()
		res, err := m.SubmitPrompt(id, text, nil, mode)
		if err != nil || res.Delivery != want {
			t.Fatalf("submit %s: %+v, %v", text, res, err)
		}
		return res
	}
	wantSent := func(want ...string) {
		t.Helper()
		waitUntil(t, "prompts "+strings.Join(want, ","), func() bool { return len(h.sent()) >= len(want) })
		if got := h.sent(); !slices.Equal(got, want) {
			t.Fatalf("sent %v, want %v", got, want)
		}
		waitHosted(t, m, id, "running", func(s SessionSnapshot) bool {
			return s.State == StateRunning && strings.Contains(transcript(s.Events), want[len(want)-1])
		})
	}
	submit("one", PromptDeliverySoft, "sent")
	submit("two", PromptDeliverySoft, "queued")
	gone := submit("gone", PromptDeliverySoft, "queued")
	if err := m.SendPrompt(id, "strict"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("SendPrompt while busy: %v", err)
	}
	if item, err := m.RemoveQueuedPrompt(id, gone.QueueID); err != nil || item.Text != "gone" {
		t.Fatalf("remove: %+v, %v", item, err)
	}
	h.finish("end_turn")
	wantSent("one", "two")

	// A steer cancels the turn and goes ahead of soft prompts, which stay queued and then run.
	soft := submit("later", PromptDeliverySoft, "queued")
	submit("steer", PromptDeliveryHard, "steering")
	wantSent("one", "two", "steer")
	if s, _ := m.Snapshot(id); queueTexts(s) != "later" || s.QueuePaused {
		t.Fatalf("queue %q paused=%v", queueTexts(s), s.QueuePaused)
	}
	if err := m.UpdateQueuedPrompt(id, soft.QueueID, PromptDeliveryHard); err != nil {
		t.Fatal(err)
	}
	wantSent("one", "two", "steer", "later")
	submit("now", PromptDeliveryInterrupt, "interrupting")
	wantSent("one", "two", "steer", "later", "now")

	// A user's cancel pauses the queue.
	submit("held", PromptDeliverySoft, "queued")
	if err := m.CancelTurn(id); err != nil {
		t.Fatal(err)
	}
	s := waitThreadState(t, m, id, StateIdle)
	if !s.QueuePaused || queueTexts(s) != "held" {
		t.Fatalf("after cancel: %q paused=%v", queueTexts(s), s.QueuePaused)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(h.sent()); n != 5 {
		t.Fatalf("paused queue sent: %v", h.sent())
	}
	if err := m.ResumePromptQueue(id); err != nil {
		t.Fatal(err)
	}
	wantSent("one", "two", "steer", "later", "now", "held")
	submit("dropped", PromptDeliverySoft, "queued")
	if err := m.ClearPromptQueue(id); err != nil {
		t.Fatal(err)
	}
	h.finish("end_turn")
	waitThreadState(t, m, id, StateIdle)
	if n := len(h.sent()); n != 6 {
		t.Fatalf("cleared prompt sent: %v", h.sent())
	}
}

// The host can be busy with a report turn this thread has not heard of yet.
func TestHostedBusyHostKeepsPrompt(t *testing.T) {
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	var tries atomic.Int64
	h.set(func() {
		h.before["host.session.prompt"] = func() error {
			if tries.Add(1) < 4 {
				return errors.New("host session busy")
			}
			return nil
		}
	})
	res, err := m.SubmitPrompt(id, "patient", nil, PromptDeliverySoft)
	if err != nil || res.Delivery != "queued" {
		t.Fatalf("submit: %+v, %v", res, err)
	}
	waitUntil(t, "delivery", func() bool { return slices.Equal(h.sent(), []string{"patient"}) })
	waitHosted(t, m, id, "empty queue", func(s SessionSnapshot) bool {
		return s.State == StateRunning && len(s.QueuedPrompts) == 0 && !s.QueuePaused
	})
}

func TestHostedPromptFailureIsRecoverable(t *testing.T) {
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	refuse := func() error { return errors.New("disk full") }
	h.set(func() { h.before["host.session.prompt"] = refuse })
	// The caller still has the text, so it must not be queued as well.
	if _, err := m.SubmitPrompt(id, "a", nil, PromptDeliverySoft); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v", err)
	}
	if s, _ := m.Snapshot(id); s.State != StateIdle || len(s.QueuedPrompts) != 0 {
		t.Fatalf("after refusal: %+v", s)
	}
	h.set(func() { delete(h.before, "host.session.prompt") })
	if err := m.SendPrompt(id, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SubmitPrompt(id, "c", nil, PromptDeliverySoft); err != nil {
		t.Fatal(err)
	}
	h.set(func() { h.before["host.session.prompt"] = refuse })
	h.finish("end_turn")
	s := waitHosted(t, m, id, "paused queue", func(s SessionSnapshot) bool { return s.QueuePaused })
	if queueTexts(s) != "c" || !strings.Contains(transcript(s.Events), "disk full") {
		t.Fatalf("queue %q, transcript %s", queueTexts(s), transcript(s.Events))
	}
}

// The reply to a prompt is lost. Whether or not the prompt arrived, it must run once.
func TestHostedUnconfirmedPrompt(t *testing.T) {
	for _, arrived := range []bool{true, false} {
		t.Run(fmt.Sprintf("arrived=%v", arrived), func(t *testing.T) {
			m, h, _ := newHostedTest(t)
			id := attachHosted(t, m, false).ThreadID
			abort := func() { panic(http.ErrAbortHandler) }
			h.set(func() {
				h.drop = func(string, bool) bool { return true }
				h.before["host.session.snapshot"] = func() error { return errors.New("unavailable") }
				if arrived {
					h.after["host.session.prompt"] = abort
				} else {
					h.before["host.session.prompt"] = func() error { abort(); return nil }
				}
			})
			res, err := m.SubmitPrompt(id, "once", nil, PromptDeliverySoft)
			if err != nil || res.Delivery != "queued" {
				t.Fatalf("submit: %+v, %v", res, err)
			}
			if s, _ := m.Snapshot(id); !s.QueuePaused || queueTexts(s) != "once" {
				t.Fatalf("not kept: %+v", s)
			}
			// Nothing may be sent while its fate is unknown.
			if err := m.ResumePromptQueue(id); err != nil {
				t.Fatal(err)
			}
			waitHosted(t, m, id, "paused again", func(s SessionSnapshot) bool { return s.QueuePaused && queueTexts(s) == "once" })
			h.set(func() { clear(h.before); clear(h.after); h.drop = nil })
			if !arrived {
				if err := m.ResumePromptQueue(id); err != nil {
					t.Fatal(err)
				}
			}
			waitHosted(t, m, id, "running", func(s SessionSnapshot) bool { return s.State == StateRunning && len(s.QueuedPrompts) == 0 })
			waitUntil(t, "arrival at the host", func() bool { return len(h.sent()) > 0 })
			h.finish("end_turn")
			waitThreadState(t, m, id, StateIdle)
			if got := h.sent(); !slices.Equal(got, []string{"once"}) {
				t.Fatalf("sent %v", got)
			}
		})
	}
}

func TestHostedLockLossMidTurn(t *testing.T) {
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	if err := m.SendPrompt(id, "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SubmitPrompt(id, "next", nil, PromptDeliverySoft); err != nil {
		t.Fatal(err)
	}
	h.takeOver("other")
	h.set(func() { h.tracked = nil })
	m.remoteLockChanged(fakeHostID, fakeSwarmID, h.holder, false)
	s, _ := m.Snapshot(id)
	if s.LockOwned || s.LockHolderLabel != "other label" || !s.QueuePaused || s.State != StateRunning {
		t.Fatalf("after loss: %+v", s)
	}
	h.finish("end_turn")
	s = waitThreadState(t, m, id, StateIdle)
	if queueTexts(s) != "next" || len(h.sent()) != 1 {
		t.Fatalf("queue %q, sent %v", queueTexts(s), h.sent())
	}
	// A renewal reported after the loss must not restore ownership.
	stale := swarm.SwarmLock{LockID: "lock-1", ExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
	m.remoteLockChanged(fakeHostID, fakeSwarmID, &stale, true)
	if s, _ = m.Snapshot(id); s.LockOwned {
		t.Fatal("stale renewal restored ownership")
	}
}

// The frontend relies on the published roster entry alone, in which a false lockOwned is left out.
func TestHostedLockLossRosterJSON(t *testing.T) {
	m, h, rec := newHostedTest(t)
	attachHosted(t, m, false)
	entry := func() map[string]any {
		all := rec.allRosters()
		raw, err := json.Marshal(all[len(all)-1].Threads[0])
		var out map[string]any
		if err == nil {
			err = json.Unmarshal(raw, &out)
		}
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if e := entry(); e["lockOwned"] != true || e["remoteHostId"] != fakeHostID || e["remoteSwarmId"] != fakeSwarmID {
		t.Fatalf("owned: %v", e)
	}

	h.takeOver("other")
	h.set(func() { h.tracked = nil })
	m.remoteLockChanged(fakeHostID, fakeSwarmID, redactedLock(h.holder), false)
	e := entry()
	lock, _ := e["swarmLock"].(map[string]any)
	if _, ok := e["lockOwned"]; ok || e["lockHolderLabel"] != "other label" || lock["clientId"] != "other" || lock["lockId"] != "" {
		t.Fatalf("taken over: %v", e)
	}

	h.set(func() { h.holder = nil })
	m.remoteLockChanged(fakeHostID, fakeSwarmID, nil, false)
	e = entry()
	for _, k := range []string{"lockOwned", "swarmLock", "lockHolderLabel"} {
		if v, ok := e[k]; ok {
			t.Errorf("unlocked: %s = %v", k, v)
		}
	}
}

// The host is unreachable, so nothing but the clock reports the loss.
func TestHostedLeaseExpiryIsPublished(t *testing.T) {
	m, h, rec := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	h.set(func() { h.dead = true })
	lock, _ := h.ownedHostLock("", "")
	lease := func(d time.Duration) {
		l := lock
		l.ExpiresAt = time.Now().Add(d).UTC().Format(time.RFC3339Nano)
		m.remoteLockChanged(fakeHostID, fakeSwarmID, &l, true)
	}
	roster := func() ThreadInfo { all := rec.allRosters(); return all[len(all)-1].Threads[0] }
	lease(100 * time.Millisecond)
	lease(time.Minute) // a renewal replaces the earlier expiry
	time.Sleep(200 * time.Millisecond)
	if !roster().LockOwned {
		t.Fatal("a renewed lease expired")
	}
	lease(100 * time.Millisecond)
	waitUntil(t, "expiry in the roster", func() bool { return !roster().LockOwned })
	// Only the host can say the swarm is unlocked.
	info := roster()
	if info.SwarmLock == nil || info.SwarmLock.ClientID != "me" || info.RemoteHostID != fakeHostID || info.RemoteSwarmID != fakeSwarmID {
		t.Fatalf("roster %+v", info)
	}
	if s, _ := m.Snapshot(id); s.LockOwned || s.SwarmLock == nil {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestHostedRejectedLockGoesViewOnly(t *testing.T) {
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	h.takeOver("other")
	if err := m.SendPrompt(id, "go"); !errors.Is(err, swarm.ErrSwarmLocked) {
		t.Fatalf("err = %v", err)
	}
	waitHosted(t, m, id, "new holder", func(s SessionSnapshot) bool { return !s.LockOwned && s.LockHolderLabel == "other label" })
	if len(h.sent()) != 0 {
		t.Fatal("prompt accepted under a lost lock")
	}
}

func TestHostedErrorsRedactToken(t *testing.T) {
	const token = "host-bearer"
	m, h, _ := newHostedTest(t)
	info := h.client.Info()
	info.Token = token
	h.client = swarm.NewClient(info)
	fail := func(text string) func() error {
		return func() error { return errors.New(text + ": Bearer " + token) }
	}
	check := func(what string, err error) {
		t.Helper()
		if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[redacted]") {
			t.Errorf("%s: %v", what, err)
		}
	}
	h.set(func() { h.before["swarm.get"] = fail("bad gateway") })
	_, err := m.AttachHostSession(AttachHostSessionRequest{HostID: fakeHostID, SwarmID: fakeSwarmID})
	check("attach", err)
	h.set(func() { delete(h.before, "swarm.get") })

	id := attachHosted(t, m, false).ThreadID
	h.set(func() { h.before["host.session.config"] = fail("host session busy") })
	err = m.SetModel(id, "big")
	check("config", err)
	if !isHostBusy(err) || mayHaveArrived(err) {
		t.Errorf("redaction changed how %v is classified", err)
	}
}

func TestHostedConfig(t *testing.T) {
	m, _, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	if err := errors.Join(m.SetModel(id, "big"), m.SetMode(id, "plan"), m.SetConfigOption(id, "effort", "high")); err != nil {
		t.Fatal(err)
	}
	waitHosted(t, m, id, "config", func(s SessionSnapshot) bool {
		return s.Model == "big" && s.PermissionMode == "plan" && s.Effort == "high"
	})
	if err := m.SetModel(id, " "); err == nil {
		t.Fatal("empty model accepted")
	}
}

func TestHostedStopAndResume(t *testing.T) {
	m, h, rec := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	if err := m.StopThread(id); err != nil {
		t.Fatal(err)
	}
	s, _ := m.Snapshot(id)
	if s.State != StateStopped || s.LockOwned || h.lockedBy() != "" {
		t.Fatalf("stopped %+v, locked by %q", s, h.lockedBy())
	}
	h.chunk("while away")
	time.Sleep(60 * time.Millisecond)
	if s, _ = m.Snapshot(id); strings.Contains(transcript(s.Events), "while away") || s.State != StateStopped {
		t.Fatal("a stopped thread followed the host")
	}
	if h.snapshot(0).State != swarm.HostSessionIdle {
		t.Fatal("stop reached the host session")
	}
	h.sleep()
	if _, err := m.RestartThread(id); err != nil {
		t.Fatal(err)
	}
	s = waitThreadState(t, m, id, StateIdle)
	if !s.LockOwned || s.SwarmPowerState != "awake" {
		t.Fatalf("resumed %+v", s)
	}
	waitTranscript(t, m, rec, id, "|system:detached from the host session; it keeps running on the host|agent_chunk:while away")

	// Resuming never takes the lock by force.
	_ = m.StopThread(id)
	h.takeOver("other")
	if info, err := m.ResumeThread(id); err != nil || info.LockOwned || info.LockHolderLabel != "other label" {
		t.Fatalf("resume under a foreign lock: %+v, %v", info, err)
	}
}

func TestHostedDetachVariants(t *testing.T) {
	for name, end := range map[string]func(*SessionManager, string) error{
		"detach": (*SessionManager).DetachHostSession, "close": (*SessionManager).CloseThread, "archive": (*SessionManager).ArchiveThread,
		"host removed": func(m *SessionManager, _ string) error { m.detachRemoteHost(fakeHostID); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			m, h, _ := newHostedTest(t)
			obs := &hostedObserver{}
			m.SetObserver(obs)
			id := attachHosted(t, m, false).ThreadID
			if err := end(m, id); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "release", func() bool { return h.lockedBy() == "" })
			if len(m.Roster().Threads) != 0 || !slices.Equal(obs.closed, []string{id}) {
				t.Fatalf("roster %+v, closed %v", m.Roster().Threads, obs.closed)
			}
			if h.snapshot(0).State != swarm.HostSessionIdle {
				t.Fatal("the host session was stopped")
			}
			if again := attachHosted(t, m, false); again.ThreadID == id || !again.LockOwned {
				t.Fatalf("reattached as %+v", again)
			}
		})
	}
}

type hostedObserver struct{ closed []string }

func (o *hostedObserver) ThreadClosed(id string)       { o.closed = append(o.closed, id) }
func (o *hostedObserver) ThreadArchived(string)        {}
func (o *hostedObserver) ThreadRenamed(string, string) {}

func TestHostedDeadHostNeverBlocksLifecycle(t *testing.T) {
	quick := func(t *testing.T, what string, fn func()) {
		t.Helper()
		start := time.Now()
		fn()
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("%s took %v", what, d)
		}
	}
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	h.set(func() { h.dead = true })
	quick(t, "stop", func() { _ = m.StopThread(id) })
	if s, _ := m.Snapshot(id); s.State != StateStopped || s.LockOwned {
		t.Fatalf("stopped %+v", s)
	}
	resumed := make(chan error, 1)
	go func() { _, err := m.ResumeThread(id); resumed <- err }()
	waitThreadState(t, m, id, StateStarting)
	quick(t, "detach during a resume", func() { _ = m.DetachHostSession(id) })
	select {
	case err := <-resumed:
		if !errors.Is(err, ErrThreadClosed) {
			t.Fatalf("resume: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("resume is stuck")
	}
	if len(m.Roster().Threads) != 0 {
		t.Fatal("thread left behind")
	}
	h.set(func() { h.dead = false })
	attachHosted(t, m, false)
	h.set(func() { h.dead = true })
	quick(t, "shutdown", m.Shutdown)
}

func TestHostedLateAttachDuringShutdown(t *testing.T) {
	m, h, _ := newHostedTest(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	h.before["host.session.snapshot"] = sync.OnceValue(func() error { close(entered); <-proceed; return nil })
	attached := make(chan error, 1)
	go func() {
		_, err := m.AttachHostSession(AttachHostSessionRequest{HostID: fakeHostID, SwarmID: fakeSwarmID})
		attached <- err
	}()
	<-entered
	m.Shutdown()
	close(proceed)
	if err := <-attached; err == nil {
		t.Fatal("attached during shutdown")
	}
	if by := h.lockedBy(); by != "" {
		t.Fatalf("lock leaked to %q", by)
	}
	if _, err := m.AttachHostSession(AttachHostSessionRequest{HostID: fakeHostID, SwarmID: fakeSwarmID}); !errors.Is(err, ErrShuttingDown) || h.lockedBy() != "" {
		t.Fatalf("after shutdown: %v", err)
	}
}

func TestHostedLocalPathsAreGuarded(t *testing.T) {
	m, h, _ := newHostedTest(t)
	id := attachHosted(t, m, false).ThreadID
	dir := t.TempDir() // exists here too, and is empty
	th, _ := m.get(id)
	h.emit(swarm.HostSessionEvent{Kind: "state"}, func(s *swarm.HostSessionSnapshot) { s.Cwd = dir })
	waitHosted(t, m, id, "cwd", func(s SessionSnapshot) bool { return s.Cwd == dir })

	if files, err := m.ListThreadFiles(id, ""); err != nil || len(files) != 0 {
		t.Errorf("files: %v, %v", files, err)
	}
	if _, err := m.RunShellCommand(id, "echo hi"); !errors.Is(err, errRemoteUnsupported) {
		t.Errorf("shell: %v", err)
	}
	if err := m.SendPromptWithFiles(id, "x", []string{"a.txt"}); !errors.Is(err, errRemoteUnsupported) {
		t.Errorf("files: %v", err)
	}
	if _, err := th.begin(StartSessionRequest{}); !errors.Is(err, errRemoteUnsupported) {
		t.Errorf("begin: %v", err)
	}
	if _, err := th.beginResume(); !errors.Is(err, errRemoteUnsupported) {
		t.Errorf("beginResume: %v", err)
	}
	if _, err := th.beginAutoResume(th.gen, 1); !errors.Is(err, errRemoteUnsupported) {
		t.Errorf("beginAutoResume: %v", err)
	}
	if n := m.ReapIdle(time.Nanosecond); n != 0 {
		t.Errorf("reaped %d", n)
	}
	if n := m.StopWorkspaceThreads(""); n != 0 {
		t.Errorf("stopped %d", n)
	}
	if n := m.MigrateWorkspaceRoot("", dir, t.TempDir()); n != 0 {
		t.Errorf("migrated %d", n)
	}
	if release, err := m.BeginWorkspaceRelocation(""); err != nil {
		t.Errorf("relocation: %v", err)
	} else {
		release()
	}

	// Messages from other threads, idle and while a turn runs.
	for _, running := range []bool{false, true} {
		if running {
			if err := m.SendPrompt(id, "go"); err != nil {
				t.Fatal(err)
			}
		}
		for name, deliver := range map[string]func(SessionEvent, queuedTurn) (string, int, error){"queue": th.deliverIncoming, "steer": th.deliverSteer} {
			if _, _, err := deliver(SessionEvent{}, queuedTurn{prompt: "from a peer"}); !errors.Is(err, errRemoteUnsupported) {
				t.Errorf("%s, running=%v: %v", name, running, err)
			}
		}
		if th.drainSteerNudge() != nil {
			t.Error("drained a steer")
		}
	}
	if !m.postSwarmHITLNotice(id, swarm.HITLMessage{SwarmID: "x", Kind: "question", Body: "hello?"}) {
		t.Error("HITL notice not recorded")
	}
	if got := h.sent(); !slices.Equal(got, []string{"go"}) {
		t.Errorf("host got %v", got)
	}
	if s, _ := m.Snapshot(id); len(s.QueuedPrompts) != 0 {
		t.Errorf("queued %+v", s.QueuedPrompts)
	}

	// Even a thread wrongly marked projectless.
	th.mu.Lock()
	th.scratch = true
	th.mu.Unlock()
	m.drop(th)
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("a local directory was removed: %v", err)
	}
}

func TestHostedThreadsAreNotPersisted(t *testing.T) {
	m, h, _ := newHostedTest(t)
	dir := t.TempDir()
	st := newStateStore(dir, t.Logf)
	m.AttachStore(st)
	id := attachHosted(t, m, false).ThreadID
	h.chunk("secret")
	if err := m.RenameThread(id, "renamed"); err != nil {
		t.Fatal(err)
	}
	st.MarkThreadTranscriptDirty(id)
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	m.AttachStore(st) // must not turn archiving on for it either
	h.chunk("more")
	_ = st.Flush()
	if files, _ := filepath.Glob(filepath.Join(dir, "transcripts", "*")); len(files) != 0 {
		t.Fatalf("transcripts %v", files)
	}
	m.Shutdown()
	st.Close()

	again := newStateStore(dir, t.Logf)
	defer again.Close()
	m2, _, _ := newTestSessions(t)
	m2.AttachStore(again)
	if n := len(m2.Roster().Threads); n != 0 {
		t.Fatalf("restored %d threads", n)
	}
	if info := createThread(t, m2, CreateThreadRequest{Harness: "fake"}); info.ThreadID == id {
		t.Fatalf("id %s was reused", id)
	}
}

// --- End to end ---

type e2eMembers struct{}

func (e2eMembers) Start(context.Context, swarmd.MemberSpec, swarmd.SessionCallbacks) (swarmd.MemberSession, error) {
	return e2eMember{}, nil
}

type e2eMember struct{}

func (e2eMember) Prompt(context.Context, string) (string, error) { return "end_turn", nil }
func (e2eMember) Cancel() error                                  { return nil }
func (e2eMember) Close()                                         {}

type e2eHostSessions struct{ starts atomic.Int64 }

func (f *e2eHostSessions) Start(_ context.Context, spec swarmd.HostSessionSpec, handler acp.Handler) (*swarmd.HostSession, error) {
	n := f.starts.Add(1)
	return &swarmd.HostSession{
		MemberSession: &e2eSession{handler: handler, spec: spec}, ACPSessionID: fmt.Sprintf("acp-%d", n),
		Configure: func(context.Context, string, string) error { return nil },
	}, nil
}

type e2eSession struct {
	handler acp.Handler
	spec    swarmd.HostSessionSpec
}

func (s *e2eSession) Cancel() error { return nil }
func (s *e2eSession) Close()        { s.spec.OnExit(nil) }

func (s *e2eSession) Prompt(ctx context.Context, text string) (string, error) {
	title, status := "read file", "completed"
	block := acp.TextBlock("streamed")
	for _, u := range []acp.SessionUpdate{
		{Kind: acp.UpdateAgentMessageChunk, Chunk: &block},
		{Kind: acp.UpdateToolCall, ToolCall: &acp.ToolCallUpdate{ToolCallID: "tc", Title: &title}},
		{Kind: acp.UpdateToolCallUpdate, ToolCall: &acp.ToolCallUpdate{ToolCallID: "tc", Status: &status}},
	} {
		s.handler.SessionUpdate(acp.SessionNotification{Update: u})
	}
	if strings.HasSuffix(text, "ask") {
		if _, err := s.handler.RequestPermission(ctx, acp.RequestPermissionRequest{
			ToolCall: acp.ToolCallUpdate{ToolCallID: "tc", Title: &title},
			Options:  []acp.PermissionOption{{OptionID: "yes", Kind: acp.OptionAllowOnce}},
		}); err != nil {
			return "", err
		}
	}
	return "end_turn", nil
}

type swarmHostAdder interface {
	AddHost(AddSwarmHostRequest) (SwarmHostStatus, error)
}

func TestHostedThreadEndToEnd(t *testing.T) {
	factory := &e2eHostSessions{}
	d, err := swarmd.New(swarmd.Config{
		WatchdogOptions: fleetTestProbes(),
		StateDir:        t.TempDir(), ListenAddr: "127.0.0.1:0", SessionFactory: e2eMembers{}, HostSessionFactory: factory,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	type frontend struct {
		m      *SessionManager
		svc    *SwarmService
		rec    *recorder
		hostID string
	}
	connect := func() frontend {
		m, _, rec := newTestSessions(t)
		m.lookup = func(string) (acp.AgentConfig, error) {
			t.Error("a local harness was started")
			return acp.AgentConfig{}, errors.New("no local child")
		}
		svc := NewSwarmService(t.TempDir(), nil)
		svc.findBin = func() string { return "" } // never launch a daemon
		t.Cleanup(func() { m.Shutdown(); _ = svc.ServiceShutdown() })
		m.SetSwarmService(svc)
		adder, ok := any(svc).(swarmHostAdder)
		if !ok {
			t.Fatal("SwarmService has no AddHost(AddSwarmHostRequest) (SwarmHostStatus, error)")
		}
		status, err := adder.AddHost(AddSwarmHostRequest{Name: "e2e", URL: d.URL(), Token: d.Info().Token, Mode: "lan"})
		if err != nil {
			t.Fatal(err)
		}
		return frontend{m, svc, rec, status.Profile.ID}
	}
	a := connect()

	var sw swarm.SwarmSnapshot
	host := swarm.NewClient(d.Info())
	if err := host.Call(t.Context(), "swarm.create", map[string]any{"title": "e2e swarm", "autoStart": false, "repoPaths": []string{t.TempDir()}}, &sw); err != nil {
		t.Fatal(err)
	}
	attach := func(f frontend, force bool) SessionSnapshot {
		t.Helper()
		s, err := f.m.AttachHostSession(AttachHostSessionRequest{HostID: f.hostID, SwarmID: sw.SwarmID, ForceTakeover: force, Harness: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := attach(a, false)
	id := s.ThreadID
	if s.State != StateIdle || !s.LockOwned || s.Title != "e2e swarm" || s.RemoteNetworkMode != "lan" {
		t.Fatalf("attached %+v", s)
	}

	// Prompt, chunks, tool call, permission, answer, end of turn.
	if res, err := a.m.SubmitPrompt(id, "please ask", nil, PromptDeliverySoft); err != nil || res.Delivery != "sent" {
		t.Fatalf("submit: %+v, %v", res, err)
	}
	s = waitThreadState(t, a.m, id, StateWaitingPermission)
	if err := a.m.RespondPermission(id, PermissionResponse{RequestID: s.PendingPermissions[0].RequestID, OptionID: "yes", Outcome: "selected"}); err != nil {
		t.Fatal(err)
	}
	waitThreadState(t, a.m, id, StateIdle)
	// A snapshot folds the tool update into its call.
	const before, after = "|user_message:please ask|agent_chunk:streamed|tool_call:tc", "|permission_request:tc|permission_resolved:yes|turn_complete:end_turn"
	s, _ = a.m.Snapshot(id)
	if got := transcript(s.Events); got != before+after {
		t.Fatalf("transcript %s", got)
	}
	if got := transcript(a.rec.threadEvents(id)); got != before+"|tool_update:tc"+after {
		t.Fatalf("live stream %s", got)
	}

	// Contention: a second frontend watches, then takes over, and the first is refused.
	b := connect()
	bs := attach(b, false)
	if bs.LockOwned || bs.LockHolderLabel == "" || bs.State != StateIdle {
		t.Fatalf("second frontend %+v", bs)
	}
	if bs = attach(b, true); !bs.LockOwned {
		t.Fatalf("takeover %+v", bs)
	}
	waitHosted(t, a.m, id, "the takeover", func(s SessionSnapshot) bool { return !s.LockOwned && s.LockHolderLabel != "" })
	if _, err := a.m.SubmitPrompt(id, "refused", nil, PromptDeliverySoft); !errors.Is(err, swarm.ErrSwarmLocked) {
		t.Fatalf("first frontend after takeover: %v", err)
	}
	if err := b.m.SendPrompt(bs.ThreadID, "from b"); err != nil {
		t.Fatal(err)
	}
	waitHosted(t, a.m, id, "the other client's turn", func(s SessionSnapshot) bool {
		return s.State == StateIdle && strings.HasSuffix(transcript(s.Events), "|turn_complete:end_turn") && strings.Contains(transcript(s.Events), "from b")
	})
	waitThreadState(t, b.m, bs.ThreadID, StateIdle)
	if err := b.m.DetachHostSession(bs.ThreadID); err != nil {
		t.Fatal(err)
	}
	if s = attach(a, false); !s.LockOwned || s.ThreadID != id {
		t.Fatalf("reacquired %+v", s)
	}

	// Sleep, then a prompt wakes the swarm.
	if _, err := host.SleepSwarm(t.Context(), sw.SwarmID, "test", s.SwarmLock.LockID); err != nil {
		t.Fatal(err)
	}
	waitHosted(t, a.m, id, "sleep", func(s SessionSnapshot) bool { return s.SwarmPowerState == "sleeping" && s.State == StateStopped })
	starts := factory.starts.Load()
	if res, err := a.m.SubmitPrompt(id, "wake", nil, PromptDeliverySoft); err != nil || res.Delivery != "sent" {
		t.Fatalf("waking submit: %+v, %v", res, err)
	}
	waitHosted(t, a.m, id, "awake", func(s SessionSnapshot) bool {
		return s.SwarmPowerState == "awake" && s.State == StateIdle && strings.Contains(transcript(s.Events), "|user_message:wake")
	})
	if factory.starts.Load() != starts+1 {
		t.Fatal("the host session was not started again")
	}

	// A renewal moves the expiry and reaches the roster.
	expiry := func() string {
		rosters := a.rec.allRosters()
		last := rosters[len(rosters)-1]
		if len(last.Threads) == 0 || last.Threads[0].SwarmLock == nil {
			return ""
		}
		return last.Threads[0].SwarmLock.ExpiresAt
	}
	first := expiry()
	time.Sleep(5 * time.Millisecond)
	if _, err := a.svc.acquireHostLock(t.Context(), a.hostID, sw.SwarmID, false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "renewal in the roster", func() bool { e := expiry(); return e != "" && e != first })

	// Detach and shutdown leave the swarm live, unlocked, and its session running.
	unlocked := func(what string) {
		t.Helper()
		snap, err := d.Store().LoadSwarm(sw.SwarmID)
		lock, lockErr := host.GetLock(t.Context(), sw.SwarmID)
		if err != nil || lockErr != nil || !snap.Live || snap.PowerState != swarm.PowerStateAwake || lock != nil {
			t.Fatalf("after %s: live=%v power=%s lock=%+v (%v, %v)", what, snap.Live, snap.PowerState, lock, err, lockErr)
		}
		var hs swarm.HostSessionSnapshot
		if err := host.Call(t.Context(), "host.session.snapshot", map[string]any{"swarmId": sw.SwarmID}, &hs); err != nil || hs.State != swarm.HostSessionIdle {
			t.Fatalf("after %s: host session %s, %v", what, hs.State, err)
		}
	}
	if err := a.m.DetachHostSession(id); err != nil {
		t.Fatal(err)
	}
	unlocked("detach")
	if s = attach(a, false); s.ThreadID == id || !strings.Contains(transcript(s.Events), "|user_message:please ask") {
		t.Fatalf("reattached %+v", s)
	}
	a.m.Shutdown()
	unlocked("shutdown")
}
