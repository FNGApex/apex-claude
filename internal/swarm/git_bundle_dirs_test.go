package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFleetGitDirsIgnoreAmbientAndBindTransfer(t *testing.T) {
	main, tip := initTestRepoWithCommit(t)
	other, _ := initTestRepoWithCommit(t)
	linked := filepath.Join(t.TempDir(), "linked checkout")
	runTestGit(t, main, "worktree", "add", "--detach", linked)
	exp, err := ExportBranchBundle(t.Context(), main, "master", GitBundleExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantGit := filepath.FromSlash(runTestGit(t, linked, "rev-parse", "--absolute-git-dir"))
	wantCommon := filepath.Join(main, ".git")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_CONFIG_COUNT", "99")

	gitDir, commonDir, err := ResolveFleetGitDirs(t.Context(), linked)
	if err != nil || !sameResolvedPath(gitDir, wantGit) || !sameResolvedPath(commonDir, wantCommon) {
		t.Fatalf("linked dirs = %q %q, want %q %q: %v", gitDir, commonDir, wantGit, wantCommon, err)
	}
	ctx := WithFleetGitDirs(t.Context(), gitDir, commonDir)
	info, err := InspectGitRepo(ctx, linked)
	if err != nil || info.HeadCommit != tip || info.HeadBranch != "" {
		t.Fatalf("wrong worktree: %+v %v", info, err)
	}
	for _, bad := range []context.Context{
		WithFleetGitDirs(t.Context(), commonDir, commonDir),
		WithFleetGitDirs(t.Context(), gitDir, gitDir),
		WithFleetGitDirs(t.Context(), "", ""),
	} {
		if _, err := ExportBranchBundle(bad, linked, "master", GitBundleExportOptions{}); !errors.Is(err, ErrGitRepoNotAllowed) {
			t.Fatalf("export with incorrect metadata: %v", err)
		}
		if _, err := ImportBranchBundle(bad, linked, "master", exp.Bundle, GitBundleImportOptions{}); !errors.Is(err, ErrGitRepoNotAllowed) {
			t.Fatalf("import with incorrect metadata: %v", err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := ResolveFleetGitDirs(cancelled, linked); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestFleetGitDirsRejectUnsafeMetadata(t *testing.T) {
	repo, _ := initTestRepoWithCommit(t)
	alias := t.TempDir()
	if err := createTestDirLink(t, filepath.Join(repo, ".git"), filepath.Join(alias, ".git")); err != nil {
		t.Skipf("cannot create directory link: %v", err)
	}
	for _, path := range []string{alias, repo + "\n", repo + "\t", repo + " ", filepath.Dir(repo)} {
		if _, _, err := ResolveFleetGitDirs(t.Context(), path); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
	// Even a valid gitfile must not permit a checkout to change metadata
	// between authorization and export.
	linked := filepath.Join(t.TempDir(), "linked")
	runTestGit(t, repo, "worktree", "add", "--detach", linked)
	gitDir, commonDir, err := ResolveFleetGitDirs(t.Context(), linked)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+commonDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := WithFleetGitDirs(t.Context(), gitDir, commonDir)
	if _, err := ExportBranchBundle(ctx, linked, "master", GitBundleExportOptions{}); !errors.Is(err, ErrGitRepoNotAllowed) {
		t.Fatalf("accepted swapped gitfile: %v", err)
	}
}
