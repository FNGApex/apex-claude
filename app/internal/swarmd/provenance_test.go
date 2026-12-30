package swarmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"apex/internal/swarm"
)

func TestProvenanceMCPAndRPCAndCoreMembers(t *testing.T) {
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)
	repoDir := initTestGitRepo(t)

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":            "Provenance Test",
		"rootThreadId":     "thread-prov",
		"repoPaths":        []string{repoDir},
		"preferredHarness": "claude",
	}, &snap); err != nil {
		t.Fatalf("swarm.create: %v", err)
	}
	swarmID := snap.SwarmID

	// 1. Daemon-seeded core members (swarm-orch, hw-watchdog, merge-<repo>) have empty SpawnedBy.
	seenCore := map[string]bool{}
	for _, m := range snap.Members {
		if m.SpawnedBy != "" {
			t.Fatalf("core member %q has unexpected SpawnedBy=%q", m.Name, m.SpawnedBy)
		}
		seenCore[m.Role] = true
	}
	for _, role := range []string{swarm.RoleSwarmOrchestrator, swarm.RoleHardwareWatchdog, swarm.RoleMergeResolver} {
		if !seenCore[role] {
			t.Fatalf("expected daemon-seeded core member with role %q, got %+v", role, snap.Members)
		}
	}

	// Verify raw members.json omits spawnedBy for core members.
	rawMembers, err := os.ReadFile(filepath.Join(d.Store().SwarmDir(swarmID), "members.json"))
	if err != nil {
		t.Fatalf("read members.json: %v", err)
	}
	var parsedMembers struct {
		Members map[string]map[string]any `json:"members"`
	}
	if err := json.Unmarshal(rawMembers, &parsedMembers); err != nil {
		t.Fatalf("unmarshal members.json: %v", err)
	}
	for name, fields := range parsedMembers.Members {
		if _, has := fields["spawnedBy"]; has {
			t.Fatalf("core member %q should omit spawnedBy in JSON, got %v", name, fields)
		}
	}

	// Create feat-001 so worker spawns link into feat-001.WorkerNames.
	ft, err := d.Store().CreateFeature(swarmID, swarm.CreateFeatureOpts{
		ID:               "feat-001",
		Title:            "Provenance Feature",
		RepoPath:         repoDir,
		OrchestratorName: "fo-feat-001",
	})
	if err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	// 2. MCP swarm_member_add by authenticated swarm-orch spawning fo-feat-001 sets SpawnedBy == "swarm-orch".
	soToken, ok := d.Runner().MemberToken(swarmID, defaultSwarmOrchName)
	if !ok {
		t.Fatalf("missing MCP token for %s", defaultSwarmOrchName)
	}
	noWT := false
	res := mcpCallTool(t, d.MCPURL(), soToken, "swarm_member_add", map[string]any{
		"name":      "fo-feat-001",
		"role":      swarm.RoleFeatureOrchestrator,
		"brief":     "orchestrate feat-001",
		"harness":   "claude",
		"featureId": ft.ID,
		"worktree":  noWT,
	})
	if res.IsError {
		t.Fatalf("swarm-orch swarm_member_add fo-feat-001 failed: %+v", res.Content)
	}
	var foMember swarm.Member
	if err := json.Unmarshal([]byte(res.Content[0].Text), &foMember); err != nil {
		t.Fatalf("decode fo-feat-001: %v", err)
	}
	if foMember.SpawnedBy != defaultSwarmOrchName {
		t.Fatalf("fo-feat-001.SpawnedBy = %q, want %q", foMember.SpawnedBy, defaultSwarmOrchName)
	}

	// 3. MCP swarm_member_add rejects caller-supplied "spawnedBy" field (cannot spoof SpawnedBy).
	spoofRes := mcpCallTool(t, d.MCPURL(), soToken, "swarm_member_add", map[string]any{
		"name":      "spoof-worker",
		"role":      swarm.RoleSwarmWorker,
		"brief":     "attempt spoof",
		"harness":   "claude",
		"featureId": ft.ID,
		"worktree":  noWT,
		"spawnedBy": "fo-feat-001",
	})
	if !spoofRes.IsError {
		t.Fatalf("expected MCP swarm_member_add with spawnedBy to be rejected, got %+v", spoofRes)
	}
	if !strings.Contains(spoofRes.Content[0].Text, "spawnedBy") {
		t.Fatalf("expected error mentioning unknown field spawnedBy, got %q", spoofRes.Content[0].Text)
	}
	if got := d.lookupMember(swarmID, "spoof-worker"); got != nil {
		t.Fatalf("spoof-worker should not have been created: %+v", got)
	}

	// 4. MCP swarm_member_add by authenticated fo-feat-001 spawning w-1 sets SpawnedBy == "fo-feat-001"
	//    AND appends "w-1" to feat-001.WorkerNames.
	foToken, ok := d.Runner().MemberToken(swarmID, "fo-feat-001")
	if !ok {
		t.Fatalf("missing MCP token for fo-feat-001")
	}
	wRes := mcpCallTool(t, d.MCPURL(), foToken, "swarm_member_add", map[string]any{
		"name":     "w-1",
		"role":     swarm.RoleSwarmWorker,
		"brief":    "implement slice 1",
		"harness":  "claude",
		"worktree": noWT,
	})
	if wRes.IsError {
		t.Fatalf("fo-feat-001 swarm_member_add w-1 failed: %+v", wRes.Content)
	}
	var w1 swarm.Member
	if err := json.Unmarshal([]byte(wRes.Content[0].Text), &w1); err != nil {
		t.Fatalf("decode w-1: %v", err)
	}
	if w1.SpawnedBy != "fo-feat-001" {
		t.Fatalf("w-1.SpawnedBy = %q, want %q", w1.SpawnedBy, "fo-feat-001")
	}
	if w1.FeatureID != ft.ID {
		t.Fatalf("w-1.FeatureID = %q, want %q", w1.FeatureID, ft.ID)
	}

	// Also verify fo-feat-001 cannot spoof spawnedBy via MCP.
	foSpoof := mcpCallTool(t, d.MCPURL(), foToken, "swarm_member_add", map[string]any{
		"name":      "w-spoof",
		"role":      swarm.RoleSwarmWorker,
		"brief":     "spoof from fo",
		"harness":   "claude",
		"worktree":  noWT,
		"spawnedBy": "hitl",
	})
	if !foSpoof.IsError {
		t.Fatalf("expected fo-feat-001 spoofed spawnedBy rejected, got %+v", foSpoof)
	}

	// 5. RPC swarm.member.add sets SpawnedBy == "hitl" and ignores/does not allow spoofing SpawnedBy.
	var wHitl swarm.Member
	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId":   swarmID,
		"name":      "w-hitl",
		"role":      swarm.RoleSwarmWorker,
		"brief":     "operator spawned worker",
		"harness":   "claude",
		"featureId": ft.ID,
		"worktree":  noWT,
		"spawnedBy": "swarm-orch",
	}, &wHitl); err != nil {
		t.Fatalf("rpc swarm.member.add failed: %v", err)
	}
	if wHitl.SpawnedBy != swarm.RoleHITL {
		t.Fatalf("rpc swarm.member.add SpawnedBy = %q, want %q", wHitl.SpawnedBy, swarm.RoleHITL)
	}

	// Verify persisted snapshot has all provenance & WorkerNames intact.
	afterSnap, err := d.Store().LoadSwarm(swarmID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	membersByName := make(map[string]swarm.Member, len(afterSnap.Members))
	for _, m := range afterSnap.Members {
		membersByName[m.Name] = m
	}
	if membersByName["fo-feat-001"].SpawnedBy != defaultSwarmOrchName {
		t.Fatalf("persisted fo-feat-001.SpawnedBy = %q, want %q", membersByName["fo-feat-001"].SpawnedBy, defaultSwarmOrchName)
	}
	if membersByName["w-1"].SpawnedBy != "fo-feat-001" {
		t.Fatalf("persisted w-1.SpawnedBy = %q, want %q", membersByName["w-1"].SpawnedBy, "fo-feat-001")
	}
	if membersByName["w-hitl"].SpawnedBy != swarm.RoleHITL {
		t.Fatalf("persisted w-hitl.SpawnedBy = %q, want %q", membersByName["w-hitl"].SpawnedBy, swarm.RoleHITL)
	}

	var gotFeature *swarm.FeatureTask
	for i := range afterSnap.Features {
		if afterSnap.Features[i].ID == ft.ID {
			gotFeature = &afterSnap.Features[i]
			break
		}
	}
	if gotFeature == nil {
		t.Fatalf("feature %q not found", ft.ID)
	}
	wantWorkers := []string{"w-1", "w-hitl"}
	if !slices.Equal(gotFeature.WorkerNames, wantWorkers) {
		t.Fatalf("feat-001.WorkerNames = %v, want %v", gotFeature.WorkerNames, wantWorkers)
	}
}

func TestRunnerConcurrentSpawnMemberWorkerNamesAndRetire(t *testing.T) {
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":            "Concurrent Runner Spawn",
		"rootThreadId":     "thread-conc-runner",
		"preferredHarness": "claude",
	}, &snap); err != nil {
		t.Fatalf("swarm.create: %v", err)
	}
	swarmID := snap.SwarmID

	ft, err := d.Store().CreateFeature(swarmID, swarm.CreateFeatureOpts{
		ID:               "feat-conc-runner",
		Title:            "Concurrent Runner Feature",
		OrchestratorName: "fo-feat-conc-runner",
	})
	if err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	const numWorkers = 8
	noWT := false
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, numWorkers)
	want := make([]string, numWorkers)

	for i := range numWorkers {
		name := fmt.Sprintf("rw-%02d", i)
		want[i] = name
		wg.Add(1)
		go func(workerName string) {
			defer wg.Done()
			<-start
			m, err := d.Runner().SpawnMember(context.Background(), SpawnMemberOpts{
				SwarmID:   swarmID,
				Name:      workerName,
				Role:      swarm.RoleSwarmWorker,
				Brief:     "concurrent work",
				Harness:   "claude",
				FeatureID: ft.ID,
				SpawnedBy: "  " + ft.OrchestratorName + " ",
				Worktree:  &noWT,
			})
			if err != nil {
				errs <- fmt.Errorf("SpawnMember %s: %w", workerName, err)
				return
			}
			if m.SpawnedBy != ft.OrchestratorName {
				errs <- fmt.Errorf("SpawnMember %s SpawnedBy = %q, want %q", workerName, m.SpawnedBy, ft.OrchestratorName)
			}
		}(name)
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}

	loaded, err := d.Store().LoadSwarm(swarmID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	got := findDaemonFeatureWorkers(t, loaded.Features, ft.ID)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("concurrent Runner WorkerNames = %v, want %v", got, want)
	}

	// Retire every worker and verify all worker names remain in FeatureTask.WorkerNames.
	for _, name := range want {
		d.Runner().StopMember(swarmID, name)
		if _, err := d.Store().RetireMember(swarmID, name, ""); err != nil {
			t.Fatalf("RetireMember %s: %v", name, err)
		}
	}

	afterRetire, err := d.Store().LoadSwarm(swarmID)
	if err != nil {
		t.Fatalf("LoadSwarm after retire: %v", err)
	}
	gotAfter := findDaemonFeatureWorkers(t, afterRetire.Features, ft.ID)
	sort.Strings(gotAfter)
	if !slices.Equal(gotAfter, want) {
		t.Fatalf("WorkerNames after retire = %v, want %v", gotAfter, want)
	}
}

func findDaemonFeatureWorkers(t *testing.T, features []swarm.FeatureTask, id string) []string {
	t.Helper()
	for _, f := range features {
		if f.ID == id {
			return append([]string(nil), f.WorkerNames...)
		}
	}
	t.Fatalf("feature %q not found", id)
	return nil
}
