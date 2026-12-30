package swarm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStatusCompactAndFilters(t *testing.T) {
	long := strings.Repeat("private brief\n", 1000)
	s := SwarmSnapshot{
		SwarmID: "demo", WorkingCount: 10, KilledCount: 40, PostCount: 100,
		HostID: "remote", PowerState: PowerStateAwake, Lock: &SwarmLock{ClientID: "holder", LockID: "secret"},
		Plan: &Plan{Tasks: map[string]string{"a": long}}, Screenshots: []Screenshot{{DataURL: long}},
		Features: []FeatureTask{
			{ID: "active", Status: FeatureStatusImplementing, Prompt: long, Summary: long},
			{ID: "done", Status: FeatureStatusCompleted, Prompt: long},
		},
		MergeQueue: []MergeRequest{{ID: "review", Status: MergeStatusReviewing, VerdictReason: strings.Repeat("界", 3000)}},
		Watchdog:   &HardwareSnapshot{TopProcesses: []ProcessTelemetry{{Name: "go", Command: "secret"}}},
	}
	for i := range 50 {
		s.Members = append(s.Members, Member{Name: fmt.Sprintf("worker-%d", i), Task: long, LastPostSnippet: long,
			Role: RoleSwarmWorker, State: MemberStateWorking, FeatureID: "active", Killed: i >= 10})
	}
	for i := range 100 {
		s.Posts = append(s.Posts, BoardPost{Seq: i + 1, Text: strings.Repeat("界", 3000)})
	}
	got := s.Status(StatusOptions{})
	raw, err := json.Marshal(got)
	if err != nil || len(raw) > 4096 || strings.Contains(string(raw), "private brief") || strings.Contains(string(raw), "secret") {
		t.Fatalf("compact size or disclosure: %d bytes, %v", len(raw), err)
	}
	t.Logf("compact status: %d bytes", len(raw))
	if len(got.Members) != 10 || got.KilledCount != 40 || got.PostCount != 100 || len(got.Posts) != 0 ||
		len(got.Features) != 1 || got.Features[0].ID != "active" || got.MergeQueue[0].ID != "review" ||
		got.HostID != "remote" || got.Lock.ClientID != "holder" || got.PowerState != PowerStateAwake {
		t.Fatalf("lost status metadata: %s", raw)
	}
	full := false
	for _, tc := range []struct{ limit, want int }{{0, 5}, {-1, 5}, {2, 2}, {100000, 50}} {
		out := s.Status(StatusOptions{Compact: &full, IncludeKilled: true, IncludePosts: true, PostLimit: tc.limit})
		if len(out.Posts) != tc.want || out.Posts[0].Seq != 101-tc.want || utf8.RuneCountInString(out.Posts[0].Text) != 513 ||
			len(out.Members) != 50 || len(out.Features) != 2 || out.Members[0].Task == "" || len(out.Features[0].Prompt) > 4100 ||
			out.Watchdog.TopProcesses[0].Command != "" || out.Lock.LockID != "" {
			t.Fatalf("unexpected full status for limit %d", tc.limit)
		}
	}
	if s.Members[0].Task != long || s.Features[0].Prompt != long || s.Lock.LockID != "secret" ||
		s.Watchdog.TopProcesses[0].Command != "secret" || utf8.RuneCountInString(s.Posts[99].Text) != 3000 {
		t.Fatal("status mutated source")
	}
}

func TestStatusHardwareRequests(t *testing.T) {
	store := NewStore(t.TempDir())
	meta, err := store.CreateSwarm(CreateSwarmOpts{Title: "hardware"})
	if err != nil {
		t.Fatal(err)
	}
	sha, expiry := strings.Repeat("a", 40), "2030-01-02T00:00:00Z"
	state := WatchdogState{ToolRequests: []HardwareToolRequest{
		{ID: "pending", RequestedBy: "worker", Status: ToolRequestPending, Command: "secret", CommitSHA: sha, ExpiresAt: expiry},
		{ID: "late", Status: ToolRequestRejected, DecidedAt: "2026-01-02T00:00:00Z", DecisionNote: "secret"},
	}}
	for i := range 8 {
		state.ToolRequests = append(state.ToolRequests, HardwareToolRequest{
			ID: fmt.Sprint(i), ToolName: "test", Purpose: "secret", Command: "secret",
			Status: ToolRequestApproved, DecidedAt: fmt.Sprintf("2026-01-01T00:00:0%dZ", i),
		})
	}
	if err := store.SaveWatchdogState(meta.SwarmID, state); err != nil {
		t.Fatal(err)
	}
	s, err := store.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatal(err)
	}
	full := false
	for _, opts := range []StatusOptions{{}, {Compact: &full}} {
		out := s.Status(opts)
		raw, err := json.Marshal(out)
		r := out.ToolRequests
		if err != nil || strings.Contains(string(raw), "secret") || len(r) != 6 || r[0].ID != "pending" ||
			r[0].CommitSHA != sha || r[0].ExpiresAt != expiry || r[0].RequestedBy != "worker" || r[1].ID != "late" || r[2].ID != "7" {
			t.Fatalf("hardware summary: %s, %v", raw, err)
		}
	}
}
