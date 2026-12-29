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
	"runtime"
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

	// Explicit conclude archives the swarm out of active swarms while preserving history & reflections.
	concluded, err := st.ConcludeSwarm(meta.SwarmID, "refl-swarm")
	if err != nil {
		t.Fatalf("ConcludeSwarm: %v", err)
	}
	if concluded.Live || concluded.ArchivedAt == "" || concluded.ArchivePath == "" {
		t.Fatalf("expected concluded swarm to be archived and non-live: %+v", concluded)
	}
	if _, err := os.Stat(st.SwarmDir(meta.SwarmID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected active swarm dir removed after conclude, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(st.ArchiveDir(meta.SwarmID), "transcript.md")); err != nil {
		t.Fatalf("expected transcript.md in archive dir: %v", err)
	}
	snap2, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm after conclude: %v", err)
	}
	if snap2.Live || snap2.Title != "Beta Swarm" || snap2.Plan == nil || snap2.ReflectionCount != 3 || len(snap2.Members) != 2 {
		t.Fatalf("concluded snapshot lost data: %+v", snap2)
	}

	// Active listing no longer includes the concluded swarm; archived listing does.
	list, err := st.ListSwarms()
	if err != nil || len(list) != 0 {
		t.Fatalf("ListSwarms after conclude: len=%d err=%v (want 0)", len(list), err)
	}
	archived, err := st.ListArchivedSwarms()
	if err != nil || len(archived) != 1 || archived[0].SwarmID != meta.SwarmID {
		t.Fatalf("ListArchivedSwarms unexpected: len=%d err=%v", len(archived), err)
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
	if perm := fi.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Fatalf("swarmd.json mode = %o, want 0600", perm)
	}

	readInfo, err := ReadDaemonInfo(stateDir)
	if err != nil || !reflect.DeepEqual(readInfo, info) {
		t.Fatalf("ReadDaemonInfo: %+v err=%v", readInfo, err)
	}

	// EnsureDaemon reuses live daemon without spawning anything.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, gotInfo, err := EnsureDaemon(ctx, stateDir, "/nonexistent/binary")
	if err != nil || !reflect.DeepEqual(gotInfo, info) {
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

func TestOneSwarmPerTUIEnforcedAndReopenedAfterConclude(t *testing.T) {
	stateDir := t.TempDir()
	st := NewStore(stateDir)

	first, err := st.CreateSwarm(CreateSwarmOpts{Title: "First Swarm", RootThreadID: "t-tui-1"})
	if err != nil {
		t.Fatalf("CreateSwarm first: %v", err)
	}
	if _, err := st.CreateSwarm(CreateSwarmOpts{Title: "Second Swarm", RootThreadID: "t-tui-1"}); !errors.Is(err, ErrThreadHasLiveSwarm) {
		t.Fatalf("expected ErrThreadHasLiveSwarm for duplicate live swarm on same TUI, got %v", err)
	}
	// A different TUI thread is still allowed its own swarm.
	other, err := st.CreateSwarm(CreateSwarmOpts{Title: "Other TUI Swarm", RootThreadID: "t-tui-2"})
	if err != nil {
		t.Fatalf("CreateSwarm other TUI: %v", err)
	}
	live, ok, err := st.LiveSwarmForThread("t-tui-1")
	if err != nil || !ok || live.SwarmID != first.SwarmID {
		t.Fatalf("LiveSwarmForThread(t-tui-1) = (%+v, %v, %v)", live, ok, err)
	}

	// Concluding the first swarm archives it and frees t-tui-1 to start a fresh swarm.
	if _, err := st.ConcludeSwarm(first.SwarmID, ""); err != nil {
		t.Fatalf("ConcludeSwarm: %v", err)
	}
	if _, ok, err := st.LiveSwarmForThread("t-tui-1"); err != nil || ok {
		t.Fatalf("expected no live swarm after conclude, ok=%v err=%v", ok, err)
	}
	fresh, err := st.CreateSwarm(CreateSwarmOpts{Title: "Fresh Swarm", RootThreadID: "t-tui-1"})
	if err != nil {
		t.Fatalf("CreateSwarm after conclude: %v", err)
	}
	if fresh.SwarmID == first.SwarmID || fresh.SwarmID == other.SwarmID {
		t.Fatalf("expected new distinct swarm id, got %s", fresh.SwarmID)
	}
}

func TestConcludeSwarmWithLogsAndStaleMigration(t *testing.T) {
	stateDir := t.TempDir()
	st := NewStore(stateDir)

	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "sw-logs", Title: "Log Archive", RootThreadID: "t-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PostMessage(meta.SwarmID, "hitl", "Ship feature A", "requests"); err != nil {
		t.Fatal(err)
	}
	logs := map[string][]json.RawMessage{
		"swarm-orch": {
			json.RawMessage(`{"kind":"message","summary":"Dispatched feat-001"}`),
		},
	}
	concluded, err := st.ConcludeSwarmWithLogs(meta.SwarmID, "refl-1", logs)
	if err != nil {
		t.Fatalf("ConcludeSwarmWithLogs: %v", err)
	}
	logFile := filepath.Join(concluded.ArchivePath, "member_logs", "swarm-orch.jsonl")
	rawLog, err := os.ReadFile(logFile)
	if err != nil || !strings.Contains(string(rawLog), "Dispatched feat-001") {
		t.Fatalf("expected archived member log at %s: err=%v content=%q", logFile, err, string(rawLog))
	}
	transcript, err := os.ReadFile(filepath.Join(concluded.ArchivePath, "transcript.md"))
	if err != nil || !strings.Contains(string(transcript), "Ship feature A") {
		t.Fatalf("expected archived transcript.md to contain board message: err=%v", err)
	}

	// Simulate a legacy non-live swarm left in <stateDir>/swarms/ and verify ArchiveStaleConcluded migrates it.
	legacy, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "sw-legacy", Title: "Legacy Dead"})
	if err != nil {
		t.Fatal(err)
	}
	legacy.Live = false
	if err := writeJSONAtomic(st.SwarmDir(legacy.SwarmID), fileSwarmJSON, legacy); err != nil {
		t.Fatal(err)
	}
	migrated, err := st.ArchiveStaleConcluded()
	if err != nil || len(migrated) != 1 || migrated[0].SwarmID != legacy.SwarmID {
		t.Fatalf("ArchiveStaleConcluded = (%+v, %v)", migrated, err)
	}
	if _, err := os.Stat(st.SwarmDir(legacy.SwarmID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected legacy swarm removed from active dir, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(st.ArchiveDir(legacy.SwarmID), "transcript.md")); err != nil {
		t.Fatalf("expected legacy swarm archived with transcript.md: %v", err)
	}
}

func TestArchiveCompletedWorkPreventsContextLeakAndKeepsMonotonicIDs(t *testing.T) {
	stateDir := t.TempDir()
	st := NewStore(stateDir)

	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "sw-cp", Title: "Long Running", RootThreadID: "t-cp"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMember(meta.SwarmID, Member{Name: "swarm-orch", Role: RoleSwarmOrchestrator, State: MemberStateWaiting}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMember(meta.SwarmID, Member{Name: "merge-repo", Role: RoleMergeResolver, RepoPath: "/repo", State: MemberStateWaiting}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMember(meta.SwarmID, Member{Name: "w-old", Role: RoleSwarmWorker, FeatureID: "feat-001", State: MemberStateWorking}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RetireMember(meta.SwarmID, "w-old", "refl-w-old"); err != nil {
		t.Fatal(err)
	}

	// Create 2 features: complete feat-001 (with approved MR), leave feat-002 active.
	f1, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{Title: "Wave 1", Prompt: "build wave 1", RepoPath: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	mr1, err := st.SubmitMergeRequest(meta.SwarmID, SubmitMergeRequestOpts{
		FeatureID:   f1.ID,
		RepoPath:    "/repo",
		Branch:      f1.Branch,
		BaseBranch:  "main",
		SubmittedBy: f1.OrchestratorName,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ResolveMergeRequest(meta.SwarmID, mr1.ID, "merge-repo", MergeStatusApproved, "green", "abc123"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteFeature(meta.SwarmID, f1.ID, "done wave 1", "refl-f1"); err != nil {
		t.Fatal(err)
	}
	f2, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{Title: "Wave 2", Prompt: "build wave 2", RepoPath: "/repo"})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue 2 HITL notices; deliver only the first.
	h1, err := st.EnqueueHITL(meta.SwarmID, HITLMessage{From: "swarm-orch", Kind: HITLKindCompleted, FeatureID: f1.ID, Summary: "f1 done"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AckHITL(meta.SwarmID, h1.Seq); err != nil {
		t.Fatal(err)
	}
	h2, err := st.EnqueueHITL(meta.SwarmID, HITLMessage{From: "swarm-orch", Kind: HITLKindUpdate, FeatureID: f2.ID, Summary: "f2 running"})
	if err != nil {
		t.Fatal(err)
	}

	// Post 10 messages.
	for i := 1; i <= 10; i++ {
		if _, err := st.PostMessage(meta.SwarmID, "swarm-orch", fmt.Sprintf("msg %d", i), "coord"); err != nil {
			t.Fatal(err)
		}
	}

	// Below threshold without Force -> no-op.
	if _, did, err := st.ArchiveCompletedWork(meta.SwarmID, ArchiveCheckpointOpts{MaxPosts: 80, RetainPosts: 3, MaxCompletedFeatures: 4}); err != nil || did {
		t.Fatalf("expected no-op below threshold, did=%v err=%v", did, err)
	}

	// Trigger checkpoint archive with RetainPosts=3.
	cp, did, err := st.ArchiveCompletedWork(meta.SwarmID, ArchiveCheckpointOpts{
		MaxPosts:    10,
		RetainPosts: 3,
	})
	if err != nil || !did {
		t.Fatalf("ArchiveCompletedWork: did=%v err=%v", did, err)
	}
	if cp.ArchivedPosts != 9 || cp.ArchivedFeatures != 1 || cp.ArchivedMerges != 1 || cp.ArchivedHITL != 1 || cp.ArchivedMembers != 1 {
		t.Fatalf("unexpected checkpoint counts: %+v", cp)
	}
	if cp.RetainedPosts != 4 || cp.LastSeq != 13 { // 3 retained + 1 pointer post at seq 13
		t.Fatalf("unexpected retained/seq: %+v", cp)
	}
	if _, err := os.Stat(filepath.Join(cp.ArchivePath, "transcript.md")); err != nil {
		t.Fatalf("expected checkpoint transcript.md: %v", err)
	}

	// Live snapshot should only retain active feat-002, core member swarm-orch, and 4 posts.
	snap, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Features) != 1 || snap.Features[0].ID != f2.ID {
		t.Fatalf("expected only active feat-002 retained, got %+v", snap.Features)
	}
	if len(snap.MergeQueue) != 0 {
		t.Fatalf("expected resolved mr-001 archived, got %+v", snap.MergeQueue)
	}
	if len(snap.Members) != 2 {
		t.Fatalf("expected retired non-core member pruned and 2 core members kept, got %+v", snap.Members)
	}
	if snap.ArchiveCount != 1 || snap.LastArchivedAt == "" {
		t.Fatalf("expected ArchiveCount=1 and LastArchivedAt set, got %+v", snap)
	}

	// Monotonic IDs & seqs must continue cleanly without colliding with archived feat-001/mr-001/seq<=13/hitl<=2.
	pNext, err := st.PostMessage(meta.SwarmID, "swarm-orch", "after checkpoint", "coord")
	if err != nil || pNext.Post.Seq != 14 {
		t.Fatalf("expected post seq 14, got %+v err=%v", pNext.Post, err)
	}
	fNext, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{Title: "Wave 3", Prompt: "build wave 3", RepoPath: "/repo"})
	if err != nil || fNext.ID != "feat-003" {
		t.Fatalf("expected feat-003, got %+v err=%v", fNext, err)
	}
	mrNext, err := st.SubmitMergeRequest(meta.SwarmID, SubmitMergeRequestOpts{
		FeatureID:   f2.ID,
		RepoPath:    "/repo",
		Branch:      f2.Branch,
		BaseBranch:  "main",
		SubmittedBy: f2.OrchestratorName,
	})
	if err != nil || mrNext.ID != "mr-002" {
		t.Fatalf("expected mr-002, got %+v err=%v", mrNext, err)
	}
	hNext, err := st.EnqueueHITL(meta.SwarmID, HITLMessage{From: "swarm-orch", Kind: HITLKindUpdate, Summary: "h3"})
	if err != nil || hNext.Seq != h2.Seq+1 {
		t.Fatalf("expected hitl seq %d, got %+v err=%v", h2.Seq+1, hNext, err)
	}

	// Concluding a swarm that already has checkpoints must cleanly merge into swarms-archive/<swarmId>/.
	concluded, err := st.ConcludeSwarm(meta.SwarmID, "")
	if err != nil {
		t.Fatalf("ConcludeSwarm after checkpoint: %v", err)
	}
	if _, err := os.Stat(filepath.Join(concluded.ArchivePath, "checkpoints", cp.ID, "transcript.md")); err != nil {
		t.Fatalf("expected earlier checkpoint preserved under final archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(concluded.ArchivePath, "transcript.md")); err != nil {
		t.Fatalf("expected final transcript.md under archive: %v", err)
	}
}

func memberStates(t *testing.T, st *Store, swarmID string) map[string]string {
	t.Helper()
	snap, err := st.LoadSwarm(swarmID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	out := make(map[string]string, len(snap.Members))
	for _, m := range snap.Members {
		out[m.Name] = m.State
	}
	return out
}

func TestSleepWakePreservesSwarmState(t *testing.T) {
	st := NewStore(t.TempDir())
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st.now = func() time.Time { return now }

	meta, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "nap", Title: "Nap", RepoPaths: []string{"/repo/a"}})
	if err != nil {
		t.Fatal(err)
	}
	if meta.PowerState != PowerStateAwake || meta.LastActivityAt != meta.CreatedAt {
		t.Fatalf("new swarm power state = %q, lastActivityAt = %q, createdAt = %q", meta.PowerState, meta.LastActivityAt, meta.CreatedAt)
	}
	for _, m := range []Member{
		{Name: "so", Role: RoleSwarmOrchestrator, State: MemberStateWorking},
		{Name: "fo", Role: RoleFeatureOrchestrator, State: MemberStateWaiting, WaitSince: 7, MentionsOnly: true, WorktreePath: "/wt/fo", Branch: "swarm/feat-001"},
		{Name: "idle", Role: RoleSwarmWorker, State: MemberStateStopped},
		{Name: "gone", Role: RoleSwarmWorker, State: MemberStateKilled},
	} {
		if _, err := st.AddMember("nap", m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreateFeature("nap", CreateFeatureOpts{Title: "F", RepoPath: "/repo/b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PostMessage("nap", "so", "hello", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueHITL("nap", HITLMessage{From: "so", Summary: "look"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetAutoSleep("nap", -1); !errors.Is(err, exit.Usage) {
		t.Fatalf("SetAutoSleep(-1) error = %v, want Usage", err)
	}
	if m, err := st.SetAutoSleep("nap", 900); err != nil || m.AutoSleepAfterSec != 900 {
		t.Fatalf("SetAutoSleep = %+v, %v", m, err)
	}
	if m, err := st.SetHostSessionID("nap", " hs-1 "); err != nil || m.HostSessionID != "hs-1" {
		t.Fatalf("SetHostSessionID = %+v, %v", m, err)
	}
	if m, err := st.MarkSwarmWaking("nap"); err != nil || m.PowerState != PowerStateAwake {
		t.Fatalf("MarkSwarmWaking on awake swarm = %q, %v", m.PowerState, err)
	}
	before, err := st.LoadSwarm("nap")
	if err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Minute)
	slept, err := st.SleepSwarm("nap", " idle ")
	if err != nil {
		t.Fatal(err)
	}
	if !slept.Live || slept.PowerState != PowerStateSleeping || slept.SleepingAt != st.stamp() || slept.SleepReason != "idle" {
		t.Fatalf("SleepSwarm = %+v", slept)
	}
	want := map[string]string{"so": MemberStateStopped, "fo": MemberStateStopped, "idle": MemberStateStopped, "gone": MemberStateKilled}
	if got := memberStates(t, st, "nap"); !reflect.DeepEqual(got, want) {
		t.Fatalf("sleeping members = %v, want %v", got, want)
	}

	now = now.Add(time.Minute)
	again, err := st.SleepSwarm("nap", "other")
	if err != nil || !reflect.DeepEqual(again, slept) {
		t.Fatalf("second SleepSwarm = %+v, %v; want %+v", again, err, slept)
	}

	// Another Store, as after a host restart, sees the same sleeping swarm.
	asleep, err := NewStore(st.StateDir()).LoadSwarm("nap")
	if err != nil {
		t.Fatal(err)
	}
	if asleep.PowerState != PowerStateSleeping || asleep.SleepingAt != slept.SleepingAt || asleep.SleepReason != "idle" ||
		asleep.AutoSleepAfterSec != 900 || asleep.HostSessionID != "hs-1" || asleep.LastActivityAt != meta.CreatedAt {
		t.Fatalf("sleeping snapshot lost lifecycle fields: %+v", asleep)
	}
	if !reflect.DeepEqual(asleep.Posts, before.Posts) || !reflect.DeepEqual(asleep.Features, before.Features) ||
		!reflect.DeepEqual(asleep.RepoPaths, before.RepoPaths) || asleep.PendingHITLCount != 1 {
		t.Fatalf("sleep changed swarm content:\nbefore %+v\nafter  %+v", before, asleep)
	}

	if m, err := st.MarkSwarmWaking("nap"); err != nil || m.PowerState != PowerStateWaking {
		t.Fatalf("MarkSwarmWaking = %q, %v", m.PowerState, err)
	}
	now = now.Add(time.Minute)
	woke, err := st.WakeSwarm("nap")
	if err != nil {
		t.Fatal(err)
	}
	if woke.PowerState != PowerStateAwake || woke.SleepingAt != "" || woke.SleepReason != "" || woke.LastActivityAt != st.stamp() {
		t.Fatalf("WakeSwarm = %+v", woke)
	}
	snap, err := st.LoadSwarm("nap")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range snap.Members {
		wantState := MemberStateWaiting
		if m.Name == "gone" {
			wantState = MemberStateKilled
		}
		if m.State != wantState {
			t.Errorf("woken member %s = %q, want %q", m.Name, m.State, wantState)
		}
		if m.Name == "fo" && (m.WaitSince != 7 || !m.MentionsOnly || m.WorktreePath != "/wt/fo" || m.Branch != "swarm/feat-001") {
			t.Errorf("sleep/wake changed fo: %+v", m)
		}
	}

	now = now.Add(time.Minute)
	if err := st.TouchSwarmActivity("nap"); err != nil {
		t.Fatal(err)
	}
	if snap, err := st.LoadSwarm("nap"); err != nil || snap.LastActivityAt != st.stamp() {
		t.Fatalf("LastActivityAt = %q, %v; want %q", snap.LastActivityAt, err, st.stamp())
	}
}

func TestLegacySwarmDefaultsAndNonLiveLifecycle(t *testing.T) {
	st := NewStore(t.TempDir())
	writeLegacy := func(id string, live bool) {
		t.Helper()
		if err := os.MkdirAll(st.SwarmDir(id), 0o755); err != nil {
			t.Fatal(err)
		}
		data := fmt.Sprintf(`{"version":1,"swarmId":%q,"title":"Old","repoPaths":[],"createdAt":"2025-01-01T00:00:00Z","live":%v}`, id, live)
		if err := os.WriteFile(filepath.Join(st.SwarmDir(id), fileSwarmJSON), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLegacy("old-live", true)
	writeLegacy("old-done", false)

	if snap, err := st.LoadSwarm("old-live"); err != nil || snap.PowerState != PowerStateAwake || snap.Lock != nil {
		t.Fatalf("legacy live swarm = %+v, %v", snap, err)
	}
	if snap, err := st.LoadSwarm("old-done"); err != nil || snap.PowerState != "" {
		t.Fatalf("legacy concluded swarm power state = %q, %v", snap.PowerState, err)
	}
	if m, err := st.SleepSwarm("old-live", ""); err != nil || m.PowerState != PowerStateSleeping {
		t.Fatalf("sleep legacy swarm = %+v, %v", m, err)
	}

	for name, op := range map[string]func(id string) error{
		"SleepSwarm":         func(id string) error { _, err := st.SleepSwarm(id, ""); return err },
		"MarkSwarmWaking":    func(id string) error { _, err := st.MarkSwarmWaking(id); return err },
		"WakeSwarm":          func(id string) error { _, err := st.WakeSwarm(id); return err },
		"TouchSwarmActivity": st.TouchSwarmActivity,
		"SetAutoSleep":       func(id string) error { _, err := st.SetAutoSleep(id, 1); return err },
		"SetHostSessionID":   func(id string) error { _, err := st.SetHostSessionID(id, "h"); return err },
		"AcquireLock":        func(id string) error { _, err := st.AcquireLock(id, "c", "", "", 0, false); return err },
	} {
		if err := op("old-done"); !errors.Is(err, exit.Transition) {
			t.Errorf("%s on concluded swarm: %v, want Transition", name, err)
		}
		if err := op("missing"); !errors.Is(err, exit.NotFound) {
			t.Errorf("%s on missing swarm: %v, want NotFound", name, err)
		}
	}

	for _, state := range []string{PowerStateAwake, PowerStateSleeping, PowerStateWaking} {
		if !ValidPowerState(state) {
			t.Errorf("ValidPowerState(%q) = false", state)
		}
	}
	if ValidPowerState("") || ValidPowerState("off") {
		t.Error("ValidPowerState accepted an unknown state")
	}
}

func TestRemoveDaemonInfoIfMatchesOwner(t *testing.T) {
	stateDir := t.TempDir()
	if err := RemoveDaemonInfoIf(stateDir, 1, "t"); err != nil {
		t.Fatalf("missing file: %v", err)
	}
	info := DaemonInfo{URL: "http://127.0.0.1:1", PID: 41, Token: "mine"}
	if err := WriteDaemonInfo(stateDir, info); err != nil {
		t.Fatal(err)
	}
	for _, other := range []DaemonInfo{{PID: 42, Token: "mine"}, {PID: 41, Token: "theirs"}} {
		if err := RemoveDaemonInfoIf(stateDir, other.PID, other.Token); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadDaemonInfo(stateDir); err != nil || got.Token != "mine" {
			t.Fatalf("removed another daemon's file for %+v: %v", other, err)
		}
	}
	if err := RemoveDaemonInfoIf(stateDir, 41, "mine"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(DaemonInfoPath(stateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner's file remains: %v", err)
	}
	if err := os.WriteFile(DaemonInfoPath(stateDir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveDaemonInfoIf(stateDir, 0, ""); err == nil {
		t.Fatal("unreadable file reported as success")
	}
	if data, err := os.ReadFile(DaemonInfoPath(stateDir)); err != nil || string(data) != "{" {
		t.Fatalf("unreadable file was changed: %q, %v", data, err)
	}
}

// On Windows the rename over swarmd.json fails while a reader holds it open.
func TestWriteDaemonInfoRetriesWhileFileIsOpen(t *testing.T) {
	stateDir := t.TempDir()
	info := DaemonInfo{URL: "http://127.0.0.1:1", PID: 1, Token: "old"}
	if err := WriteDaemonInfo(stateDir, info); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(DaemonInfoPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	time.AfterFunc(30*time.Millisecond, func() {
		_ = reader.Close()
		close(closed)
	})
	info.Token = "new"
	err = WriteDaemonInfo(stateDir, info)
	<-closed
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ReadDaemonInfo(stateDir); err != nil || got.Token != "new" {
		t.Fatalf("after rewrite: %+v, %v", got, err)
	}
}
