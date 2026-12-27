package board

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"apex/internal/exit"
	"apex/internal/ledger"
)

func setupBoardRepo(t *testing.T) (string, *Store) {
	t.Helper()
	root := t.TempDir()
	for _, agent := range []string{"ui", "api"} {
		skillDir := filepath.Join(root, ".agents", "skills", agent)
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: "+agent+"\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, st
}

func TestPathsOverlapDetection(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"app/frontend", "app/frontend/src/App.svelte", true},
		{"app/frontend/**", "app/frontend/src/lib", true},
		{"app/frontend", "app/internal", false},
		{"crates/render", "crates/render-vk", false},
		{"cmd/apex/main.go", "cmd/apex/main.go", true},
		{"docs/*.md", "docs/readme.md", true},
	}
	for _, tc := range cases {
		if got := PathsOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("PathsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestOwnershipOverlapsAndRelease(t *testing.T) {
	_, st := setupBoardRepo(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return now }

	if _, ov, err := st.ClaimPaths("ui", "ui/001", []string{"app/frontend/**"}, time.Hour); err != nil || len(ov) != 0 {
		t.Fatalf("first ClaimPaths = (%v, %v)", ov, err)
	}
	_, ov, err := st.ClaimPaths("api", "api/001", []string{"app/frontend/src/lib", "internal/api"}, time.Hour)
	if err != nil || len(ov) != 1 {
		t.Fatalf("overlapping ClaimPaths = (%+v, %v), want 1 overlap", ov, err)
	}
	if err := st.ReleasePaths("api", []string{"app/frontend/src/lib"}); err != nil {
		t.Fatal(err)
	}
	snap, err := st.Snapshot("")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Overlaps) != 0 {
		t.Fatalf("expected 0 overlaps after release, got %+v", snap.Overlaps)
	}
	// Expiry clears claims automatically.
	now = now.Add(2 * time.Hour)
	snap, err = st.Snapshot("")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Ownership) != 0 {
		t.Fatalf("expected expired claims pruned, got %+v", snap.Ownership)
	}
}

func TestMergeQueueSerialized(t *testing.T) {
	_, st := setupBoardRepo(t)
	e1, err := st.EnqueueMerge("ui", "feat/ui-card", "master", "ui/001", "npm test")
	if err != nil || e1.ID != "mq-001" || e1.Status != MergeQueued {
		t.Fatalf("Enqueue 1 = (%+v, %v)", e1, err)
	}
	if _, err := st.EnqueueMerge("ui", "feat/ui-card", "master", "ui/001", ""); !errors.Is(err, exit.Transition) {
		t.Fatalf("duplicate branch enqueue err = %v, want Transition", err)
	}
	e2, err := st.EnqueueMerge("api", "feat/api-v2", "master", "api/001", "go test ./...")
	if err != nil || e2.ID != "mq-002" {
		t.Fatalf("Enqueue 2 = (%+v, %v)", e2, err)
	}
	next, err := st.NextMerge()
	if err != nil || next.ID != "mq-001" || next.Status != MergeRunning {
		t.Fatalf("NextMerge = (%+v, %v)", next, err)
	}
	// Serialized: cannot start second while first is running.
	if _, err := st.NextMerge(); !errors.Is(err, exit.Transition) {
		t.Fatalf("second NextMerge while running err = %v, want Transition", err)
	}
	if _, err := st.UpdateMerge("mq-001", MergeMerged, "tests passed"); err != nil {
		t.Fatalf("UpdateMerge merged: %v", err)
	}
	next2, err := st.NextMerge()
	if err != nil || next2.ID != "mq-002" {
		t.Fatalf("NextMerge 2 = (%+v, %v)", next2, err)
	}
	if _, err := st.UpdateMerge("mq-002", MergeCancelled, "superseded"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func TestSnapshotAggregatesCoordinatorsNeedsAndRender(t *testing.T) {
	root, st := setupBoardRepo(t)
	uiLedger, err := ledger.Open(root, "ui")
	if err != nil {
		t.Fatal(err)
	}
	it, _, err := uiLedger.Add("task", "build coordinator board pane")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uiLedger.Claim(it.ID, "ui", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	handoff := "---\ncheckout: " + root + "\nbranch: feat/ui\nhead: abc123\n---\n## Open threads\n- Waiting on dark theme contrast approval\n"
	if err := os.WriteFile(filepath.Join(uiLedger.Dir(), "handoff.md"), []byte(handoff), 0o644); err != nil {
		t.Fatal(err)
	}
	need, err := st.PostNeed("api", "approval", "Approve schema migration v2", "api/004")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := st.Snapshot("")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Coordinators) != 1 || snap.Coordinators[0].Name != "ui" || snap.Coordinators[0].InProgressCount != 1 {
		t.Fatalf("coordinators = %+v", snap.Coordinators)
	}
	if len(snap.NeedsYou) != 2 {
		t.Fatalf("needsYou = %+v, want 2 (handoff thread + explicit need)", snap.NeedsYou)
	}
	var buf bytes.Buffer
	RenderText(&buf, snap)
	out := buf.String()
	for _, want := range []string{"NEEDS YOU (2)", "COORDINATORS (1)", "build coordinator board pane", "Approve schema migration v2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("RenderText missing %q:\n%s", want, out)
		}
	}
	if _, err := st.ResolveNeed(need.ID, "approved"); err != nil {
		t.Fatal(err)
	}
	snap2, err := st.Snapshot("")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.NeedsYou) != 1 {
		t.Fatalf("needsYou after resolve = %+v, want 1", snap2.NeedsYou)
	}
}
