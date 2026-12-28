package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/internal/reflection"
	"apex/internal/swarm"
)

type mockSwarmDaemon struct {
	server    *httptest.Server
	token     string
	mu        sync.Mutex
	calls     []string
	sseConns  atomic.Int32
	sseDrop   atomic.Bool
	sseEvents chan swarm.DaemonEvent
	done      chan struct{}
	hitlAcked int
	concluded bool
	snap      swarm.SwarmSnapshot
}

func newMockSwarmDaemon(t *testing.T, stateDir string) *mockSwarmDaemon {
	t.Helper()
	m := &mockSwarmDaemon{
		token:     "test-token-12345",
		sseEvents: make(chan swarm.DaemonEvent, 32),
		done:      make(chan struct{}),
		snap: swarm.SwarmSnapshot{
			SwarmID:      "swarm-mock-1",
			Title:        "Mock Swarm",
			Backend:      swarm.BackendApexSwarmd,
			RootThreadID: "t1",
			Live:         true,
			Elastic:      true,
			Members:      []swarm.Member{{Name: "swarm-orch", Role: swarm.RoleSwarmOrchestrator, State: swarm.MemberStateWorking}},
			Posts:        []swarm.BoardPost{{Seq: 1, Agent: "hitl", Text: "hello"}},
			Features:     []swarm.FeatureTask{},
			MergeQueue:   []swarm.MergeRequest{},
		},
	}
	m.sseDrop.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      int64           `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.calls = append(m.calls, req.Method)
		m.mu.Unlock()

		var result any
		switch req.Method {
		case "ping":
			result = map[string]any{"ok": true, "version": "test-1.0", "pid": os.Getpid()}
		case "swarm.list":
			result = []swarm.SwarmSnapshot{m.snap}
		case "swarm.get":
			result = m.snap
		case "swarm.create":
			var p map[string]any
			_ = json.Unmarshal(req.Params, &p)
			cp := m.snap
			if title, ok := p["title"].(string); ok && title != "" {
				cp.Title = title
			}
			if rt, ok := p["rootThreadId"].(string); ok {
				cp.RootThreadID = rt
			}
			result = cp
		case "swarm.request":
			result = swarm.FeatureTask{
				ID:     "feat-001",
				Title:  "New Feature",
				Branch: "swarm/feat-001",
				Status: swarm.FeatureStatusQueued,
			}
		case "swarm.post":
			result = swarm.PostResult{
				Post:        swarm.BoardPost{Seq: 2, Agent: "hitl", Text: "update"},
				WakeTargets: []string{"swarm-orch"},
			}
		case "swarm.board":
			result = m.snap.Posts
		case "swarm.member.log":
			// Return daemon-swarmd MemberLogEntry shape to verify flexible decoding.
			result = []map[string]any{
				{
					"seq":      7,
					"kind":     "tool_call",
					"time":     "2026-12-28T20:00:00Z",
					"summary":  "Ran tests",
					"detail":   "all green",
					"toolName": "run_command",
					"status":   "completed",
				},
			}
		case "swarm.hitl":
			result = []swarm.HITLMessage{
				{Seq: 3, SwarmID: m.snap.SwarmID, From: "swarm-orch", Kind: swarm.HITLKindUpdate, Summary: "Phase 1 done"},
			}
		case "swarm.hitl.ack":
			var p struct {
				UpToSeq int `json:"upToSeq"`
			}
			_ = json.Unmarshal(req.Params, &p)
			m.mu.Lock()
			m.hitlAcked = p.UpToSeq
			m.mu.Unlock()
			result = map[string]any{"ok": true}
		case "watchdog.status":
			result = swarm.HardwareSnapshot{CPUCount: 8, RAMTotalGB: 32, RAMFreeGB: 20, RAMUsedPercent: 37.5, DiskFreeGB: 100}
		case "watchdog.tool.list":
			result = []swarm.HardwareToolRequest{{ID: "hw-001", ToolName: "docker", Status: swarm.ToolRequestPending}}
		case "swarm.conclude":
			m.mu.Lock()
			m.concluded = true
			m.mu.Unlock()
			result = swarm.SwarmMeta{SwarmID: m.snap.SwarmID, Live: false}
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	})

	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		connNum := m.sseConns.Add(1)
		// Drop the very first SSE connection to verify automatic exponential-backoff reconnect.
		if connNum == 1 && m.sseDrop.Load() {
			return
		}

		for {
			select {
			case <-r.Context().Done():
				return
			case <-m.done:
				return
			case ev := <-m.sseEvents:
				fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, string(ev.Data))
				flusher.Flush()
			}
		}
	})

	m.server = httptest.NewServer(mux)
	t.Cleanup(func() {
		close(m.done)
		m.server.CloseClientConnections()
		m.server.Close()
	})

	err := swarm.WriteDaemonInfo(stateDir, swarm.DaemonInfo{
		PID:       os.Getpid(),
		URL:       m.server.URL,
		Token:     m.token,
		Version:   "test-1.0",
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("WriteDaemonInfo: %v", err)
	}
	return m
}

func TestSwarmServiceLiveRPCAndSSE(t *testing.T) {
	stateDir := t.TempDir()
	mock := newMockSwarmDaemon(t, stateDir)
	em := newCaptureEmitter()

	ws := NewWorkspaceRegistry(em)
	sessions := NewSessionManager(em, ws)
	t1 := sessions.newThread("t1", "", "Root Thread")
	sessions.regMu.Lock()
	sessions.threads[t1.id] = t1
	sessions.order = append(sessions.order, t1)
	sessions.regMu.Unlock()

	svc := NewSwarmService(stateDir, em)
	t.Cleanup(func() { _ = svc.ServiceShutdown() })
	sessions.SetSwarmService(svc)

	// Wait for SSE reconnect (connection #2 after #1 is dropped).
	deadline := time.Now().Add(4 * time.Second)
	for mock.sseConns.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if mock.sseConns.Load() < 2 {
		t.Fatalf("expected SSE reconnect (>=2 conns), got %d", mock.sseConns.Load())
	}

	st := svc.DaemonStatus()
	if !st.Running || st.URL != mock.server.URL || st.Version != "test-1.0" {
		t.Fatalf("unexpected DaemonStatus: %+v", st)
	}

	swarms, err := svc.ListSwarms()
	if err != nil || len(swarms) != 1 || swarms[0].SwarmID != "swarm-mock-1" {
		t.Fatalf("ListSwarms: %+v err=%v", swarms, err)
	}
	got, err := svc.GetSwarm("swarm-mock-1")
	if err != nil || got.Title != "Mock Swarm" {
		t.Fatalf("GetSwarm: %+v err=%v", got, err)
	}
	created, err := svc.CreateSwarm(CreateSwarmRequest{Title: "Elastic Test", RootThreadID: "t1"})
	if err != nil || created.Title != "Elastic Test" {
		t.Fatalf("CreateSwarm: %+v err=%v", created, err)
	}
	ft, err := svc.SubmitRequest(SwarmFeatureRequest{SwarmID: "swarm-mock-1", Prompt: "build auth"})
	if err != nil || ft.ID != "feat-001" {
		t.Fatalf("SubmitRequest: %+v err=%v", ft, err)
	}
	postRes, err := svc.PostBoard("swarm-mock-1", "hitl", "update", "general")
	if err != nil || postRes.Post.Seq != 2 {
		t.Fatalf("PostBoard: %+v err=%v", postRes, err)
	}
	posts, err := svc.ReadBoard("swarm-mock-1", 0, 10, nil)
	if err != nil || len(posts) != 1 {
		t.Fatalf("ReadBoard: %+v err=%v", posts, err)
	}
	logs, err := svc.GetMemberLog("swarm-mock-1", "swarm-orch")
	if err != nil || len(logs) != 1 || logs[0].StepIndex != 7 || logs[0].Type != "tool_call" || len(logs[0].ToolNames) != 1 || logs[0].ToolNames[0] != "run_command" {
		t.Fatalf("GetMemberLog normalization failed: %+v err=%v", logs, err)
	}
	hitl, err := svc.ListHITL("swarm-mock-1", false)
	if err != nil || len(hitl) != 1 || hitl[0].Seq != 3 {
		t.Fatalf("ListHITL: %+v err=%v", hitl, err)
	}
	if err := svc.AckHITL("swarm-mock-1", 3); err != nil {
		t.Fatalf("AckHITL: %v", err)
	}
	mock.mu.Lock()
	acked := mock.hitlAcked
	mock.mu.Unlock()
	if acked != 3 {
		t.Fatalf("expected hitlAcked=3, got %d", acked)
	}
	wd, err := svc.GetWatchdogStatus(stateDir)
	if err != nil || wd.CPUCount != 8 {
		t.Fatalf("GetWatchdogStatus: %+v err=%v", wd, err)
	}
	reqs, err := svc.ListToolRequests("swarm-mock-1")
	if err != nil || len(reqs) != 1 || reqs[0].ToolName != "docker" {
		t.Fatalf("ListToolRequests: %+v err=%v", reqs, err)
	}

	// Push SSE events and verify translation + HITL forwarding into root thread t1.
	snapBytes, _ := json.Marshal(mock.snap)
	wdBytes, _ := json.Marshal(swarm.HardwareSnapshot{CPUCount: 12, Throttled: true})
	hitlBytes, _ := json.Marshal(swarm.HITLMessage{
		Seq:       5,
		SwarmID:   "swarm-mock-1",
		From:      "swarm-orch",
		Kind:      swarm.HITLKindUpdate,
		FeatureID: "feat-001",
		Summary:   "Checkpoint ready",
		Body:      "Full **markdown** checkpoint details.",
	})

	mock.sseEvents <- swarm.DaemonEvent{Type: "swarm.updated", Data: snapBytes}
	mock.sseEvents <- swarm.DaemonEvent{Type: "watchdog.updated", Data: wdBytes}
	mock.sseEvents <- swarm.DaemonEvent{Type: "swarm.hitl", Data: hitlBytes}

	em.waitFor(t, EventSwarmChanged, 2*time.Second)
	em.waitFor(t, EventSwarmWatchdog, 2*time.Second)
	em.waitFor(t, EventSwarmHITL, 2*time.Second)

	// Verify HITL notice surfaced on t1 with backwards-compatible Message and structured Swarm* fields.
	var noticeEv *SessionEvent
	noticeDeadline := time.Now().Add(2 * time.Second)
	for noticeEv == nil && time.Now().Before(noticeDeadline) {
		for _, ev := range t1.Snapshot().Events {
			if ev.Kind == EvSystem && ev.Message != "" {
				cp := ev
				noticeEv = &cp
				break
			}
		}
		if noticeEv == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if noticeEv == nil {
		t.Fatalf("expected EvSystem HITL notice on root thread t1, got %+v", t1.Snapshot().Events)
	}
	if noticeEv.SwarmID != "swarm-mock-1" ||
		noticeEv.SwarmFrom != "swarm-orch" ||
		noticeEv.SwarmKind != swarm.HITLKindUpdate ||
		noticeEv.SwarmFeatureID != "feat-001" ||
		noticeEv.SwarmSummary != "Checkpoint ready" ||
		noticeEv.SwarmBody != "Full **markdown** checkpoint details." {
		t.Fatalf("unexpected structured Swarm* fields on HITL notice: %+v", *noticeEv)
	}

	// ConcludeSwarm RPC works.
	meta, err := svc.ConcludeSwarm("swarm-mock-1", "ref-1")
	if err != nil || meta.Live {
		t.Fatalf("ConcludeSwarm: %+v err=%v", meta, err)
	}

	// CRITICAL INVARIANT: ServiceShutdown() must NOT kill or stop apex-swarmd!
	if err := svc.ServiceShutdown(); err != nil {
		t.Fatalf("ServiceShutdown: %v", err)
	}
	info, err := swarm.ReadDaemonInfo(stateDir)
	if err != nil {
		t.Fatalf("swarmd.json should still exist after ServiceShutdown: %v", err)
	}
	if err := swarm.NewClient(info).Ping(context.Background()); err != nil {
		t.Fatalf("mock daemon must still respond after SwarmService.ServiceShutdown: %v", err)
	}
}

func TestSwarmServiceOfflineFallback(t *testing.T) {
	stateDir := t.TempDir()
	local := swarm.NewStore(stateDir)
	meta, err := local.CreateSwarm(swarm.CreateSwarmOpts{Title: "Offline Swarm", RootThreadID: "t9"})
	if err != nil {
		t.Fatalf("CreateSwarm local: %v", err)
	}
	if _, err := local.EnqueueHITL(meta.SwarmID, swarm.HITLMessage{
		From:    "swarm-orch",
		Kind:    swarm.HITLKindUpdate,
		Summary: "Saved offline",
	}); err != nil {
		t.Fatalf("EnqueueHITL local: %v", err)
	}

	svc := NewSwarmService(stateDir, newCaptureEmitter())
	defer svc.ServiceShutdown()

	if st := svc.DaemonStatus(); st.Running {
		t.Fatalf("expected daemon offline, got %+v", st)
	}

	list, err := svc.ListSwarms()
	if err != nil || len(list) != 1 || list[0].SwarmID != meta.SwarmID {
		t.Fatalf("offline ListSwarms: %+v err=%v", list, err)
	}
	got, err := svc.GetSwarm(meta.SwarmID)
	if err != nil || got.Title != "Offline Swarm" {
		t.Fatalf("offline GetSwarm: %+v err=%v", got, err)
	}
	if _, err := svc.PostBoard(meta.SwarmID, "hitl", "offline note", "general"); err != nil {
		t.Fatalf("offline PostBoard: %v", err)
	}
	posts, err := svc.ReadBoard(meta.SwarmID, 0, 10, nil)
	if err != nil || len(posts) != 1 {
		t.Fatalf("offline ReadBoard: %+v err=%v", posts, err)
	}
	hitl, err := svc.ListHITL(meta.SwarmID, false)
	if err != nil || len(hitl) != 1 {
		t.Fatalf("offline ListHITL: %+v err=%v", hitl, err)
	}
	if err := svc.AckHITL(meta.SwarmID, hitl[0].Seq); err != nil {
		t.Fatalf("offline AckHITL: %v", err)
	}
	wd, err := svc.GetWatchdogStatus(stateDir)
	if err != nil || wd.CPUCount < 1 {
		t.Fatalf("offline GetWatchdogStatus: %+v err=%v", wd, err)
	}
	if reqs, err := svc.ListToolRequests(meta.SwarmID); err != nil || reqs == nil {
		t.Fatalf("offline ListToolRequests: %+v err=%v", reqs, err)
	}
	concluded, err := svc.ConcludeSwarm(meta.SwarmID, "ref-offline")
	if err != nil || concluded.Live {
		t.Fatalf("offline ConcludeSwarm: %+v err=%v", concluded, err)
	}
}

func TestSwarmServiceReflections(t *testing.T) {
	stateDir := t.TempDir()
	repoDir := t.TempDir()
	reflDir := filepath.Join(repoDir, ".apex", "reflections")
	if err := os.MkdirAll(reflDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := reflection.NewStore(reflDir)
	entry, err := store.Write(reflection.Reflection{
		SwarmID:          "swarm-ref-1",
		Role:             reflection.RoleSwarmWorker,
		AgentName:        "worker-a",
		Summary:          "Completed slice cleanly",
		WentRight:        []string{"fast test loop"},
		WentWrong:        []string{"missed nil check initially"},
		ToolingProposals: []string{"add vet check"},
	})
	if err != nil {
		t.Fatalf("store.Write: %v", err)
	}

	svc := NewSwarmService(stateDir, newCaptureEmitter())
	defer svc.ServiceShutdown()

	items, err := svc.ListReflections(repoDir, reflection.StatusPending, "swarm-ref-1")
	if err != nil || len(items) != 1 || items[0].ID != entry.ID {
		t.Fatalf("ListReflections: %+v err=%v", items, err)
	}
	stats, err := svc.GetReflectionStats(repoDir)
	if err != nil || stats.Pending != 1 || stats.Total != 1 {
		t.Fatalf("GetReflectionStats: %+v err=%v", stats, err)
	}
	digest, err := svc.GetReflectionDigest(repoDir, reflection.StatusPending, "swarm-ref-1")
	if err != nil || digest == "" {
		t.Fatalf("GetReflectionDigest: len=%d err=%v", len(digest), err)
	}
	consumed, err := svc.ConsumeReflections(repoDir, []string{entry.ID}, false, "cycle-1")
	if err != nil || len(consumed) != 1 || consumed[0].Status != reflection.StatusConsumed {
		t.Fatalf("ConsumeReflections: %+v err=%v", consumed, err)
	}
	stats, err = svc.GetReflectionStats(repoDir)
	if err != nil || stats.Pending != 0 || stats.Consumed != 1 {
		t.Fatalf("GetReflectionStats after consume: %+v err=%v", stats, err)
	}
}
