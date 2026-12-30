package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"apex/app/internal/mcpbroker"
	"apex/app/internal/swarmd"
)

func TestFleetStorageMCPPush(t *testing.T) {
	local, _ := initFleetTestRepo(t)
	remote := cloneFleetTestRepo(t, local)
	d, err := swarmd.New(swarmd.Config{StateDir: t.TempDir(), DefaultRepoPath: remote, Token: "storage-test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	m := &SessionManager{
		swarmSvc: newFleetGitTestService(t, "paired", d.URL(), d.Info().Token),
		threads:  map[string]*thread{"operator": {cwd: local}},
	}
	args := mcpbroker.FleetSyncBranchArgs{Direction: "push", HostID: "paired", RepoPath: local, Branch: "master"}
	path := filepath.Join(local, ".git", "objects", "info", "alternates")
	data := filepath.ToSlash(filepath.Join(remote, ".git", "objects")) + "\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := m.FleetSyncBranch(t.Context(), "operator", args); err == nil || got != nil || strings.Contains(err.Error(), remote) {
		t.Fatalf("unsafe push: %v %v", got, err)
	}
	if refs := runFleetTestGit(t, remote, "for-each-ref", "refs/apex-fleet"); refs != "" {
		t.Fatalf("unexpected publication: %s", refs)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.FleetSyncBranch(t.Context(), "operator", args); err != nil {
		t.Fatalf("ordinary push: %v", err)
	}
}
