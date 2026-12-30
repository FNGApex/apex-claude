//go:build !windows

package privatefs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// ProtectFile and ProtectMatchingFiles preserve existing permissions outside Windows.
func ProtectFile(path string) error                                       { return nil }
func ProtectMatchingFiles(dir string, match func(name string) bool) error { return nil }

// WriteFileAtomic syncs a 0600 temporary file and replaces path in the same directory.
func WriteFileAtomic(path string, data []byte) error {
	return writeAtomic(path, data, false)
}

// WritePrivateFileAtomic requires an existing private directory owned by the caller.
func WritePrivateFileAtomic(path string, data []byte) error {
	return writeAtomic(path, data, true)
}

func writeAtomic(path string, data []byte, private bool) error {
	dir := filepath.Dir(path)
	if !private {
		if err := MkdirAll(dir); err != nil {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return safeError(err)
	}
	if !info.IsDir() {
		return errProtect
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return safeError(err)
	}
	defer root.Close()
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(info, pinned) {
		return errProtect
	}
	if private {
		st, ok := pinned.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Geteuid() || pinned.Mode().Perm() != 0700 {
			return errProtect
		}
	}
	name := filepath.Base(path)
	if info, err := root.Lstat(name); err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || !ok || st.Nlink != 1 {
			return errProtect
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return safeError(err)
	}
	leaf := tempName("." + name + "-*.tmp")
	tmp, err := root.OpenFile(leaf, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return safeError(err)
	}
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = root.Rename(leaf, name)
	}
	if err != nil {
		_ = root.Remove(leaf)
	}
	return safeError(err)
}
