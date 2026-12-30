package envexec

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"apex/internal/privatefs"
)

func ensurePrivateDir(path string) bool {
	return privatefs.MkdirAll(path) == nil
}

func processGone(pid int) bool {
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err == nil {
		syscall.CloseHandle(h)
	}
	// Access denied and all other ambiguous results must preserve the files.
	return err == syscall.Errno(87) // ERROR_INVALID_PARAMETER for an absent PID
}

const deleteAccess = 0x10000

// Keep each ancestor pinned without write or delete sharing while opening
// the next component. Open reparse points themselves and reject them.
func withEnvDir(path string, remove bool, visit func(*os.File)) {
	abs, err := filepath.Abs(path)
	if err != nil || len(filepath.VolumeName(abs)) != 2 || len(abs) <= 3 {
		return
	}
	current := abs[:3]
	var dir *os.File
	for _, part := range strings.Split(abs[3:], "\\") {
		if !validEnvName(part) {
			return
		}
		current = filepath.Join(current, part)
		access := uint32(syscall.GENERIC_READ)
		if remove && current == abs {
			access |= deleteAccess
		}
		dir = openEnvEntry(current, access, true)
		if dir == nil {
			return
		}
		defer dir.Close()
	}
	visit(dir)
}

func validEnvName(name string) bool {
	return filepath.IsLocal(name) && name != "." && !strings.ContainsAny(name, "\\/:") &&
		!strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

func openEnvEntry(path string, access uint32, directory bool) *os.File {
	p, err := syscall.UTF16PtrFromString("\\\\?\\" + path)
	if err != nil {
		return nil
	}
	h, err := syscall.CreateFile(p, access, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_OPEN_REPARSE_POINT|syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil
	}
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(h, &info) != nil ||
		info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0) != directory ||
		(!directory && info.NumberOfLinks != 1) {
		syscall.CloseHandle(h)
		return nil
	}
	return os.NewFile(uintptr(h), path)
}

func wipeEnvFile(dir *os.File, name string) {
	if !validEnvName(name) {
		return
	}
	f := openEnvEntry(filepath.Join(dir.Name(), name), syscall.GENERIC_READ|syscall.GENERIC_WRITE|deleteAccess, false)
	if f != nil {
		defer f.Close()
		if zeroEnvFile(f) {
			removeEnvEntry(f)
		}
	}
}

var setEnvFileInfo = syscall.NewLazyDLL("kernel32.dll").NewProc("SetFileInformationByHandle")

func removeEnvEntry(f *os.File) {
	const fileDispositionInfo = 4
	deleteFile := uint32(1)
	setEnvFileInfo.Call(f.Fd(), fileDispositionInfo, uintptr(unsafe.Pointer(&deleteFile)), unsafe.Sizeof(deleteFile))
}
