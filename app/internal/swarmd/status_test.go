package swarmd

import (
	"encoding/json"
	"strings"
	"testing"

	"apex/internal/swarm"
)

func TestMCPSwarmStatusAndMemberResponses(t *testing.T) {
	props := allMCPToolDefs()["swarm_status"].InputSchema["properties"].(map[string]any)
	for _, key := range []string{"compact", "includePosts", "includeKilled", "postLimit"} {
		if props[key] == nil {
			t.Fatalf("missing %s", key)
		}
	}
	h := newHostFixture(t)
	id := MemberIdentity{SwarmID: h.id, Role: swarm.RoleSwarmOrchestrator, MemberName: defaultSwarmOrchName}
	call := func(name, args string) string {
		t.Helper()
		res := h.d.callMCPTool(t.Context(), id, name, []byte(args))
		if res.IsError || res.StructuredContent == nil {
			t.Fatalf("%s: %+v", name, res)
		}
		return res.Content[0].Text
	}
	add := call("swarm_member_add", `{"name":"test-worker","role":"swarm-worker","brief":"private brief","worktree":false}`)
	if strings.Contains(add, "private brief") || !strings.Contains(add, `"spawnedBy":"swarm-orch"`) {
		t.Fatalf("add: %s", add)
	}
	call("swarm_post", `{"text":"board one"}`)
	call("swarm_post", `{"text":"board two"}`)
	if got := call("swarm_status", "{}"); strings.Contains(got, "private brief") || strings.Contains(got, "board two") || !strings.Contains(got, "test-worker") {
		t.Fatalf("default: %s", got)
	}
	retire := call("swarm_member_retire", `{"name":"test-worker"}`)
	if strings.Contains(retire, "private brief") || !strings.Contains(retire, `"killed":true`) {
		t.Fatalf("retire: %s", retire)
	}
	if got := call("swarm_status", "{}"); strings.Contains(got, "test-worker") {
		t.Fatalf("retired member in default: %s", got)
	}
	got := call("swarm_status", `{"compact":false,"includePosts":true,"includeKilled":true,"postLimit":1}`)
	var out swarm.SwarmSnapshot
	if err := json.Unmarshal([]byte(got), &out); err != nil || len(out.Posts) != 1 || !strings.Contains(got, "private brief") {
		t.Fatalf("full: %s, %v", got, err)
	}
}
