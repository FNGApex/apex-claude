//go:build !windows

package privatefs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Protect preserves existing permissions outside Windows.
func (b *RetryBudget) Protect(path string) error { return b.err() }

// ProtectTree preserves existing permissions outside Windows.
func (b *RetryBudget) ProtectTree(path string, policy func(rel string) Mode) error { return b.err() }

// MkdirAll creates missing directories with mode 0700 before umask.
func (b *RetryBudget) MkdirAll(path string) error {
	if err := b.err(); err != nil {
		return err
	}
	return safeError(os.MkdirAll(path, 0700))
}

// CreateTemp creates a temporary file with mode 0600 before umask.
func CreateTemp(dir, pattern string) (*os.File, error) {
	f, err := os.CreateTemp(dir, pattern)
	return f, safeError(err)
}

// CreatePrivateTemp checks the dedicated directory and creates a file
// relative to that same open directory, preserving existing permissions.
func CreatePrivateTemp(dir, pattern string) (*os.File, error) {
	if dir == "" || strings.Contains(pattern, "/") {
		return nil, errProtect
	}
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, safeError(err)
	}
	if !info.IsDir() {
		return nil, errProtect
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, safeError(err)
	}
	defer root.Close()
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(info, pinned) || pinned.Mode().Perm() != 0700 {
		return nil, errProtect
	}
	st, ok := pinned.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return nil, errProtect
	}
	for range 100 {
		f, err := root.OpenFile(tempName(pattern), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if !os.IsExist(err) {
			return f, safeError(err)
		}
	}
	return nil, errProtect
}
