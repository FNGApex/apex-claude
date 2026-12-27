package globalstore

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/exit"
)

func isolateStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "apex-store")
	t.Setenv(EnvStoreDir, dir)
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t",
	} {
		t.Setenv(k, v)
	}
	return dir
}

func TestInitNotesStatusAndBareRemoteSync(t *testing.T) {
	storeDir := isolateStore(t)

	// Create a bare remote repo to test full commit + pull + push + conflict handling.
	bare := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", "-b", "main", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}

	initRes, err := Init(bare, "main")
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if !initRes.Created || initRes.Dir != storeDir || initRes.Branch != "main" {
		t.Fatalf("InitResult = %+v", initRes)
	}

	// Global notes append & read (LF-safe).
	if _, err := AppendNote("GLOBAL.md", "Prefer Rust workspace checks via apex lease"); err != nil {
		t.Fatalf("AppendNote: %v", err)
	}
	_, content, err := ReadNotes("GLOBAL.md")
	if err != nil || !strings.Contains(content, "- Prefer Rust workspace checks via apex lease\n") || strings.ContainsRune(content, '\r') {
		t.Fatalf("ReadNotes = %q, %v", content, err)
	}

	// First sync commits & pushes to empty bare remote.
	syncRes, err := Sync(SyncOptions{Message: "test: first sync"})
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if !syncRes.Committed || !syncRes.Pushed {
		t.Fatalf("Sync 1 result = %+v", syncRes)
	}

	// Clean status check.
	st, err := Status()
	if err != nil || !st.GitRepo || len(st.DirtyFiles) != 0 {
		t.Fatalf("Status = %+v, %v", st, err)
	}

	// Simulate oversized file (> 5 MiB) refused before committing.
	big := filepath.Join(storeDir, "projects", "demo", "huge.bin")
	if err := os.MkdirAll(filepath.Dir(big), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, make([]byte, maxSyncFileBytes+10), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(SyncOptions{}); !errors.Is(err, exit.Transition) {
		t.Fatalf("oversized sync err = %v, want Transition", err)
	}
	_ = os.Remove(big)

	// Simulate second machine pushing a conflicting edit to GLOBAL.md -> Sync must abort cleanly with exit.Conflict.
	clone := filepath.Join(t.TempDir(), "machine2")
	if out, err := exec.Command("git", "clone", "-q", bare, clone).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(clone, "GLOBAL.md"), []byte("machine2 conflicting change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(clone, "add", "GLOBAL.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(clone, "commit", "-q", "-m", "machine2 edit"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(clone, "push", "-q", "origin", "main"); err != nil {
		t.Fatal(err)
	}

	if _, err := SetNotes("GLOBAL.md", "machine1 conflicting change\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(SyncOptions{Message: "machine1 edit"}); !errors.Is(err, exit.Conflict) {
		t.Fatalf("conflict sync err = %v, want Conflict", err)
	}
}
