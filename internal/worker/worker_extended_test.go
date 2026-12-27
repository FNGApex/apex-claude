package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/config"
	"apex/internal/exit"
)

func TestParseSkillsAllowsDomainNames(t *testing.T) {
	got, err := ParseSkills("code/feature-design, review/mod-review, plain-skill, a/b/c")
	if err != nil {
		t.Fatalf("ParseSkills domain/name: %v", err)
	}
	want := "code/feature-design,review/mod-review,plain-skill,a/b/c"
	if strings.Join(got, ",") != want {
		t.Fatalf("ParseSkills = %q, want %q", strings.Join(got, ","), want)
	}
	for _, bad := range []string{"/lead", "trail/", "a//b", "../x", "Upper/case", "a/b_c"} {
		if _, err := ParseSkills(bad); !errors.Is(err, exit.Usage) {
			t.Errorf("ParseSkills(%q) err = %v, want Usage", bad, err)
		}
	}
}

func TestLiveAllParallelOrder(t *testing.T) {
	root, m := newRepo(t)
	var mfs []Manifest
	for _, slug := range []string{"alpha", "beta", "gamma", "delta"} {
		mf, err := m.Spawn(root, slug, "", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		mfs = append(mfs, mf)
	}
	commit(t, m.Worktree(mfs[1].ID), "b.txt", "beta\n")
	write(t, filepath.Join(m.Worktree(mfs[2].ID), "dirty.txt"), "dirty\n")

	lives, err := m.LiveAll(mfs)
	if err != nil {
		t.Fatalf("LiveAll: %v", err)
	}
	if len(lives) != 4 {
		t.Fatalf("len(lives) = %d, want 4", len(lives))
	}
	if lives[0].Ahead != 0 || lives[0].Dirty != 0 || lives[0].Worktree != "ok" {
		t.Fatalf("alpha live = %+v", lives[0])
	}
	if lives[1].Ahead != 1 || lives[1].Dirty != 0 {
		t.Fatalf("beta live = %+v", lives[1])
	}
	if lives[2].Ahead != 0 || lives[2].Dirty != 1 {
		t.Fatalf("gamma live = %+v", lives[2])
	}
	if lives[3].Worktree != "ok" {
		t.Fatalf("delta live = %+v", lives[3])
	}
}

func TestSpawnSparseExcludesPatternsAndKeepsMainFull(t *testing.T) {
	root, m := newRepo(t)
	if err := os.MkdirAll(filepath.Join(root, "art", "weapons"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "art", "weapons", "rifle.png"), "fake-png")
	write(t, filepath.Join(root, "art", "weapons", "rifle.blend"), "fake-blend")
	write(t, filepath.Join(root, "art", "weapons", "manifest.json"), "{}\n")
	write(t, filepath.Join(root, "src", "main.go"), "package main\n")
	run(t, root, "add", "art", "src")
	run(t, root, "commit", "-q", "-m", "add assets and src")

	patterns := []string{"/*", "!/art/**/*.png", "!/art/**/*.blend"}
	mf, err := m.SpawnSparse(root, "code-lane", "", "code-only", patterns, []string{"code/implement"}, "orchestrator/1")
	if err != nil {
		t.Fatalf("SpawnSparse: %v", err)
	}
	if mf.SparseProfile != "code-only" {
		t.Fatalf("SparseProfile = %q, want code-only", mf.SparseProfile)
	}
	wt := m.Worktree(mf.ID)
	// Excluded assets must not exist in sparse worktree.
	for _, absent := range []string{
		filepath.Join(wt, "art", "weapons", "rifle.png"),
		filepath.Join(wt, "art", "weapons", "rifle.blend"),
	} {
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("expected sparse worktree to exclude %s, err=%v", absent, err)
		}
	}
	// Non-excluded files must exist in sparse worktree.
	for _, present := range []string{
		filepath.Join(wt, "art", "weapons", "manifest.json"),
		filepath.Join(wt, "src", "main.go"),
	} {
		if _, err := os.Stat(present); err != nil {
			t.Fatalf("expected sparse worktree to include %s: %v", present, err)
		}
	}
	// Main checkout must stay non-sparse and retain all art files.
	if _, err := os.Stat(filepath.Join(root, "art", "weapons", "rifle.png")); err != nil {
		t.Fatalf("main checkout lost rifle.png: %v", err)
	}
	if out := run(t, root, "ls-files", "-t"); strings.Contains(out, "\nS ") || strings.HasPrefix(out, "S ") {
		t.Fatalf("main checkout became sparse:\n%s", out)
	}
}

func TestRemoveBlocksNonAllowlistedIgnoredFiles(t *testing.T) {
	root, m := newRepo(t)
	write(t, filepath.Join(root, ".gitignore"), "*.unity3d\nbin/\nnode_modules/\nunity/*/Library/\n")
	run(t, root, "add", ".gitignore")
	run(t, root, "commit", "-q", "-m", "add gitignore")

	// Allow custom unity/*/Library/ cache in repo config.
	_, err := config.Save(root, &config.Config{
		Version: config.CurrentVersion,
		Worktrees: &config.WorktreesConfig{
			IgnoredAllowlist: []string{"unity/*/Library/"},
		},
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	mf, err := m.Spawn(root, "assets", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	wt := m.Worktree(mf.ID)

	// Allowlisted ignored caches alone must NOT block removal.
	if err := os.MkdirAll(filepath.Join(wt, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "unity", "proj", "Library"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(wt, "bin", "out.dll"), "x")
	write(t, filepath.Join(wt, "unity", "proj", "Library", "cache.db"), "x")

	// Non-allowlisted ignored .unity3d bundle MUST block Remove without --force.
	write(t, filepath.Join(wt, "weapons.unity3d"), "bundle-data")
	_, err = m.Remove(1, false, false)
	if !errors.Is(err, exit.Transition) || !strings.Contains(err.Error(), "weapons.unity3d") {
		t.Fatalf("Remove with non-allowlisted ignored file: err = %v, want Transition naming weapons.unity3d", err)
	}
	// Worktree and ignored artifact must still be intact.
	if _, statErr := os.Stat(filepath.Join(wt, "weapons.unity3d")); statErr != nil {
		t.Fatalf("weapons.unity3d was deleted despite block: %v", statErr)
	}

	// Removing the non-allowlisted file leaves only allowlisted caches -> Remove succeeds cleanly.
	if err := os.Remove(filepath.Join(wt, "weapons.unity3d")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Remove(1, false, false); err != nil {
		t.Fatalf("Remove with only allowlisted caches failed: %v", err)
	}
}
