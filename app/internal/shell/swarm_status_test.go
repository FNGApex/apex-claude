package shell

import (
	"encoding/json"
	"strings"
	"testing"

	"apex/app/internal/mcpbroker"
	"apex/internal/swarm"
)

func TestMCPSwarmStatusAndRead(t *testing.T) {
	dir := t.TempDir()
	mock := newMockSwarmDaemon(t, dir)
	mock.snap.Members[0].Task = "brief"
	mock.snap.Members = append(mock.snap.Members, swarm.Member{Name: "retired", Killed: true})
	mock.snap.Posts = append(mock.snap.Posts, swarm.BoardPost{Seq: 2, Text: "recent " + mock.token})
	mock.snap.ToolRequests = []swarm.HardwareToolStatus{{
		ID: "hw-1", ToolName: "test " + mock.token, Pool: mock.server.URL, CommitSHA: mock.token, ExpiresAt: mock.token,
	}}
	mock.snap.MergeQueue = []swarm.MergeRequest{{
		ID: "mr-1", Hold: true, HoldReason: mock.token, ReviewedBy: mock.token, ReviewedTreeSHA: mock.token, ReviewedCommitSHA: mock.token,
	}}
	mock.snap.Watchdog = &swarm.HardwareSnapshot{TopProcesses: []swarm.ProcessTelemetry{{Name: "go", Command: "secret-command"}}}
	svc := NewSwarmService(dir, newCaptureEmitter())
	t.Cleanup(func() { _ = svc.ServiceShutdown() })
	m := &SessionManager{swarmSvc: svc, threads: map[string]*thread{"root": {id: "root"}}}

	check := func(v any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(v)
		if err != nil || strings.Contains(string(b), mock.token) || strings.Contains(string(b), mock.server.URL) || strings.Contains(string(b), "secret-command") {
			t.Fatalf("redaction: %s, %v", b, err)
		}
	}
	v, err := m.SwarmStatus(t.Context(), "root", mcpbroker.SwarmStatusArgs{})
	check(v, err)
	all := v.([]swarm.SwarmSnapshot)
	if len(all) != 1 || len(all[0].Members) != 1 || all[0].Members[0].Task != "" || len(all[0].Posts) != 0 || len(all[0].ToolRequests) != 1 {
		t.Fatalf("compact list: %+v", all)
	}
	compact := false
	v, err = m.SwarmStatus(t.Context(), "root", mcpbroker.SwarmStatusArgs{
		SwarmID: mock.snap.SwarmID, Compact: &compact, IncludePosts: true, IncludeKilled: true, PostLimit: 1,
	})
	check(v, err)
	s := v.(swarm.SwarmSnapshot)
	if len(s.Members) != 2 || s.Members[0].Task != "brief" || len(s.Posts) != 1 || s.Posts[0].Seq != 2 || s.Watchdog == nil || len(s.ToolRequests) != 1 {
		t.Fatalf("full status: %+v", s)
	}
	v, err = m.SwarmRead(t.Context(), "root", mcpbroker.SwarmReadArgs{SwarmID: mock.snap.SwarmID})
	check(v, err)
	read := v.(swarm.BoardReadResult)
	if read.Count != 2 || len(read.Posts) != 2 {
		t.Fatalf("read: %+v", read)
	}
}
