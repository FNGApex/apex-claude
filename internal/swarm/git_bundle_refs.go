package swarm

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Check from the known canonical directory outwards. Git can create missing
// parents, but must never follow an existing link (including an NTFS junction)
// in a loose ref, lock or reflog path.
func plainGitPath(base, relative string, directory bool) error {
	if !fs.ValidPath(relative) || !filepath.IsLocal(relative) || strings.ContainsAny(relative, "\\:") {
		return ErrGitQuarantineCollision
	}
	path := base
	leaf := filepath.Join(base, relative)
	for part := range strings.SplitSeq(relative, "/") {
		path = filepath.Join(path, part)
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return ErrGitQuarantineCollision
		}
		if path == leaf && !directory {
			if !fi.Mode().IsRegular() {
				return ErrGitQuarantineCollision
			}
		} else if !fi.IsDir() {
			return ErrGitQuarantineCollision
		}
	}
	return nil
}

// Loose symbolic refs are small text files. Check every hop physically, even
// when a branch parent is a directory link that Git's symbolic-ref cannot see.
// An absent branch can be packed or unborn. HEAD itself must always exist.
func checkProtectedGitRef(dir, common, name string) error {
	for depth := 0; depth < 5; depth++ {
		if plainGitPath(dir, name, false) != nil {
			return ErrGitQuarantineCollision
		}
		f, err := os.Open(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) && name != "HEAD" {
			return nil
		}
		if err != nil {
			return ErrGitQuarantineCollision
		}
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		f.Close()
		if err != nil || len(data) > 4096 {
			return ErrGitQuarantineCollision
		}
		value := strings.TrimSpace(string(data))
		if ValidateGitCommitSHA(value) == nil {
			return nil
		}
		target, ok := strings.CutPrefix(value, "ref:")
		name = strings.TrimSpace(target)
		// Only follow local branch aliases. Any other namespace could
		// alias quarantine or use per-worktree storage.
		if !ok || !strings.HasPrefix(name, "refs/heads/") {
			return ErrGitQuarantineCollision
		}
		dir = common
	}
	return ErrGitQuarantineCollision
}

func (dirs fleetGitDirs) checkPublication(ref string) error {
	for _, dir := range []string{dirs.git, dirs.common} {
		canonical, err := filepath.EvalSymlinks(dir)
		if err != nil || canonical != dir {
			return ErrGitQuarantineCollision
		}
	}
	for _, name := range []string{ref, ref + ".lock", "logs/" + ref, "packed-refs"} {
		if err := plainGitPath(dirs.common, name, false); err != nil {
			return err
		}
	}
	return dirs.checkProtectedRefs()
}

func (dirs fleetGitDirs) checkProtectedRefs() error {
	if err := checkProtectedGitRef(dirs.common, dirs.common, "refs/heads/master"); err != nil {
		return err
	}
	if err := checkProtectedGitRef(dirs.common, dirs.common, "HEAD"); err != nil {
		return err
	}
	if dirs.git != dirs.common {
		if err := checkProtectedGitRef(dirs.git, dirs.common, "HEAD"); err != nil {
			return err
		}
	}

	// A shared ref can also move another linked checkout's HEAD. Bound the
	// scan and fail closed on incomplete, redirected or unreadable records.
	if err := plainGitPath(dirs.common, "worktrees", true); err != nil {
		return err
	}
	parent := filepath.Join(dirs.common, "worktrees")
	f, err := os.Open(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrGitQuarantineCollision
	}
	const maxWorktrees = 1024
	entries, err := f.ReadDir(maxWorktrees + 1)
	f.Close()
	if (err != nil && !errors.Is(err, io.EOF)) || len(entries) > maxWorktrees {
		return ErrGitQuarantineCollision
	}
	for _, entry := range entries {
		if err := plainGitPath(parent, entry.Name(), true); err != nil {
			return err
		}
		if err := checkProtectedGitRef(filepath.Join(parent, entry.Name()), dirs.common, "HEAD"); err != nil {
			return err
		}
	}
	return nil
}
