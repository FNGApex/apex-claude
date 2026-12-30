package swarm

import (
	"errors"
	"testing"

	"apex/internal/exit"
)

func TestMergeHoldQueueAndReview(t *testing.T) {
	st := NewStore(t.TempDir())
	const id = "merge-holds"
	if _, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: id}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []Member{
		{Name: "orch", Role: RoleSwarmOrchestrator},
		{Name: "resolver", Role: RoleMergeResolver, RepoPath: "repo"},
		{Name: "fo", Role: RoleFeatureOrchestrator},
	} {
		m.State = MemberStateWaiting
		if _, err := st.AddMember(id, m); err != nil {
			t.Fatal(err)
		}
	}
	submit := func(repo string) MergeRequest {
		t.Helper()
		ft, err := st.CreateFeature(id, CreateFeatureOpts{Title: "test", RepoPath: repo, OrchestratorName: "fo"})
		if err != nil {
			t.Fatal(err)
		}
		mr, err := st.SubmitMergeRequest(id, SubmitMergeRequestOpts{
			FeatureID: ft.ID, ReviewedCommitSHA: " abc ", ReviewedTreeSHA: " def ", ReviewedBy: " reviewer ",
		})
		if err != nil {
			t.Fatal(err)
		}
		return mr
	}
	first, second, third := submit("repo"), submit("repo"), submit("repo")
	other := submit("other")
	for _, actor := range []string{"resolver", "fo", "unknown"} {
		if _, _, err := st.SetMergeHold(id, first.ID, actor, true, ""); !errors.Is(err, exit.Transition) {
			t.Fatalf("hold by %s: %v", actor, err)
		}
	}
	change := func(mr MergeRequest, hold bool, wantNext string) MergeRequest {
		t.Helper()
		got, next, err := st.SetMergeHold(id, mr.ID, "orch", hold, " pause ")
		if err != nil || got.Hold != hold || (hold && got.Status != MergeStatusQueued) || (!hold && got.HoldReason != "") {
			t.Fatalf("hold=%v: %+v, %v", hold, got, err)
		}
		if (wantNext == "") != (next == nil) || next != nil && (next.ID != wantNext || next.Hold || next.Status != MergeStatusReviewing) {
			t.Fatalf("want promotion %q, got %+v", wantNext, next)
		}
		return got
	}
	change(second, true, "")
	change(first, true, third.ID)
	snap, err := st.LoadSwarm(id)
	if err != nil {
		t.Fatal(err)
	}
	got := snap.MergeQueue[0]
	if !got.Hold || got.HoldReason != "pause" || got.ReviewedCommitSHA != "abc" || got.ReviewedTreeSHA != "def" || got.ReviewedBy != "reviewer" {
		t.Fatalf("persisted request: %+v", got)
	}
	if snap.MergeQueue[3].ID != other.ID || snap.MergeQueue[3].Status != MergeStatusReviewing {
		t.Fatalf("other repo changed: %+v", snap.MergeQueue[3])
	}
	if _, _, err := st.ResolveMergeRequest(id, first.ID, "resolver", MergeStatusApproved, "", ""); !errors.Is(err, exit.Transition) {
		t.Fatalf("approve held: %v", err)
	}
	if got := change(second, false, ""); got.Status != MergeStatusQueued {
		t.Fatalf("release preempted active review: %+v", got)
	}
	_, next, err := st.ResolveMergeRequest(id, third.ID, "resolver", MergeStatusRejected, "conflict", "")
	if err != nil || next == nil || next.ID != second.ID {
		t.Fatalf("expected held first to be skipped: %+v, %v", next, err)
	}
	_, next, err = st.ResolveMergeRequestWithReview(id, second.ID, "resolver", MergeStatusApproved, "ok", "123",
		MergeReview{ReviewedCommitSHA: " new ", ReviewedBy: " final "})
	if err != nil || next != nil {
		t.Fatalf("only held request remains: %+v, %v", next, err)
	}
	if _, _, err := st.SetMergeHold(id, second.ID, "orch", true, ""); !errors.Is(err, exit.Transition) {
		t.Fatalf("hold approved: %v", err)
	}
	change(first, false, first.ID)
	change(first, false, "")
	snap, err = st.LoadSwarm(id)
	if err != nil {
		t.Fatal(err)
	}
	got = snap.MergeQueue[1]
	if got.ReviewedCommitSHA != "new" || got.ReviewedTreeSHA != "def" || got.ReviewedBy != "final" || got.MergeCommit != "123" {
		t.Fatalf("persisted approval: %+v", got)
	}
}
