package main

import (
	"crypto/rand"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"apex/internal/privatefs"
)

func prepareCEFCache(stateDir string, repairs *privatefs.RetryBudget) (string, func()) {
	return prepareWindowsCEFCache(stateDir, os.TempDir(), repairs)
}

func prepareWindowsCEFCache(stateDir, tempDir string, repairs *privatefs.RetryBudget) (string, func()) {
	stateDir = cefStateDir(stateDir)
	root := filepath.Join(stateDir, "cef-cache")
	if prepareWindowsCache(root, false, repairs) {
		return root, func() {}
	}
	log.Print("apexcode: linked CEF cache or profile, trying a private browser profile")
	fallback := filepath.Join(stateDir, "cef-cache-private")
	if prepareWindowsCache(fallback, true, repairs) {
		return fallback, func() {}
	}
	log.Print("apexcode: private browser profile unavailable, trying a temporary cache")
	temp := filepath.Join(tempDir, "apex-cef-"+rand.Text())
	if repairs.MkdirAll(temp) == nil {
		if root, err := os.OpenRoot(temp); err == nil {
			return temp, func() { removeTemporaryCache(root) }
		}
	}
	log.Print("apexcode: cannot secure temporary CEF cache, using incognito tabs")
	return "", func() {}
}

var (
	cefKernel      = syscall.NewLazyDLL("kernel32.dll")
	cefFinalPath   = cefKernel.NewProc("GetFinalPathNameByHandleW")
	cefSetFileInfo = cefKernel.NewProc("SetFileInformationByHandle")
)

// Resolve only the state directory. EvalSymlinks can leave Windows junctions
// in the path, which privatefs correctly rejects when walking ancestors.
func cefStateDir(path string) string {
	if os.MkdirAll(path, 0700) != nil {
		return path
	}
	f, err := os.Open(path)
	if err != nil {
		return path
	}
	defer f.Close()
	buf := make([]uint16, 32768)
	n, _, _ := cefFinalPath.Call(f.Fd(), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
	if n > 0 && n < uintptr(len(buf)) {
		resolved := strings.TrimPrefix(syscall.UTF16ToString(buf[:n]), `\\?\`)
		if len(filepath.VolumeName(resolved)) == 2 {
			return resolved
		}
	}
	return path
}

// The primary cache can be in use or have an unexpected owner. Keep it
// available on permission errors, but require a fully private fallback.
func prepareWindowsCache(path string, fallback bool, repairs *privatefs.RetryBudget) bool {
	err := repairs.MkdirAll(path)
	if err != nil && cefReparsePoint(path) {
		return false
	}
	walkErr := repairs.ProtectTree(path, nil)
	if err != nil || walkErr != nil {
		log.Print("apexcode: could not fully protect the CEF cache")
		if fallback {
			return false
		}
	}
	return !cefReparsePoint(path) && !cefReparsePoint(filepath.Join(path, "workspace-profile"))
}

// Check the reparse attribute even when FileMode lacks ModeSymlink.
func cefReparsePoint(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func cefProfilePath(root, path string) string {
	// Recheck before use. CEF may already have the profile files open.
	if privatefs.MkdirAll(root) != nil || privatefs.MkdirAll(path) != nil {
		log.Print("apexcode: could not fully protect the CEF workspace profile")
		if cefReparsePoint(root) || cefReparsePoint(path) {
			return ""
		}
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return ""
		}
	}
	return path
}

// Keep the temporary directory pinned for the run. Leave a busy or
// redirected tree alone. Confine recursive removal to the pinned root.
func removeTemporaryCache(root *os.Root) {
	path := root.Name()
	info, err := root.Stat(".")
	if err != nil || !clearCEFCache(root) {
		root.Close()
		log.Print("apexcode: could not safely clean the temporary CEF cache")
		return
	}
	root.Close()
	if !removeCEFDir(path, info) {
		log.Print("apexcode: could not remove the temporary CEF cache directory")
	}
}

func clearCEFCache(root *os.Root) bool {
	if privatefs.ProtectTree(root.Name(), nil) != nil {
		return false
	}
	dir, err := root.Open(".")
	if err != nil {
		return false
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return false
	}
	for _, name := range names {
		if root.RemoveAll(name) != nil {
			return false
		}
	}
	return true
}

// The pinned root has to close before requesting DELETE. Confirm identity
// on the handle used for removal so a replacement is never deleted.
func removeCEFDir(path string, original os.FileInfo) bool {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	const deleteAccess = 0x10000
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|deleteAccess, syscall.FILE_SHARE_READ, nil,
		syscall.OPEN_EXISTING, syscall.FILE_FLAG_OPEN_REPARSE_POINT|syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.IsDir() || !os.SameFile(original, info) {
		return false
	}
	const fileDispositionInfo = 4
	remove := uint32(1)
	ok, _, _ := cefSetFileInfo.Call(f.Fd(), fileDispositionInfo, uintptr(unsafe.Pointer(&remove)), unsafe.Sizeof(remove))
	return ok != 0
}
