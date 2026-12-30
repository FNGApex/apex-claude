//go:build !windows

package privatefs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

type secretDir struct{ *os.Root }

func (r *secretDir) Readdirnames(n int) ([]string, error) {
	f, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(n)
}

// Walk one component at a time, pinning each directory and comparing its
// identity with the no-follow lookup before operating below it.
func (b *RetryBudget) withSecretDir(dir string, fn func(*secretDir) error) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return errProtect
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return err
	}
	defer func() { root.Close() }()
	parts := strings.Split(dir[1:], "/")
	for i, name := range parts {
		if i == len(parts)-1 {
			if err := root.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
				return err
			}
		}
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() {
			return errProtect
		}
		child, err := root.OpenRoot(name)
		if err != nil {
			return err
		}
		root.Close()
		root = child
		pinned, err := root.Stat(".")
		if err != nil || !os.SameFile(info, pinned) {
			return errProtect
		}
	}
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !owned(info) || f.Chmod(0700) != nil {
		return errProtect
	}
	info, err = f.Stat()
	if err != nil || info.Mode().Perm() != 0700 {
		return errProtect
	}
	return fn(&secretDir{root})
}

func owned(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && (info.IsDir() || info.Mode().IsRegular() && st.Nlink == 1)
}

// An exclusive nonblocking flock is the liveness proof. In particular, if
// startup got the lock between creation and flock, never write an unlinked file.
func (r *secretDir) lock(f *os.File, name string, expected os.FileInfo) (os.FileInfo, error) {
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, errProtect
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !owned(info) {
		return nil, errProtect
	}
	current, err := r.Lstat(name)
	if err != nil || !os.SameFile(info, current) || (expected != nil && !os.SameFile(expected, info)) || f.Chmod(0600) != nil {
		return nil, errProtect
	}
	return info, nil
}

var currentSecret = v2Secret

func sweepCompanions(*secretDir, []string) error { return nil }

func (b *RetryBudget) createSecretAt(root *secretDir) (*SecretFile, *os.File, error) {
	name := tempName("secret-v2-*.tmp")
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, nil, err
	}
	info, err := root.lock(f, name, nil)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	parent, err := root.OpenRoot(".")
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return &SecretFile{lock: f, path: f.Name(), info: info, parent: parent}, f, nil
}

func sweepSecretAt(root *secretDir, name string, expired func(os.FileInfo) bool) error {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || !owned(info) {
		return errProtect
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	pinned, err := root.lock(f, name, info)
	if err != nil {
		return errProtect
	}
	if !expired(pinned) {
		return nil
	}
	return root.remove(name, pinned, nil)
}

// POSIX has no unlink-by-handle. Serialize removals on the pinned private
// directory, checking its permissions again and holding the file lock until
// unlink completes. As with the file permissions, this trusts the same UID.
func (r *secretDir) remove(name string, original os.FileInfo, writer *os.File) error {
	dir, err := r.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errProtect
	}
	parent, err := dir.Stat()
	if err != nil || !owned(parent) || parent.Mode().Perm() != 0700 {
		return errProtect
	}
	checkName := func() error {
		info, err := r.Lstat(name)
		if err != nil {
			return err
		}
		if !os.SameFile(info, original) {
			return ErrSecretReplaced
		}
		if !owned(info) {
			return errProtect
		}
		return nil
	}
	// Unlink alone leaves existing readers able to read the secret. Only
	// the owner has a pinned writable descriptor. Never reopen by name.
	if writer != nil {
		if err := checkName(); err != nil {
			return err
		}
		pinned, err := writer.Stat()
		if err != nil || !pinned.Mode().IsRegular() || !owned(pinned) || !os.SameFile(original, pinned) {
			return errProtect
		}
		if err := writer.Truncate(0); err != nil {
			return errProtect
		}
	}
	if err := checkName(); err != nil {
		return err
	}
	return r.Remove(name)
}

func (s *SecretFile) Remove() error {
	r := &secretDir{s.parent}
	err := r.remove(filepath.Base(s.Path()), s.info, s.lock)
	if os.IsNotExist(err) {
		err = nil
	}
	if err == nil || err == ErrSecretReplaced {
		s.parent.Close()
		s.lock.Close()
		return err
	}
	return errProtect
}
