package reflection

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestStore(t *testing.T, start time.Time) (*Store, func(d time.Duration)) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "reflections")
	s := NewStore(dir)
	var mu sync.Mutex
	cur := start
	s.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}
	return s, advance
}

func TestWriteAndRoundTripSpecialYAMLAndMultiline(t *testing.T) {
	base := time.Date(2026, 12, 28, 12, 34, 56, 0, time.UTC)
	s, _ := newTestStore(t, base)

	in := Reflection{
		SwarmID:   "swarm: #1 [alpha]",
		FeatureID: "feat-true",
		RepoPath:  `C:\Users\dev\repo: "quoted"`,
		Role:      RoleFeatureOrchestrator,
		AgentName: "fo-alpha #1",
		Harness:   "agy",
		Model:     "gemini-helium: high",
		Summary:   "Completed feature: \"alpha\" with #edge-cases",
		WentRight: []string{
			"Zero conflicts: rebase was clean",
			"Multiline finding:\nline two\nline three",
		},
		WentWrong: []string{
			"Watcher polled too slowly #perf",
		},
		Inconsistencies: []string{
			"SKILL.md said `.claude/` while AGENTS.md said `.apex/`",
		},
		ToolingProposals: []string{
			"Add `apex reflect digest --since` flag",
		},
		Evidence: []string{
			"internal/reflection/reflection.go:1",
		},
		Notes: "Paragraph one.\n\n## Embedded Heading\n\n```yaml\nkey: \"value\"\n```\n\n## Went Wrong\n\nNot a separate section!",
	}

	got, err := s.Write(in)
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if got.ID != "20261228-123456-0001" {
		t.Fatalf("unexpected ID: %q", got.ID)
	}
	if got.Status != StatusPending {
		t.Fatalf("expected pending, got %q", got.Status)
	}
	if got.CreatedAt != "2026-12-28T12:34:56Z" {
		t.Fatalf("unexpected CreatedAt: %q", got.CreatedAt)
	}
	if !strings.HasSuffix(filepath.Base(got.Path), "-feature-orchestrator-fo-alpha-1.md") {
		t.Fatalf("unexpected filename: %s", filepath.Base(got.Path))
	}

	raw, err := os.ReadFile(got.Path)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if bytes.ContainsRune(raw, '\r') {
		t.Fatalf("output file contains CR byte")
	}

	loaded, err := s.Show(got.ID)
	if err != nil {
		t.Fatalf("Show failed: %v", err)
	}
	if loaded.SwarmID != in.SwarmID {
		t.Errorf("SwarmID mismatch: got %q want %q", loaded.SwarmID, in.SwarmID)
	}
	if loaded.RepoPath != in.RepoPath {
		t.Errorf("RepoPath mismatch: got %q want %q", loaded.RepoPath, in.RepoPath)
	}
	if loaded.AgentName != in.AgentName {
		t.Errorf("AgentName mismatch: got %q want %q", loaded.AgentName, in.AgentName)
	}
	if loaded.Model != in.Model {
		t.Errorf("Model mismatch: got %q want %q", loaded.Model, in.Model)
	}
	if loaded.Summary != in.Summary {
		t.Errorf("Summary mismatch: got %q want %q", loaded.Summary, in.Summary)
	}
	if !reflect.DeepEqual(loaded.WentRight, in.WentRight) {
		t.Errorf("WentRight mismatch:\ngot:  %#v\nwant: %#v", loaded.WentRight, in.WentRight)
	}
	if !reflect.DeepEqual(loaded.WentWrong, in.WentWrong) {
		t.Errorf("WentWrong mismatch: got %#v want %#v", loaded.WentWrong, in.WentWrong)
	}
	if !reflect.DeepEqual(loaded.Inconsistencies, in.Inconsistencies) {
		t.Errorf("Inconsistencies mismatch: got %#v want %#v", loaded.Inconsistencies, in.Inconsistencies)
	}
	if !reflect.DeepEqual(loaded.ToolingProposals, in.ToolingProposals) {
		t.Errorf("ToolingProposals mismatch: got %#v want %#v", loaded.ToolingProposals, in.ToolingProposals)
	}
	if !reflect.DeepEqual(loaded.Evidence, in.Evidence) {
		t.Errorf("Evidence mismatch: got %#v want %#v", loaded.Evidence, in.Evidence)
	}
	if loaded.Notes != in.Notes {
		t.Errorf("Notes mismatch:\ngot:\n%q\nwant:\n%q", loaded.Notes, in.Notes)
	}
}

func TestCRLFNormalizationAndParse(t *testing.T) {
	s, _ := newTestStore(t, time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))

	entry, err := s.Write(Reflection{
		Role:      RoleSwarmWorker,
		AgentName: "worker-crlf",
		Summary:   "line1\r\nline2\rline3",
		WentRight: []string{"win\r\ncheck"},
		Notes:     "note a\r\nnote b\rnote c\r\n",
	})
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	raw, err := os.ReadFile(entry.Path)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if bytes.ContainsRune(raw, '\r') {
		t.Fatalf("expected LF-only output, found CR")
	}

	// Simulate an externally edited CRLF file and ensure Parse normalizes it cleanly.
	crlf := bytes.ReplaceAll(raw, []byte("\n"), []byte("\r\n"))
	parsed, err := Parse(crlf)
	if err != nil {
		t.Fatalf("Parse CRLF failed: %v", err)
	}
	if parsed.Summary != "line1\nline2\nline3" {
		t.Fatalf("Summary mismatch: %q", parsed.Summary)
	}
	if parsed.Notes != "note a\nnote b\nnote c" {
		t.Fatalf("Notes mismatch: %q", parsed.Notes)
	}
	if !reflect.DeepEqual(parsed.WentRight, []string{"win\ncheck"}) {
		t.Fatalf("WentRight mismatch: %#v", parsed.WentRight)
	}
}

func TestWriteValidation(t *testing.T) {
	s, _ := newTestStore(t, time.Now().UTC())

	cases := []struct {
		name string
		in   Reflection
	}{
		{"bad role", Reflection{Role: "unknown", AgentName: "a", Summary: "ok"}},
		{"missing agent", Reflection{Role: RoleSwarmWorker, Summary: "ok"}},
		{"bad agent slash", Reflection{Role: RoleSwarmWorker, AgentName: "a/b", Summary: "ok"}},
		{"empty content", Reflection{Role: RoleSwarmWorker, AgentName: "w1"}},
		{"bad status", Reflection{Role: RoleSwarmWorker, AgentName: "w1", Summary: "ok", Status: "archived"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Write(tc.in)
			if !errors.Is(err, ErrUsage) {
				t.Fatalf("expected ErrUsage, got %v", err)
			}
		})
	}

	// Finding without summary should succeed.
	if _, err := s.Write(Reflection{
		Role:      RoleSwarmWorker,
		AgentName: "w1",
		WentWrong: []string{"no summary needed when finding present"},
	}); err != nil {
		t.Fatalf("expected finding-only write to succeed, got %v", err)
	}
}

func TestListFiltersStatsConsumeIdempotencyAndDigest(t *testing.T) {
	base := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	s, advance := newTestStore(t, base)

	// Empty store behaves cleanly.
	items, err := s.List(Filter{})
	if err != nil || len(items) != 0 {
		t.Fatalf("empty List: items=%d err=%v", len(items), err)
	}
	st, err := s.Stats()
	if err != nil || st.Total != 0 || st.ByRole == nil || st.BySwarm == nil {
		t.Fatalf("empty Stats: %+v err=%v", st, err)
	}

	r1, err := s.Write(Reflection{
		SwarmID:          "swarm-1",
		FeatureID:        "feat-a",
		Role:             RoleSwarmWorker,
		AgentName:        "w-1",
		Summary:          "Built parser",
		WentRight:        []string{"Clean tests"},
		WentWrong:        []string{"Slow initial scan"},
		ToolingProposals: []string{"Cache index"},
	})
	if err != nil {
		t.Fatal(err)
	}
	advance(10 * time.Second)
	r2, err := s.Write(Reflection{
		SwarmID:         "swarm-1",
		FeatureID:       "feat-b",
		Role:            RoleMergeResolver,
		AgentName:       "mr-1",
		Summary:         "Merged feat-a",
		Inconsistencies: []string{"Two scripts define exit codes"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Same second as r2 to test sequence bump.
	r3, err := s.Write(Reflection{
		SwarmID:   "swarm-2",
		FeatureID: "feat-c",
		Role:      RoleSwarmOrchestrator,
		AgentName: "so-1",
		Summary:   "Swarm checkpoint",
		Notes:     "All workers reported in.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if r3.ID <= r2.ID {
		t.Fatalf("expected r3.ID (%s) > r2.ID (%s)", r3.ID, r2.ID)
	}

	// List newest-first.
	all, err := s.List(Filter{Status: "all"})
	if err != nil || len(all) != 3 {
		t.Fatalf("List all: len=%d err=%v", len(all), err)
	}
	if all[0].ID != r3.ID || all[1].ID != r2.ID || all[2].ID != r1.ID {
		t.Fatalf("unexpected order: %s, %s, %s", all[0].ID, all[1].ID, all[2].ID)
	}

	// Filter by SwarmID, Role, FeatureID.
	bySwarm, err := s.List(Filter{SwarmID: "swarm-1"})
	if err != nil || len(bySwarm) != 2 {
		t.Fatalf("bySwarm: len=%d err=%v", len(bySwarm), err)
	}
	byRole, err := s.List(Filter{Role: RoleMergeResolver})
	if err != nil || len(byRole) != 1 || byRole[0].ID != r2.ID {
		t.Fatalf("byRole: %+v err=%v", byRole, err)
	}
	byFeat, err := s.List(Filter{FeatureID: "feat-a"})
	if err != nil || len(byFeat) != 1 || byFeat[0].ID != r1.ID {
		t.Fatalf("byFeat: %+v err=%v", byFeat, err)
	}

	// Stats before consume.
	st, err = s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Pending != 3 || st.Consumed != 0 || st.Total != 3 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.OldestPending != r1.CreatedAt || st.NewestPending != r3.CreatedAt {
		t.Fatalf("unexpected pending bounds: oldest=%s newest=%s", st.OldestPending, st.NewestPending)
	}
	if st.BySwarm["swarm-1"] != 2 || st.BySwarm["swarm-2"] != 1 {
		t.Fatalf("unexpected BySwarm: %+v", st.BySwarm)
	}

	// Digest includes headings grouped by role.
	digest, err := s.BuildDigest(Filter{Status: StatusPending})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# Reflection Digest",
		"Total reflections: 3 (3 pending, 0 consumed)",
		"## Went Wrong",
		"### swarm-worker",
		"Slow initial scan",
		"## Inconsistencies",
		"### merge-resolver",
		"Two scripts define exit codes",
		"## Tooling Proposals",
		"Cache index",
		"## Went Right",
		"Clean tests",
		"## Notes",
		"All workers reported in.",
	} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest missing %q:\n%s", want, digest)
		}
	}
	if strings.ContainsRune(digest, '\r') {
		t.Fatalf("digest contains CR")
	}

	// Consume with nonexistent ID fails without mutating valid ID.
	advance(5 * time.Second)
	if _, err := s.Consume([]string{r1.ID, "missing-id"}, "cycle-bad"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	checkR1, _ := s.Show(r1.ID)
	if checkR1.Status != StatusPending {
		t.Fatalf("r1 should remain pending after failed Consume")
	}

	// Consume r1.
	consumed, err := s.Consume([]string{r1.ID, r1.ID}, "cycle-001")
	if err != nil || len(consumed) != 1 || consumed[0].ID != r1.ID {
		t.Fatalf("Consume r1: %+v err=%v", consumed, err)
	}
	origConsumedAt := consumed[0].ConsumedAt

	// Consume r1 again is idempotent and does not overwrite consumedAt/consumedBy.
	advance(60 * time.Second)
	again, err := s.Consume([]string{r1.ID}, "cycle-002")
	if err != nil || len(again) != 0 {
		t.Fatalf("expected idempotent 0 consumed, got %+v err=%v", again, err)
	}
	after, err := s.Show(r1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.ConsumedAt != origConsumedAt || after.ConsumedBy != "cycle-001" {
		t.Fatalf("consume metadata overwritten: %+v", after)
	}

	// ConsumeAll marks remaining 2 pending entries.
	rest, err := s.ConsumeAll("cycle-002")
	if err != nil || len(rest) != 2 {
		t.Fatalf("ConsumeAll: len=%d err=%v", len(rest), err)
	}
	st, err = s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Pending != 0 || st.Consumed != 3 || st.OldestPending != "" || st.NewestPending != "" {
		t.Fatalf("unexpected stats after ConsumeAll: %+v", st)
	}

	// Empty pending digest.
	emptyDigest, err := s.BuildDigest(Filter{Status: StatusPending})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emptyDigest, "_No matching reflections._") {
		t.Fatalf("unexpected empty digest:\n%s", emptyDigest)
	}
}

func TestConcurrentWrites(t *testing.T) {
	s, _ := newTestStore(t, time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC))
	const n = 12
	var wg sync.WaitGroup
	ids := make(chan string, n)
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := s.Write(Reflection{
				Role:      RoleSwarmWorker,
				AgentName: "worker",
				Summary:   "concurrent reflection",
				Evidence:  []string{string(rune('a' + i))},
			})
			if err != nil {
				errs <- err
				return
			}
			ids <- r.ID
		}(i)
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write error: %v", err)
	}
	seen := map[string]bool{}
	for id := range ids {
		if seen[id] {
			t.Fatalf("duplicate ID generated: %s", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Fatalf("got %d unique IDs, want %d", len(seen), n)
	}
}

func TestParseSingleQuotedAndErrors(t *testing.T) {
	doc := `---
id: 20261228-120000-0001
role: 'hitl'
agentName: 'operator''s session'
createdAt: 2026-12-28T12:00:00Z
status: pending
---

## Summary

Quick note

## Went Right

* Star bullet works
`
	r, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if r.AgentName != "operator's session" {
		t.Fatalf("unexpected AgentName: %q", r.AgentName)
	}
	if !reflect.DeepEqual(r.WentRight, []string{"Star bullet works"}) {
		t.Fatalf("unexpected WentRight: %#v", r.WentRight)
	}

	if _, err := Parse([]byte("no frontmatter")); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt, got %v", err)
	}
	if _, err := Parse([]byte("---\nid: 1\n---\n")); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for missing keys, got %v", err)
	}
}
