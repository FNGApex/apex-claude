package main

import (
	"encoding/json"
	"strings"
	"testing"

	"apex/internal/board"
)

func TestBoardOwnAndMergeQueueCLI(t *testing.T) {
	root := initTestGitRepo(t)
	addTestAgent(t, root, "ui")
	addTestAgent(t, root, "api")

	if code, _, errs := apex(t, root, "add", "task", "render board", "--agent", "ui"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	if code, _, errs := apex(t, root, "claim", "1", "--owner", "ui", "--start", "--agent", "ui"); code != 0 {
		t.Fatalf("claim: %d %s", code, errs)
	}
	if code, _, errs := apex(t, root, "own", "--coordinator", "ui", "--item", "ui/001", "app/frontend/**"); code != 0 {
		t.Fatalf("own ui: %d %s", code, errs)
	}
	code, out, errs := apex(t, root, "own", "--coordinator", "api", "app/frontend/src")
	if code != 0 || !strings.Contains(out, "WARNING overlap") {
		t.Fatalf("own api overlap: %d %s\n%s", code, errs, out)
	}
	if code, _, errs := apex(t, root, "board", "need", "--coordinator", "api", "--kind", "approval", "Approve endpoint break"); code != 0 {
		t.Fatalf("board need: %d %s", code, errs)
	}
	if code, _, errs := apex(t, root, "merge-queue", "enqueue", "--coordinator", "ui", "--branch", "feat/ui", "--base", "main"); code != 0 {
		t.Fatalf("mq enqueue: %d %s", code, errs)
	}
	if code, _, errs := apex(t, root, "merge-queue", "next"); code != 0 {
		t.Fatalf("mq next: %d %s", code, errs)
	}
	code, out, errs = apex(t, root, "board", "--json")
	if code != 0 {
		t.Fatalf("board --json: %d %s", code, errs)
	}
	var snap board.Snapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Coordinators) != 2 || len(snap.Overlaps) != 1 || len(snap.MergeQueue) != 1 || len(snap.NeedsYou) < 2 {
		t.Fatalf("unexpected board snapshot: coords=%d overlaps=%d mq=%d needs=%d",
			len(snap.Coordinators), len(snap.Overlaps), len(snap.MergeQueue), len(snap.NeedsYou))
	}
	if code, _, errs := apex(t, root, "merge-queue", "complete", "mq-001", "--note", "merged cleanly"); code != 0 {
		t.Fatalf("mq complete: %d %s", code, errs)
	}
	if code, _, errs := apex(t, root, "unown", "--coordinator", "api"); code != 0 {
		t.Fatalf("unown: %d %s", code, errs)
	}
}
