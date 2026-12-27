package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"apex/internal/config"
	"apex/internal/exit"
)

func setupAuditRepo(t *testing.T) (mainRoot, bareRemote, wtParent string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t",
		"GIT_AUTHOR_DATE":    "2026-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE": "2026-01-01T00:00:00Z",
	} {
		t.Setenv(k, v)
	}
	bareRemote = filepath.Join(tmp, "remote.git")
	mainRoot = filepath.Join(tmp, "repo")
	wtParent = filepath.Join(tmp, "worktrees")
	if err := os.MkdirAll(bareRemote, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mainRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtParent, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, bareRemote, "init", "--bare", "-q")
	run(t, mainRoot, "init", "-q", "-b", "master")
	run(t, mainRoot, "config", "core.autocrlf", "false")
	run(t, mainRoot, "remote", "add", "origin", bareRemote)
	write(t, filepath.Join(mainRoot, ".gitignore"), "*.unity3d\nbin/\n")
	write(t, filepath.Join(mainRoot, "a.txt"), "base\n")
	run(t, mainRoot, "add", ".gitignore", "a.txt")
	run(t, mainRoot, "commit", "-q", "-m", "init")
	run(t, mainRoot, "push", "-q", "-u", "origin", "master")

	// Create a second remote integration branch `origin/0.2-test`.
	run(t, mainRoot, "checkout", "-q", "-b", "0.2-test")
	write(t, filepath.Join(mainRoot, "b.txt"), "0.2\n")
	run(t, mainRoot, "add", "b.txt")
	run(t, mainRoot, "commit", "-q", "-m", "0.2-test base")
	run(t, mainRoot, "push", "-q", "-u", "origin", "0.2-test")
	run(t, mainRoot, "checkout", "-q", "master")

	// Configure multi-ref integration & protected glob.
	if _, err := config.Save(mainRoot, &config.Config{
		Version: config.CurrentVersion,
		Worktrees: &config.WorktreesConfig{
			IntegrationRefs:   []string{"origin/0.2-test", "origin/master"},
			ProtectedBranches: []string{"0.2-test", "portal/*"},
			ParentDirs:        []string{wtParent},
			ReapMinAgeHours:   72,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	return mainRoot, bareRemote, wtParent
}

func ageWorktreeFiles(t *testing.T, wtPath string, ts time.Time) {
	t.Helper()
	_ = os.Chtimes(wtPath, ts, ts)
	if gd := resolveWorktreeGitDir(wtPath); gd != "" {
		_ = os.Chtimes(filepath.Join(gd, "index"), ts, ts)
		_ = os.Chtimes(filepath.Join(gd, "HEAD"), ts, ts)
	}
}

func TestAuditSixGatesAndSafeReap(t *testing.T) {
	root, _, wtParent := setupAuditRepo(t)
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	oldTime := now.Add(-120 * time.Hour)

	// 1. Stale ready worktree merged into origin/0.2-test (NOT master!), with allowlisted bin/ cache.
	wtReady := filepath.Join(wtParent, "t3-ready")
	run(t, root, "worktree", "add", "-q", "-b", "t3/ready-lane", wtReady, "origin/0.2-test")
	if err := os.MkdirAll(filepath.Join(wtReady, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(wtReady, "bin", "cache.dll"), "cache")
	ageWorktreeFiles(t, wtReady, oldTime)

	// 2. Worktree blocked by non-allowlisted >1 MiB ignored .unity3d bundle.
	wtIgnored := filepath.Join(wtParent, "t3-ignored")
	run(t, root, "worktree", "add", "-q", "-b", "t3/ignored-art", wtIgnored, "origin/0.2-test")
	if err := os.WriteFile(filepath.Join(wtIgnored, "huge.unity3d"), make([]byte, IgnoredLargeThreshold+64), 0o644); err != nil {
		t.Fatal(err)
	}
	ageWorktreeFiles(t, wtIgnored, oldTime)

	// 3. Protected glob branch `portal/live`.
	wtProtected := filepath.Join(wtParent, "portal-live")
	run(t, root, "worktree", "add", "-q", "-b", "portal/live", wtProtected, "origin/master")
	ageWorktreeFiles(t, wtProtected, oldTime)

	// 4. Active thread branch (blocked by Gate 1).
	wtActiveThread := filepath.Join(wtParent, "t3-active")
	run(t, root, "worktree", "add", "-q", "-b", "t3/active-lane", wtActiveThread, "origin/0.2-test")
	ageWorktreeFiles(t, wtActiveThread, oldTime)

	// 5. Recent index mtime worktree (old commit, fresh index touch -> blocked by Gate 6).
	wtRecent := filepath.Join(wtParent, "t3-recent")
	run(t, root, "worktree", "add", "-q", "-b", "t3/recent-lane", wtRecent, "origin/0.2-test")
	ageWorktreeFiles(t, wtRecent, oldTime)
	if gd := resolveWorktreeGitDir(wtRecent); gd != "" {
		fresh := now.Add(-2 * time.Hour)
		_ = os.Chtimes(filepath.Join(gd, "index"), fresh, fresh)
	}

	// 6. Unpushed local-only commit (blocked by Gate 5).
	wtUnpushed := filepath.Join(wtParent, "t3-unpushed")
	run(t, root, "worktree", "add", "-q", "-b", "t3/unpushed-lane", wtUnpushed, "origin/0.2-test")
	commit(t, wtUnpushed, "local.txt", "only local\n")
	ageWorktreeFiles(t, wtUnpushed, oldTime)

	// 7. Process-held worktree (blocked by Gate 2).
	wtProc := filepath.Join(wtParent, "t3-proc")
	run(t, root, "worktree", "add", "-q", "-b", "t3/proc-lane", wtProc, "origin/0.2-test")
	ageWorktreeFiles(t, wtProc, oldTime)

	// 8. Empty orphan dir and non-empty orphan dir inside wtParent.
	orphanEmpty := filepath.Join(wtParent, "orphan-empty")
	orphanNonEmpty := filepath.Join(wtParent, "orphan-keep")
	if err := os.MkdirAll(orphanEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(orphanNonEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(orphanNonEmpty, ".keep"), "stay")

	noLeases := func(string) ([]ActiveLeaseRef, error) { return nil, nil }
	fakeProcs := func() ([]ProcessInfo, error) {
		return []ProcessInfo{{PID: 99999, Name: "blender.exe", CmdLine: "blender --file " + wtProc}}, nil
	}

	// Without Gate 1 input: ready worktree is pending Gate 1, and Reap(--apply) MUST refuse!
	repNoG1, err := AuditWorktrees(root, AuditOptions{
		Now:                  func() time.Time { return now },
		ProcessInspector:     fakeProcs,
		ActiveLeaseInspector: noLeases,
	})
	if err != nil {
		t.Fatalf("AuditWorktrees(no gate1): %v", err)
	}
	if repNoG1.Gate1Provided || repNoG1.Counts.CandidatesReady != 0 || repNoG1.Counts.CandidatesPendingGate1 != 2 {
		t.Fatalf("unexpected no-Gate1 counts: %+v", repNoG1.Counts)
	}
	if _, err := ReapWorktrees(root, AuditOptions{
		Apply:                true,
		Now:                  func() time.Time { return now },
		ProcessInspector:     fakeProcs,
		ActiveLeaseInspector: noLeases,
	}); !errors.Is(err, exit.Transition) {
		t.Fatalf("Reap --apply without Gate 1: err = %v, want Transition", err)
	}

	// Write Gate 1 active threads file: t3/active-lane unsettled, t3/ready-lane settled.
	threadsFile := filepath.Join(t.TempDir(), "threads.json")
	write(t, threadsFile, `{"threads":[
		{"branch":"t3/active-lane","settled":false},
		{"branch":"t3/ready-lane","settled":true}
	]}`)

	baseOpts := AuditOptions{
		ActiveThreadsFile:    threadsFile,
		Now:                  func() time.Time { return now },
		ProcessInspector:     fakeProcs,
		ActiveLeaseInspector: noLeases,
		FullSizes:            true,
	}
	rep, err := AuditWorktrees(root, baseOpts)
	if err != nil {
		t.Fatalf("AuditWorktrees: %v", err)
	}
	byBranch := map[string]WorktreeAuditEntry{}
	for _, e := range rep.Worktrees {
		byBranch[e.Branch] = e
	}
	if got := byBranch["t3/ready-lane"]; got.Classification != "candidate_reap" || !got.Gates.Gate5MergedAndPushed || len(got.MergedInto) != 1 || got.MergedInto[0] != "origin/0.2-test" {
		t.Fatalf("t3/ready-lane = %+v", got)
	}
	if got := byBranch["t3/ignored-art"]; got.Gates.Gate4CleanAndIgnoredSafe || len(got.NonAllowlistedIgnored) != 1 || !got.NonAllowlistedIgnored[0].Large {
		t.Fatalf("t3/ignored-art = %+v", got)
	}
	if got := byBranch["portal/live"]; got.Classification != "protected" || got.Gates.Gate3UnlockedUnprotected {
		t.Fatalf("portal/live = %+v", got)
	}
	if got := byBranch["t3/active-lane"]; got.Gates.Gate1ThreadInactive != "fail" || got.Classification == "candidate_reap" {
		t.Fatalf("t3/active-lane = %+v", got)
	}
	if got := byBranch["t3/recent-lane"]; got.Gates.Gate6OldEnough || got.Classification == "candidate_reap" {
		t.Fatalf("t3/recent-lane = %+v", got)
	}
	if got := byBranch["t3/unpushed-lane"]; got.Gates.Gate5MergedAndPushed || got.Classification == "candidate_reap" {
		t.Fatalf("t3/unpushed-lane = %+v", got)
	}
	if got := byBranch["t3/proc-lane"]; got.Gates.Gate2NoProcessOrLease || len(got.BlockingProcesses) != 1 {
		t.Fatalf("t3/proc-lane = %+v", got)
	}
	if rep.Counts.Orphans != 2 || rep.Counts.EmptyOrphans != 1 {
		t.Fatalf("orphan counts = %+v", rep.Counts)
	}

	// Dry-run reap leaves everything on disk.
	dry, err := ReapWorktrees(root, baseOpts)
	if err != nil || !dry.DryRun || len(dry.RemovedWorktrees) != 0 {
		t.Fatalf("dry-run reap = %+v, %v", dry, err)
	}
	if _, err := os.Stat(wtReady); err != nil {
		t.Fatalf("dry-run deleted wtReady")
	}

	// Apply reap with --remove-empty-orphans: removes ONLY wtReady (keeping branch!) and orphanEmpty.
	applyOpts := baseOpts
	applyOpts.Apply = true
	applyOpts.RemoveEmptyOrphans = true
	applied, err := ReapWorktrees(root, applyOpts)
	if err != nil {
		t.Fatalf("ReapWorktrees apply: %v", err)
	}
	if len(applied.RemovedWorktrees) != 1 || !samePath(canon(applied.RemovedWorktrees[0]), canon(wtReady)) {
		t.Fatalf("RemovedWorktrees = %v, want [%s]", applied.RemovedWorktrees, wtReady)
	}
	if len(applied.RemovedEmptyOrphans) != 1 || !samePath(canon(applied.RemovedEmptyOrphans[0]), canon(orphanEmpty)) {
		t.Fatalf("RemovedEmptyOrphans = %v, want [%s]", applied.RemovedEmptyOrphans, orphanEmpty)
	}
	if _, err := os.Stat(wtReady); !os.IsNotExist(err) {
		t.Fatalf("wtReady still exists after reap")
	}
	// Branch MUST be preserved.
	if br := run(t, root, "branch", "--list", "t3/ready-lane"); !strings.Contains(br, "t3/ready-lane") {
		t.Fatalf("reap deleted branch t3/ready-lane; branch must be kept")
	}
	// Non-empty orphan and all held worktrees MUST remain untouched.
	for _, keep := range []string{wtIgnored, wtProtected, wtActiveThread, wtRecent, wtUnpushed, wtProc, orphanNonEmpty} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("reap wrongly removed %s: %v", keep, err)
		}
	}
}
