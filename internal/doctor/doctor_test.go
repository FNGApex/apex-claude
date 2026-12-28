package doctor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"apex/internal/exit"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestDiagnoseAntiPatternsAndQuietWindowMaintain(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Isolate lease dir so active machine leases never interfere with this unit test.
	t.Setenv("APEX_LEASE_DIR", filepath.Join(t.TempDir(), "leases"))
	t.Setenv("APEX_MACHINE_CONFIG", filepath.Join(t.TempDir(), "machine.json"))

	runGit(t, root, "init", "-q", "-b", "main")
	runGit(t, root, "config", "core.autocrlf", "false")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "a.txt")
	runGit(t, root, "commit", "-q", "-m", "init")

	// Enable Windows fsmonitor anti-pattern and verify Diagnose detects it.
	if runtime.GOOS == "windows" {
		runGit(t, root, "config", "--local", "core.fsmonitor", "true")
	}
	rep, err := Diagnose(root)
	if err != nil {
		t.Fatalf("Diagnose: %v", err)
	}
	if rep.Git == nil || rep.WorktreeCount != 1 {
		t.Fatalf("Diagnose git/worktree = (%+v, %d)", rep.Git, rep.WorktreeCount)
	}
	if runtime.GOOS == "windows" {
		foundFSM := false
		for _, f := range rep.Findings {
			if f.Code == "anti_pattern_fsmonitor_windows" && f.Severity == "critical" {
				foundFSM = true
			}
		}
		if !foundFSM || rep.OK {
			t.Fatalf("expected critical anti_pattern_fsmonitor_windows finding, got %+v", rep.Findings)
		}
		runGit(t, root, "config", "--local", "core.fsmonitor", "false")
	}

	// Dry-run maintain plans MIDX + commit-graph without mutating.
	dry, err := Maintain(root, MaintainOptions{Apply: false})
	if err != nil || !dry.DryRun || len(dry.PlannedActions) < 3 {
		t.Fatalf("Maintain dry-run = (%+v, %v)", dry, err)
	}

	// Apply maintain writes commit-graph & MIDX cleanly.
	applied, err := Maintain(root, MaintainOptions{Apply: true, Repack: true})
	if err != nil || applied.DryRun || len(applied.Executed) < 4 {
		t.Fatalf("Maintain apply = (%+v, %v)", applied, err)
	}
	repAfter, err := Diagnose(root)
	if err != nil {
		t.Fatal(err)
	}
	if !repAfter.Git.MIDXPresent || repAfter.Git.CommitGraphKind == "none" {
		t.Fatalf("expected MIDX and commit-graph after maintain: %+v", repAfter.Git)
	}

	// Active worker blocks repo maintain (quiet-window gate).
	workersDir := filepath.Join(root, ".apex", "workers")
	if err := os.MkdirAll(workersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workersDir, "001.json"), []byte(`{
  "id": "001",
  "slug": "busy",
  "state": "active",
  "branch": "apex/001-busy",
  "base": "main",
  "base_sha": "deadbeef",
  "skills": [],
  "created": "2026-01-01T00:00:00Z"
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Maintain(root, MaintainOptions{Apply: true}); !errors.Is(err, exit.Transition) {
		t.Fatalf("Maintain with active worker: err = %v, want exit.Transition", err)
	}
}
