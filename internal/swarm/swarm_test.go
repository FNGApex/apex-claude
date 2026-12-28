package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/internal/exit"
)

func TestRoleCapabilitiesPolicy(t *testing.T) {
	cases := []struct {
		role string
		want Capabilities
	}{
		{
			role: RoleHITL,
			want: Capabilities{CanSpawnSubagents: true, CanManageSwarm: true},
		},
		{
			role: RoleSwarmOrchestrator,
			want: Capabilities{CanSpawnSubagents: true, CanManageSwarm: true, CanDispatchWorkers: true},
		},
		{
			role: RoleFeatureOrchestrator,
			want: Capabilities{CanSpawnSubagents: true, CanDispatchWorkers: true},
		},
		{
			role: RoleMergeResolver,
			want: Capabilities{CanSpawnSubagents: true, CanRenderMergeVerdict: true},
		},
		{
			role: RoleHardwareWatchdog,
			want: Capabilities{CanApproveHardwareTool: true},
		},
		{
			role: RoleSwarmWorker,
			want: Capabilities{},
		},
		{
			role: "unknown-role",
			want: Capabilities{},
		},
	}

	for _, tc := range cases {
		got := RoleCapabilities(tc.role)
		if got != tc.want {
			t.Errorf("RoleCapabilities(%q) = %+v, want %+v", tc.role, got, tc.want)
		}
	}
}

func TestStoreLifecycleAndElasticity(t *testing.T) {
	stateDir := t.TempDir()
	st := NewStore(stateDir)

	meta, err := st.CreateSwarm(CreateSwarmOpts{
		SwarmID:      "sw-test-1",
		Title:        "Alpha Swarm",
		RootThreadID: "thread-hitl-1",
		RepoPaths:    []string{"/repo/a"},
	})
	if err != nil {
		t.Fatalf("CreateSwarm: %v", err)
	}
	if !meta.Live || !meta.Elastic || meta.Backend != BackendApexSwarmd {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// Verify all expected on-disk files exist.
	for _, fn := range []string{
		"swarm.json", "members.json", "board.jsonl",
		"features.json", "merge_queue.json", "watchdog.json", "hitl_inbox.jsonl",
	} {
		if _, err := os.Stat(filepath.Join(st.SwarmDir(meta.SwarmID), fn)); err != nil {
			t.Errorf("expected file %s: %v", fn, err)
		}
	}

	// Path traversal rejected.
	if _, err := st.LoadSwarm("../escape"); !errors.Is(err, exit.Usage) {
		t.Errorf("expected Usage error for traversal id, got %v", err)
	}

	// Add members, then retire all of them -> swarm stays LIVE (elastic).
	if _, err := st.AddMember(meta.SwarmID, Member{Name: "so", Role: RoleSwarmOrchestrator}); err != nil {
		t.Fatalf("add so: %v", err)
	}
	if _, err := st.AddMember(meta.SwarmID, Member{Name: "worker-1", Role: RoleSwarmWorker, Harness: "claude", Tier: "standard"}); err != nil {
		t.Fatalf("add worker-1: %v", err)
	}
	if _, err := st.RetireMember(meta.SwarmID, "worker-1", "refl-w1"); err != nil {
		t.Fatalf("retire worker-1: %v", err)
	}
	if _, err := st.RetireMember(meta.SwarmID, "so", "refl-so"); err != nil {
		t.Fatalf("retire so: %v", err)
	}

	snap, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	if !snap.Live || !snap.Elastic {
		t.Fatalf("elastic swarm auto-concluded after retiring members: live=%v elastic=%v", snap.Live, snap.Elastic)
	}
	if snap.KilledCount != 2 || snap.ReflectionCount != 2 {
		t.Fatalf("unexpected counts: killed=%d reflections=%d", snap.KilledCount, snap.ReflectionCount)
	}

	// Plan & title updates.
	if err := st.SetTitle(meta.SwarmID, "Beta Swarm"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}
	if err := st.SetPlan(meta.SwarmID, &Plan{
		Goal:  &Goal{Title: "Ship v1", Line: "All slices merged"},
		Tasks: map[string]string{"worker-1": "Implement store"},
	}); err != nil {
		t.Fatalf("SetPlan: %v", err)
	}

	// Explicit conclude preserves history & reflections.
	concluded, err := st.ConcludeSwarm(meta.SwarmID, "refl-swarm")
	if err != nil {
		t.Fatalf("ConcludeSwarm: %v", err)
	}
	if concluded.Live {
		t.Fatal("expected concluded swarm to be non-live")
	}
	snap2, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm after conclude: %v", err)
	}
	if snap2.Live || snap2.Title != "Beta Swarm" || snap2.Plan == nil || snap2.ReflectionCount != 3 || len(snap2.Members) != 2 {
		t.Fatalf("concluded snapshot lost data: %+v", snap2)
	}

	list, err := st.ListSwarms()
	if err != nil || len(list) != 1 || list[0].SwarmID != meta.SwarmID {
		t.Fatalf("ListSwarms unexpected: len=%d err=%v", len(list), err)
	}
}

func TestBoardMentionsWakeTargetsScreenshotsAndReadSemantics(t *testing.T) {
	stateDir := t.TempDir()
	st := NewStore(stateDir)
	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "board-1", Title: "Board Test"})
	if err != nil {
		t.Fatalf("CreateSwarm: %v", err)
	}

	for _, m := range []Member{
		{Name: "so", Role: RoleSwarmOrchestrator, State: MemberStateWorking},
		{Name: "fo-a", Role: RoleFeatureOrchestrator, State: MemberStateWaiting},
		{Name: "worker-1", Role: RoleSwarmWorker, State: MemberStateWaiting},
		{Name: "worker-2", Role: RoleSwarmWorker, State: MemberStateWaiting},
		{Name: "watcher", Role: RoleHardwareWatchdog, State: MemberStateWaiting},
	} {
		if _, err := st.AddMember(meta.SwarmID, m); err != nil {
			t.Fatalf("AddMember %s: %v", m.Name, err)
		}
	}

	// Set wait modes: fo-a mentionsOnly, worker-1 mentionsOnly, worker-2 mentionsOnly since=1, watcher any post.
	if _, err := st.SetMemberWait(meta.SwarmID, "fo-a", 0, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetMemberWait(meta.SwarmID, "worker-1", 0, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetMemberWait(meta.SwarmID, "worker-2", 1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetMemberWait(meta.SwarmID, "watcher", 0, false); err != nil {
		t.Fatal(err)
	}

	// Post #1: mentions group prefix @worker and includes email (must be ignored) + screenshot inside stateDir.
	shotPath := filepath.Join(stateDir, "shot.png")
	if err := os.WriteFile(shotPath, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 0o644); err != nil {
		t.Fatal(err)
	}
	res1, err := st.PostMessage(meta.SwarmID, "so",
		fmt.Sprintf("ping @worker mail dev@example.com\nScreenshot: %s | preview\nScreenshot: /tmp/../bad.png | ignored", shotPath),
		"coord")
	if err != nil {
		t.Fatalf("PostMessage 1: %v", err)
	}
	if res1.Post.Seq != 1 {
		t.Fatalf("seq=%d, want 1", res1.Post.Seq)
	}
	if !reflect.DeepEqual(res1.Post.Mentions, []string{"worker"}) {
		t.Fatalf("mentions=%v, want [worker]", res1.Post.Mentions)
	}
	// worker-2 has waitSince=1 so seq=1 must NOT wake it. fo-a is mentionsOnly. watcher is mentionsOnly=false.
	if !reflect.DeepEqual(res1.WakeTargets, []string{"watcher", "worker-1"}) {
		t.Fatalf("wakeTargets=%v, want [watcher worker-1]", res1.WakeTargets)
	}
	if len(res1.Screenshots) != 1 || !strings.HasPrefix(res1.Screenshots[0].DataURL, "data:image/png;base64,") {
		t.Fatalf("unexpected screenshots: %+v", res1.Screenshots)
	}

	// Post #2: @all wakes fo-a, worker-1, worker-2, watcher (not author so).
	res2, err := st.PostMessage(meta.SwarmID, "so", "@all status check", "coord")
	if err != nil {
		t.Fatalf("PostMessage 2: %v", err)
	}
	if !reflect.DeepEqual(res2.WakeTargets, []string{"fo-a", "watcher", "worker-1", "worker-2"}) {
		t.Fatalf("wakeTargets #2=%v", res2.WakeTargets)
	}

	// Post #3: unaddressed post wakes only watcher (mentionsOnly=false).
	res3, err := st.PostMessage(meta.SwarmID, "fo-a", "fyi log entry", "features")
	if err != nil {
		t.Fatalf("PostMessage 3: %v", err)
	}
	if !reflect.DeepEqual(res3.WakeTargets, []string{"watcher"}) {
		t.Fatalf("wakeTargets #3=%v, want [watcher]", res3.WakeTargets)
	}

	// ReadBoard semantics.
	recent, err := st.ReadBoard(meta.SwarmID, 0, 2, nil)
	if err != nil || len(recent) != 2 || recent[0].Seq != 2 || recent[1].Seq != 3 {
		t.Fatalf("ReadBoard recent=%+v err=%v", recent, err)
	}
	after1, err := st.ReadBoard(meta.SwarmID, 1, 1, nil)
	if err != nil || len(after1) != 1 || after1[0].Seq != 2 {
		t.Fatalf("ReadBoard after1=%+v err=%v", after1, err)
	}
	exact, err := st.ReadBoard(meta.SwarmID, 99, 1, []int{3, 1})
	if err != nil || len(exact) != 2 || exact[0].Seq != 1 || exact[1].Seq != 3 {
		t.Fatalf("ReadBoard exact=%+v err=%v", exact, err)
	}
}

func TestFeatureAndSequentialMergeHandshake(t *testing.T) {
	st := NewStore(t.TempDir())
	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "mr-swarm", Title: "Merge Test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []Member{
		{Name: "so", Role: RoleSwarmOrchestrator, State: MemberStateWaiting},
		{Name: "mr-repo-a", Role: RoleMergeResolver, RepoPath: "/repo/a", State: MemberStateWaiting},
		{Name: "fo-1", Role: RoleFeatureOrchestrator, RepoPath: "/repo/a", State: MemberStateWaiting},
		{Name: "fo-2", Role: RoleFeatureOrchestrator, RepoPath: "/repo/a", State: MemberStateWaiting},
		{Name: "w-1", Role: RoleSwarmWorker, RepoPath: "/repo/a", State: MemberStateWorking},
	} {
		if _, err := st.AddMember(meta.SwarmID, m); err != nil {
			t.Fatal(err)
		}
	}

	f1, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{
		Title: "Feature One", RepoPath: "/repo/a", OrchestratorName: "fo-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if f1.Branch != "swarm/"+f1.ID {
		t.Fatalf("unexpected branch: %s", f1.Branch)
	}
	f2, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{
		Title: "Feature Two", RepoPath: "/repo/a", OrchestratorName: "fo-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	fOtherRepo, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{
		Title: "Other Repo", RepoPath: "/repo/b", OrchestratorName: "fo-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Worker cannot submit merge request.
	if _, err := st.SubmitMergeRequest(meta.SwarmID, SubmitMergeRequestOpts{
		FeatureID: f1.ID, SubmittedBy: "w-1",
	}); !errors.Is(err, exit.Transition) {
		t.Fatalf("expected Transition error when worker submits MR, got %v", err)
	}

	mr1, err := st.SubmitMergeRequest(meta.SwarmID, SubmitMergeRequestOpts{FeatureID: f1.ID})
	if err != nil {
		t.Fatal(err)
	}
	if mr1.Status != MergeStatusReviewing || mr1.ResolverName != "mr-repo-a" {
		t.Fatalf("mr1 unexpected: %+v", mr1)
	}
	// Second MR on same repo must queue FIFO.
	mr2, err := st.SubmitMergeRequest(meta.SwarmID, SubmitMergeRequestOpts{FeatureID: f2.ID})
	if err != nil {
		t.Fatal(err)
	}
	if mr2.Status != MergeStatusQueued {
		t.Fatalf("mr2 should be queued, got %s", mr2.Status)
	}
	// MR on different repo reviews independently.
	mr3, err := st.SubmitMergeRequest(meta.SwarmID, SubmitMergeRequestOpts{FeatureID: fOtherRepo.ID})
	if err != nil {
		t.Fatal(err)
	}
	if mr3.Status != MergeStatusReviewing {
		t.Fatalf("mr3 (repo b) should be reviewing, got %s", mr3.Status)
	}

	// Non-resolver roles MUST be rejected.
	for _, actor := range []string{"w-1", "fo-1", "so"} {
		if _, _, err := st.ResolveMergeRequest(meta.SwarmID, mr1.ID, actor, MergeStatusApproved, "lgtm", "abc"); !errors.Is(err, exit.Transition) {
			t.Errorf("actor %s should not resolve MR, got %v", actor, err)
		}
	}
	// Cannot resolve queued MR before active reviewing MR finishes.
	if _, _, err := st.ResolveMergeRequest(meta.SwarmID, mr2.ID, "mr-repo-a", MergeStatusApproved, "skip", "abc"); !errors.Is(err, exit.Transition) {
		t.Errorf("expected Transition error resolving queued MR, got %v", err)
	}
	// Cannot complete feature before MR approved.
	if _, err := st.CompleteFeature(meta.SwarmID, f1.ID, "early", "refl-f1"); !errors.Is(err, exit.Transition) {
		t.Errorf("expected Transition error completing unapproved feature, got %v", err)
	}

	// Approve mr1 -> promotes mr2 to reviewing.
	resolved1, next, err := st.ResolveMergeRequest(meta.SwarmID, mr1.ID, "mr-repo-a", MergeStatusApproved, "gates green", "deadbeef")
	if err != nil {
		t.Fatalf("ResolveMergeRequest mr1: %v", err)
	}
	if resolved1.Status != MergeStatusApproved || resolved1.MergeCommit != "deadbeef" {
		t.Fatalf("resolved1 unexpected: %+v", resolved1)
	}
	if next == nil || next.ID != mr2.ID || next.Status != MergeStatusReviewing {
		t.Fatalf("expected mr2 promoted to reviewing, got %+v", next)
	}

	// Reject mr2 -> f2 becomes rejected, can resubmit.
	resolved2, next2, err := st.ResolveMergeRequest(meta.SwarmID, mr2.ID, "mr-repo-a", MergeStatusRejected, "conflict in main.go", "")
	if err != nil {
		t.Fatalf("ResolveMergeRequest mr2: %v", err)
	}
	if resolved2.Status != MergeStatusRejected || next2 != nil {
		t.Fatalf("resolved2=%+v next2=%+v", resolved2, next2)
	}
	if _, err := st.CompleteFeature(meta.SwarmID, f2.ID, "should fail", ""); !errors.Is(err, exit.Transition) {
		t.Fatalf("rejected feature must not complete, got %v", err)
	}
	mr2Retry, err := st.SubmitMergeRequest(meta.SwarmID, SubmitMergeRequestOpts{FeatureID: f2.ID})
	if err != nil || mr2Retry.Status != MergeStatusReviewing {
		t.Fatalf("resubmit mr2 failed: mr=%+v err=%v", mr2Retry, err)
	}

	// Complete f1 after approval.
	doneF1, err := st.CompleteFeature(meta.SwarmID, f1.ID, "merged cleanly", "refl-f1")
	if err != nil {
		t.Fatalf("CompleteFeature f1: %v", err)
	}
	if doneF1.Status != FeatureStatusCompleted || doneF1.ReflectionID != "refl-f1" {
		t.Fatalf("doneF1 unexpected: %+v", doneF1)
	}

	// Verify board notifications were emitted.
	posts, err := st.ReadBoard(meta.SwarmID, 0, 20, nil)
	if err != nil || len(posts) < 3 {
		t.Fatalf("expected verdict + completion board posts, got %d err=%v", len(posts), err)
	}
}

func TestHITLInboxPersistenceAndAck(t *testing.T) {
	stateDir := t.TempDir()
	st := NewStore(stateDir)
	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "hitl-1", Title: "HITL Test"})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := st.EnqueueHITL(meta.SwarmID, HITLMessage{From: "so", Kind: HITLKindUpdate, Summary: "started"})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := st.EnqueueHITL(meta.SwarmID, HITLMessage{From: "so", Kind: HITLKindCompleted, FeatureID: "feat-001", Summary: "done"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate TUI/daemon restart with a fresh Store instance.
	st2 := NewStore(stateDir)
	pending, err := st2.DrainPendingHITL(meta.SwarmID)
	if err != nil || len(pending) != 2 {
		t.Fatalf("expected 2 pending HITL messages, got %+v err=%v", pending, err)
	}
	if pending[0].Seq != m1.Seq || pending[1].Seq != m2.Seq {
		t.Fatalf("unexpected seq order: %+v", pending)
	}
	acked, err := st2.AckHITL(meta.SwarmID, m1.Seq)
	if err != nil || acked != 1 {
		t.Fatalf("AckHITL=%d err=%v", acked, err)
	}
	pending2, err := st2.DrainPendingHITL(meta.SwarmID)
	if err != nil || len(pending2) != 1 || pending2[0].Seq != m2.Seq {
		t.Fatalf("expected only m2 pending, got %+v err=%v", pending2, err)
	}
}

func TestConcurrentBoardPosts(t *testing.T) {
	st := NewStore(t.TempDir())
	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "race-1", Title: "Race Test"})
	if err != nil {
		t.Fatal(err)
	}
	const n = 20
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(idx int) {
			defer wg.Done()
			if _, err := st.PostMessage(meta.SwarmID, fmt.Sprintf("w-%d", idx), "hello", "bench"); err != nil {
				t.Errorf("PostMessage %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	posts, err := st.ReadBoard(meta.SwarmID, 0, 0, nil)
	if err != nil || len(posts) != n {
		t.Fatalf("got %d posts, want %d (err=%v)", len(posts), n, err)
	}
	for i, p := range posts {
		if p.Seq != i+1 {
			t.Fatalf("expected monotonic seq %d, got %d", i+1, p.Seq)
		}
	}
}

func TestWatchdogAdmitAndToolQueue(t *testing.T) {
	stateDir := t.TempDir()
	st := NewStore(stateDir)
	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "wd-1", Title: "Watchdog Test"})
	if err != nil {
		t.Fatal(err)
	}

	// Verify real host probes run cleanly without cgo/errors.
	realWD := NewWatchdog(DefaultWatchdogPolicy())
	realSnap := realWD.Snapshot(stateDir)
	if realSnap.CPUCount < 1 || realSnap.DiskTotalGB <= 0 {
		t.Fatalf("unexpected real host snapshot: %+v", realSnap)
	}

	var (
		load1       = 1.0
		freeRAM     = 16.0
		totalRAM    = 32.0
		freeDisk    = 50.0
		totalDisk   = 200.0
		pausedPools map[string]string
	)
	wd := NewWatchdog(
		WatchdogPolicy{
			MinFreeDiskGB:          5.0,
			MaxRAMPercent:          90.0,
			MaxLoadPerCPU:          4.0,
			MaxConcurrentCheckouts: 2,
		},
		WithStore(st, meta.SwarmID),
		WithCPUCount(4),
		WithProbes(
			func() (float64, float64, float64) { return load1, load1, load1 },
			func() (float64, float64) { return freeRAM, totalRAM },
			func(string) (float64, float64) { return freeDisk, totalDisk },
			func(string) (int, int, map[string]string) { return 1, 0, pausedPools },
		),
	)

	if ok, reason, _ := wd.Admit("worktree", stateDir); !ok {
		t.Fatalf("expected admit ok, got reason=%q", reason)
	}

	// Concurrent checkout cap.
	wd.AcquireCheckout()
	wd.AcquireCheckout()
	if ok, reason, _ := wd.Admit("worktree", stateDir); ok || !strings.Contains(reason, "checkout") {
		t.Fatalf("expected checkout denial, got ok=%v reason=%q", ok, reason)
	}
	wd.ReleaseCheckout()
	wd.ReleaseCheckout()

	// Disk pressure.
	freeDisk = 2.0
	if ok, reason, _ := wd.Admit("worktree", stateDir); ok || !strings.Contains(reason, "disk") {
		t.Fatalf("expected disk denial, got ok=%v reason=%q", ok, reason)
	}
	freeDisk = 50.0

	// RAM pressure.
	freeRAM = 1.0
	if ok, reason, _ := wd.Admit("command", stateDir); ok || !strings.Contains(reason, "RAM") {
		t.Fatalf("expected RAM denial, got ok=%v reason=%q", ok, reason)
	}
	freeRAM = 16.0

	// Load pressure.
	load1 = 24.0 // 24 / 4 = 6.0 > 4.0
	if ok, reason, _ := wd.Admit("command", stateDir); ok || !strings.Contains(reason, "load/CPU") {
		t.Fatalf("expected load denial, got ok=%v reason=%q", ok, reason)
	}
	load1 = 1.0

	// Paused lease pool.
	pausedPools = map[string]string{"gpu": "thermal"}
	if ok, reason, _ := wd.Admit("gpu", stateDir); ok || !strings.Contains(reason, "paused") {
		t.Fatalf("expected paused pool denial, got ok=%v reason=%q", ok, reason)
	}

	// Tool request queue enforces hardware-watchdog role.
	req, err := wd.RequestTool(HardwareToolRequest{
		RequestedBy: "fo-1",
		ToolName:    "cuda-bench-wrapper",
		Purpose:     "benchmark tensor ops",
		Pool:        "gpu",
	})
	if err != nil || req.Status != ToolRequestPending {
		t.Fatalf("RequestTool: %+v err=%v", req, err)
	}
	for _, role := range []string{RoleSwarmWorker, RoleSwarmOrchestrator, RoleFeatureOrchestrator, RoleMergeResolver, RoleHITL} {
		if _, err := wd.DecideTool(req.ID, role, ToolRequestApproved, "nope"); !errors.Is(err, exit.Transition) {
			t.Errorf("role %s should not decide tool requests, got %v", role, err)
		}
	}
	decided, err := wd.DecideTool(req.ID, RoleHardwareWatchdog, ToolRequestApproved, "safe within lease")
	if err != nil || decided.Status != ToolRequestApproved {
		t.Fatalf("DecideTool: %+v err=%v", decided, err)
	}
	if _, err := wd.DecideTool(req.ID, RoleHardwareWatchdog, ToolRequestRejected, "late"); !errors.Is(err, exit.Transition) {
		t.Fatalf("expected Transition error on double decision, got %v", err)
	}
	approved, err := wd.ListToolRequests(ToolRequestApproved)
	if err != nil || len(approved) != 1 || approved[0].ID != req.ID {
		t.Fatalf("ListToolRequests: %+v err=%v", approved, err)
	}
}

func TestWatchdogCustomStatePathPersistence(t *testing.T) {
	customPath := filepath.Join(t.TempDir(), "custom-watchdog.json")
	wd1 := NewWatchdog(DefaultWatchdogPolicy(), WithStatePath(customPath), WithCPUCount(4), WithProbes(
		func() (float64, float64, float64) { return 0.5, 0.5, 0.5 },
		func() (float64, float64) { return 16.0, 32.0 },
		func(string) (float64, float64) { return 100.0, 200.0 },
		func(string) (int, int, map[string]string) { return 0, 0, nil },
	))

	req, err := wd1.RequestTool(HardwareToolRequest{
		RequestedBy: "fo-1",
		ToolName:    "custom-wrapper",
		Purpose:     "verify custom statePath reload",
	})
	if err != nil {
		t.Fatalf("RequestTool: %v", err)
	}
	if _, err := wd1.PersistSnapshot(t.TempDir()); err != nil {
		t.Fatalf("PersistSnapshot: %v", err)
	}

	// Reload from a fresh Watchdog pointing at the same custom filename.
	wd2 := NewWatchdog(DefaultWatchdogPolicy(), WithStatePath(customPath))
	pending, err := wd2.ListToolRequests(ToolRequestPending)
	if err != nil || len(pending) != 1 || pending[0].ID != req.ID {
		t.Fatalf("expected persisted pending request %q, got %+v err=%v", req.ID, pending, err)
	}
	decided, err := wd2.DecideTool(req.ID, RoleHardwareWatchdog, ToolRequestApproved, "ok")
	if err != nil || decided.Status != ToolRequestApproved {
		t.Fatalf("DecideTool on reloaded custom statePath: %+v err=%v", decided, err)
	}
	st, err := readWatchdogFilePath(customPath)
	if err != nil || st.Latest == nil || st.Latest.CPUCount != 4 {
		t.Fatalf("expected persisted Latest snapshot, got %+v err=%v", st.Latest, err)
	}
}

func TestClientDaemonInfoRPCAndSSE(t *testing.T) {
	stateDir := t.TempDir()
	const token = "secret-bearer-token"

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "ping":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]bool{"ok": true}})
		case "fail":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "boom"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]string{"method": req.Method}})
		}
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, ": heartbeat\n\nid: 7\nevent: board:post\ndata: {\"seq\":7}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	info := DaemonInfo{
		PID:       os.Getpid(),
		URL:       srv.URL,
		Token:     token,
		Version:   "0.1.0-test",
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := WriteDaemonInfo(stateDir, info); err != nil {
		t.Fatalf("WriteDaemonInfo: %v", err)
	}
	fi, err := os.Stat(DaemonInfoPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("swarmd.json mode = %o, want 0600", perm)
	}

	readInfo, err := ReadDaemonInfo(stateDir)
	if err != nil || readInfo != info {
		t.Fatalf("ReadDaemonInfo: %+v err=%v", readInfo, err)
	}

	// EnsureDaemon reuses live daemon without spawning anything.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, gotInfo, err := EnsureDaemon(ctx, stateDir, "/nonexistent/binary")
	if err != nil || gotInfo != info {
		t.Fatalf("EnsureDaemon reuse failed: info=%+v err=%v", gotInfo, err)
	}
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	var echo map[string]string
	if err := client.Call(ctx, "swarm.list", nil, &echo); err != nil || echo["method"] != "swarm.list" {
		t.Fatalf("Call echo: %+v err=%v", echo, err)
	}
	var rpcErr *RPCError
	if err := client.Call(ctx, "fail", nil, nil); !errors.As(err, &rpcErr) || rpcErr.Code != -32000 {
		t.Fatalf("expected RPCError -32000, got %v", err)
	}

	var events []DaemonEvent
	if err := client.StreamEvents(ctx, func(ev DaemonEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	if len(events) != 1 || events[0].ID != "7" || events[0].Type != "board:post" || !slices.Contains([]string{string(events[0].Data)}, `{"seq":7}`) {
		t.Fatalf("unexpected SSE events: %+v", events)
	}

	if err := RemoveDaemonInfo(stateDir); err != nil {
		t.Fatalf("RemoveDaemonInfo: %v", err)
	}
	if err := RemoveDaemonInfo(stateDir); err != nil {
		t.Fatalf("second RemoveDaemonInfo should succeed: %v", err)
	}
}
