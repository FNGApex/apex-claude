//go:build !windows

package envexec

import (
	"os"
	"path/filepath"
	"syscall"
)

func privateEnvDir(info os.FileInfo) bool {
	return info.IsDir() && info.Mode().Perm() == 0700 && info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func ensurePrivateDir(path string) bool {
	if filepath.Base(path) == tmpEnvDirName {
		state := filepath.Dir(path)
		if os.MkdirAll(state, 0700) != nil {
			return false
		}
		if fi, err := os.Lstat(state); err != nil || !fi.IsDir() {
			return false
		}
	}
	if err := os.Mkdir(path, 0700); err != nil && (filepath.Base(path) != tmpEnvDirName || !os.IsExist(err)) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && privateEnvDir(info)
}

func processGone(pid int) bool {
	return syscall.Kill(pid, 0) == syscall.ESRCH
}

func withEnvDir(path string, remove bool, visit func(*os.File)) {
	parent := filepath.Dir(path)
	if remove && filepath.Base(parent) == tmpEnvDirName {
		info, err := os.Lstat(parent)
		if err != nil || !privateEnvDir(info) {
			return
		}
		parent = filepath.Dir(parent)
	}
	if info, err := os.Lstat(parent); err != nil || !info.IsDir() {
		return
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	dir := os.NewFile(uintptr(fd), path)
	defer dir.Close()
	if info, err := dir.Stat(); err == nil && privateEnvDir(info) {
		visit(dir)
	}
}

// Confine opens to the verified directory even if its name is replaced.
func wipeEnvFile(dir *os.File, name string) {
	root, err := os.OpenRoot(dir.Name())
	if err != nil {
		return
	}
	defer root.Close()
	pinned, err := dir.Stat()
	if err != nil {
		return
	}
	if current, err := root.Stat("."); err != nil || !os.SameFile(pinned, current) {
		return
	}
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return
	}
	f, err := root.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return
	}
	if zeroEnvFile(f) {
		_ = root.Remove(name)
	}
}

func removeEnvEntry(dir *os.File) {
	info, err := dir.Stat()
	if err != nil {
		return
	}
	if current, err := os.Lstat(dir.Name()); err == nil && os.SameFile(info, current) {
		_ = syscall.Rmdir(dir.Name())
	}
}
