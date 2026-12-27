package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/globalstore"
)

func TestStateNotesAndGlobalOffloadCLI(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "apex-store")
	t.Setenv(globalstore.EnvStoreDir, storeDir)
	root := initTestGitRepo(t)
	addTestAgent(t, root, "orchestrator")

	// Initialize global store (local git repo, no remote).
	code, out, errs := apex(t, root, "state", "init", "--json")
	if code != 0 || !strings.Contains(out, `"created": true`) {
		t.Fatalf("state init: %d %s\n%s", code, errs, out)
	}
	if code, _, errs := apex(t, root, "notes", "append", "Always run apex precommit before merge"); code != 0 {
		t.Fatalf("notes append: %d %s", code, errs)
	}
	code, out, errs = apex(t, root, "notes", "show")
	if code != 0 || !strings.Contains(out, "- Always run apex precommit before merge") {
		t.Fatalf("notes show: %d %s\n%s", code, errs, out)
	}

	// Create repo ledger item + workers dir, then offload state to global store via --global.
	if code, _, errs := apex(t, root, "add", "task", "offload me", "--agent", "orchestrator"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	workersDir := filepath.Join(root, ".apex", "workers")
	if err := os.MkdirAll(workersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workersDir, "keep-local.txt"), []byte("wt"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errs = apex(t, root, "config", "offload", "--global", "--json")
	if code != 0 {
		t.Fatalf("config offload --global: %d %s", code, errs)
	}
	var res struct {
		NewStateDir   string `json:"newStateDir"`
		NewWorkersDir string `json:"newWorkersDir"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.NewStateDir, filepath.Join(storeDir, "projects")) {
		t.Fatalf("expected NewStateDir under global store projects/, got %s", res.NewStateDir)
	}
	// Workers MUST remain in-repo at <root>/.apex/workers and NOT be copied into offloaded stateDir!
	if _, err := os.Stat(filepath.Join(workersDir, "keep-local.txt")); err != nil {
		t.Fatalf("expected workers file kept in repo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(res.NewStateDir, "workers", "keep-local.txt")); !os.IsNotExist(err) {
		t.Fatalf("workers file leaked into offloaded stateDir!")
	}

	// State sync commits local changes cleanly.
	code, out, errs = apex(t, root, "state", "sync", "--json")
	if code != 0 || !strings.Contains(out, `"committed": true`) {
		t.Fatalf("state sync: %d %s\n%s", code, errs, out)
	}
}
