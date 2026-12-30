package shell

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"apex/app/internal/mcpbroker"
	"apex/app/internal/swarmd"
	"apex/internal/swarm"
)

func TestFleetSyncMCPGitMetadataAuthority(t *testing.T) {
	root, _ := initFleetTestRepo(t)
	outside, _ := initFleetTestRepo(t)
	linked := filepath.Join(root, "linked")
	runFleetTestGit(t, root, "worktree", "add", "--detach", linked)
	foreign := filepath.Join(root, "foreign")
	runFleetTestGit(t, outside, "worktree", "add", "--detach", foreign)
	separate := filepath.Join(root, "separate")
	runFleetTestGit(t, root, "init", "--separate-git-dir", filepath.Join(outside, "metadata"), separate)
	m := &SessionManager{
		swarmSvc: newRouterTestService(t, nil, nil),
		threads:  map[string]*thread{"operator": {cwd: root}},
	}
	// Ambient metadata inside the authorized directory must not conceal
	// foreign metadata behind an otherwise authorized checkout.
	t.Setenv("GIT_DIR", filepath.Join(root, ".git"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(root, ".git"))
	t.Setenv("GIT_WORK_TREE", root)
	for _, path := range []string{foreign, separate} {
		if _, err := m.fleetSyncRepo("operator", path); err == nil || strings.Contains(err.Error(), outside) {
			t.Fatalf("unsafe metadata authorization: %v", err)
		}
	}
	t.Setenv("GIT_DIR", filepath.Join(outside, ".git"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(outside, ".git"))
	t.Setenv("GIT_WORK_TREE", outside)
	path, gitDir, commonDir, err := m.authorizeFleetSyncRepo(t.Context(), "operator", linked)
	if err != nil || gitDir == commonDir {
		t.Fatalf("authorized linked checkout: %v, dirs %q %q", err, gitDir, commonDir)
	}
	ctx := bindFleetGitDirs(t.Context(), gitDir, commonDir)
	if _, err := swarm.InspectGitRepo(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := swarm.InspectGitRepo(ctx, root); err == nil {
		t.Fatal("worktree approval reused for main checkout")
	}
}

func TestFleetSyncMCPAuthority(t *testing.T) {
	root, _ := initFleetTestRepo(t)
	outside, _ := initFleetTestRepo(t)
	m := &SessionManager{
		swarmSvc:   newRouterTestService(t, nil, nil),
		workspaces: &WorkspaceRegistry{list: []*workspace{{id: "ws", roots: []string{root}}}},
		threads: map[string]*thread{
			"operator":     {cwd: root},
			"orch":         {role: RoleOrchestrator, workspaceID: "ws", cwd: outside},
			"worker":       {role: RoleWorker, cwd: root},
			"swarm-worker": {role: "swarm-worker", cwd: root},
			"worker-id":    {workerID: "w1", cwd: root},
			"child":        {parentThreadID: "operator", role: RoleOrchestrator, cwd: root},
			"launched":     {agentStarted: true, cwd: root},
			"hardware":     {role: RoleFleetHardwareAgent, cwd: root},
			"subagent":     {role: RoleSubagent, cwd: root},
			"closed":       {closed: true, cwd: root},
			"isolated":     {sandboxMode: "read-only", cwd: root},
			"remote":       {envTarget: "ssh", cwd: root},
		},
	}
	args := mcpbroker.FleetSyncBranchArgs{Direction: "push", HostID: "paired", RepoPath: root, Branch: "master"}
	start := mcpbroker.SwarmStartArgs{Title: "Sync", HostPolicy: "auto", RepoPaths: []string{root}, SyncBranch: true}
	for _, id := range []string{"worker", "swarm-worker", "worker-id", "child", "launched", "hardware", "subagent", "closed", "isolated", "remote", "missing"} {
		if m.FleetSyncEnabled(id) {
			t.Fatalf("%s can sync", id)
		}
		if _, err := m.FleetSyncBranch(t.Context(), id, args); err == nil || !strings.Contains(err.Error(), "unavailable for this thread") {
			t.Fatalf("sync not denied for %s: %v", id, err)
		}
		if _, err := m.SwarmStart(t.Context(), id, start); err == nil {
			t.Fatalf("syncBranch not denied for %s", id)
		}
	}
	for _, id := range []string{"operator", "orch"} {
		if _, err := m.fleetSyncRepo(id, root); err != nil {
			t.Fatalf("authorized %s: %v", id, err)
		}
		for _, path := range []string{"", ".", outside, filepath.Join(root, ".git")} {
			args.RepoPath, start.RepoPaths = path, []string{path}
			if _, err := m.FleetSyncBranch(t.Context(), id, args); err == nil || strings.Contains(err.Error(), outside) || !strings.Contains(err.Error(), "authorized") {
				t.Fatalf("unsafe sync repo for %s: %v", id, err)
			}
			if _, err := m.SwarmStart(t.Context(), id, start); err == nil || strings.Contains(err.Error(), outside) || !strings.Contains(err.Error(), "authorized") {
				t.Fatalf("unsafe auto sync repo for %s: %v", id, err)
			}
		}
	}
	linked := filepath.Join(root, "linked")
	runFleetTestGit(t, outside, "worktree", "add", "--detach", linked)
	if _, err := m.fleetSyncRepo("operator", linked); err == nil {
		t.Fatal("allowed linked checkout sharing references outside the caller root")
	}
	separate := filepath.Join(root, "separate")
	runFleetTestGit(t, root, "init", "--separate-git-dir", filepath.Join(outside, "metadata"), separate)
	if _, err := m.fleetSyncRepo("operator", separate); err == nil {
		t.Fatal("allowed repository metadata outside the caller root")
	}
	args.RepoPath = root
	for _, branch := range []string{"", " ", "HEAD", "-bad", "refs/heads/master", "../escape", " master", "main\n"} {
		args.Branch = branch
		if _, err := m.FleetSyncBranch(t.Context(), "operator", args); err == nil || !strings.Contains(err.Error(), "explicit branch") {
			t.Fatalf("branch %q not rejected: %v", branch, err)
		}
	}
}

func TestFleetSyncHostApprovalGuidance(t *testing.T) {
	local, _ := initFleetTestRepo(t)
	d, err := swarmd.New(swarmd.Config{StateDir: t.TempDir(), Token: "private-sync-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	svc := newFleetGitTestService(t, "paired", d.URL(), d.Info().Token)
	m := &SessionManager{swarmSvc: svc, threads: map[string]*thread{"operator": {cwd: local}}}
	for _, direction := range []string{"push", "fetch"} {
		v, err := m.FleetSyncBranch(t.Context(), "operator", mcpbroker.FleetSyncBranchArgs{
			Direction: direction, HostID: "paired", RepoPath: local, Branch: "master",
		})
		result, ok := v.(FleetSyncBranchResult)
		if !ok || result.OK || result.Direction != direction || err != errFleetRepoApproval ||
			!strings.Contains(result.Summary, "--repo") || result.Summary != err.Error() {
			t.Fatalf("expected structured host guidance for %s: %+v, %v", direction, v, err)
		}
	}
	_, err = svc.CreateSwarmOnHost("paired", CreateSwarmRequest{
		Title: "Requires approval", RepoPaths: []string{local}, SyncBranch: true,
	})
	if err != errFleetRepoApproval || !strings.Contains(err.Error(), "--repo") {
		t.Fatalf("expected host guidance before launch, got %v", err)
	}
}

func TestFleetSyncMCPResult(t *testing.T) {
	local, root := initFleetTestRepo(t)
	remote := cloneFleetTestRepo(t, local)
	d, err := swarmd.New(swarmd.Config{StateDir: t.TempDir(), DefaultRepoPath: remote, Token: "private-sync-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	m := &SessionManager{
		swarmSvc: newFleetGitTestService(t, "paired", d.URL(), d.Info().Token),
		threads:  map[string]*thread{"root": {role: RoleOrchestrator, cwd: local}},
	}
	runFleetTestGit(t, local, "branch", "topic/push")
	runFleetTestGit(t, remote, "branch", "topic/fetch")
	for _, direction := range []string{"push", "fetch"} {
		args := mcpbroker.FleetSyncBranchArgs{Direction: direction, HostID: "paired", RepoPath: local, Branch: "topic/" + direction}
		got, err := m.FleetSyncBranch(t.Context(), "root", args)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 7 || fields["ok"] != true ||
			fields["direction"] != direction || fields["hostId"] != "paired" || fields["branch"] != args.Branch ||
			fields["commitSha"] != root || fields["quarantineRef"] != "refs/apex-fleet/paired/"+args.Branch || fields["summary"] == "" || fields["summary"] == nil {
			t.Fatalf("unexpected MCP result: %s (%v)", raw, err)
		}
		for _, secret := range []string{d.Info().Token, d.URL(), filepath.Base(filepath.Dir(local)), "bundleBase64", "repoPath"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("sensitive data in %s result", direction)
			}
		}
	}
}
