package swarm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(hardenedGitEnv(),
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Committer",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepoWithCommit(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runTestGit(t, dir, "init", "-b", "master")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "add", "README.md")
	runTestGit(t, dir, "commit", "-m", "initial commit")
	sha := runTestGit(t, dir, "rev-parse", "HEAD")
	return dir, sha
}

func cloneLocalTestRepo(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "clone")
	cmd := exec.Command("git", "clone", "--no-local", src, dst)
	cmd.Env = hardenedGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v\n%s", err, string(out))
	}
	return dst
}

func TestValidateGitBranchNameAndCommitSHA(t *testing.T) {
	validBranches := []string{
		"main",
		"master",
		"feat/foo",
		"swarm/feat-009",
		"release/v1.2.3",
		"a",
		"A1_b.2/c-3",
		strings.Repeat("a", 200),
	}
	for _, b := range validBranches {
		if err := ValidateGitBranchName(b); err != nil {
			t.Errorf("ValidateGitBranchName(%q) unexpected error: %v", b, err)
		}
	}

	invalidBranches := []string{
		"",
		strings.Repeat("a", 201),
		"-u",
		"--upload-pack=evil",
		"-leading",
		"../evil",
		"feat/../evil",
		"a..b",
		"foo.lock",
		"foo.lock/bar",
		"HEAD",
		"HEAD/sub",
		"refs",
		"refs/heads/main",
		"refs/tags/v1",
		"foo//bar",
		"foo/.hidden",
		".hidden",
		"_leading",
		"/leading",
		"trailing/",
		"trailing.",
		"seg./child",
		"foo bar",
		"foo\tbar",
		"foo\nbar",
		"foo\rbar",
		"foo\x00bar",
		"foo\x1fbar",
		"foo\x7fbar",
		"foo\\bar",
		"foo@{1}",
		"foo~1",
		"foo^1",
		"foo:bar",
		"foo?bar",
		"foo*bar",
		"foo[0]",
		"foo]0",
		"nonascii-\u00e9",
	}
	for _, b := range invalidBranches {
		err := ValidateGitBranchName(b)
		if !errors.Is(err, ErrGitBranchInvalid) {
			t.Errorf("ValidateGitBranchName(%q) = %v, want ErrGitBranchInvalid", b, err)
		}
	}

	validSHAs := []string{
		strings.Repeat("0", 40),
		"0123456789abcdef0123456789abcdef01234567",
		strings.Repeat("a", 64),
	}
	for _, s := range validSHAs {
		if err := ValidateGitCommitSHA(s); err != nil {
			t.Errorf("ValidateGitCommitSHA(%q) unexpected error: %v", s, err)
		}
	}

	invalidSHAs := []string{
		"",
		"HEAD",
		"-abcdef0123456789abcdef0123456789abcdef01",
		strings.Repeat("A", 40),
		strings.Repeat("a", 39),
		strings.Repeat("a", 41),
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("g", 40),
	}
	for _, s := range invalidSHAs {
		if err := ValidateGitCommitSHA(s); !errors.Is(err, ErrGitCommitInvalid) {
			t.Errorf("ValidateGitCommitSHA(%q) = %v, want ErrGitCommitInvalid", s, err)
		}
	}
}

func TestRepoInfoAndResolveGitRepoPath(t *testing.T) {
	ctx := context.Background()
	repoDir, rootSHA := initTestRepoWithCommit(t)

	info, err := InspectGitRepo(ctx, repoDir)
	if err != nil {
		t.Fatalf("InspectGitRepo: %v", err)
	}
	if !slices.Equal(info.RootCommits, []string{rootSHA}) {
		t.Fatalf("RootCommits = %v, want [%s]", info.RootCommits, rootSHA)
	}
	if info.HeadCommit != rootSHA {
		t.Fatalf("HeadCommit = %q, want %q", info.HeadCommit, rootSHA)
	}
	if info.HeadBranch != "master" {
		t.Fatalf("HeadBranch = %q, want master", info.HeadBranch)
	}

	// Unborn HEAD repository should succeed with empty roots/head commit.
	emptyRepo := t.TempDir()
	runTestGit(t, emptyRepo, "init", "-b", "main")
	emptyInfo, err := InspectGitRepo(ctx, emptyRepo)
	if err != nil {
		t.Fatalf("InspectGitRepo empty repo: %v", err)
	}
	if len(emptyInfo.RootCommits) != 0 || emptyInfo.HeadCommit != "" || emptyInfo.HeadBranch != "main" {
		t.Fatalf("unexpected unborn repo info: %+v", emptyInfo)
	}

	// Detached HEAD should have empty HeadBranch but valid HeadCommit and RootCommits.
	runTestGit(t, repoDir, "checkout", "--detach", rootSHA)
	detachedInfo, err := InspectGitRepo(ctx, repoDir)
	if err != nil {
		t.Fatalf("InspectGitRepo detached: %v", err)
	}
	if detachedInfo.HeadBranch != "" || detachedInfo.HeadCommit != rootSHA {
		t.Fatalf("unexpected detached info: %+v", detachedInfo)
	}
	runTestGit(t, repoDir, "checkout", "master")

	// Allowlist enforcement: fail closed on empty non-nil slice, accept listed repo, reject others.
	if _, err := ResolveGitRepoPath(repoDir, []string{}); !errors.Is(err, ErrGitRepoNotAllowed) {
		t.Fatalf("empty allowlist = %v, want ErrGitRepoNotAllowed", err)
	}
	resolved, err := ResolveGitRepoPath(repoDir, []string{repoDir})
	if err != nil {
		t.Fatalf("ResolveGitRepoPath allowed: %v", err)
	}
	if resolved == "" {
		t.Fatal("empty resolved path")
	}

	otherRepo, _ := initTestRepoWithCommit(t)
	if _, err := ResolveGitRepoPath(otherRepo, []string{repoDir}); !errors.Is(err, ErrGitRepoNotAllowed) {
		t.Fatalf("unallowed repo = %v, want ErrGitRepoNotAllowed", err)
	}

	// Reject relative paths, null bytes, subdirectories, .git dir, and non-git directories.
	if _, err := ResolveGitRepoPath(".", nil); !errors.Is(err, ErrGitRepoInvalid) {
		t.Fatalf("relative path = %v, want ErrGitRepoInvalid", err)
	}
	if _, err := ResolveGitRepoPath(repoDir+"\x00evil", nil); !errors.Is(err, ErrGitRepoInvalid) {
		t.Fatalf("null byte path = %v, want ErrGitRepoInvalid", err)
	}
	subDir := filepath.Join(repoDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveGitRepoPath(subDir, nil); !errors.Is(err, ErrGitRepoInvalid) {
		t.Fatalf("subdir path = %v, want ErrGitRepoInvalid", err)
	}
	if _, err := ResolveGitRepoPath(filepath.Join(repoDir, ".git"), nil); !errors.Is(err, ErrGitRepoInvalid) {
		t.Fatalf(".git path = %v, want ErrGitRepoInvalid", err)
	}
	nonGitDir := t.TempDir()
	if _, err := ResolveGitRepoPath(nonGitDir, nil); !errors.Is(err, ErrGitRepoInvalid) {
		t.Fatalf("non-git path = %v, want ErrGitRepoInvalid", err)
	}

	// Symlink escape tests (both pointing outside allowlist and pointing to allowed repo).
	symlinkParent := t.TempDir()
	escapeLink := filepath.Join(symlinkParent, "escape")
	if err := createTestDirLink(t, otherRepo, escapeLink); err != nil {
		t.Skipf("symlink/junction creation unavailable on this host: %v", err)
	}
	if _, err := ResolveGitRepoPath(escapeLink, []string{repoDir}); err == nil {
		t.Fatal("symlink escaping allowlist was unexpectedly accepted")
	}
	aliasLink := filepath.Join(symlinkParent, "alias")
	if err := createTestDirLink(t, repoDir, aliasLink); err == nil {
		if _, err := ResolveGitRepoPath(aliasLink, []string{repoDir}); err == nil {
			t.Fatal("symlink pointing to allowed repo was unexpectedly accepted")
		}
	}
}

func createTestDirLink(t *testing.T, target, link string) error {
	t.Helper()
	err := os.Symlink(target, link)
	if err == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		// NTFS directory junctions require no elevated privilege and are reported as ModeSymlink by Go's os.Lstat.
		cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
		if jErr := cmd.Run(); jErr == nil {
			return nil
		}
	}
	return err
}

func TestGitBundleRoundTripQuarantineAndFiles(t *testing.T) {
	ctx := context.Background()
	repoA, baseSHA := initTestRepoWithCommit(t)
	repoB := cloneLocalTestRepo(t, repoA)

	// Add an unrelated branch and tag in repoA to verify export ONLY includes the requested branch.
	runTestGit(t, repoA, "checkout", "-b", "other-branch")
	if err := os.WriteFile(filepath.Join(repoA, "other.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoA, "add", "other.txt")
	runTestGit(t, repoA, "commit", "-m", "other branch commit")
	runTestGit(t, repoA, "tag", "v1.0.0")

	// Create target branch feat/work on repoA.
	runTestGit(t, repoA, "checkout", "master")
	runTestGit(t, repoA, "checkout", "-b", "feat/work")
	if err := os.WriteFile(filepath.Join(repoA, "work.txt"), []byte("work payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoA, "add", "work.txt")
	runTestGit(t, repoA, "commit", "-m", "feat work commit")
	workSHA := runTestGit(t, repoA, "rev-parse", "HEAD")

	// Record repoB's initial state before import.
	repoBMasterBefore := runTestGit(t, repoB, "rev-parse", "refs/heads/master")
	repoBHeadBefore := runTestGit(t, repoB, "rev-parse", "HEAD")
	repoBBranchBefore := runTestGit(t, repoB, "symbolic-ref", "--short", "HEAD")

	// Export incremental bundle using baseSHA.
	exp, err := ExportBranchBundle(ctx, repoA, "feat/work", GitBundleExportOptions{BaseCommit: baseSHA})
	if err != nil {
		t.Fatalf("ExportBranchBundle incremental: %v", err)
	}
	if exp.Branch != "feat/work" || exp.Commit != workSHA || exp.Bytes == 0 {
		t.Fatalf("unexpected export metadata: %+v", exp)
	}

	// First import into repoB.
	imp1, err := ImportBranchBundle(ctx, repoB, "feat/work", exp.Bundle, GitBundleImportOptions{})
	if err != nil {
		t.Fatalf("ImportBranchBundle #1: %v", err)
	}
	if imp1.Branch != "feat/work" || imp1.Commit != workSHA || !strings.HasPrefix(imp1.QuarantineRef, QuarantineRefPrefix+"feat/work/") {
		t.Fatalf("unexpected import #1: %+v", imp1)
	}
	if got := runTestGit(t, repoB, "rev-parse", imp1.QuarantineRef); got != workSHA {
		t.Fatalf("quarantine ref #1 commit = %s, want %s", got, workSHA)
	}

	// Verify repoB's HEAD, master, and non-quarantine refs were completely untouched.
	if got := runTestGit(t, repoB, "rev-parse", "refs/heads/master"); got != repoBMasterBefore {
		t.Fatalf("master moved: %s != %s", got, repoBMasterBefore)
	}
	if got := runTestGit(t, repoB, "rev-parse", "HEAD"); got != repoBHeadBefore {
		t.Fatalf("HEAD moved: %s != %s", got, repoBHeadBefore)
	}
	if got := runTestGit(t, repoB, "symbolic-ref", "--short", "HEAD"); got != repoBBranchBefore {
		t.Fatalf("HEAD branch changed: %s != %s", got, repoBBranchBefore)
	}
	if _, err := os.Stat(filepath.Join(repoB, "work.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("working tree was unexpectedly modified: %v", err)
	}
	if tags := runTestGit(t, repoB, "tag", "-l"); tags != "" {
		t.Fatalf("unexpected tags imported: %q", tags)
	}

	// Second import of the same bundle must create a DISTINCT quarantine ref and keep the first intact.
	imp2, err := ImportBranchBundle(ctx, repoB, "feat/work", exp.Bundle, GitBundleImportOptions{})
	if err != nil {
		t.Fatalf("ImportBranchBundle #2: %v", err)
	}
	if imp2.QuarantineRef == imp1.QuarantineRef {
		t.Fatalf("second import reused quarantine ref %s", imp2.QuarantineRef)
	}
	if got := runTestGit(t, repoB, "rev-parse", imp1.QuarantineRef); got != workSHA {
		t.Fatalf("first quarantine ref altered: %s", got)
	}
	if got := runTestGit(t, repoB, "rev-parse", imp2.QuarantineRef); got != workSHA {
		t.Fatalf("second quarantine ref commit = %s, want %s", got, workSHA)
	}

	// File-based export and import round-trip + symlink and ".." rejection.
	bundleDir := t.TempDir()
	bundleFile := filepath.Join(bundleDir, "work.bundle")
	if _, err := ExportBranchBundleToFile(ctx, repoA, "feat/work", bundleFile, GitBundleExportOptions{}); err != nil {
		t.Fatalf("ExportBranchBundleToFile: %v", err)
	}
	imp3, err := ImportBranchBundleFromFile(ctx, repoB, "feat/work", bundleFile, GitBundleImportOptions{})
	if err != nil {
		t.Fatalf("ImportBranchBundleFromFile: %v", err)
	}
	if imp3.Commit != workSHA || imp3.QuarantineRef == imp1.QuarantineRef || imp3.QuarantineRef == imp2.QuarantineRef {
		t.Fatalf("unexpected file import: %+v", imp3)
	}

	// Reject ".." traversal on bundle file paths (avoid filepath.Join which calls Clean).
	traversalPath := bundleDir + string(os.PathSeparator) + "sub" + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "escape.bundle"
	if _, err := ExportBranchBundleToFile(ctx, repoA, "feat/work", traversalPath, GitBundleExportOptions{}); !errors.Is(err, ErrGitBundlePathInvalid) {
		t.Fatalf("export traversal = %v, want ErrGitBundlePathInvalid", err)
	}
	if _, err := ImportBranchBundleFromFile(ctx, repoB, "feat/work", traversalPath, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundlePathInvalid) {
		t.Fatalf("import traversal = %v, want ErrGitBundlePathInvalid", err)
	}

	// Reject symlinks on bundle file paths (when symlink creation is permitted).
	linkPath := filepath.Join(bundleDir, "link.bundle")
	if err := os.Symlink(bundleFile, linkPath); err == nil {
		if _, err := ImportBranchBundleFromFile(ctx, repoB, "feat/work", linkPath, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundlePathInvalid) {
			t.Fatalf("import symlink = %v, want ErrGitBundlePathInvalid", err)
		}
		if _, err := ExportBranchBundleToFile(ctx, repoA, "feat/work", linkPath, GitBundleExportOptions{}); !errors.Is(err, ErrGitBundlePathInvalid) {
			t.Fatalf("export symlink = %v, want ErrGitBundlePathInvalid", err)
		}
	}
}

type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func TestGitBundleRejectsCorruptWrongRefMultiRefAndOversize(t *testing.T) {
	ctx := context.Background()
	repoA, _ := initTestRepoWithCommit(t)
	repoB := cloneLocalTestRepo(t, repoA)

	// Create branch feat/big with 64 KiB of incompressible random data.
	runTestGit(t, repoA, "checkout", "-b", "feat/big")
	bigData := make([]byte, 64<<10)
	if _, err := rand.Read(bigData); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "blob.bin"), bigData, 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoA, "add", "blob.bin")
	runTestGit(t, repoA, "commit", "-m", "large incompressible blob")

	// 1. Bounded size enforced WHILE creating (streaming export cap).
	if _, err := ExportBranchBundle(ctx, repoA, "feat/big", GitBundleExportOptions{MaxBytes: 4096}); !errors.Is(err, ErrGitBundleTooLarge) {
		t.Fatalf("oversize export = %v, want ErrGitBundleTooLarge", err)
	}

	// Export full valid bundle for import checks.
	exp, err := ExportBranchBundle(ctx, repoA, "feat/big", GitBundleExportOptions{})
	if err != nil {
		t.Fatalf("ExportBranchBundle full: %v", err)
	}
	if exp.Bytes <= 4096 {
		t.Fatalf("expected bundle > 4096 bytes, got %d", exp.Bytes)
	}

	// 2. Bounded size enforced WHILE reading (ImportBranchBundle, streaming reader, and Base64 pre-decode check).
	if _, err := ImportBranchBundle(ctx, repoB, "feat/big", exp.Bundle, GitBundleImportOptions{MaxBytes: 4096}); !errors.Is(err, ErrGitBundleTooLarge) {
		t.Fatalf("oversize byte import = %v, want ErrGitBundleTooLarge", err)
	}
	// Verify streaming reader stops promptly without consuming an unbounded stream.
	hugeReader := &countingReader{r: bytes.NewReader(make([]byte, 2<<20))}
	if _, err := ImportBranchBundleFromReader(ctx, repoB, "feat/big", hugeReader, GitBundleImportOptions{MaxBytes: 4096}); !errors.Is(err, ErrGitBundleTooLarge) {
		t.Fatalf("oversize reader import = %v, want ErrGitBundleTooLarge", err)
	}
	if hugeReader.read > gitStreamChunkBytes*2 {
		t.Fatalf("reader consumed too much data before aborting: %d bytes", hugeReader.read)
	}
	// Base64 pre-decode check rejects even invalid-content base64 if decoded size exceeds MaxBytes.
	oversizeB64 := base64.StdEncoding.EncodeToString(exp.Bundle)
	if _, err := ImportBranchBundleBase64(ctx, repoB, "feat/big", oversizeB64, GitBundleImportOptions{MaxBytes: 4096}); !errors.Is(err, ErrGitBundleTooLarge) {
		t.Fatalf("oversize base64 import = %v, want ErrGitBundleTooLarge", err)
	}
	if _, err := ImportBranchBundleBase64(ctx, repoB, "feat/big", "not valid base64!", GitBundleImportOptions{}); !errors.Is(err, ErrGitBundleInvalid) {
		t.Fatalf("invalid base64 = %v, want ErrGitBundleInvalid", err)
	}

	// 3. Reject corrupt bundle bytes.
	if _, err := ImportBranchBundle(ctx, repoB, "feat/big", []byte("# v2 git bundle\ncorrupt-payload\n"), GitBundleImportOptions{}); !errors.Is(err, ErrGitBundleInvalid) {
		t.Fatalf("corrupt bundle = %v, want ErrGitBundleInvalid", err)
	}

	// 4. Reject bundle whose ref does not match requested branch.
	if _, err := ImportBranchBundle(ctx, repoB, "feat/other", exp.Bundle, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundleInvalid) {
		t.Fatalf("mismatched branch = %v, want ErrGitBundleInvalid", err)
	}

	// 5. Reject bundle containing multiple refs.
	multiBundlePath := filepath.Join(t.TempDir(), "multi.bundle")
	runTestGit(t, repoA, "bundle", "create", multiBundlePath, "refs/heads/feat/big", "refs/heads/master")
	multiBytes, err := os.ReadFile(multiBundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ImportBranchBundle(ctx, repoB, "feat/big", multiBytes, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundleInvalid) {
		t.Fatalf("multi-ref bundle = %v, want ErrGitBundleInvalid", err)
	}

	// 6. Reject bundle containing HEAD instead of refs/heads/<branch>.
	headBundlePath := filepath.Join(t.TempDir(), "head.bundle")
	runTestGit(t, repoA, "bundle", "create", headBundlePath, "HEAD")
	headBytes, err := os.ReadFile(headBundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ImportBranchBundle(ctx, repoB, "feat/big", headBytes, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundleInvalid) {
		t.Fatalf("HEAD bundle = %v, want ErrGitBundleInvalid", err)
	}
}

func TestGitBundleNeverExecutesHooks(t *testing.T) {
	ctx := context.Background()
	repoA, baseSHA := initTestRepoWithCommit(t)
	repoB := cloneLocalTestRepo(t, repoA)

	runTestGit(t, repoA, "checkout", "-b", "feat/hooks-test")
	if err := os.WriteFile(filepath.Join(repoA, "hooktest.txt"), []byte("payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoA, "add", "hooktest.txt")
	runTestGit(t, repoA, "commit", "-m", "hook test commit")

	sentinel := filepath.Join(t.TempDir(), "hook-fired.txt")
	hookScript := "#!/bin/sh\necho fired >> '" + filepath.ToSlash(sentinel) + "'\nexit 0\n"
	hookNames := []string{
		"reference-transaction",
		"pre-receive",
		"post-receive",
		"post-checkout",
		"post-merge",
		"post-rewrite",
		"pre-auto-gc",
	}
	for _, repo := range []string{repoA, repoB} {
		hooksDir := filepath.Join(repo, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range hookNames {
			p := filepath.Join(hooksDir, name)
			if err := os.WriteFile(p, []byte(hookScript), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Run InspectGitRepo, ExportBranchBundle, and ImportBranchBundle: NONE may trigger any hook!
	if _, err := InspectGitRepo(ctx, repoA); err != nil {
		t.Fatalf("InspectGitRepo: %v", err)
	}
	exp, err := ExportBranchBundle(ctx, repoA, "feat/hooks-test", GitBundleExportOptions{BaseCommit: baseSHA})
	if err != nil {
		t.Fatalf("ExportBranchBundle: %v", err)
	}
	if _, err := ImportBranchBundle(ctx, repoB, "feat/hooks-test", exp.Bundle, GitBundleImportOptions{}); err != nil {
		t.Fatalf("ImportBranchBundle: %v", err)
	}

	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canary hook executed during bundle operations! sentinel=%s err=%v", sentinel, err)
	}
}

func TestGitBundleBlocksUntrustedInsteadOfAndSSHCommand(t *testing.T) {
	ctx := context.Background()
	repoA, baseSHA := initTestRepoWithCommit(t)
	repoB := cloneLocalTestRepo(t, repoA)

	runTestGit(t, repoA, "checkout", "-b", "feat/insteadof-test")
	if err := os.WriteFile(filepath.Join(repoA, "safe.txt"), []byte("safe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoA, "add", "safe.txt")
	runTestGit(t, repoA, "commit", "-m", "safe commit")

	exp, err := ExportBranchBundle(ctx, repoA, "feat/insteadof-test", GitBundleExportOptions{BaseCommit: baseSHA})
	if err != nil {
		t.Fatalf("ExportBranchBundle: %v", err)
	}

	canaryDir := t.TempDir()
	sentinel := filepath.Join(canaryDir, "ssh-pwned.txt")
	canaryCmd := "sh -c \"echo pwned > '" + filepath.ToSlash(sentinel) + "'\""

	// Poison target repo's .git/config with url.*.insteadOf matching temp directory prefixes and core.sshCommand.
	tempDir := os.TempDir()
	prefixes := []string{
		tempDir,
		filepath.ToSlash(tempDir),
		"/",
	}
	if vol := filepath.VolumeName(tempDir); vol != "" {
		prefixes = append(prefixes, vol+`\`, vol+"/")
	}
	for _, prefix := range prefixes {
		runTestGit(t, repoB, "config", "--add", "url.ssh://evil/.insteadOf", prefix)
	}
	runTestGit(t, repoB, "config", "core.sshCommand", canaryCmd)

	// Also poison process environment variables that hardenedGitEnv must strip/override.
	evilGlobalCfg := filepath.Join(canaryDir, "evil-gitconfig")
	if err := os.WriteFile(evilGlobalCfg, []byte("[core]\n\tsshCommand = "+canaryCmd+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", evilGlobalCfg)
	t.Setenv("GIT_SSH_COMMAND", canaryCmd)
	t.Setenv("GIT_SSH", "sh")
	t.Setenv("SSH_ASKPASS", canaryCmd)

	// 1. ImportBranchBundle must succeed safely via git index-pack without executing core.sshCommand.
	imp, err := ImportBranchBundle(ctx, repoB, "feat/insteadof-test", exp.Bundle, GitBundleImportOptions{
		ExpectedCommit: exp.Commit,
	})
	if err != nil {
		t.Fatalf("ImportBranchBundle with poisoned .git/config failed: %v", err)
	}
	if imp.Commit != exp.Commit {
		t.Fatalf("imported commit = %s, want %s", imp.Commit, exp.Commit)
	}
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("core.sshCommand canary executed during ImportBranchBundle! sentinel=%s err=%v", sentinel, err)
	}

	// 2. Hardened git command must also block ssh:// transport outright even if fetch were invoked.
	gitPath, err := resolveGitBinary()
	if err != nil {
		t.Fatalf("resolveGitBinary: %v", err)
	}
	hooksDir := t.TempDir()
	if _, _, fetchErr := runHardenedGitOutput(ctx, gitPath, repoB, hooksDir, "fetch", "--no-tags", "--", "ssh://evil/repo.git"); fetchErr == nil {
		t.Fatal("expected hardened git fetch ssh:// to fail")
	}
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("core.sshCommand canary executed during hardened ssh fetch! sentinel=%s err=%v", sentinel, err)
	}
}

func TestGitBundleRejectsNonCommitAndExpectedCommitWithoutLeavingQuarantineRefs(t *testing.T) {
	ctx := context.Background()
	repoA, _ := initTestRepoWithCommit(t)
	repoB := cloneLocalTestRepo(t, repoA)

	// Create an annotated tag in repoA and craft a bundle advertising the tag object as refs/heads/feat/tag-trick.
	runTestGit(t, repoA, "tag", "-a", "v-evil", "-m", "annotated tag object")
	tagSHA := runTestGit(t, repoA, "rev-parse", "refs/tags/v-evil")
	if objType := runTestGit(t, repoA, "cat-file", "-t", tagSHA); objType != "tag" {
		t.Fatalf("expected annotated tag object, got %q", objType)
	}

	tagBundlePath := filepath.Join(t.TempDir(), "tag.bundle")
	runTestGit(t, repoA, "bundle", "create", tagBundlePath, "refs/tags/v-evil")
	rawBundle, err := os.ReadFile(tagBundlePath)
	if err != nil {
		t.Fatal(err)
	}
	craftedBundle := bytes.Replace(rawBundle, []byte(" refs/tags/v-evil\n"), []byte(" refs/heads/feat/tag-trick\n"), 1)
	if bytes.Equal(craftedBundle, rawBundle) {
		t.Fatal("failed to rewrite tag bundle header")
	}

	if _, err := ImportBranchBundle(ctx, repoB, "feat/tag-trick", craftedBundle, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundleInvalid) {
		t.Fatalf("crafted annotated-tag bundle = %v, want ErrGitBundleInvalid", err)
	}
	if refs := runTestGit(t, repoB, "for-each-ref", QuarantineRefPrefix); refs != "" {
		t.Fatalf("non-commit bundle left behind quarantine refs: %q", refs)
	}

	// ExpectedCommit mismatch must fail BEFORE creating any quarantine ref.
	runTestGit(t, repoA, "checkout", "-b", "feat/expected")
	if err := os.WriteFile(filepath.Join(repoA, "exp.txt"), []byte("expected\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoA, "add", "exp.txt")
	runTestGit(t, repoA, "commit", "-m", "expected commit")
	exp, err := ExportBranchBundle(ctx, repoA, "feat/expected", GitBundleExportOptions{})
	if err != nil {
		t.Fatalf("ExportBranchBundle: %v", err)
	}

	_, err = ImportBranchBundle(ctx, repoB, "feat/expected", exp.Bundle, GitBundleImportOptions{
		ExpectedCommit: strings.Repeat("f", 40),
	})
	if !errors.Is(err, ErrGitBundleInvalid) || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched ExpectedCommit = %v, want ErrGitBundleInvalid with 'does not match'", err)
	}
	if refs := runTestGit(t, repoB, "for-each-ref", QuarantineRefPrefix); refs != "" {
		t.Fatalf("mismatched ExpectedCommit left behind quarantine refs: %q", refs)
	}
}

func TestGitBundleRejectsAncestorSymlinkPaths(t *testing.T) {
	ctx := context.Background()
	repoA, _ := initTestRepoWithCommit(t)
	repoB := cloneLocalTestRepo(t, repoA)

	realRoot := t.TempDir()
	realSub := filepath.Join(realRoot, "sub")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	realBundle := filepath.Join(realSub, "valid.bundle")
	if _, err := ExportBranchBundleToFile(ctx, repoA, "master", realBundle, GitBundleExportOptions{}); err != nil {
		t.Fatalf("ExportBranchBundleToFile real path: %v", err)
	}

	symParent := t.TempDir()
	symGrandparent := filepath.Join(symParent, "sym-grandparent")
	if err := createTestDirLink(t, realRoot, symGrandparent); err != nil {
		t.Skipf("symlink/junction creation unavailable on this host: %v", err)
	}

	outThroughSym := filepath.Join(symGrandparent, "sub", "out.bundle")
	if _, err := ExportBranchBundleToFile(ctx, repoA, "master", outThroughSym, GitBundleExportOptions{}); !errors.Is(err, ErrGitBundlePathInvalid) {
		t.Fatalf("ExportBranchBundleToFile via symlink grandparent = %v, want ErrGitBundlePathInvalid", err)
	}

	inThroughSym := filepath.Join(symGrandparent, "sub", "valid.bundle")
	if _, err := ImportBranchBundleFromFile(ctx, repoB, "master", inThroughSym, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundlePathInvalid) {
		t.Fatalf("ImportBranchBundleFromFile via symlink grandparent = %v, want ErrGitBundlePathInvalid", err)
	}
}

func TestGitBundleRejectsFsckFailingObjectAndLeavesNoPackOrRef(t *testing.T) {
	ctx := context.Background()
	repoA, baseSHA := initTestRepoWithCommit(t)
	repoB := cloneLocalTestRepo(t, repoA)
	repoFull := cloneLocalTestRepo(t, repoA)

	// Craft a malformed commit missing email addresses (triggers git fsck missingEmail error).
	treeSHA := runTestGit(t, repoA, "rev-parse", baseSHA+"^{tree}")
	badCommitPayload := fmt.Sprintf(
		"tree %s\nparent %s\nauthor Bad Author 1700000000 +0000\ncommitter Bad Committer 1700000000 +0000\n\nmalformed commit missing email\n",
		treeSHA, baseSHA,
	)

	hashCmd := exec.Command("git", "hash-object", "-t", "commit", "--stdin", "-w", "--literally")
	hashCmd.Dir = repoA
	hashCmd.Env = hardenedGitEnv()
	hashCmd.Stdin = strings.NewReader(badCommitPayload)
	hashOut, err := hashCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git hash-object --literally failed: %v\n%s", err, string(hashOut))
	}
	badCommitSHA := strings.TrimSpace(string(hashOut))
	if err := ValidateGitCommitSHA(badCommitSHA); err != nil {
		t.Fatalf("unexpected malformed commit sha %q: %v", badCommitSHA, err)
	}
	runTestGit(t, repoA, "update-ref", "refs/heads/feat/bad-fsck", badCommitSHA)

	// Sanity-check that git fsck --strict actually rejects the crafted commit in repoA.
	fsckSrc := exec.Command("git", "fsck", "--strict")
	fsckSrc.Dir = repoA
	fsckSrc.Env = hardenedGitEnv()
	if out, fsckErr := fsckSrc.CombinedOutput(); fsckErr == nil {
		t.Fatalf("expected git fsck --strict on source repo to fail for missingEmail commit, got ok:\n%s", string(out))
	}

	listInstalledPacks := func(t *testing.T, repo string) []string {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(repo, ".git", "objects", "pack"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			t.Fatalf("read pack dir: %v", err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, ".pack") || strings.HasSuffix(name, ".idx") {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return names
	}

	assertRejectedCleanly := func(t *testing.T, targetRepo string, bundleBytes []byte) {
		t.Helper()
		packsBefore := listInstalledPacks(t, targetRepo)
		if _, err := ImportBranchBundle(ctx, targetRepo, "feat/bad-fsck", bundleBytes, GitBundleImportOptions{}); !errors.Is(err, ErrGitBundleInvalid) {
			t.Fatalf("ImportBranchBundle(fsck-failing) = %v, want ErrGitBundleInvalid", err)
		}
		if refs := runTestGit(t, targetRepo, "for-each-ref", QuarantineRefPrefix); refs != "" {
			t.Fatalf("fsck-failing bundle left behind quarantine refs: %q", refs)
		}
		if packsAfter := listInstalledPacks(t, targetRepo); !slices.Equal(packsBefore, packsAfter) {
			t.Fatalf("fsck-failing bundle installed packfiles in .git/objects/pack: before=%v after=%v", packsBefore, packsAfter)
		}
		// Ensure the malformed commit was never installed into the target object database.
		catCmd := exec.Command("git", "cat-file", "-e", badCommitSHA)
		catCmd.Dir = targetRepo
		catCmd.Env = hardenedGitEnv()
		if err := catCmd.Run(); err == nil {
			t.Fatalf("malformed commit %s unexpectedly present in target object database", badCommitSHA)
		}
		// Target repo must still pass git fsck --strict cleanly (zero malformed packfile retained).
		runTestGit(t, targetRepo, "fsck", "--strict")
	}

	// 1. Incremental bundle (baseSHA..feat/bad-fsck).
	incPath := filepath.Join(t.TempDir(), "bad-inc.bundle")
	runTestGit(t, repoA, "bundle", "create", incPath, "refs/heads/feat/bad-fsck", "^"+baseSHA)
	incBytes, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatal(err)
	}
	assertRejectedCleanly(t, repoB, incBytes)

	// 2. Full-history bundle (refs/heads/feat/bad-fsck).
	fullPath := filepath.Join(t.TempDir(), "bad-full.bundle")
	runTestGit(t, repoA, "bundle", "create", fullPath, "refs/heads/feat/bad-fsck")
	fullBytes, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	assertRejectedCleanly(t, repoFull, fullBytes)
}

func TestLocateBundlePackOffsetAndValidateIndexPackOutput(t *testing.T) {
	sha40 := strings.Repeat("a", 40)
	sha64 := strings.Repeat("b", 64)

	validV2 := "# v2 git bundle\n" + sha40 + " refs/heads/main\n\nPACK\x00\x00\x00\x02"
	off, err := locateBundlePackOffset(strings.NewReader(validV2))
	if err != nil {
		t.Fatalf("locateBundlePackOffset(v2) unexpected error: %v", err)
	}
	if got := validV2[off : off+4]; got != "PACK" {
		t.Fatalf("v2 offset %d pointed to %q, want PACK", off, got)
	}

	validV3 := "# v3 git bundle\n@object-format=sha256\n" + sha64 + " refs/heads/main\n\nPACK\x00\x00\x00\x02"
	off, err = locateBundlePackOffset(strings.NewReader(validV3))
	if err != nil {
		t.Fatalf("locateBundlePackOffset(v3) unexpected error: %v", err)
	}
	if got := validV3[off : off+4]; got != "PACK" {
		t.Fatalf("v3 offset %d pointed to %q, want PACK", off, got)
	}

	invalidHeaders := []string{
		"",
		"# v1 git bundle\n" + sha40 + " refs/heads/main\n\nPACK",
		"# v2 git bundle\n\nPACK",
		"# v2 git bundle\r\n" + sha40 + " refs/heads/main\r\n\r\nPACK",
		"# v2 git bundle\n" + sha40 + " refs/heads/main\n\nNOPE",
		"# v2 git bundle\n" + sha40 + " refs/heads/main\n\nPAC",
		"# v2 git bundle\n" + strings.Repeat("x", maxGitBundleHeaderBytes) + "\n\nPACK",
	}
	for i, tc := range invalidHeaders {
		if _, err := locateBundlePackOffset(strings.NewReader(tc)); !errors.Is(err, ErrGitBundleInvalid) {
			t.Errorf("invalidHeaders[%d] = %v, want ErrGitBundleInvalid", i, err)
		}
	}

	for _, okOut := range []string{"pack\t" + sha40 + "\n", "keep\t" + sha64 + "\n", "pack\t" + sha40 + "\r\n"} {
		if err := validateIndexPackOutput(okOut); err != nil {
			t.Errorf("validateIndexPackOutput(%q) unexpected error: %v", okOut, err)
		}
	}
	for _, badOut := range []string{"", "pack " + sha40 + "\n", "other\t" + sha40 + "\n", "pack\tnot-a-sha\n", "pack\t" + sha40 + "\nextra\n"} {
		if err := validateIndexPackOutput(badOut); !errors.Is(err, ErrGitBundleInvalid) {
			t.Errorf("validateIndexPackOutput(%q) = %v, want ErrGitBundleInvalid", badOut, err)
		}
	}
}

func TestGitBundleHostQuarantine(t *testing.T) {
	for _, host := range []string{"", "local", "auto", "incoming", "INCOMING", ".", "..", "a/b", "a\\b", "-bad", "a.lock", "a\n"} {
		if _, err := FleetQuarantineRef(host, "master"); err == nil {
			t.Errorf("accepted host %q", host)
		}
	}
	ctx := context.Background()
	src, root := initTestRepoWithCommit(t)
	dst := cloneLocalTestRepo(t, src)
	runTestGit(t, src, "commit", "--allow-empty", "-m", "next")
	tip := runTestGit(t, src, "rev-parse", "HEAD")
	runTestGit(t, src, "symbolic-ref", "refs/heads/alias", "refs/heads/master")
	if _, err := ExportBranchBundle(ctx, src, "alias", GitBundleExportOptions{}); !errors.Is(err, ErrGitBranchInvalid) {
		t.Fatalf("symbolic source: %v", err)
	}
	exp, err := ExportBranchBundle(ctx, src, "master", GitBundleExportOptions{BaseCommit: tip, PreferIncremental: true})
	if err != nil {
		t.Fatal(err)
	}
	const ref = "refs/apex-fleet/paired/master"
	opts := GitBundleImportOptions{HostID: "paired", ExpectedCommit: tip}
	for _, target := range []string{"refs/heads/master", "refs/heads/missing"} {
		runTestGit(t, dst, "symbolic-ref", ref, target)
		if _, err := ImportBranchBundle(ctx, dst, "master", exp.Bundle, opts); !errors.Is(err, ErrGitQuarantineCollision) {
			t.Fatalf("symbolic quarantine %s: %v", target, err)
		}
		if runTestGit(t, dst, "symbolic-ref", ref) != target {
			t.Fatal("symbolic ref changed")
		}
		runTestGit(t, dst, "symbolic-ref", "--delete", ref)
	}
	runTestGit(t, dst, "update-ref", ref, root)
	for _, attempt := range []string{"fast-forward", "retry"} {
		imp, err := ImportBranchBundle(ctx, dst, "master", exp.Bundle, opts)
		if err != nil || imp.QuarantineRef != ref || imp.Commit != tip || runTestGit(t, dst, "rev-parse", ref) != tip {
			t.Fatalf("%s: %+v %v", attempt, imp, err)
		}
	}
	// Replaying a correct header cannot bypass strict pack verification.
	corrupt := bytes.Clone(exp.Bundle)
	corrupt[len(corrupt)-1] ^= 1
	if _, err := ImportBranchBundle(ctx, dst, "master", corrupt, opts); !errors.Is(err, ErrGitBundleInvalid) {
		t.Fatalf("corrupt retry: %v", err)
	}
	for _, history := range []string{"rewind", "diverged"} {
		other := root
		if history == "diverged" {
			other = runTestGit(t, src, "commit-tree", "HEAD^{tree}", "-p", root, "-m", "side branch")
		}
		runTestGit(t, src, "update-ref", "refs/heads/master", other)
		rejected, err := ExportBranchBundle(ctx, src, "master", GitBundleExportOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ImportBranchBundle(ctx, dst, "master", rejected.Bundle, GitBundleImportOptions{HostID: "paired", ExpectedCommit: other}); !errors.Is(err, ErrGitQuarantineCollision) {
			t.Fatalf("%s: %v", history, err)
		}
		if runTestGit(t, dst, "rev-parse", ref) != tip {
			t.Fatalf("%s moved quarantine tip", history)
		}
	}
	if runTestGit(t, dst, "symbolic-ref", "HEAD") != "refs/heads/master" || runTestGit(t, dst, "rev-parse", "refs/heads/master") != root ||
		runTestGit(t, dst, "status", "--porcelain") != "" {
		t.Fatal("checkout changed")
	}
	opts.HostID = "second"
	imp, err := ImportBranchBundle(ctx, dst, "master", exp.Bundle, opts)
	if err != nil || imp.QuarantineRef != "refs/apex-fleet/second/master" || imp.Commit != tip {
		t.Fatalf("second host import: %+v %v", imp, err)
	}
}

func TestGitBundleRejectsQuarantineAliases(t *testing.T) {
	ctx := context.Background()
	src, root := initTestRepoWithCommit(t)
	runTestGit(t, src, "commit", "--allow-empty", "-m", "next")
	exp, err := ExportBranchBundle(ctx, src, "master", GitBundleExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	const ref = "refs/apex-fleet/paired/master"
	for _, protected := range []string{"HEAD", "refs/heads/master"} {
		t.Run(protected, func(t *testing.T) {
			dst := cloneLocalTestRepo(t, src)
			runTestGit(t, dst, "update-ref", ref, root)
			// Isolate the master alias case from the HEAD check.
			runTestGit(t, dst, "update-ref", "--no-deref", "HEAD", root)
			runTestGit(t, dst, "symbolic-ref", "refs/heads/alias", ref)
			runTestGit(t, dst, "symbolic-ref", protected, "refs/heads/alias")
			if _, err := ImportBranchBundle(ctx, dst, "master", exp.Bundle, GitBundleImportOptions{HostID: "paired"}); !errors.Is(err, ErrGitQuarantineCollision) {
				t.Fatalf("accepted alias from %s: %v", protected, err)
			}
			if runTestGit(t, dst, "symbolic-ref", protected) != ref || runTestGit(t, dst, "rev-parse", ref) != root {
				t.Fatal("alias or target changed")
			}
		})
	}
}

func TestGitBundleQuarantineRejectsStaleUpdate(t *testing.T) {
	repo, root := initTestRepoWithCommit(t)
	const ref = "refs/apex-fleet/paired/master"
	runTestGit(t, repo, "update-ref", ref, root)
	tip := runTestGit(t, repo, "commit-tree", "HEAD^{tree}", "-p", root, "-m", "incoming")
	winner := runTestGit(t, repo, "commit-tree", "HEAD^{tree}", "-p", root, "-m", "concurrent")
	gitPath, err := resolveGitBinary()
	if err != nil {
		t.Fatal(err)
	}
	hooksDir := t.TempDir()
	git := func(args ...string) (string, int, error) {
		// Install another writer's tip after ancestry verification but before CAS.
		if args[0] == "update-ref" {
			runTestGit(t, repo, "update-ref", ref, winner, root)
		}
		return runHardenedGitOutput(context.Background(), gitPath, repo, hooksDir, args...)
	}
	dir := filepath.Join(repo, ".git")
	if err := storeQuarantineTip(git, fleetGitDirs{dir, dir}, ref, tip, true); !errors.Is(err, ErrGitQuarantineCollision) {
		t.Fatalf("stale update: %v", err)
	}
	if got := runTestGit(t, repo, "rev-parse", ref); got != winner {
		t.Fatalf("concurrent tip lost: got %s, want %s", got, winner)
	}
}
