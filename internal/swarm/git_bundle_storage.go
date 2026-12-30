package swarm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// The approved common directory alone does not constrain Git's reads. Check
// storage before traversing history, including during repo identity checks.
func (dirs fleetGitDirs) checkStorage(ctx context.Context) error {
	return CheckFleetGitStorage(ctx, dirs.common)
}

// CheckFleetGitApproval checks authorized metadata directories before a daemon
// registers a repository. No branch is known yet, so check the physical trees
// but leave individual branch names, values and collisions to transfer time.
func CheckFleetGitApproval(ctx context.Context, gitDir, commonDir string) error {
	if err := CheckFleetGitStorage(ctx, commonDir); err != nil {
		return err
	}
	dirs := fleetGitDirs{git: gitDir, common: commonDir}
	if plainGitPath(commonDir, "objects/pack", true) != nil || dirs.checkProtectedRefs() != nil {
		return ErrGitRepoInvalid
	}

	// Share one budget across loose branches, quarantine refs and reflogs.
	// Git can create missing trees, but no existing ancestor may redirect.
	budget := gitScanBudget{dirs: 1 << 14, entries: 1 << 18}
	for _, name := range []string{"refs/heads", "refs/apex-fleet", "logs/refs/heads", "logs/refs/apex-fleet"} {
		if plainGitPath(commonDir, name, true) != nil {
			return ErrGitRepoInvalid
		}
		path := filepath.Join(commonDir, name)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		// A 200-byte branch can have 100 components, plus a host or
		// incoming directory and a generated quarantine suffix.
		if err := budget.scan(ctx, path, 102); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// CheckFleetGitStorage applies the transfer storage checks to a canonical
// common directory after the caller has authorized its location.
func CheckFleetGitStorage(ctx context.Context, commonDir string) error {
	if plainGitPath(commonDir, "packed-refs", false) != nil ||
		plainGitPath(commonDir, "objects/info", true) != nil {
		return ErrGitRepoInvalid
	}
	objects := filepath.Join(commonDir, "objects")
	// Even a regular alternates file can introduce further object databases.
	// Only absence is safe, including on case-insensitive filesystems.
	for _, name := range []string{"alternates", "http-alternates"} {
		if _, err := os.Lstat(filepath.Join(objects, "info", name)); !errors.Is(err, os.ErrNotExist) {
			return ErrGitRepoInvalid
		}
	}
	// A normal store has up to 256 loose fanout directories, pack and
	// info, plus nested metadata such as info/commit-graphs. Bound both
	// directory opens and loose file counts independently of bundle size.
	budget := gitScanBudget{dirs: 1024, entries: 1 << 18}
	return budget.scan(ctx, objects, 4)
}

type gitScanBudget struct {
	dirs, entries int
}

// Stream directory entry types in batches. This avoids a separate stat for
// each loose object on filesystems that supply types during enumeration.
func (b *gitScanBudget) scan(ctx context.Context, path string, remainingDepth int) error {
	if remainingDepth < 0 || b.dirs == 0 {
		return ErrGitRepoInvalid
	}
	b.dirs--
	f, err := os.Open(path)
	if err != nil {
		return ErrGitRepoInvalid
	}
	defer f.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := f.ReadDir(256)
		b.entries -= len(entries)
		if b.entries < 0 || (err != nil && !errors.Is(err, io.EOF)) {
			return ErrGitRepoInvalid
		}
		for _, entry := range entries {
			switch entry.Type() {
			case 0: // regular file
			case os.ModeDir:
				if err := b.scan(ctx, filepath.Join(path, entry.Name()), remainingDepth-1); err != nil {
					return err
				}
			default: // links, junctions, devices and other special files
				return ErrGitRepoInvalid
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}
