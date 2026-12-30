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
	budget := objectScanBudget{dirs: 1024, entries: 1 << 18}
	return budget.scan(ctx, objects, 0)
}

type objectScanBudget struct {
	dirs, entries int
}

// Stream directory entry types in batches. This avoids a separate stat for
// each loose object on filesystems that supply types during enumeration.
func (b *objectScanBudget) scan(ctx context.Context, path string, depth int) error {
	if depth > 4 || b.dirs == 0 {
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
				if err := b.scan(ctx, filepath.Join(path, entry.Name()), depth+1); err != nil {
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
