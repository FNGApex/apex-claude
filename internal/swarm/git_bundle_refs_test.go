package swarm

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestGitBundleRejectsRedirectedRefParents(t *testing.T) {
	src, root := initTestRepoWithCommit(t)
	runTestGit(t, src, "commit", "--allow-empty", "-m", "incoming")
	exp, err := ExportBranchBundle(t.Context(), src, "master", GitBundleExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ link, host string }{
		{"refs/apex-fleet/paired", "paired"},
		{"refs/apex-fleet", ""},
		{"logs/refs/apex-fleet/paired", "paired"},
	} {
		t.Run(tc.link, func(t *testing.T) {
			dst := cloneLocalTestRepo(t, src)
			runTestGit(t, dst, "update-ref", "refs/heads/master", root)
			heads := filepath.Join(dst, ".git", "refs", "heads")
			link := filepath.Join(dst, ".git", tc.link)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := createTestDirLink(t, heads, link); err != nil {
				t.Skipf("cannot create directory link: %v", err)
			}
			_, err := ImportBranchBundle(t.Context(), dst, "master", exp.Bundle, GitBundleImportOptions{HostID: tc.host})
			if !errors.Is(err, ErrGitQuarantineCollision) {
				t.Fatalf("redirected parent: %v", err)
			}
			if runTestGit(t, dst, "rev-parse", "HEAD") != root || runTestGit(t, dst, "rev-parse", "refs/heads/master") != root {
				t.Fatal("main checkout moved")
			}
			if _, err := os.Lstat(filepath.Join(heads, "incoming")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy quarantine escaped: %v", err)
			}
		})
	}
}

func TestGitBundleLinkedWorktreeProtectsEveryHead(t *testing.T) {
	src, root := initTestRepoWithCommit(t)
	dst := cloneLocalTestRepo(t, src)
	runTestGit(t, src, "commit", "--allow-empty", "-m", "incoming")
	exp, err := ExportBranchBundle(t.Context(), src, "master", GitBundleExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	other := filepath.Join(t.TempDir(), "other")
	runTestGit(t, dst, "worktree", "add", "--detach", linked)
	runTestGit(t, dst, "worktree", "add", "--detach", other)
	const ref = "refs/apex-fleet/paired/master"
	runTestGit(t, dst, "update-ref", ref, root)
	runTestGit(t, dst, "symbolic-ref", "refs/heads/alias", ref)
	gitDir, commonDir, err := ResolveFleetGitDirs(t.Context(), linked)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithFleetGitDirs(t.Context(), gitDir, commonDir)
	opts := GitBundleImportOptions{HostID: "paired"}
	for _, checkout := range []string{dst, linked, other} {
		runTestGit(t, checkout, "symbolic-ref", "HEAD", "refs/heads/alias")
		if _, err := ImportBranchBundle(ctx, linked, "master", exp.Bundle, opts); !errors.Is(err, ErrGitQuarantineCollision) {
			t.Fatalf("HEAD alias in %s: %v", checkout, err)
		}
		if runTestGit(t, checkout, "rev-parse", "HEAD") != root || runTestGit(t, dst, "rev-parse", ref) != root {
			t.Fatal("protected tip moved")
		}
		runTestGit(t, checkout, "update-ref", "--no-deref", "HEAD", root)
	}
	// Detached worktrees and packed branches must still support a normal import.
	runTestGit(t, dst, "symbolic-ref", "HEAD", "refs/heads/master")
	runTestGit(t, dst, "pack-refs", "--all")
	got, err := ImportBranchBundle(ctx, linked, "master", exp.Bundle, opts)
	if err != nil || got.Commit != exp.Commit || runTestGit(t, dst, "rev-parse", ref) != exp.Commit {
		t.Fatalf("safe linked import: %+v %v", got, err)
	}
	for _, checkout := range []string{dst, linked, other} {
		if runTestGit(t, checkout, "rev-parse", "HEAD") != root {
			t.Fatal("checkout moved")
		}
	}
}
