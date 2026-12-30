package shell

import (
	"context"
	"strings"
	"testing"

	"apex/app/internal/swarmd"
)

func TestFleetSyncBranchLoopback(t *testing.T) {
	local, root := initFleetTestRepo(t)
	remote := cloneFleetTestRepo(t, local)
	d, err := swarmd.New(swarmd.Config{StateDir: t.TempDir(), DefaultRepoPath: remote, Token: "sync-test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	svc := newFleetGitTestService(t, "paired", d.URL(), d.Info().Token)

	runFleetTestGit(t, local, "commit", "--allow-empty", "-m", "unpushed")
	tip := runFleetTestGit(t, local, "rev-parse", "HEAD")
	req := FleetSyncBranchRequest{HostID: "paired", RepoPath: local, Direction: "push", ExpectedCommit: root}
	if _, err := svc.SyncFleetBranch(req); err == nil {
		t.Fatal("accepted stale placement commit")
	}
	req.ExpectedCommit = tip
	result, err := svc.SyncFleetBranch(req)
	if err != nil || !result.OK || result.CommitSHA != tip || result.QuarantineRef != "refs/apex-fleet/paired/master" || result.Branch != "master" || strings.Contains(result.Summary, local) {
		t.Fatalf("push: %+v %v", result, err)
	}
	if runFleetTestGit(t, remote, "rev-parse", result.QuarantineRef) != tip || runFleetTestGit(t, remote, "rev-parse", "HEAD") != root {
		t.Fatal("push changed HEAD or failed to create quarantine ref")
	}
	runFleetTestGit(t, remote, "branch", "feat/result")
	req.Direction, req.Branch, req.ExpectedCommit = "fetch", "feat/result", ""
	result, err = svc.SyncFleetBranch(req)
	if err != nil || !result.OK || result.CommitSHA != root || result.QuarantineRef != "refs/apex-fleet/paired/feat/result" {
		t.Fatalf("fetch: %+v %v", result, err)
	}
	if runFleetTestGit(t, local, "rev-parse", result.QuarantineRef) != root || runFleetTestGit(t, local, "rev-parse", "HEAD") != tip {
		t.Fatal("fetch changed HEAD or failed to create quarantine ref")
	}
}
