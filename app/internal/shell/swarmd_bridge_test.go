package shell

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
	"apex/app/internal/swarmd"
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
		mu            sync.Mutex
		hitlAllParams []bool
		ackedSeqs     []int
		sseConns      atomic.Int32
		sseEvents     = make(chan swarm.DaemonEvent, 16)
		done          = make(chan struct{})
		snap          = swarm.SwarmSnapshot{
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

// --- Multi-host ---

type stubMember struct{}

func (stubMember) Prompt(context.Context, string) (string, error) { return "end_turn", nil }
func (stubMember) Cancel() error                                  { return nil }
func (stubMember) Close()                                         {}

type stubMemberFactory struct{}

func (stubMemberFactory) Start(context.Context, swarmd.MemberSpec, swarmd.SessionCallbacks) (swarmd.MemberSession, error) {
	return stubMember{}, nil
}

type stubHostSessionFactory struct{ starts atomic.Int32 }

func (f *stubHostSessionFactory) Start(context.Context, swarmd.HostSessionSpec, acp.Handler) (*swarmd.HostSession, error) {
	f.starts.Add(1)
	return &swarmd.HostSession{MemberSession: stubMember{}, ACPSessionID: "acp-stub"}, nil
}

const testHostToken = "tok-4f1c9a77b2e84d0e"

type testSwarmHost struct {
	d        *swarmd.Daemon
	cfg      swarmd.Config
	client   *swarm.Client
	sessions *stubHostSessionFactory
}

// startTestSwarmHost runs a real daemon. It must only ever listen on loopback.
func startTestSwarmHost(t *testing.T, edit ...func(*swarmd.Config)) *testSwarmHost {
	t.Helper()
	t.Setenv("APEX_LEASE_DIR", t.TempDir()) // its watchdog reads the leases
	h := &testSwarmHost{sessions: &stubHostSessionFactory{}}
	h.cfg = swarmd.Config{
		WatchdogOptions: fleetTestProbes(),
		StateDir:        t.TempDir(), ListenAddr: "127.0.0.1:0", Token: testHostToken, WatchdogInterval: time.Hour,
		SessionFactory: stubMemberFactory{}, HostSessionFactory: h.sessions,
	}
	for _, fn := range edit {
		fn(&h.cfg)
	}
	h.start(t)
	return h
}

func (h *testSwarmHost) start(t *testing.T) {
	t.Helper()
	d, err := swarmd.New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	h.d, h.client = d, swarm.NewClient(d.Info())
}

func (h *testSwarmHost) create(t *testing.T, title string) string {
	t.Helper()
	var snap swarm.SwarmSnapshot
	if err := h.client.Call(t.Context(), "swarm.create", map[string]any{"title": title}, &snap); err != nil {
		t.Fatal(err)
	}
	return snap.SwarmID
}

func (h *testSwarmHost) lock(t *testing.T, swarmID string) *swarm.SwarmLock {
	t.Helper()
	lock, err := h.d.Store().GetLock(swarmID)
	if err != nil {
		t.Fatal(err)
	}
	return lock
}

func newHostTestService(t *testing.T, stateDir string) (*SwarmService, *captureEmitter, *atomic.Int32) {
	t.Helper()
	em := newCaptureEmitter()
	svc := NewSwarmService(stateDir, em)
	launches := &atomic.Int32{}
	svc.mu.Lock()
	svc.ensureFn = func(context.Context, string, string) (*swarm.Client, swarm.DaemonInfo, error) {
		launches.Add(1)
		return nil, swarm.DaemonInfo{}, errors.New("tests never launch apex-swarmd")
	}
	svc.mu.Unlock()
	t.Cleanup(func() { _ = svc.ServiceShutdown() })
	return svc, em, launches
}

func setLockTiming(svc *SwarmService, renew time.Duration, now func() time.Time) {
	svc.locks.mu.Lock()
	defer svc.locks.mu.Unlock()
	svc.locks.renew = renew
	if now != nil {
		svc.locks.now = now
	}
}

type lockNotice struct {
	lockID string
	owned  bool
}

// watchLockNotices records what SessionManager.remoteLockChanged is told, per swarm.
func watchLockNotices(svc *SwarmService) func(swarmID string) []lockNotice {
	var mu sync.Mutex
	seen := map[string][]lockNotice{}
	svc.locks.mu.Lock()
	defer svc.locks.mu.Unlock()
	svc.locks.observe = func(key swarmLockKey, lock *swarm.SwarmLock, owned bool) {
		n := lockNotice{owned: owned}
		if lock != nil {
			n.lockID = lock.LockID
			if n.lockID == "" {
				n.lockID = "holder:" + lock.ClientID
			}
		}
		mu.Lock()
		defer mu.Unlock()
		seen[key.swarmID] = append(seen[key.swarmID], n)
	}
	return func(swarmID string) []lockNotice {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen[swarmID])
	}
}

func lastNotice(notices []lockNotice) lockNotice {
	if len(notices) == 0 {
		return lockNotice{lockID: "no notice"}
	}
	return notices[len(notices)-1]
}

func toldOwned(notices []lockNotice) bool {
	return slices.ContainsFunc(notices, func(n lockNotice) bool { return n.owned })
}

func addTestHost(t *testing.T, svc *SwarmService, name, url string) string {
	t.Helper()
	st, err := svc.AddHost(AddSwarmHostRequest{Name: name, URL: url, Token: testHostToken})
	if err != nil {
		t.Fatalf("AddHost: %v", err)
	}
	return st.Profile.ID
}

func trackedLocks(svc *SwarmService) int {
	svc.locks.mu.Lock()
	defer svc.locks.mu.Unlock()
	return len(svc.locks.held)
}

func changedSnapshots(em *captureEmitter, hostID, swarmID string) []swarm.SwarmSnapshot {
	var out []swarm.SwarmSnapshot
	for _, ev := range em.all() {
		if snap, ok := ev.data.(swarm.SwarmSnapshot); ok && ev.name == EventSwarmChanged &&
			snap.HostID == hostID && snap.SwarmID == swarmID {
			out = append(out, snap)
		}
	}
	return out
}

func lockEvent(t *testing.T, swarmID string, lock *swarm.SwarmLock) swarm.DaemonEvent {
	t.Helper()
	data, err := json.Marshal(map[string]any{"swarmId": swarmID, "lock": lock})
	if err != nil {
		t.Fatal(err)
	}
	return swarm.DaemonEvent{Type: "swarm.lock.changed", Data: data}
}

type proxyGate struct {
	arrived, release chan struct{}
	open             func()
}

// swarmProxy sits in front of a daemon to hold back or fail individual RPC replies.
type swarmProxy struct {
	url   string
	mu    sync.Mutex
	gates map[string]*proxyGate
	down  atomic.Bool

	broken      sync.Map    // RPC method -> fails with 502
	redact      atomic.Bool // withhold lock ids, as hosts may everywhere but acquire and heartbeat
	muteLocks   atomic.Bool // drop swarm.lock.changed
	checkIDs    atomic.Bool
	staleLockID atomic.Int32 // requests carrying a lockId while the swarm was unlocked
}

var lockIDField = regexp.MustCompile(`"lockId":"[^"]*"`)

type sseRewriter struct {
	source  io.ReadCloser
	lines   *bufio.Reader
	rewrite func([]byte) []byte
	pending []byte
}

func (r *sseRewriter) Read(out []byte) (int, error) {
	if len(r.pending) == 0 {
		line, err := r.lines.ReadBytes('\n')
		if len(line) == 0 {
			return 0, err
		}
		r.pending = r.rewrite(line)
	}
	n := copy(out, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *sseRewriter) Close() error { return r.source.Close() }

func newSwarmProxy(t *testing.T, host *testSwarmHost) *swarmProxy {
	t.Helper()
	target, err := url.Parse(host.d.URL())
	if err != nil {
		t.Fatal(err)
	}
	forward := httputil.NewSingleHostReverseProxy(target)
	forward.ErrorLog = log.New(io.Discard, "", 0)
	p := &swarmProxy{gates: map[string]*proxyGate{}}
	forward.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.URL.Path == "/events" {
			resp.Body = &sseRewriter{source: resp.Body, lines: bufio.NewReader(resp.Body), rewrite: func(line []byte) []byte {
				if p.muteLocks.Load() {
					line = bytes.Replace(line, []byte("event: swarm.lock.changed"), []byte("event: muted"), 1)
				}
				if p.redact.Load() {
					line = lockIDField.ReplaceAll(line, []byte(`"lockId":""`))
				}
				return line
			}}
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rpc" {
			forward.ServeHTTP(w, r)
			return
		}
		if p.down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			Method string `json:"method"`
			Params struct {
				SwarmID string `json:"swarmId"`
				LockID  string `json:"lockId"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		if _, broken := p.broken.Load(req.Method); broken {
			http.Error(w, "broken", http.StatusBadGateway)
			return
		}
		if p.checkIDs.Load() && req.Params.LockID != "" {
			if lock, err := host.d.Store().GetLock(req.Params.SwarmID); err != nil || lock == nil {
				p.staleLockID.Add(1)
			}
		}
		if p.redact.Load() && req.Method != "swarm.lock.acquire" && req.Method != "swarm.lock.heartbeat" {
			rec := httptest.NewRecorder()
			forward.ServeHTTP(rec, r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.Code)
			_, _ = w.Write(lockIDField.ReplaceAll(rec.Body.Bytes(), []byte(`"lockId":""`)))
			return
		}
		p.mu.Lock()
		gate := p.gates[req.Method]
		delete(p.gates, req.Method)
		p.mu.Unlock()
		if gate == nil {
			forward.ServeHTTP(w, r)
			return
		}
		// The daemon acts now; the caller hears about it once the gate opens.
		rec := httptest.NewRecorder()
		forward.ServeHTTP(rec, r)
		close(gate.arrived)
		<-gate.release
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	p.url = srv.URL
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return p
}

func (p *swarmProxy) hold(t *testing.T, method string) *proxyGate {
	t.Helper()
	g := &proxyGate{arrived: make(chan struct{}), release: make(chan struct{})}
	g.open = sync.OnceFunc(func() { close(g.release) })
	t.Cleanup(g.open)
	p.mu.Lock()
	p.gates[method] = g
	p.mu.Unlock()
	return g
}

func (g *proxyGate) wait(t *testing.T) {
	t.Helper()
	select {
	case <-g.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("gated RPC never arrived")
	}
}

func TestSwarmHostRegistry(t *testing.T) {
	host := startTestSwarmHost(t)
	host.create(t, "hosted")
	dir := t.TempDir()
	svc, em, launches := newHostTestService(t, dir)
	registry := filepath.Join(dir, swarmHostsFile)
	req := AddSwarmHostRequest{Name: "  Studio  ", URL: host.d.URL() + "/", Token: testHostToken, DefaultRepoPath: "/srv/repo"}
	var shown []any

	tested, err := svc.TestHost(req)
	if err != nil || !tested.Connected || tested.SwarmCount != 1 || tested.Profile.Mode != "lan" || tested.Profile.Name != "Studio" {
		t.Fatalf("TestHost: %+v %v", tested, err)
	}
	if _, err := os.Stat(registry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("TestHost persisted: %v", err)
	}
	added, err := svc.AddHost(req)
	if err != nil || !added.Connected || added.SwarmCount != 1 || !added.Profile.HasToken || added.HostInfo == nil ||
		added.Profile.URL != host.d.URL() {
		t.Fatalf("AddHost: %+v %v", added, err)
	}
	stored, err := os.ReadFile(registry)
	if err != nil || !strings.Contains(string(stored), testHostToken) {
		t.Fatalf("registry: %q %v", stored, err)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(registry); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("registry mode: %v %v", fi.Mode(), err)
		}
	}
	em.waitFor(t, EventSwarmHostsChanged, 5*time.Second)

	for _, bad := range []AddSwarmHostRequest{
		{Name: " ", URL: req.URL, Token: testHostToken},
		{Name: "x", URL: req.URL, Token: testHostToken, Mode: "local"},
		{Name: "x", URL: "http://u:p@127.0.0.1:1", Token: testHostToken},
		{Name: "x", URL: req.URL, Token: ""},
		{Name: "x", URL: req.URL, Token: testHostToken + "-wrong"},
	} {
		if _, err := svc.AddHost(bad); err == nil {
			t.Fatalf("AddHost accepted %+v", bad)
		} else {
			shown = append(shown, err.Error())
		}
		if _, err := svc.TestHost(bad); err == nil {
			t.Fatalf("TestHost accepted %+v", bad)
		}
	}
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway: "+r.Header.Get("Authorization"), http.StatusBadGateway)
	}))
	defer echo.Close()
	_, err = svc.AddHost(AddSwarmHostRequest{Name: "echo", URL: echo.URL, Token: testHostToken})
	if err == nil || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("echoed token: %v", err)
	}
	shown = append(shown, err.Error())
	if after, _ := os.ReadFile(registry); !bytes.Equal(after, stored) {
		t.Fatalf("failed adds changed the registry: %s", after)
	}

	req.Name, req.Mode = "Renamed", "tunnel"
	again, err := svc.AddHost(req)
	if err != nil || again.Profile.ID != added.Profile.ID || again.Profile.Name != "Renamed" || again.Profile.Mode != "tunnel" {
		t.Fatalf("re-add: %+v %v", again, err)
	}
	list := svc.ListHosts()
	if len(list) != 2 || list[0].Profile.ID != localSwarmHostID || list[0].Connected || list[0].Error == "" || !list[1].Connected {
		t.Fatalf("ListHosts: %+v", list)
	}
	info, err := svc.GetHostInfo(added.Profile.ID)
	if err != nil || info.SwarmCount != 1 {
		t.Fatalf("GetHostInfo: %+v %v", info, err)
	}
	shown = append(shown, tested, added, again, list, info)

	for name, call := range map[string]func() error{
		"info":    func() error { _, err := svc.GetHostInfo("nope"); return err },
		"list":    func() error { _, err := svc.ListHostSwarms("nope"); return err },
		"create":  func() error { _, err := svc.CreateSwarmOnHost("nope", CreateSwarmRequest{Title: "x"}); return err },
		"sleep":   func() error { _, err := svc.SleepSwarm("nope", "s"); return err },
		"acquire": func() error { _, err := svc.AcquireSwarmLock("nope", "s", false); return err },
		"release": func() error { return svc.ReleaseSwarmLock("nope", "s") },
		"remove":  func() error { return svc.RemoveHost("nope") },
		"local":   func() error { return svc.RemoveHost(localSwarmHostID) },
		"attach":  func() error { _, err := svc.AttachHostSession(AttachHostSessionRequest{}); return err },
		"detach":  func() error { return svc.DetachHostSession("t1") },
	} {
		if call() == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
	if launches.Load() != 0 {
		t.Fatalf("launched apex-swarmd %d times", launches.Load())
	}

	other, otherEm, _ := newHostTestService(t, dir)
	reloaded := other.ListHosts()
	if len(reloaded) != 2 || reloaded[1].Profile.ID != added.Profile.ID || !reloaded[1].Connected ||
		reloaded[1].Profile.DefaultRepoPath != "/srv/repo" {
		t.Fatalf("reload: %+v", reloaded)
	}
	_ = other.ServiceShutdown()

	if err := svc.RemoveHost(added.Profile.ID); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(registry); strings.Contains(string(after), testHostToken) {
		t.Fatalf("token survived removal: %s", after)
	}
	if list := svc.ListHosts(); len(list) != 1 {
		t.Fatalf("after remove: %+v", list)
	}
	waitUntil(t, "removal published", func() bool {
		var last []SwarmHostStatus
		for _, ev := range em.all() {
			if ev.name == EventSwarmHostsChanged {
				last = ev.data.([]SwarmHostStatus)
			}
		}
		return len(last) == 1
	})

	for _, ev := range append(em.all(), otherEm.all()...) {
		shown = append(shown, ev.data)
	}
	data, err := json.Marshal(shown)
	if err != nil || strings.Contains(string(data), testHostToken) {
		t.Fatalf("token leaked (%v): %s", err, data)
	}
}

func TestSwarmHostRegistryCorrupt(t *testing.T) {
	host := startTestSwarmHost(t)
	for _, content := range []string{`{"version":1,"hosts":[`, `{"version":2,"hosts":[]}`, `{"version":1,"hosts":[{"id":"h"}]}`} {
		dir := t.TempDir()
		path := filepath.Join(dir, swarmHostsFile)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		svc, _, _ := newHostTestService(t, dir)
		if list := svc.ListHosts(); len(list) != 1 || !strings.Contains(list[0].Error, "saved hosts were not loaded") {
			t.Fatalf("ListHosts: %+v", list)
		}
		if _, err := svc.AddHost(AddSwarmHostRequest{Name: "n", URL: host.d.URL(), Token: testHostToken}); err == nil {
			t.Fatalf("AddHost overwrote %q", content)
		}
		if after, _ := os.ReadFile(path); string(after) != content {
			t.Fatalf("registry rewritten: %s", after)
		}
	}
}

func TestSwarmClientIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			id, err := loadSwarmClientID(dir)
			if err != nil {
				t.Error(err)
			}
			ids[i] = id
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] || !strings.HasPrefix(id, "client-") {
			t.Fatalf("ids differ: %v", ids)
		}
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(dir, swarmClientIDFile)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("client id mode: %v %v", fi, err)
		}
	}
	svc, _, launches := newHostTestService(t, dir)
	if st := svc.DaemonStatus(); st.Running || st.ClientID != ids[0] {
		t.Fatalf("offline status: %+v", st)
	}
	if st, err := svc.EnsureDaemon(); err == nil || st.ClientID != ids[0] || launches.Load() != 1 {
		t.Fatalf("EnsureDaemon: %+v %v", st, err)
	}
}

func TestRemoteHostEventsStayRemote(t *testing.T) {
	host := startTestSwarmHost(t, func(cfg *swarmd.Config) { cfg.WatchdogInterval = 20 * time.Millisecond })
	// The host's own root thread happens to share an id with a local one.
	var theirs swarm.SwarmSnapshot
	if err := host.client.Call(t.Context(), "swarm.create", map[string]any{"title": "theirs", "rootThreadId": "t1"}, &theirs); err != nil {
		t.Fatal(err)
	}

	em := newCaptureEmitter()
	sessions := NewSessionManager(em, NewWorkspaceRegistry(em))
	t1 := sessions.newThread("t1", "", "Local Root")
	sessions.regMu.Lock()
	sessions.threads[t1.id] = t1
	sessions.order = append(sessions.order, t1)
	sessions.regMu.Unlock()

	dir := t.TempDir()
	svc, svcEm, _ := newHostTestService(t, dir)
	sessions.SetSwarmService(svc)
	hostID := addTestHost(t, svc, "Studio", host.d.URL())

	mine, err := svc.CreateSwarmOnHost(hostID, CreateSwarmRequest{Title: "mine", RootThreadID: "t1"})
	if err != nil || mine.HostID != hostID || mine.HostName != "Studio" || mine.RootThreadID != "" {
		t.Fatalf("CreateSwarmOnHost: %+v %v", mine, err)
	}
	if got, err := host.d.Store().LoadSwarm(mine.SwarmID); err != nil || got.RootThreadID != "" {
		t.Fatalf("rootThreadId reached the host: %+v %v", got, err)
	}

	waitUntil(t, "remote swarm.updated", func() bool {
		// Repeat: the stream may not be subscribed yet.
		_ = host.client.Call(t.Context(), "swarm.autosleep.set", map[string]any{"swarmId": theirs.SwarmID, "afterSec": 60}, nil)
		return len(changedSnapshots(svcEm, hostID, theirs.SwarmID)) > 0
	})
	for _, snap := range changedSnapshots(svcEm, hostID, theirs.SwarmID) {
		if snap.RootThreadID != "" || snap.HostName != "Studio" {
			t.Fatalf("remote snapshot: %+v", snap)
		}
	}
	hitl, _ := json.Marshal(swarm.HITLMessage{Seq: 1, SwarmID: theirs.SwarmID, Kind: swarm.HITLKindUpdate, Summary: "remote"})
	svc.handleHostEvent(hostID, swarm.DaemonEvent{Type: "swarm.hitl", Data: hitl})
	svc.handleHostEvent(hostID, swarm.DaemonEvent{Type: "watchdog.updated", Data: []byte(`{"cpuCount":99}`)})
	listed, err := svc.ListHostSwarms(hostID)
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListHostSwarms: %+v %v", listed, err)
	}
	for _, snap := range listed {
		if snap.HostID != hostID || snap.HostName != "Studio" || snap.RootThreadID != "" {
			t.Fatalf("listed snapshot: %+v", snap)
		}
	}
	time.Sleep(200 * time.Millisecond) // several remote watchdog ticks

	svc.mu.RLock()
	roots, delivered := len(svc.roots), len(svc.deliveredHITL)
	svc.mu.RUnlock()
	if roots != 0 || delivered != 0 || len(t1.Snapshot().Events) != 0 {
		t.Fatalf("remote state leaked: roots=%d delivered=%d events=%+v", roots, delivered, t1.Snapshot().Events)
	}
	for _, ev := range svcEm.all() {
		if ev.name == EventSwarmHITL || ev.name == EventSwarmWatchdog {
			t.Fatalf("forwarded remote %s: %+v", ev.name, ev.data)
		}
	}

	offline, err := swarm.NewStore(dir).CreateSwarm(swarm.CreateSwarmOpts{Title: "local only"})
	if err != nil {
		t.Fatal(err)
	}
	local, err := svc.ListHostSwarms(localSwarmHostID)
	if err != nil || len(local) != 1 || local[0].SwarmID != offline.SwarmID || local[0].HostID != localSwarmHostID ||
		local[0].HostName != localSwarmHostName {
		t.Fatalf("local list: %+v %v", local, err)
	}
	_ = host.d.Close()
	if got, err := svc.ListHostSwarms(hostID); err == nil {
		t.Fatalf("offline remote served %+v", got)
	}
}

func TestSwarmHostLockLifecycle(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "locked")
	svc, em, _ := newHostTestService(t, t.TempDir())
	setLockTiming(svc, 20*time.Millisecond, nil)
	notices := watchLockNotices(svc)
	hostID := addTestHost(t, svc, "Studio", host.d.URL())
	clientID, label, err := svc.clientIdentity()
	if err != nil {
		t.Fatal(err)
	}

	before := time.Now()
	lock, err := svc.AcquireSwarmLock(hostID, id, false)
	if err != nil || lock.ClientID != clientID || lock.ClientLabel != label || lock.FencingToken == 0 {
		t.Fatalf("acquire: %+v %v", lock, err)
	}
	expires, err := time.Parse(time.RFC3339Nano, lock.ExpiresAt)
	if ttl := time.Duration(lock.TTLSeconds) * time.Second; err != nil || expires.Before(before.Add(ttl)) || expires.After(time.Now().Add(ttl)) {
		t.Fatalf("expiry not in local time: %s %v", lock.ExpiresAt, err)
	}
	first := host.lock(t, id).HeartbeatAt
	waitUntil(t, "renewal", func() bool {
		held, ok := svc.ownedHostLock(hostID, id)
		return ok && host.lock(t, id).HeartbeatAt != first && held.HeartbeatAt != lock.HeartbeatAt
	})
	waitUntil(t, "a notice per renewal", func() bool {
		got := notices(id)
		return len(got) >= 4 && !slices.ContainsFunc(got, func(n lockNotice) bool { return n != lockNotice{lock.LockID, true} })
	})
	waitUntil(t, "snapshot with our lease in local time", func() bool {
		for _, snap := range changedSnapshots(em, hostID, id) {
			if held, ok := svc.ownedHostLock(hostID, id); ok && snap.Lock != nil && snap.Lock.LockID == "" &&
				snap.Lock.ClientID == held.ClientID && snap.Lock.FencingToken == held.FencingToken {
				return true
			}
		}
		return false
	})
	forced, err := svc.AcquireSwarmLock(hostID, id, true)
	if err != nil || forced.LockID != lock.LockID || forced.FencingToken != lock.FencingToken {
		t.Fatalf("takeover of our own lock churned: %+v %v", forced, err)
	}
	if err := svc.ReleaseSwarmLock(hostID, id); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.ownedHostLock(hostID, id); ok || host.lock(t, id) != nil || trackedLocks(svc) != 0 {
		t.Fatalf("release left %+v", host.lock(t, id))
	}
	if err := svc.ReleaseSwarmLock(hostID, id); err != nil {
		t.Fatalf("second release: %v", err)
	}
	waitUntil(t, "release notice", func() bool { return lastNotice(notices(id)) == lockNotice{} })
}

func TestSwarmHostLockContention(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "contended")
	a, aEm, _ := newHostTestService(t, t.TempDir())
	b, _, _ := newHostTestService(t, t.TempDir())
	setLockTiming(a, 20*time.Millisecond, nil)
	setLockTiming(b, 20*time.Millisecond, nil)
	aNotices := watchLockNotices(a)
	onA := addTestHost(t, a, "A", host.d.URL())
	onB := addTestHost(t, b, "B", host.d.URL())

	lockA, err := a.AcquireSwarmLock(onA, id, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.AcquireSwarmLock(onB, id, false)
	var conflict *swarm.LockedError
	if !errors.Is(err, swarm.ErrSwarmLocked) || !errors.As(err, &conflict) || conflict.Current.ClientID != lockA.ClientID ||
		conflict.Current.FencingToken != lockA.FencingToken || conflict.Current.LockID != "" {
		t.Fatalf("contention: %v %+v", err, conflict)
	}
	if _, err := b.SleepSwarm(onB, id); !errors.Is(err, swarm.ErrSwarmLocked) {
		t.Fatalf("sleep past another lock: %v", err)
	}
	lockB, err := b.AcquireSwarmLock(onB, id, true)
	if err != nil || lockB.FencingToken <= lockA.FencingToken || lockB.ClientID == lockA.ClientID {
		t.Fatalf("takeover: %+v %v", lockB, err)
	}
	waitUntil(t, "A to see the loss", func() bool {
		if _, ok := a.ownedHostLock(onA, id); ok || trackedLocks(a) != 0 {
			return false
		}
		snaps := changedSnapshots(aEm, onA, id)
		return len(snaps) > 0 && snaps[len(snaps)-1].Lock != nil && snaps[len(snaps)-1].Lock.LockID == "" &&
			snaps[len(snaps)-1].Lock.ClientID == lockB.ClientID && snaps[len(snaps)-1].Lock.FencingToken == lockB.FencingToken
	})
	time.Sleep(100 * time.Millisecond) // A must not take it back
	if got := host.lock(t, id); got == nil || got.LockID != lockB.LockID {
		t.Fatalf("lock after takeover: %+v", got)
	}
	if _, ok := b.ownedHostLock(onB, id); !ok {
		t.Fatal("B lost its lock")
	}
	if got := lastNotice(aNotices(id)); (got != lockNotice{"holder:" + lockB.ClientID, false}) {
		t.Fatalf("A was last told %+v", got)
	}
}

// A lease can end with no event at all, as expiry does; only reading the host shows it.
func TestSwarmHostReadsUpdateForeignLocks(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "foreign")
	remote, _, _ := newHostTestService(t, t.TempDir())
	remoteNotices := watchLockNotices(remote)
	hostID := addTestHost(t, remote, "Studio", host.d.URL())
	dir := t.TempDir()
	if err := swarm.WriteDaemonInfo(dir, host.d.Info()); err != nil {
		t.Fatal(err)
	}
	local, _, _ := newHostTestService(t, dir)
	localNotices := watchLockNotices(local)

	read := func() {
		t.Helper()
		if _, err := remote.ListHostSwarms(hostID); err != nil {
			t.Fatal(err)
		}
		if _, err := local.GetSwarm(id); err != nil {
			t.Fatal(err)
		}
	}
	// Taken and dropped in the store, so the daemon announces neither.
	theirs, err := host.d.Store().AcquireLock(id, "client-other", "Other", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	read()
	for what, notices := range map[string]func(string) []lockNotice{"remote": remoteNotices, "local": localNotices} {
		if got := lastNotice(notices(id)); (got != lockNotice{"holder:" + theirs.ClientID, false}) {
			t.Fatalf("%s: told %+v", what, got)
		}
	}
	if err := host.d.Store().ReleaseLock(id, theirs.LockID, theirs.ClientID, false); err != nil {
		t.Fatal(err)
	}
	read()
	read()
	for what, notices := range map[string]func(string) []lockNotice{"remote": remoteNotices, "local": localNotices} {
		if got := notices(id); len(got) != 2 || (got[1] != lockNotice{}) {
			t.Fatalf("%s: unchanged reads repeated or the release was missed: %+v", what, got)
		}
	}

	// A reply older than the latest notice is dropped.
	mark := remote.lockReadMark()
	remote.handleHostEvent(hostID, lockEvent(t, id, &theirs))
	remote.observeReadLock(hostID, id, nil, mark)
	if got := lastNotice(remoteNotices(id)); (got != lockNotice{theirs.LockID, false}) {
		t.Fatalf("stale read applied: %+v", got)
	}
}

func TestSwarmHostLateRepliesKeepNewerHolder(t *testing.T) {
	host := startTestSwarmHost(t)
	proxy := newSwarmProxy(t, host)
	a, _, _ := newHostTestService(t, t.TempDir())
	b, _, _ := newHostTestService(t, t.TempDir())
	notices := watchLockNotices(a)
	onA := addTestHost(t, a, "A", proxy.url)
	onB := addTestHost(t, b, "B", host.d.URL())
	list := func() chan error {
		done := make(chan error, 1)
		go func() {
			_, err := a.ListHostSwarms(onA)
			done <- err
		}()
		return done
	}
	holds := func(what, id string, lock swarm.SwarmLock) {
		t.Helper()
		time.Sleep(80 * time.Millisecond)
		if got := lastNotice(notices(id)); (got != lockNotice{"holder:" + lock.ClientID, false}) {
			t.Fatalf("%s: told %+v", what, got)
		}
	}
	told := func(id string, lock swarm.SwarmLock) {
		t.Helper()
		waitUntil(t, "takeover notice", func() bool { return lastNotice(notices(id)) == lockNotice{"holder:" + lock.ClientID, false} })
	}

	id := host.create(t, "read before takeover")
	gate := proxy.hold(t, "swarm.list")
	read := list()
	gate.wait(t)
	theirs, err := b.AcquireSwarmLock(onB, id, false)
	if err != nil {
		t.Fatal(err)
	}
	told(id, theirs)
	gate.open()
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	holds("read answered late", id, theirs)

	id = host.create(t, "release overtaken")
	if _, err := a.AcquireSwarmLock(onA, id, false); err != nil {
		t.Fatal(err)
	}
	gate = proxy.hold(t, "swarm.lock.release")
	released := make(chan error, 1)
	go func() { released <- a.ReleaseSwarmLock(onA, id) }()
	gate.wait(t)
	if theirs, err = b.AcquireSwarmLock(onB, id, false); err != nil {
		t.Fatal(err)
	}
	told(id, theirs)
	gate.open()
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	holds("release answered late", id, theirs)

	id = host.create(t, "read during acquire")
	gate = proxy.hold(t, "swarm.lock.acquire")
	acquired := make(chan error, 1)
	go func() {
		_, err := a.AcquireSwarmLock(onA, id, false)
		acquired <- err
	}()
	gate.wait(t)
	if err := <-list(); err != nil {
		t.Fatal(err)
	}
	gate.open()
	if err := <-acquired; err != nil {
		t.Fatal(err)
	}
	if got := notices(id); slices.ContainsFunc(got, func(n lockNotice) bool { return !n.owned }) {
		t.Fatalf("a read during our acquire was applied: %+v", got)
	}
}

func TestSwarmHostLockLateEvents(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "late")
	svc, _, _ := newHostTestService(t, t.TempDir())
	hostID := addTestHost(t, svc, "Studio", host.d.URL())
	lock, err := svc.AcquireSwarmLock(hostID, id, false)
	if err != nil {
		t.Fatal(err)
	}
	older := lock
	older.LockID, older.FencingToken = "lock-older", lock.FencingToken-1
	svc.handleHostEvent(hostID, lockEvent(t, id, &older))
	first := host.lock(t, id).HeartbeatAt
	svc.handleHostEvent(hostID, lockEvent(t, id, nil))
	// A release notice for an earlier lease only prompts a renewal, which the host still accepts.
	waitUntil(t, "renewal after a release notice", func() bool { return host.lock(t, id).HeartbeatAt != first })
	if held, ok := svc.ownedHostLock(hostID, id); !ok || held.LockID != lock.LockID {
		t.Fatalf("late events dropped the lock: %+v %v", held, ok)
	}

	svc.hostLockRejected(hostID, id, "lock-older")
	if _, ok := svc.ownedHostLock(hostID, id); !ok {
		t.Fatal("rejection of another lock dropped ours")
	}
	newer := lock
	newer.LockID, newer.FencingToken = "lock-newer", lock.FencingToken+1
	svc.handleHostEvent(hostID, lockEvent(t, id, &newer))
	if _, ok := svc.ownedHostLock(hostID, id); ok || trackedLocks(svc) != 0 {
		t.Fatal("a newer lease did not take ours")
	}

	if _, err := svc.AcquireSwarmLock(hostID, id, false); err != nil {
		t.Fatal(err)
	}
	held, _ := svc.ownedHostLock(hostID, id)
	svc.hostLockRejected(hostID, id, held.LockID)
	if _, ok := svc.ownedHostLock(hostID, id); ok || trackedLocks(svc) != 0 {
		t.Fatal("rejected lock still tracked")
	}
}

func TestSwarmHostLockLateReplies(t *testing.T) {
	host := startTestSwarmHost(t)
	proxy := newSwarmProxy(t, host)
	a, _, _ := newHostTestService(t, t.TempDir())
	b, _, _ := newHostTestService(t, t.TempDir())
	setLockTiming(a, 20*time.Millisecond, nil)
	notices := watchLockNotices(a)
	onA := addTestHost(t, a, "A", proxy.url)
	onB := addTestHost(t, b, "B", host.d.URL())
	stays := func(what, id string, owned bool) {
		t.Helper()
		time.Sleep(80 * time.Millisecond)
		if _, ok := a.ownedHostLock(onA, id); ok != owned {
			t.Fatalf("%s: owned=%v", what, ok)
		}
	}

	id := host.create(t, "release")
	if _, err := a.AcquireSwarmLock(onA, id, false); err != nil {
		t.Fatal(err)
	}
	gate := proxy.hold(t, "swarm.lock.heartbeat")
	gate.wait(t)
	if err := a.ReleaseSwarmLock(onA, id); err != nil {
		t.Fatal(err)
	}
	gate.open()
	stays("heartbeat after release", id, false)
	if got := lastNotice(notices(id)); (got != lockNotice{}) {
		t.Fatalf("heartbeat after release: last told %+v", got)
	}

	id = host.create(t, "takeover")
	if _, err := a.AcquireSwarmLock(onA, id, false); err != nil {
		t.Fatal(err)
	}
	gate = proxy.hold(t, "swarm.lock.heartbeat")
	gate.wait(t)
	winner, err := b.AcquireSwarmLock(onB, id, true)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "takeover seen", func() bool { return lastNotice(notices(id)) == lockNotice{"holder:" + winner.ClientID, false} })
	gate.open()
	stays("heartbeat after takeover", id, false)
	if got := lastNotice(notices(id)); (got != lockNotice{"holder:" + winner.ClientID, false}) {
		t.Fatalf("heartbeat after takeover: last told %+v", got)
	}

	type result struct {
		lock swarm.SwarmLock
		err  error
	}
	acquire := func(id string) chan result {
		out := make(chan result, 1)
		go func() {
			lock, err := a.AcquireSwarmLock(onA, id, false)
			out <- result{lock, err}
		}()
		return out
	}

	id = host.create(t, "release during acquire")
	gate = proxy.hold(t, "swarm.lock.acquire")
	pending := acquire(id)
	gate.wait(t)
	if err := a.ReleaseSwarmLock(onA, id); err != nil {
		t.Fatal(err)
	}
	gate.open()
	if got := <-pending; got.err == nil {
		t.Fatalf("acquire survived a release: %+v", got.lock)
	}
	if lock := host.lock(t, id); lock != nil || trackedLocks(a) != 0 || toldOwned(notices(id)) {
		t.Fatalf("lock left behind: %+v %+v", lock, notices(id))
	}

	id = host.create(t, "event before reply")
	gate = proxy.hold(t, "swarm.lock.acquire")
	pending = acquire(id)
	gate.wait(t)
	a.handleHostEvent(onA, lockEvent(t, id, host.lock(t, id)))
	gate.open()
	if got := <-pending; got.err != nil {
		t.Fatal(got.err)
	}
	stays("event before the acquire reply", id, true)
	if got := notices(id); slices.ContainsFunc(got, func(n lockNotice) bool { return !n.owned }) {
		t.Fatalf("told we lost a lock we were acquiring: %+v", got)
	}

	id = host.create(t, "overtaken acquire")
	gate = proxy.hold(t, "swarm.lock.acquire")
	pending = acquire(id)
	gate.wait(t)
	taken, err := b.AcquireSwarmLock(onB, id, true)
	if err != nil {
		t.Fatal(err)
	}
	a.handleHostEvent(onA, lockEvent(t, id, &taken))
	gate.open()
	if got := <-pending; !errors.Is(got.err, swarm.ErrSwarmLocked) {
		t.Fatalf("overtaken acquire: %+v %v", got.lock, got.err)
	}
	stays("overtaken acquire", id, false)
	if got := notices(id); toldOwned(got) {
		t.Fatalf("told we own an overtaken lease: %+v", got)
	}
}

func TestSwarmHostLockLeaseExpiry(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "expiry")
	proxy := newSwarmProxy(t, host)
	svc, _, _ := newHostTestService(t, t.TempDir())
	var skew atomic.Int64
	setLockTiming(svc, 10*time.Millisecond, func() time.Time { return time.Now().Add(time.Duration(skew.Load())) })
	notices := watchLockNotices(svc)
	hostID := addTestHost(t, svc, "Studio", proxy.url)
	lock, err := svc.AcquireSwarmLock(hostID, id, false)
	if err != nil {
		t.Fatal(err)
	}
	proxy.down.Store(true)
	time.Sleep(100 * time.Millisecond)
	if _, ok := svc.ownedHostLock(hostID, id); !ok || trackedLocks(svc) != 1 {
		t.Fatal("transport errors dropped a live lease")
	}
	skew.Store(int64(2 * time.Minute))
	if _, ok := svc.ownedHostLock(hostID, id); ok {
		t.Fatal("expired lease still owned")
	}
	waitUntil(t, "expired lease forgotten", func() bool {
		return trackedLocks(svc) == 0 && lastNotice(notices(id)) == lockNotice{"holder:" + lock.ClientID, false}
	})
	// Once the host answers again, it says whether the swarm is unlocked.
	if err := host.d.Store().ReleaseLock(id, lock.LockID, lock.ClientID, false); err != nil {
		t.Fatal(err)
	}
	proxy.down.Store(false)
	if _, err := svc.ListHostSwarms(hostID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "unlocked by the host", func() bool { return lastNotice(notices(id)) == lockNotice{} })
}

func TestSwarmHostLockFailedRelease(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "failed-release")
	proxy := newSwarmProxy(t, host)
	svc, _, _ := newHostTestService(t, t.TempDir())
	notices := watchLockNotices(svc)
	hostID := addTestHost(t, svc, "Studio", proxy.url)
	lock, err := svc.AcquireSwarmLock(hostID, id, false)
	if err != nil {
		t.Fatal(err)
	}
	proxy.broken.Store("swarm.lock.release", true)
	if err := svc.ReleaseSwarmLock(hostID, id); err == nil {
		t.Fatal("failed release reported as done")
	}
	if trackedLocks(svc) != 0 || host.lock(t, id) == nil {
		t.Fatalf("tracked %d, host lock %+v", trackedLocks(svc), host.lock(t, id))
	}
	waitUntil(t, "still shown as locked", func() bool {
		return lastNotice(notices(id)) == lockNotice{"holder:" + lock.ClientID, false}
	})
}

func TestSwarmHostPower(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "power")
	svc, em, _ := newHostTestService(t, t.TempDir())
	hostID := addTestHost(t, svc, "Studio", host.d.URL())

	for _, seconds := range []int{600, 0} {
		snap, err := svc.SetAutoSleep(hostID, id, seconds)
		if err != nil || snap.AutoSleepAfterSec != seconds || snap.HostID != hostID {
			t.Fatalf("SetAutoSleep(%d): %+v %v", seconds, snap, err)
		}
	}
	if _, err := svc.SetAutoSleep(hostID, id, -1); err == nil {
		t.Fatal("negative auto-sleep accepted")
	}
	for _, locked := range []bool{false, true} {
		if locked {
			if _, err := svc.AcquireSwarmLock(hostID, id, false); err != nil {
				t.Fatal(err)
			}
		}
		snap, err := svc.SleepSwarm(hostID, id)
		if err != nil || snap.PowerState != swarm.PowerStateSleeping || snap.HostName != "Studio" {
			t.Fatalf("sleep (locked=%v): %+v %v", locked, snap, err)
		}
		starts := host.sessions.starts.Load()
		snap, err = svc.WakeSwarm(hostID, id)
		if err != nil || snap.PowerState != swarm.PowerStateAwake {
			t.Fatalf("wake (locked=%v): %+v %v", locked, snap, err)
		}
		waitUntil(t, "host session started by wake", func() bool { return host.sessions.starts.Load() > starts })
	}
	if len(changedSnapshots(em, hostID, id)) == 0 {
		t.Fatal("no swarm:changed")
	}
}

func TestSwarmHostStreamReconnect(t *testing.T) {
	host := startTestSwarmHost(t)
	svc, em, _ := newHostTestService(t, t.TempDir())
	hostID := addTestHost(t, svc, "Studio", host.d.URL())
	remoteConnected := func() bool {
		statuses := svc.hostStatuses()
		return len(statuses) == 2 && statuses[1].Connected
	}

	// The restarted daemon keeps its address, token and state.
	host.cfg.ListenAddr = strings.TrimPrefix(host.d.URL(), "http://")
	if err := host.d.Close(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "disconnect", func() bool { return !remoteConnected() })
	host.start(t)
	waitUntil(t, "reconnect", remoteConnected)

	id := host.create(t, "after restart")
	waitUntil(t, "events after reconnect", func() bool {
		_ = host.client.Call(t.Context(), "swarm.autosleep.set", map[string]any{"swarmId": id, "afterSec": 60}, nil)
		return len(changedSnapshots(em, hostID, id)) > 0
	})
	var states []bool
	for _, ev := range em.all() {
		if ev.name == EventSwarmHostsChanged {
			list := ev.data.([]SwarmHostStatus)
			states = append(states, len(list) == 2 && list[1].Connected)
		}
	}
	if len(states) < 3 || !states[0] || !states[len(states)-1] || !slices.Contains(states, false) {
		t.Fatalf("connectivity events: %v", states)
	}
}

func TestSwarmShutdownAndRemoveReleaseLocks(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "shutdown")

	svc, _, _ := newHostTestService(t, t.TempDir())
	hostID := addTestHost(t, svc, "Studio", host.d.URL())
	if _, err := svc.AcquireSwarmLock(hostID, id, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.RemoveHost(hostID); err != nil {
		t.Fatal(err)
	}
	if lock := host.lock(t, id); lock != nil || trackedLocks(svc) != 0 {
		t.Fatalf("RemoveHost left %+v", lock)
	}

	hostID = addTestHost(t, svc, "Studio", host.d.URL())
	if _, err := svc.AcquireSwarmLock(hostID, id, false); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := svc.ServiceShutdown(); err != nil {
			t.Fatal(err)
		}
	}
	if lock := host.lock(t, id); lock != nil {
		t.Fatalf("shutdown left %+v", lock)
	}
	if snap, err := host.d.Store().LoadSwarm(id); err != nil || !snap.Live {
		t.Fatalf("swarm did not survive: %+v %v", snap, err)
	}
	if _, err := svc.AcquireSwarmLock(hostID, id, false); err == nil || host.lock(t, id) != nil {
		t.Fatalf("acquire after shutdown: %v", err)
	}

	dead := startTestSwarmHost(t)
	deadSwarm := dead.create(t, "dead")
	proxy := newSwarmProxy(t, dead)
	for _, finish := range []func(*SwarmService, string) error{
		func(s *SwarmService, h string) error { return s.RemoveHost(h) },
		func(s *SwarmService, _ string) error { return s.ServiceShutdown() },
	} {
		svc, _, _ := newHostTestService(t, t.TempDir())
		hostID := addTestHost(t, svc, "Dead", proxy.url)
		if _, err := svc.AcquireSwarmLock(hostID, deadSwarm, true); err != nil {
			t.Fatal(err)
		}
		gate := proxy.hold(t, "swarm.lock.release") // the release never answers
		start := time.Now()
		if err := finish(svc, hostID); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took > swarmHostReleaseTimeout+3*time.Second || trackedLocks(svc) != 0 {
			t.Fatalf("hung on a dead host for %v", took)
		}
		gate.open()
	}
}

func TestSwarmLocalHostAndPairing(t *testing.T) {
	dir := t.TempDir()
	svc, em, launches := newHostTestService(t, dir)
	info, err := svc.GetLocalPairingInfo()
	if err != nil || info.Running || info.Token != "" || info.CommandHint != "apex-swarmd --lan" || info.NetworkMode != "local" {
		t.Fatalf("no daemon: %+v %v", info, err)
	}

	host := startTestSwarmHost(t)
	if err := swarm.WriteDaemonInfo(dir, host.d.Info()); err != nil {
		t.Fatal(err)
	}
	info, err = svc.GetLocalPairingInfo()
	if err != nil || !info.Running || info.Token != testHostToken || info.URL != host.d.URL() || info.HostName == "" {
		t.Fatalf("pairing: %+v %v", info, err)
	}
	st := svc.DaemonStatus()
	if !st.Running || st.ClientID == "" || st.NetworkMode != "local" || st.HostName == "" {
		t.Fatalf("status: %+v", st)
	}
	if list := svc.ListHosts(); !list[0].Connected || list[0].HostInfo == nil {
		t.Fatalf("local host: %+v", list)
	}

	snap, err := svc.CreateSwarmOnHost(localSwarmHostID, CreateSwarmRequest{Title: "here", RootThreadID: "t1"})
	if err != nil || snap.HostID != localSwarmHostID || snap.HostName != localSwarmHostName || snap.RootThreadID != "t1" {
		t.Fatalf("local create: %+v %v", snap, err)
	}
	if _, err := svc.AcquireSwarmLock(localSwarmHostID, snap.SwarmID, false); err != nil {
		t.Fatal(err)
	}
	// The daemon refuses these without our lock id.
	if _, err := svc.SubmitRequest(SwarmFeatureRequest{SwarmID: snap.SwarmID, Prompt: "work"}); err != nil {
		t.Fatalf("request under our lock: %v", err)
	}
	if got, err := svc.GetSwarm(snap.SwarmID); err != nil || got.HostID != localSwarmHostID {
		t.Fatalf("GetSwarm: %+v %v", got, err)
	}
	waitUntil(t, "local events tagged", func() bool { return len(changedSnapshots(em, localSwarmHostID, snap.SwarmID)) > 1 })
	if _, err := svc.ConcludeSwarm(snap.SwarmID, ""); err != nil {
		t.Logf("conclude: %v", err)
	}
	if launches.Load() != 0 {
		t.Fatalf("launched apex-swarmd %d times", launches.Load())
	}
}

// startLocalSwarmHost is a daemon on the service's own state dir, where a store fallback would write.
func startLocalSwarmHost(t *testing.T) (*testSwarmHost, string) {
	t.Helper()
	dir := t.TempDir()
	host := startTestSwarmHost(t, func(cfg *swarmd.Config) { cfg.StateDir = dir })
	if err := swarm.WriteDaemonInfo(dir, host.d.Info()); err != nil {
		t.Fatal(err)
	}
	return host, dir
}

type localSwarmState struct {
	posts, unackedHITL int
	live               bool
}

func readLocalState(t *testing.T, st *swarm.Store, id string) localSwarmState {
	t.Helper()
	snap, err := st.LoadSwarm(id)
	if err != nil {
		t.Fatal(err)
	}
	hitl, err := st.ListHITL(id, false)
	if err != nil && snap.Live {
		t.Fatal(err)
	}
	return localSwarmState{posts: snap.PostCount, unackedHITL: len(hitl), live: snap.Live}
}

func enqueueTestHITL(t *testing.T, st *swarm.Store, id string) int {
	t.Helper()
	msg, err := st.EnqueueHITL(id, swarm.HITLMessage{From: "swarm-orch", Kind: swarm.HITLKindUpdate, Summary: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	return msg.Seq
}

func localMutations(svc *SwarmService, id string, seq int) map[string]func() error {
	return map[string]func() error{
		"post":    func() error { _, err := svc.PostBoard(id, "hitl", "note", "general"); return err },
		"archive": func() error { _, err := svc.ArchiveCheckpoint(id); return err },
		"conclude": func() error {
			_, err := svc.ConcludeSwarm(id, "")
			return err
		},
		"ack": func() error { return svc.AckHITL(id, seq) },
	}
}

func TestSwarmHostLocalMutationsAreFenced(t *testing.T) {
	for _, daemon := range []bool{true, false} {
		t.Run(fmt.Sprintf("daemon=%v", daemon), func(t *testing.T) {
			var dir, id string
			var st *swarm.Store
			if daemon {
				var host *testSwarmHost
				host, dir = startLocalSwarmHost(t)
				id, st = host.create(t, "fenced"), host.d.Store()
			} else {
				dir = t.TempDir()
				st = swarm.NewStore(dir)
				meta, err := st.CreateSwarm(swarm.CreateSwarmOpts{Title: "fenced"})
				if err != nil {
					t.Fatal(err)
				}
				id = meta.SwarmID
			}
			svc, _, _ := newHostTestService(t, dir)
			seq := enqueueTestHITL(t, st, id)

			theirs, err := st.AcquireLock(id, "client-other", "Other", "", 60, false)
			if err != nil {
				t.Fatal(err)
			}
			before := readLocalState(t, st, id)
			for name, call := range localMutations(svc, id, seq) {
				if err := call(); !errors.Is(err, swarm.ErrSwarmLocked) {
					t.Fatalf("%s under a foreign lock: %v", name, err)
				}
				if after := readLocalState(t, st, id); after != before {
					t.Fatalf("%s wrote past the lock: %+v -> %+v", name, before, after)
				}
			}
			if err := st.ReleaseLock(id, theirs.LockID, theirs.ClientID, false); err != nil {
				t.Fatal(err)
			}

			if daemon {
				if _, err := svc.AcquireSwarmLock(localSwarmHostID, id, false); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.SubmitRequest(SwarmFeatureRequest{SwarmID: id, Prompt: "work"}); err != nil {
					t.Fatalf("request under our lock: %v", err)
				}
			}
			mutations := localMutations(svc, id, seq)
			for _, name := range []string{"post", "ack", "archive", "conclude"} {
				if err := mutations[name](); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			if after := readLocalState(t, st, id); after.live || trackedLocks(svc) != 0 {
				t.Fatalf("not concluded: %+v", after)
			}
		})
	}
}

// A daemon that answered the ping may have applied the call, so its failure is never retried on the store.
func TestSwarmHostLocalFailureDoesNotFallBack(t *testing.T) {
	host, dir := startLocalSwarmHost(t)
	id := host.create(t, "no fallback")
	proxy := newSwarmProxy(t, host)
	info := host.d.Info()
	info.URL = proxy.url
	if err := swarm.WriteDaemonInfo(dir, info); err != nil {
		t.Fatal(err)
	}
	svc, _, _ := newHostTestService(t, dir)
	seq := enqueueTestHITL(t, host.d.Store(), id)
	before := readLocalState(t, host.d.Store(), id)
	for _, method := range []string{"swarm.post", "swarm.hitl.ack", "swarm.archive.checkpoint", "swarm.conclude"} {
		proxy.broken.Store(method, true)
	}
	for name, call := range localMutations(svc, id, seq) {
		if err := call(); err == nil {
			t.Fatalf("%s hid a transport error", name)
		}
	}
	if after := readLocalState(t, host.d.Store(), id); after != before {
		t.Fatalf("wrote to the store: %+v -> %+v", before, after)
	}
}

func TestSwarmHostRefusedAckRetries(t *testing.T) {
	host, dir := startLocalSwarmHost(t)
	id := host.create(t, "ack")
	svc, em, _ := newHostTestService(t, dir)
	notices := watchLockNotices(svc)
	st := host.d.Store()
	waitUntil(t, "local stream", func() bool {
		_ = host.client.Call(t.Context(), "swarm.autosleep.set", map[string]any{"swarmId": id, "afterSec": 60}, nil)
		return len(changedSnapshots(em, localSwarmHostID, id)) > 0
	})
	delivered := func() bool { return readLocalState(t, st, id).unackedHITL == 0 }

	var theirs swarm.SwarmLock
	refuse := func() {
		t.Helper()
		seq := enqueueTestHITL(t, st, id)
		var err error
		if theirs, err = host.client.AcquireLock(t.Context(), id, "client-other", "Other", "", 60, false); err != nil {
			t.Fatal(err)
		}
		svc.ackHITLAsync(svc.tryConnect(), id, seq)
		if delivered() {
			t.Fatal("acked past a foreign lock")
		}
	}

	refuse()
	if err := host.client.ReleaseLock(t.Context(), id, theirs.LockID, theirs.ClientID, false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "ack retried once the lock was released", delivered)

	refuse()
	// Released without an event, so only our own acquire can prompt the retry.
	if err := st.ReleaseLock(id, theirs.LockID, theirs.ClientID, false); err != nil {
		t.Fatal(err)
	}
	if delivered() {
		t.Fatal("retried without a trigger")
	}
	if _, err := svc.AcquireSwarmLock(localSwarmHostID, id, false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "ack retried on acquire", delivered)

	if err := svc.ReleaseSwarmLock(localSwarmHostID, id); err != nil {
		t.Fatal(err)
	}
	refuse()
	waitUntil(t, "foreign lock notice", func() bool {
		last := lastNotice(notices(id))
		return last.lockID != "" && !last.owned
	})
	if err := st.ReleaseLock(id, theirs.LockID, theirs.ClientID, false); err != nil {
		t.Fatal(err)
	}
	if delivered() {
		t.Fatal("retried without a trigger")
	}
	if _, err := svc.GetSwarm(id); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "ack retried once a read showed the lock gone", delivered)
}

func TestSwarmHostRedactedLocks(t *testing.T) {
	host := startTestSwarmHost(t)
	id := host.create(t, "redacted")
	proxy := newSwarmProxy(t, host)
	proxy.redact.Store(true)
	proxy.checkIDs.Store(true)
	a, _, _ := newHostTestService(t, t.TempDir())
	b, _, _ := newHostTestService(t, t.TempDir())
	notices := watchLockNotices(a)
	onA := addTestHost(t, a, "A", proxy.url)
	onB := addTestHost(t, b, "B", host.d.URL())

	lock, err := a.AcquireSwarmLock(onA, id, false)
	if err != nil || lock.LockID == "" {
		t.Fatalf("acquire: %+v %v", lock, err)
	}
	list, err := a.ListHostSwarms(onA)
	held, ok := a.ownedHostLock(onA, id)
	if err != nil || !ok || len(list) != 1 || list[0].Lock == nil || list[0].Lock.LockID != "" ||
		list[0].Lock.ExpiresAt != held.ExpiresAt || list[0].Lock.HeartbeatAt != held.HeartbeatAt {
		t.Fatalf("snapshot of our redacted lease: %+v %+v %v", list, held, err)
	}

	// A renewal by the host broadcasts our own lease, redacted.
	told := len(notices(id))
	waitUntil(t, "lease broadcast", func() bool {
		if _, err := host.client.AcquireLockWithID(t.Context(), id, lock.LockID, lock.ClientID, "", "", 60, false); err != nil {
			t.Fatal(err)
		}
		return len(notices(id)) > told
	})
	a.acquireFailed(swarmLockKey{onA, id}, a.liveHostClient(onA), &swarm.RPCError{Code: swarmLockedCode, Message: "locked"})
	time.Sleep(100 * time.Millisecond)
	if _, ok := a.ownedHostLock(onA, id); !ok || slices.ContainsFunc(notices(id), func(n lockNotice) bool { return !n.owned }) {
		t.Fatalf("lost our own redacted lease: %+v", notices(id))
	}
	if _, err := a.SetAutoSleep(onA, id, 60); err != nil {
		t.Fatalf("mutation under our lock: %v", err)
	}

	proxy.broken.Store("swarm.lock.status", true)
	a.hostLockRejected(onA, id, lock.LockID)
	waitUntil(t, "rejection reads as locked, not free", func() bool {
		return lastNotice(notices(id)) == lockNotice{"holder:" + lock.ClientID, false}
	})
	proxy.broken.Delete("swarm.lock.status")

	theirs := func() swarm.SwarmLock {
		t.Helper()
		if _, err := a.AcquireSwarmLock(onA, id, true); err != nil {
			t.Fatal(err)
		}
		winner, err := b.AcquireSwarmLock(onB, id, true)
		if err != nil {
			t.Fatal(err)
		}
		return winner
	}
	lost := func(winner swarm.SwarmLock) {
		t.Helper()
		waitUntil(t, "loss with the holder", func() bool {
			_, ok := a.ownedHostLock(onA, id)
			return !ok && lastNotice(notices(id)) == lockNotice{"holder:" + winner.ClientID, false}
		})
	}
	lost(theirs()) // found by the event

	// Found by the heartbeat, with neither the event nor a status reply: the refusal names the holder.
	if err := b.ReleaseSwarmLock(onB, id); err != nil {
		t.Fatal(err)
	}
	proxy.muteLocks.Store(true)
	if err := a.RemoveHost(onA); err != nil { // the stream in place was opened unmuted
		t.Fatal(err)
	}
	onA = addTestHost(t, a, "A", proxy.url)
	proxy.broken.Store("swarm.lock.status", true)
	winner := theirs()
	a.locks.pokeHost(onA)
	lost(winner)
	proxy.broken.Delete("swarm.lock.status")

	_, err = a.AcquireSwarmLock(onA, id, false)
	var conflict *swarm.LockedError
	if !errors.As(err, &conflict) || conflict.Current.ClientID != winner.ClientID {
		t.Fatalf("failed acquire: %v", err)
	}
	if err := b.ReleaseSwarmLock(onB, id); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetAutoSleep(onA, id, 0); err != nil {
		t.Fatalf("unlocked mutation: %v", err)
	}
	if n := proxy.staleLockID.Load(); n != 0 {
		t.Fatalf("%d requests carried a lockId for an unlocked swarm", n)
	}
}

func TestSwarmHostRPCSurface(t *testing.T) {
	want := map[string]int{
		"ListHosts": 0, "AddHost": 1, "RemoveHost": 1, "TestHost": 1, "GetHostInfo": 1, "GetLocalPairingInfo": 0,
		"ListHostSwarms": 1, "CreateSwarmOnHost": 2, "SleepSwarm": 2, "WakeSwarm": 2, "SetAutoSleep": 3,
		"AcquireSwarmLock": 3, "ReleaseSwarmLock": 2, "AttachHostSession": 1, "DetachHostSession": 1,
		"ListHostHarnesses": 1, "AddHostHarnessAccount": 3, "RemoveHostHarnessAccount": 3, "SetActiveHostHarnessAccount": 3,
		"StartHostHarnessLogin": 3, "StartNewHostHarnessLogin": 3, "HostHarnessLogins": 1, "SubmitHostHarnessLogin": 3, "CancelHostHarnessLogin": 2,
		"OpenHostHarnessLogin": 2, "SelectFleetHost": 1,
	}
	service := reflect.TypeOf(&SwarmService{})
	for name, params := range want {
		method, ok := service.MethodByName(name)
		if !ok || method.Type.NumIn()-1 != params {
			t.Errorf("%s: missing or not %d parameters", name, params)
		}
	}
}
