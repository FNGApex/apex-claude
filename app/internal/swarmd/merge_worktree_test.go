package swarmd

import (
	"os"
	"path/filepath"
	"testing"

	"apex/internal/swarm"
)

func TestPrepareWorktreeMergeBase(t *testing.T) {
	d, id := newChildDaemon(t, newChildFactory())
	repo, seed := initSwarmdTestRepo(t)
	git := func(args ...string) string {
		t.Helper()
		return runRepoTestGit(t, repo, args...)
	}
	// Keep the runner and runRepoTestGit (which disables system config) consistent on Windows.
	git("config", "core.autocrlf", "false")
	git("branch", "swarm/feature")
	git("branch", "swarm/feature--worker")
	git("branch", "swarm/busy")
	git("checkout", "-b", "swarm/diverged")
	git("commit", "--allow-empty", "-m", "unmerged")
	diverged := git("rev-parse", "HEAD")
	git("checkout", "master")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("commit", "-am", "target")
	target := git("rev-parse", "HEAD")

	check := func(role, feature, name, want string) string {
		t.Helper()
		dir, branch, managed, err := d.runner.prepareWorktree(SpawnMemberOpts{
			SwarmID: id, Role: role, FeatureID: feature, Name: name,
		}, repo)
		if err != nil || !managed {
			t.Fatalf("prepare %s: managed=%t err=%v", name, managed, err)
		}
		if got := runRepoTestGit(t, dir, "rev-parse", "HEAD"); got != want || git("rev-parse", branch) != want {
			t.Fatalf("%s: HEAD=%s want=%s", branch, got, want)
		}
		if dirty := runRepoTestGit(t, dir, "status", "--porcelain"); dirty != "" {
			t.Fatalf("%s dirty: %s", branch, dirty)
		}
		return dir
	}
	featureDir := check(swarm.RoleFeatureOrchestrator, "feature", "fo", target)
	runRepoTestGit(t, featureDir, "commit", "--allow-empty", "-m", "feature work")
	featureTip := git("rev-parse", "swarm/feature")
	check(swarm.RoleSwarmWorker, "feature", "worker", featureTip)
	check(swarm.RoleFeatureOrchestrator, "diverged", "diverged", diverged)

	busy := t.TempDir()
	git("worktree", "add", busy, "swarm/busy")
	if _, _, _, err := d.runner.prepareWorktree(SpawnMemberOpts{
		SwarmID: id, Role: swarm.RoleFeatureOrchestrator, FeatureID: "busy", Name: "busy",
	}, repo); err == nil {
		t.Fatal("expected Git to refuse a branch checked out elsewhere")
	}
	if git("rev-parse", "swarm/busy") != seed || git("rev-parse", "HEAD") != target {
		t.Fatal("moved a branch in another worktree")
	}
}
