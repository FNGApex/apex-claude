package swarm

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGitBundleStorage(t *testing.T) {
	src, tip := initTestRepoWithCommit(t)
	runTestGit(t, src, "pack-refs", "--all")
	loose := t.TempDir()
	if err := os.CopyFS(loose, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, src, "repack", "-ad")
	exp, err := ExportBranchBundle(t.Context(), src, "master", GitBundleExportOptions{})
	if err != nil || exp.Commit != tip {
		t.Fatalf("packed export: %v", err)
	}
	packs, err := filepath.Glob(filepath.Join(src, ".git", "objects", "pack", "*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("expected a single pack: %v %v", packs, err)
	}
	pack := "objects/pack/" + filepath.Base(packs[0])
	fanout := "objects/" + tip[:2]
	commit := fanout + "/" + tip[2:]
	for _, name := range []string{
		"packed-refs", "objects", "objects/info", "objects/pack", pack, strings.TrimSuffix(pack, ".pack") + ".idx",
		fanout, commit,
		"objects/info/alternates", "objects/info/http-alternates",
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			fixture := src
			if name == fanout || name == commit {
				fixture = loose
			}
			if err := os.CopyFS(repo, os.DirFS(fixture)); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(repo, ".git", name)
			if name == "objects/info/alternates" || name == "objects/info/http-alternates" {
				data := filepath.ToSlash(filepath.Join(src, ".git", "objects")) + "\n"
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				target := filepath.Join(t.TempDir(), "external")
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				if info.IsDir() {
					err = createTestDirLink(t, target, path)
				} else {
					err = os.Symlink(target, path)
					if err != nil && runtime.GOOS == "windows" {
						// Without symbolic link privileges, exercise a junction
						// at the same leaf and check rejection before calling Git.
						t.Logf("using a junction instead of a file symlink: %v", err)
						err = createTestDirLink(t, t.TempDir(), path)
					}
				}
				if err != nil {
					t.Skipf("link unavailable: %v", err)
				}
			}
			dirs := fleetGitDirs{common: filepath.Join(repo, ".git")}
			if err := dirs.checkStorage(t.Context()); !errors.Is(err, ErrGitRepoInvalid) {
				t.Fatalf("storage: %v", err)
			}
			if _, err := InspectGitRepo(t.Context(), repo); !errors.Is(err, ErrGitRepoInvalid) {
				t.Fatalf("inspect: %v", err)
			}
			if _, err := ExportBranchBundle(t.Context(), repo, "master", GitBundleExportOptions{}); !errors.Is(err, ErrGitRepoInvalid) {
				t.Fatalf("export: %v", err)
			}
			if _, err := ImportBranchBundle(t.Context(), repo, "master", exp.Bundle, GitBundleImportOptions{HostID: "paired"}); !errors.Is(err, ErrGitRepoInvalid) {
				t.Fatalf("import: %v", err)
			}
		})
	}
}

func TestFleetGitApproval(t *testing.T) {
	// A detached HEAD lets us test each storage path independently.
	fixture := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte(strings.Repeat("a", 40)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := CheckFleetGitApproval(t.Context(), dir, dir); err != nil {
			t.Fatalf("absent loose refs: %v", err)
		}
		return dir
	}
	for _, name := range []string{
		"refs", "refs/heads", "refs/heads/topic/nested", "refs/apex-fleet", "refs/apex-fleet/paired/topic",
		"logs", "logs/refs", "logs/refs/heads/topic", "logs/refs/apex-fleet", "logs/refs/apex-fleet/paired/topic",
	} {
		t.Run(name, func(t *testing.T) {
			dir := fixture(t)
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			if err := createTestDirLink(t, t.TempDir(), path); err != nil {
				t.Skipf("link unavailable: %v", err)
			}
			if err := CheckFleetGitApproval(t.Context(), dir, dir); !errors.Is(err, ErrGitRepoInvalid) {
				t.Fatalf("redirected %s: %v", name, err)
			}
		})
	}
	for _, name := range []string{"HEAD", "private/HEAD", "worktrees/other/HEAD", "refs/heads/master", "objects/pack"} {
		t.Run(name, func(t *testing.T) {
			dir := fixture(t)
			gitDir := dir
			if name == "private/HEAD" {
				gitDir = filepath.Join(dir, "private")
			}
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("ref: refs/apex-fleet/paired/topic\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := CheckFleetGitApproval(t.Context(), gitDir, dir); !errors.Is(err, ErrGitRepoInvalid) {
				t.Fatalf("invalid %s: %v", name, err)
			}
		})
	}
	t.Run("branch-specific alias", func(t *testing.T) {
		dir := fixture(t)
		heads := filepath.Join(dir, "refs", "heads")
		if err := os.MkdirAll(heads, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(heads, "alias"), []byte("ref: refs/heads/topic\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := CheckFleetGitApproval(t.Context(), dir, dir); err != nil {
			t.Fatalf("unrelated alias: %v", err)
		}
	})
}

func TestGitBundleStorageBounds(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "info", "commit-graphs"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, budget := range []gitScanBudget{{dirs: 2, entries: 10}, {dirs: 10, entries: 1}} {
		if err := budget.scan(t.Context(), root, 4); !errors.Is(err, ErrGitRepoInvalid) {
			t.Fatalf("incomplete scan accepted: %v", err)
		}
	}
	budget := gitScanBudget{dirs: 10, entries: 10}
	if err := budget.scan(t.Context(), root, 1); !errors.Is(err, ErrGitRepoInvalid) {
		t.Fatalf("excess depth accepted: %v", err)
	}
}
