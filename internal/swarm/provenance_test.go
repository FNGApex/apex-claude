package swarm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAddMemberSpawnedByPersistenceAndOmission(t *testing.T) {
	st := NewStore(t.TempDir())
	meta, err := st.CreateSwarm(CreateSwarmOpts{
		SwarmID: "sw-prov-json",
		Title:   "Provenance JSON",
	})
	if err != nil {
		t.Fatalf("CreateSwarm: %v", err)
	}

	seeded, err := st.AddMember(meta.SwarmID, Member{
		Name: "swarm-orch",
		Role: RoleSwarmOrchestrator,
	})
	if err != nil {
		t.Fatalf("AddMember swarm-orch: %v", err)
	}
	if seeded.SpawnedBy != "" {
		t.Fatalf("expected empty SpawnedBy for seeded member, got %q", seeded.SpawnedBy)
	}

	trimmed, err := st.AddMember(meta.SwarmID, Member{
		Name:      "fo-feat-001",
		Role:      RoleFeatureOrchestrator,
		FeatureID: "feat-001",
		SpawnedBy: "  swarm-orch \t",
	})
	if err != nil {
		t.Fatalf("AddMember fo-feat-001: %v", err)
	}
	if trimmed.SpawnedBy != "swarm-orch" {
		t.Fatalf("expected trimmed SpawnedBy %q, got %q", "swarm-orch", trimmed.SpawnedBy)
	}

	// Verify raw members.json omits spawnedBy when empty and persists it when non-empty.
	rawBytes, err := os.ReadFile(filepath.Join(st.SwarmDir(meta.SwarmID), fileMembersJSON))
	if err != nil {
		t.Fatalf("read members.json: %v", err)
	}
	var rawFile struct {
		Members map[string]map[string]any `json:"members"`
	}
	if err := json.Unmarshal(rawBytes, &rawFile); err != nil {
		t.Fatalf("unmarshal members.json: %v", err)
	}
	if _, hasKey := rawFile.Members["swarm-orch"]["spawnedBy"]; hasKey {
		t.Fatalf("expected spawnedBy omitted from JSON for empty SpawnedBy, got %v", rawFile.Members["swarm-orch"])
	}
	if got, _ := rawFile.Members["fo-feat-001"]["spawnedBy"].(string); got != "swarm-orch" {
		t.Fatalf("expected spawnedBy %q in members.json, got %q", "swarm-orch", got)
	}

	snap, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	byName := make(map[string]Member, len(snap.Members))
	for _, m := range snap.Members {
		byName[m.Name] = m
	}
	if byName["swarm-orch"].SpawnedBy != "" {
		t.Fatalf("LoadSwarm swarm-orch.SpawnedBy = %q, want empty", byName["swarm-orch"].SpawnedBy)
	}
	if byName["fo-feat-001"].SpawnedBy != "swarm-orch" {
		t.Fatalf("LoadSwarm fo-feat-001.SpawnedBy = %q, want %q", byName["fo-feat-001"].SpawnedBy, "swarm-orch")
	}
}

func TestAddMemberAppendsWorkerNamesToMatchingFeature(t *testing.T) {
	st := NewStore(t.TempDir())
	clock := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	st.now = func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	}

	meta, err := st.CreateSwarm(CreateSwarmOpts{
		SwarmID: "sw-prov-match",
		Title:   "WorkerNames Matching",
	})
	if err != nil {
		t.Fatalf("CreateSwarm: %v", err)
	}

	// Succeeds cleanly when no feature exists yet (e.g. before CreateFeature).
	if _, err := st.AddMember(meta.SwarmID, Member{
		Name:      "w-early",
		Role:      RoleSwarmWorker,
		FeatureID: "feat-missing",
		SpawnedBy: "fo-missing",
	}); err != nil {
		t.Fatalf("AddMember before CreateFeature failed: %v", err)
	}

	// Create feat-10 first (to ensure prefix "feat-1" cannot accidentally match "feat-10").
	f10, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{
		ID:               "feat-10",
		Title:            "Feature Ten",
		OrchestratorName: "fo-feat-10",
	})
	if err != nil {
		t.Fatalf("CreateFeature feat-10: %v", err)
	}

	// Worker targeting feat-1 when only feat-10 exists must NOT match feat-10
	// (even if SpawnedBy matches feat-10's orchestrator).
	if _, err := st.AddMember(meta.SwarmID, Member{
		Name:      "w-nonmatch-prefix",
		Role:      RoleSwarmWorker,
		FeatureID: "feat-1",
		SpawnedBy: "fo-feat-10",
	}); err != nil {
		t.Fatalf("AddMember w-nonmatch-prefix: %v", err)
	}

	snap, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	if ft := findFeatureByID(t, snap.Features, "feat-10"); len(ft.WorkerNames) != 0 {
		t.Fatalf("feat-10 unexpectedly matched feat-1 worker: %v", ft.WorkerNames)
	}

	// Now create feat-1 with a pre-seeded worker name to test deduplication.
	f1, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{
		ID:               "feat-1",
		Title:            "Feature One",
		OrchestratorName: "fo-feat-1",
		WorkerNames:      []string{"w-pre"},
	})
	if err != nil {
		t.Fatalf("CreateFeature feat-1: %v", err)
	}

	// Non-worker role with matching FeatureID must NOT be appended to WorkerNames.
	if _, err := st.AddMember(meta.SwarmID, Member{
		Name:      "fo-feat-1",
		Role:      RoleFeatureOrchestrator,
		FeatureID: "feat-1",
		SpawnedBy: "swarm-orch",
	}); err != nil {
		t.Fatalf("AddMember fo-feat-1: %v", err)
	}

	// Exact FeatureID match appends to feat-1 only and updates UpdatedAt.
	if _, err := st.AddMember(meta.SwarmID, Member{
		Name:      "w-f1-a",
		Role:      RoleSwarmWorker,
		FeatureID: "feat-1",
		SpawnedBy: "fo-feat-1",
	}); err != nil {
		t.Fatalf("AddMember w-f1-a: %v", err)
	}

	// Deduplicates worker name already present in WorkerNames.
	if _, err := st.AddMember(meta.SwarmID, Member{
		Name:      "w-pre",
		Role:      RoleSwarmWorker,
		FeatureID: "feat-1",
		SpawnedBy: "fo-feat-1",
	}); err != nil {
		t.Fatalf("AddMember w-pre: %v", err)
	}

	// Fallback by SpawnedBy == OrchestratorName when FeatureID is empty.
	if _, err := st.AddMember(meta.SwarmID, Member{
		Name:      "w-f10-fallback",
		Role:      RoleSwarmWorker,
		SpawnedBy: "fo-feat-10",
	}); err != nil {
		t.Fatalf("AddMember w-f10-fallback: %v", err)
	}

	// Skips orchestrator self even if added with RoleSwarmWorker.
	fSelf, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{
		ID:               "feat-self",
		Title:            "Self Check",
		OrchestratorName: "same-name",
	})
	if err != nil {
		t.Fatalf("CreateFeature feat-self: %v", err)
	}
	if _, err := st.AddMember(meta.SwarmID, Member{
		Name:      "same-name",
		Role:      RoleSwarmWorker,
		FeatureID: fSelf.ID,
		SpawnedBy: "same-name",
	}); err != nil {
		t.Fatalf("AddMember same-name: %v", err)
	}

	snap, err = st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm final: %v", err)
	}

	gotF1 := findFeatureByID(t, snap.Features, f1.ID)
	wantF1 := []string{"w-pre", "w-f1-a"}
	if !slices.Equal(gotF1.WorkerNames, wantF1) {
		t.Fatalf("feat-1 WorkerNames = %v, want %v", gotF1.WorkerNames, wantF1)
	}
	if gotF1.UpdatedAt == f1.UpdatedAt {
		t.Fatalf("expected feat-1 UpdatedAt to advance on worker append, stayed %s", gotF1.UpdatedAt)
	}

	gotF10 := findFeatureByID(t, snap.Features, f10.ID)
	wantF10 := []string{"w-f10-fallback"}
	if !slices.Equal(gotF10.WorkerNames, wantF10) {
		t.Fatalf("feat-10 WorkerNames = %v, want %v", gotF10.WorkerNames, wantF10)
	}
	if gotF10.UpdatedAt == f10.UpdatedAt {
		t.Fatalf("expected feat-10 UpdatedAt to advance on worker append, stayed %s", gotF10.UpdatedAt)
	}

	gotSelf := findFeatureByID(t, snap.Features, fSelf.ID)
	if len(gotSelf.WorkerNames) != 0 {
		t.Fatalf("expected orchestrator self skipped from WorkerNames, got %v", gotSelf.WorkerNames)
	}
}

func TestAddMemberConcurrentPreservesAllWorkerNamesAndRetireKeepsThem(t *testing.T) {
	st := NewStore(t.TempDir())
	meta, err := st.CreateSwarm(CreateSwarmOpts{
		SwarmID: "sw-prov-concurrent",
		Title:   "Concurrent Workers",
	})
	if err != nil {
		t.Fatalf("CreateSwarm: %v", err)
	}

	ft, err := st.CreateFeature(meta.SwarmID, CreateFeatureOpts{
		ID:               "feat-conc",
		Title:            "Concurrent Feature",
		OrchestratorName: "fo-feat-conc",
	})
	if err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	const numWorkers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, numWorkers)
	want := make([]string, numWorkers)

	for i := range numWorkers {
		name := fmt.Sprintf("w-%02d", i)
		want[i] = name
		wg.Add(1)
		go func(workerName string, useFallback bool) {
			defer wg.Done()
			<-start
			m := Member{
				Name:      workerName,
				Role:      RoleSwarmWorker,
				SpawnedBy: ft.OrchestratorName,
			}
			if !useFallback {
				m.FeatureID = ft.ID
			}
			if _, err := st.AddMember(meta.SwarmID, m); err != nil {
				errs <- fmt.Errorf("AddMember %s: %w", workerName, err)
			}
		}(name, i%2 == 1)
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}

	snap, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm: %v", err)
	}
	got := append([]string(nil), findFeatureByID(t, snap.Features, ft.ID).WorkerNames...)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("concurrent WorkerNames = %v, want %v", got, want)
	}

	// Retire every worker and verify WorkerNames retains all 8 names.
	for _, name := range want {
		if _, err := st.RetireMember(meta.SwarmID, name, "refl-"+strings.TrimPrefix(name, "w-")); err != nil {
			t.Fatalf("RetireMember %s: %v", name, err)
		}
	}

	afterRetire, err := st.LoadSwarm(meta.SwarmID)
	if err != nil {
		t.Fatalf("LoadSwarm after retire: %v", err)
	}
	if afterRetire.KilledCount != numWorkers {
		t.Fatalf("KilledCount = %d, want %d", afterRetire.KilledCount, numWorkers)
	}
	gotAfter := append([]string(nil), findFeatureByID(t, afterRetire.Features, ft.ID).WorkerNames...)
	sort.Strings(gotAfter)
	if !slices.Equal(gotAfter, want) {
		t.Fatalf("WorkerNames after retire = %v, want %v", gotAfter, want)
	}
}

func findFeatureByID(t *testing.T, features []FeatureTask, id string) FeatureTask {
	t.Helper()
	for _, f := range features {
		if f.ID == id {
			return f
		}
	}
	t.Fatalf("feature %q not found in %+v", id, features)
	return FeatureTask{}
}
