package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/acp/acptest"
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
	hitlMsgs  []swarm.HITLMessage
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
			m.mu.Lock()
			if m.hitlMsgs != nil {
				result = m.hitlMsgs
			} else {
				result = []swarm.HITLMessage{
					{Seq: 3, SwarmID: m.snap.SwarmID, From: "swarm-orch", Kind: swarm.HITLKindUpdate, Summary: "Phase 1 done"},
				}
			}
			m.mu.Unlock()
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
	// Filter specifically by SwarmSummary because async reconnect flush may also deliver seq=3 ("Phase 1 done").
	var noticeEv *SessionEvent
	noticeDeadline := time.Now().Add(2 * time.Second)
	for noticeEv == nil && time.Now().Before(noticeDeadline) {
		for _, ev := range t1.Snapshot().Events {
			if ev.Kind == EvSystem && ev.SwarmSummary == "Checkpoint ready" {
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
	if cp, err := svc.ArchiveCheckpoint(meta.SwarmID); err != nil || cp.ArchivedHITL != 1 {
		t.Fatalf("offline ArchiveCheckpoint: %+v err=%v", cp, err)
	}
	concluded, err := svc.ConcludeSwarm(meta.SwarmID, "ref-offline")
	if err != nil || concluded.Live || concluded.ArchivePath == "" {
		t.Fatalf("offline ConcludeSwarm: %+v err=%v", concluded, err)
	}
	if activeAfter, err := svc.ListSwarms(); err != nil || len(activeAfter) != 0 {
		t.Fatalf("expected 0 active swarms after conclude, got %+v err=%v", activeAfter, err)
	}
	if archivedAfter, err := svc.ListArchivedSwarms(); err != nil || len(archivedAfter) != 1 || archivedAfter[0].SwarmID != meta.SwarmID {
		t.Fatalf("expected 1 archived swarm after conclude, got %+v err=%v", archivedAfter, err)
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

func countSwarmHITLEvents(snap SessionSnapshot, swarmID string) (swarmSys, a2a, user int) {
	for _, ev := range snap.Events {
		switch ev.Kind {
		case EvSystem:
			if ev.SwarmID == swarmID {
				swarmSys++
			}
		case EvA2AMessage:
			a2a++
		case EvUserMessage:
			user++
		}
	}
	return swarmSys, a2a, user
}

func TestSwarmHITLWakesIdleThread(t *testing.T) {
	repoDir := initGitRepo(t, false)
	m, _, _, rec := newCP5Env(t, repoDir)

	parent := createThread(t, m, CreateThreadRequest{WorkspaceID: "w1", Harness: "fake", Title: "Parent HITL"})
	waitThreadState(t, m, parent.ThreadID, StateIdle)

	stateDir := t.TempDir()
	mock := newMockSwarmDaemon(t, stateDir)
	mock.mu.Lock()
	mock.snap.SwarmID = "swarm-wake-1"
	mock.snap.RootThreadID = parent.ThreadID
	// Disable reconnect flush interference by returning an empty list on swarm.hitl.
	mock.hitlMsgs = []swarm.HITLMessage{}
	mock.mu.Unlock()

	em := newCaptureEmitter()
	svc := NewSwarmService(stateDir, em)
	t.Cleanup(func() { _ = svc.ServiceShutdown() })
	svc.SetSessionManager(m)

	// Wait for SSE connection.
	waitUntil(t, "sse connected", func() bool { return mock.sseConns.Load() >= 2 })

	// Send HITL message via live SSE with seq=42.
	msg := swarm.HITLMessage{
		Seq:       42,
		SwarmID:   "swarm-wake-1",
		From:      "fo-feat-007",
		Kind:      swarm.HITLKindUpdate,
		FeatureID: "feat-007",
		Summary:   "Part 1 ready for review",
		Body:      "All unit tests passed under -race.",
	}
	hitlBytes, _ := json.Marshal(msg)
	mock.sseEvents <- swarm.DaemonEvent{Type: "swarm.hitl", Data: hitlBytes}

	// Idle thread must wake and run exactly 1 turn with the structured HITL prompt.
	waitThreadTurns(t, m, &rec.recorder, parent.ThreadID, 1)

	snap, err := m.Snapshot(parent.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	out := lastAgentChunk(snap)
	for _, want := range []string{
		"Swarm: swarm-wake-1",
		"Kind: update",
		"From: fo-feat-007",
		"Feature: feat-007",
		"Seq: 42",
		"Summary: Part 1 ready for review",
		"All unit tests passed under -race.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("woken turn missing %q in output %q", want, out)
		}
	}

	swarmSys, a2a, user := countSwarmHITLEvents(snap, "swarm-wake-1")
	if swarmSys != 1 || a2a != 0 || user != 0 {
		t.Fatalf("expected 1 EvSystem Swarm bubble, 0 EvA2AMessage, 0 EvUserMessage; got sys=%d a2a=%d user=%d", swarmSys, a2a, user)
	}

	var found *SessionEvent
	for _, ev := range snap.Events {
		if ev.Kind == EvSystem && ev.SwarmID == "swarm-wake-1" {
			cp := ev
			found = &cp
			break
		}
	}
	if found == nil || found.SwarmFrom != "fo-feat-007" || found.SwarmFeatureID != "feat-007" || found.SwarmSummary != "Part 1 ready for review" || found.SwarmBody != "All unit tests passed under -race." {
		t.Fatalf("unexpected Swarm* metadata on woken EvSystem event: %+v", found)
	}

	waitUntil(t, "hitl seq 42 acked", func() bool {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return mock.hitlAcked >= 42
	})
}

func TestSwarmHITLQueuesWhenBusy(t *testing.T) {
	repoDir := initGitRepo(t, false)
	m, _, _, rec := newCP5Env(t, repoDir)

	parent := createThread(t, m, CreateThreadRequest{WorkspaceID: "w1", Harness: "fake", Title: "Busy HITL"})
	waitThreadState(t, m, parent.ThreadID, StateIdle)

	gate := filepath.Join(t.TempDir(), "busy-gate")
	if err := m.SendPrompt(parent.ThreadID, acptest.PrefixWaitFile+gate+":busy-complete"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "parent running busy turn", func() bool {
		s, _ := m.Snapshot(parent.ThreadID)
		return s.State == StateRunning && strings.Contains(lastAgentChunk(s), "waiting")
	})

	posted := m.postSwarmHITLNotice(parent.ThreadID, swarm.HITLMessage{
		Seq:       7,
		SwarmID:   "swarm-busy-1",
		From:      "swarm-orch",
		Kind:      swarm.HITLKindEscalation,
		FeatureID: "feat-007",
		Summary:   "Need approval to merge",
		Body:      "Merge conflict resolved locally.",
	})
	if !posted {
		t.Fatal("expected postSwarmHITLNotice to return true on busy thread")
	}

	// Single Swarm EvSystem bubble should be visible immediately while busy.
	midSnap, _ := m.Snapshot(parent.ThreadID)
	swarmSys, a2a, _ := countSwarmHITLEvents(midSnap, "swarm-busy-1")
	if swarmSys != 1 || a2a != 0 {
		t.Fatalf("expected 1 EvSystem Swarm bubble and 0 EvA2AMessage while busy; got sys=%d a2a=%d", swarmSys, a2a)
	}

	// Release busy turn; queued HITL turn must run automatically as turn 2.
	if err := os.WriteFile(gate, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, &rec.recorder, parent.ThreadID, 2)

	afterSnap, _ := m.Snapshot(parent.ThreadID)
	if !strings.Contains(allAgentText(afterSnap), "Need approval to merge") || !strings.Contains(allAgentText(afterSnap), "Merge conflict resolved locally.") {
		t.Fatalf("queued HITL turn did not execute after busy turn: %q", allAgentText(afterSnap))
	}
	swarmSys, a2a, _ = countSwarmHITLEvents(afterSnap, "swarm-busy-1")
	if swarmSys != 1 || a2a != 0 {
		t.Fatalf("expected exactly 1 EvSystem Swarm bubble and 0 EvA2AMessage after drain; got sys=%d a2a=%d", swarmSys, a2a)
	}
}

func TestSwarmHITLStoppedResumableAndFallbackAndClosed(t *testing.T) {
	t.Run("resumable stopped thread auto-resumes and drains wakeup", func(t *testing.T) {
		repoDir := initGitRepo(t, false)
		m, _, _, rec := newCP5Env(t, repoDir)

		th := createThread(t, m, CreateThreadRequest{WorkspaceID: "w1", Harness: "fake", Title: "Resumable HITL"})
		waitThreadState(t, m, th.ThreadID, StateIdle)

		if err := m.StopThread(th.ThreadID); err != nil {
			t.Fatal(err)
		}
		waitThreadState(t, m, th.ThreadID, StateStopped)

		posted := m.postSwarmHITLNotice(th.ThreadID, swarm.HITLMessage{
			Seq:       11,
			SwarmID:   "swarm-resume-1",
			From:      "swarm-orch",
			Kind:      swarm.HITLKindUpdate,
			FeatureID: "feat-007",
			Summary:   "Woke stopped thread",
			Body:      "Resumed cleanly from HITL.",
		})
		if !posted {
			t.Fatal("expected postSwarmHITLNotice to return true for resumable stopped thread")
		}

		waitThreadTurns(t, m, &rec.recorder, th.ThreadID, 1)
		snap, _ := m.Snapshot(th.ThreadID)
		if !strings.Contains(lastAgentChunk(snap), "Woke stopped thread") || !strings.Contains(lastAgentChunk(snap), "Resumed cleanly from HITL.") {
			t.Fatalf("resumed thread did not drain HITL turn: %q", lastAgentChunk(snap))
		}
		swarmSys, a2a, _ := countSwarmHITLEvents(snap, "swarm-resume-1")
		if swarmSys != 1 || a2a != 0 {
			t.Fatalf("expected 1 EvSystem Swarm bubble and 0 EvA2AMessage after resume; got sys=%d a2a=%d", swarmSys, a2a)
		}
	})

	t.Run("non-resumable stopped thread falls back to single bubble", func(t *testing.T) {
		em := newCaptureEmitter()
		ws := NewWorkspaceRegistry(em)
		m := NewSessionManager(em, ws)
		t1 := m.newThread("t-nonres", "", "No Harness")
		m.regMu.Lock()
		m.threads[t1.id] = t1
		m.order = append(m.order, t1)
		m.regMu.Unlock()

		posted := m.postSwarmHITLNotice(t1.id, swarm.HITLMessage{
			Seq:     1,
			SwarmID: "swarm-fallback-1",
			From:    "swarm-orch",
			Kind:    swarm.HITLKindUpdate,
			Summary: "Fallback notice",
		})
		if !posted {
			t.Fatal("expected fallback postSwarmHITLNotice to return true on non-closed thread")
		}
		snap := t1.Snapshot()
		swarmSys, a2a, _ := countSwarmHITLEvents(snap, "swarm-fallback-1")
		if swarmSys != 1 || a2a != 0 {
			t.Fatalf("expected 1 EvSystem Swarm bubble and 0 EvA2AMessage on fallback; got sys=%d a2a=%d", swarmSys, a2a)
		}
	})

	t.Run("closed thread ignores safely without acking", func(t *testing.T) {
		em := newCaptureEmitter()
		ws := NewWorkspaceRegistry(em)
		m := NewSessionManager(em, ws)
		t1 := m.newThread("t-closed", "", "Closed Thread")
		m.regMu.Lock()
		m.threads[t1.id] = t1
		m.order = append(m.order, t1)
		m.regMu.Unlock()
		if err := m.CloseThread(t1.id); err != nil {
			t.Fatal(err)
		}

		posted := m.postSwarmHITLNotice(t1.id, swarm.HITLMessage{
			Seq:     99,
			SwarmID: "swarm-closed-1",
			From:    "swarm-orch",
			Kind:    swarm.HITLKindUpdate,
			Summary: "Should be ignored",
		})
		if posted {
			t.Fatal("expected postSwarmHITLNotice to return false for closed thread")
		}

		// Also verify deliverHITL unclaims and does not emit EventSwarmHITL on closed thread.
		stateDir := t.TempDir()
		svc := NewSwarmService(stateDir, em)
		t.Cleanup(func() { _ = svc.ServiceShutdown() })
		svc.SetSessionManager(m)
		svc.mu.Lock()
		svc.roots["swarm-closed-1"] = t1.id
		svc.mu.Unlock()
		svc.deliverHITL(swarm.HITLMessage{
			Seq:     99,
			SwarmID: "swarm-closed-1",
			From:    "swarm-orch",
			Kind:    swarm.HITLKindUpdate,
			Summary: "Should unclaim",
		})
		svc.mu.RLock()
		_, stillClaimed := svc.deliveredHITL["swarm-closed-1"][99]
		svc.mu.RUnlock()
		if stillClaimed {
			t.Fatal("expected seq 99 to be unclaimed when thread is closed")
		}
	})
}

func TestSwarmHITLDedupeAndReconnectFlush(t *testing.T) {
	stateDir := t.TempDir()
	token := "dedupe-token-123"
	var (
		mu             sync.Mutex
		hitlAllParams  []bool
		ackedSeqs      []int
		sseConns       atomic.Int32
		sseEvents      = make(chan swarm.DaemonEvent, 16)
		done           = make(chan struct{})
		snap           = swarm.SwarmSnapshot{
			SwarmID:      "swarm-dedupe-1",
			Title:        "Dedupe Swarm",
			RootThreadID: "t-dedupe",
			Live:         true,
		}
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any
		switch req.Method {
		case "ping":
			result = map[string]any{"ok": true, "version": "test-1.0", "pid": os.Getpid()}
		case "swarm.list":
			result = []swarm.SwarmSnapshot{snap}
		case "swarm.hitl":
			var p struct {
				SwarmID string `json:"swarmId"`
				All     bool   `json:"all"`
			}
			_ = json.Unmarshal(req.Params, &p)
			mu.Lock()
			hitlAllParams = append(hitlAllParams, p.All)
			mu.Unlock()
			// Return intentionally unsorted unacked messages to verify ascending seq delivery.
			result = []swarm.HITLMessage{
				{Seq: 12, SwarmID: snap.SwarmID, From: "swarm-orch", Kind: swarm.HITLKindUpdate, Summary: "Msg twelve"},
				{Seq: 10, SwarmID: snap.SwarmID, From: "swarm-orch", Kind: swarm.HITLKindUpdate, Summary: "Msg ten"},
			}
		case "swarm.hitl.ack":
			var p struct {
				UpToSeq int `json:"upToSeq"`
			}
			_ = json.Unmarshal(req.Params, &p)
			mu.Lock()
			ackedSeqs = append(ackedSeqs, p.UpToSeq)
			mu.Unlock()
			result = map[string]any{"ok": true}
		default:
			result = map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		n := sseConns.Add(1)
		if n == 1 || n == 2 {
			// Force reconnects to exercise flushUnackedHITL across multiple reconnects.
			return
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case <-done:
				return
			case ev := <-sseEvents:
				fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, string(ev.Data))
				flusher.Flush()
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		close(done)
		srv.CloseClientConnections()
		srv.Close()
	})
	if err := swarm.WriteDaemonInfo(stateDir, swarm.DaemonInfo{
		PID:       os.Getpid(),
		URL:       srv.URL,
		Token:     token,
		Version:   "test-1.0",
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	em := newCaptureEmitter()
	ws := NewWorkspaceRegistry(em)
	m := NewSessionManager(em, ws)
	t1 := m.newThread("t-dedupe", "", "Dedupe Root")
	m.regMu.Lock()
	m.threads[t1.id] = t1
	m.order = append(m.order, t1)
	m.regMu.Unlock()

	svc := NewSwarmService(stateDir, em)
	t.Cleanup(func() { _ = svc.ServiceShutdown() })
	svc.SetSessionManager(m)

	// Wait until all 3 SSE connections have occurred (flush ran on each reconnect).
	waitUntil(t, "3 sse conns", func() bool { return sseConns.Load() >= 3 })

	// Also push duplicate live SSE events for seq=10 and seq=12.
	for _, seq := range []int{10, 12, 10} {
		b, _ := json.Marshal(swarm.HITLMessage{
			Seq:     seq,
			SwarmID: snap.SwarmID,
			From:    "swarm-orch",
			Kind:    swarm.HITLKindUpdate,
			Summary: fmt.Sprintf("Dup seq %d", seq),
		})
		sseEvents <- swarm.DaemonEvent{Type: "swarm.hitl", Data: b}
	}

	// Wait for both messages to be flushed and acked.
	waitUntil(t, "both hitl seqs delivered and acked", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(ackedSeqs) >= 2 && len(t1.Snapshot().Events) >= 2
	})
	// Give any stray duplicate SSE events time to arrive.
	time.Sleep(150 * time.Millisecond)

	// Verify swarm.hitl was called with all=false.
	mu.Lock()
	allFlags := append([]bool(nil), hitlAllParams...)
	acks := append([]int(nil), ackedSeqs...)
	mu.Unlock()
	if len(allFlags) == 0 {
		t.Fatal("expected swarm.hitl RPC to be called during reconnect flush")
	}
	for _, flag := range allFlags {
		if flag {
			t.Fatalf("expected flushUnackedHITL to call swarm.hitl with all=false, got %v", allFlags)
		}
	}
	if len(acks) != 2 {
		t.Fatalf("expected exactly 2 acks (seq 10 and 12), got %v", acks)
	}

	// Verify ascending delivery order (10 before 12) and exact dedupe (no duplicates).
	var summaries []string
	for _, ev := range t1.Snapshot().Events {
		if ev.Kind == EvSystem && ev.SwarmID == snap.SwarmID {
			summaries = append(summaries, ev.SwarmSummary)
		}
	}
	if len(summaries) != 2 || summaries[0] != "Msg ten" || summaries[1] != "Msg twelve" {
		t.Fatalf("expected [Msg ten, Msg twelve] in ascending order with zero duplicates, got %v", summaries)
	}

	// Verify EventSwarmHITL was emitted exactly twice.
	em.mu.Lock()
	hitlEmitCount := 0
	for _, e := range em.events {
		if e.name == EventSwarmHITL {
			hitlEmitCount++
		}
	}
	em.mu.Unlock()
	if hitlEmitCount != 2 {
		t.Fatalf("expected exactly 2 EventSwarmHITL emissions, got %d", hitlEmitCount)
	}
}
