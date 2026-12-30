package swarmd

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"apex/internal/swarm"
)

func TestMergeHoldMCPAndResolverWake(t *testing.T) {
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	repo := t.TempDir()
	orch := MemberIdentity{SwarmID: id, MemberName: "orch", Role: swarm.RoleSwarmOrchestrator}
	fo := MemberIdentity{SwarmID: id, MemberName: "fo", Role: swarm.RoleFeatureOrchestrator}
	resolver := MemberIdentity{SwarmID: id, MemberName: "resolver", Role: swarm.RoleMergeResolver}
	for _, member := range []MemberIdentity{orch, fo, resolver} {
		_, err := d.store.AddMember(id, swarm.Member{
			Name: member.MemberName, Role: member.Role, State: swarm.MemberStateWaiting,
			RepoPath: repo, Harness: "claude", Model: "fake",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	call := func(actor MemberIdentity, tool, args string) swarm.MergeRequest {
		t.Helper()
		res := d.callMCPTool(t.Context(), actor, tool, json.RawMessage(args))
		var mr swarm.MergeRequest
		if res.IsError || json.Unmarshal([]byte(res.Content[0].Text), &mr) != nil || mr.ID == "" {
			t.Fatalf("%s: %+v", tool, res)
		}
		return mr
	}
	submit := func() swarm.MergeRequest {
		t.Helper()
		ft, err := d.store.CreateFeature(id, swarm.CreateFeatureOpts{Title: "test", RepoPath: repo, OrchestratorName: "fo"})
		if err != nil {
			t.Fatal(err)
		}
		return call(fo, "swarm_merge_submit", fmt.Sprintf(`{"featureId":%q,"reviewedCommitSha":"abc","reviewedTreeSha":"def","reviewedBy":"one"}`, ft.ID))
	}
	first := submit()
	session := recv(t, "resolver", f.sessions)
	checkWake := func(mr swarm.MergeRequest) {
		t.Helper()
		turn := recv(t, "review", session.turns)
		if !strings.Contains(turn.text, "Merge request "+mr.ID+" ready") {
			t.Fatalf("wrong wake: %s", turn.text)
		}
		turn.end <- "end_turn"
		waitParked(t, d, id, resolver.MemberName)
	}
	checkWake(first)
	second := submit()
	hold := fmt.Sprintf(`{"mrId":%q,"hold":true,"holdReason":"pending"}`, first.ID)
	for _, actor := range []MemberIdentity{fo, resolver} {
		if res := d.callMCPTool(t.Context(), actor, "swarm_merge_hold", json.RawMessage(hold)); !res.IsError {
			t.Fatalf("hold allowed for %s", actor.Role)
		}
	}
	if got := call(orch, "swarm_merge_hold", hold); !got.Hold || got.HoldReason != "pending" {
		t.Fatalf("hold result: %+v", got)
	}
	checkWake(second)
	for _, args := range []string{`{}`, `{"compact":false,"includePosts":false}`} {
		res := d.callMCPTool(t.Context(), resolver, "swarm_status", json.RawMessage(args))
		var snap swarm.SwarmSnapshot
		if res.IsError || json.Unmarshal([]byte(res.Content[0].Text), &snap) != nil || len(snap.MergeQueue) != 2 {
			t.Fatalf("resolver status: %+v", res)
		}
		mr := snap.MergeQueue[0]
		if mr.ID != first.ID || !mr.Hold || mr.HoldReason != "pending" || mr.ReviewedCommitSHA != "abc" ||
			mr.ReviewedTreeSHA != "def" || mr.ReviewedBy != "one" || snap.MergeQueue[1].Status != swarm.MergeStatusReviewing {
			t.Fatalf("unexpected resolver queue: %+v", snap.MergeQueue)
		}
	}
	noFlag := fmt.Sprintf(`{"mrId":%q}`, first.ID)
	if res := d.callMCPTool(t.Context(), orch, "swarm_merge_hold", json.RawMessage(noFlag)); !res.IsError {
		t.Fatal("omitting hold must not release a request")
	}
	// No other eligible request remains. Releasing the first must wake it again.
	call(orch, "swarm_merge_hold", fmt.Sprintf(`{"mrId":%q,"hold":true}`, second.ID))
	call(orch, "swarm_merge_hold", fmt.Sprintf(`{"mrId":%q,"hold":false}`, first.ID))
	checkWake(first)
	approved := call(resolver, "swarm_merge_verdict", fmt.Sprintf(`{"mrId":%q,"status":"approved","reason":"ok","reviewedBy":"two"}`, first.ID))
	if approved.ReviewedBy != "two" || approved.ReviewedCommitSHA != "abc" || approved.ReviewedTreeSHA != "def" {
		t.Fatalf("approval result: %+v", approved)
	}
	prompt := formatRolePreamble(MemberSpec{Role: swarm.RoleMergeResolver})
	if !strings.Contains(prompt, "before git merge") || !strings.Contains(prompt, "swarm_status(compact:false, includePosts:false)") || !strings.Contains(prompt, "held") {
		t.Fatalf("resolver missing recheck: %s", prompt)
	}
}
