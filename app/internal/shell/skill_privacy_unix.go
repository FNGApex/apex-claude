//go:build !windows

package shell

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func withPlainSkill(path string, fn func(*os.File) error) error { return withLinkedSkill(path, fn) }

func withSkillRoot(path string, fn func() error) error {
	// Check each component before descending.
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	var ensure func(string) error
	ensure = func(dir string) error {
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		if err := ensure(parent); err != nil {
			return err
		}
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return os.Mkdir(dir, 0755)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errUnsafeSkill
		}
		return nil
	}
	if err := ensure(path); err != nil {
		return err
	}
	return fn()
}

func skillMarker(path string) (bool, error) {
	info, err := os.Lstat(filepath.Join(path, accountSyncedMarker))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Nlink != 1 {
		return false, errUnsafeSkill
	}
	return true, nil
}

func checkSkillTree(path string) error {
	return filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errUnsafeSkill
		}
		return nil
	})
}

func renameSkill(path, leaf string) error {
	if !plainAccountDir(path) {
		return errUnsafeSkill
	}
	if marked, err := skillMarker(path); err != nil || !marked {
		return errUnsafeSkill
	}
	dst := filepath.Join(filepath.Dir(path), leaf)
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		return errUnsafeSkill
	}
	return os.Rename(path, dst)
}
