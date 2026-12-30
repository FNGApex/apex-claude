package swarmd

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"apex/internal/swarm"
)

func TestHardwareDecisionWakesRequester(t *testing.T) {
	for _, status := range []string{swarm.ToolRequestApproved, swarm.ToolRequestRejected} {
		t.Run(status, func(t *testing.T) {
			f := newChildFactory()
			d, id := newChildDaemon(t, f)
			spawnChild(t, d, id, "worker", "request hardware")
			session := recv(t, "worker session", f.sessions)
			first := recv(t, "request turn", session.turns)
			sha := strings.Repeat("a", 40)
			expiry := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			args, err := json.Marshal(map[string]string{
				"toolName": "build", "purpose": "verify", "commitSha": sha, "expiresAt": expiry,
			})
			if err != nil {
				t.Fatal(err)
			}
			worker := MemberIdentity{SwarmID: id, MemberName: "worker", Role: swarm.RoleSwarmWorker}
			res := d.callMCPTool(t.Context(), worker, "swarm_hardware_request", args)
			if res.IsError {
				t.Fatalf("request failed: %+v", res)
			}
			var req swarm.HardwareToolRequest
			if err := json.Unmarshal([]byte(res.Content[0].Text), &req); err != nil {
				t.Fatal(err)
			}
			recordWait(t, d, id, "worker", 0)
			first.end <- "end_turn"
			waitParked(t, d, id, "worker")

			decided, err := d.decideHardwareTool(id, req.ID, swarm.RoleHardwareWatchdog, status, "check @all")
			if err != nil || decided.CommitSHA != sha || decided.ExpiresAt != expiry {
				t.Fatalf("decision = %+v, err = %v", decided, err)
			}
			turn := recv(t, "decision wake", session.turns)
			turn.end <- "end_turn"
			waitParked(t, d, id, "worker")
			if _, err := d.decideHardwareTool(id, req.ID, swarm.RoleHardwareWatchdog, status, "duplicate"); err == nil {
				t.Fatal("duplicate decision succeeded")
			}
			posts, err := d.store.ReadBoard(id, 0, 0, nil)
			if err != nil || len(posts) != 1 {
				t.Fatalf("decision posts = %+v, err = %v", posts, err)
			}
			post := posts[0]
			if len(post.Mentions) != 1 || post.Mentions[0] != "worker" || !strings.Contains(turn.text, post.Text) ||
				!strings.Contains(post.Text, req.ID) || !strings.Contains(post.Text, status) {
				t.Fatalf("unexpected post %+v or wake %q", post, turn.text)
			}
			if status == swarm.ToolRequestApproved && (!strings.Contains(post.Text, sha) || !strings.Contains(post.Text, expiry)) {
				t.Fatalf("missing approval scope in %q", post.Text)
			}
		})
	}
}
