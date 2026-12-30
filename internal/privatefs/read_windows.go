package privatefs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// Resolve each component relative to the already validated directory handle.
// A rename cannot redirect the next lookup. Keep using the validated leaf
// handle for the actual read, even if the name is subsequently replaced.
func openRead(path string) (*os.File, error) {
	path = filepath.FromSlash(path)
	vol := filepath.VolumeName(path)
	if path == "" || (vol != "" && !filepath.IsAbs(path)) {
		return nil, errProtect
	}
	for _, part := range strings.Split(path[len(vol):], "\\") {
		if part != "" && part != "." && !validName(part) {
			return nil, errProtect
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil || len(filepath.VolumeName(abs)) != 2 || len(abs) <= 3 {
		return nil, errProtect
	}
	parent, err := openReadAt(0, "\\??\\"+abs[:3], true)
	if err != nil {
		// An unavailable drive is not a missing state file.
		return nil, errProtect
	}
	parts := strings.Split(abs[3:], "\\")
	for i, part := range parts {
		child, err := openReadAt(parent, part, i < len(parts)-1)
		syscall.CloseHandle(parent)
		if err != nil {
			return nil, err
		}
		parent = child
	}
	return os.NewFile(uintptr(parent), "state"), nil
}

// Unlike openAt for repairs, reads need neither exclusive access nor any
// authority to inspect/change the owner or ACL. Allow hard links and writers
// that share read access. Never retry a failed lookup with a following open.
func openReadAt(parent syscall.Handle, name string, directory bool) (syscall.Handle, error) {
	if parent != 0 && !validName(name) {
		return 0, errProtect
	}
	buf, err := syscall.UTF16FromString(name)
	if err != nil || len(buf) > 32767 {
		return 0, errProtect
	}
	u := unicodeString{uint16((len(buf) - 1) * 2), uint16(len(buf) * 2), &buf[0]}
	oa := objectAttributes{root: parent, name: &u, attributes: objCaseInsensitive | objDontReparse}
	oa.length = uint32(unsafe.Sizeof(oa))
	access := uintptr(fileReadAttributes | syscall.SYNCHRONIZE)
	if !directory {
		access |= fileReadData
	}
	const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	var h syscall.Handle
	var iosb [2]uintptr
	status, _, _ := ntCreateFile.Call(
		uintptr(unsafe.Pointer(&h)), access, uintptr(unsafe.Pointer(&oa)),
		uintptr(unsafe.Pointer(&iosb)), 0, 0, share, fileOpen,
		fileOpenReparsePoint|fileSynchronousIONonalert, 0, 0)
	switch uint32(status) {
	case 0:
	case 0xc0000034: // STATUS_OBJECT_NAME_NOT_FOUND on a single component
		return 0, os.ErrNotExist
	case 0xc0000022:
		return 0, os.ErrPermission
	default:
		return 0, errProtect
	}
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(h, &info) != nil ||
		info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0) != directory {
		syscall.CloseHandle(h)
		return 0, errProtect
	}
	return h, nil
}
