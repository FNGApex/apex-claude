package privatefs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	ntdll        = syscall.NewLazyDLL("ntdll.dll")
	ntCreateFile = ntdll.NewProc("NtCreateFile")
)

type unicodeString struct {
	length, maximumLength uint16
	buffer                *uint16
}

type objectAttributes struct {
	length     uint32
	root       syscall.Handle
	name       *unicodeString
	attributes uint32
	security   *byte
	qos        uintptr
}

const (
	fileOpen   = 1
	fileCreate = 2
	fileOpenIf = 3

	fileDirectory             = 1
	fileSynchronousIONonalert = 0x20
	fileNonDirectory          = 0x40
	fileOpenReparsePoint      = 0x200000
	objCaseInsensitive        = 0x40
	objDontReparse            = 0x1000

	fileReadAttributes = 0x80
	readControl        = 0x20000
	writeDAC           = 0x40000
	fileReadData       = 1 // FILE_LIST_DIRECTORY for directories
	repairAccess       = readControl | writeDAC
)

// openAt opens a single component relative to a pinned directory, or the
// drive root itself. Deny write and delete sharing to block concurrent
// in-place changes and renames during validation and repair. Another
// directory can still acquire a hard link while this handle is open.
func openAt(parent syscall.Handle, name string, access, disposition, options uint32, d descriptor) (syscall.Handle, bool, error) {
	return openAtWithRetry(parent, name, access, disposition, options, d, nil)
}

func openAtWithRetry(parent syscall.Handle, name string, access, disposition, options uint32, d descriptor, retrySharing func() bool) (syscall.Handle, bool, error) {
	if parent != 0 && !validName(name) {
		return 0, false, errProtect
	}
	buf, err := syscall.UTF16FromString(name)
	if err != nil || len(buf) > 32767 {
		return 0, false, errProtect
	}
	u := unicodeString{uint16((len(buf) - 1) * 2), uint16(len(buf) * 2), &buf[0]}
	oa := objectAttributes{root: parent, name: &u, attributes: objCaseInsensitive | objDontReparse}
	oa.length = uint32(unsafe.Sizeof(oa))
	if d != nil {
		oa.security = &d[0]
	}
	var h syscall.Handle
	var iosb [2]uintptr
	// Metadata-only opens do not participate in Windows share checks.
	// Request read data (list for directories) to actually exclude renames.
	access |= fileReadData | fileReadAttributes | syscall.SYNCHRONIZE
	options |= fileOpenReparsePoint | fileSynchronousIONonalert
	const statusSharingViolation = 0xc0000043
	var status uintptr
	for {
		status, _, _ = ntCreateFile.Call(
			uintptr(unsafe.Pointer(&h)), uintptr(access), uintptr(unsafe.Pointer(&oa)),
			uintptr(unsafe.Pointer(&iosb)), 0, 0, syscall.FILE_SHARE_READ,
			uintptr(disposition), uintptr(options), 0, 0)
		if uint32(status) != statusSharingViolation || retrySharing == nil || !retrySharing() {
			break
		}
	}
	switch uint32(status) {
	case 0:
	case 0xc0000034, 0xc000003a: // STATUS_OBJECT_NAME_NOT_FOUND, STATUS_OBJECT_PATH_NOT_FOUND
		return 0, false, os.ErrNotExist
	case 0xc0000035: // STATUS_OBJECT_NAME_COLLISION
		return 0, false, os.ErrExist
	case 0xc0000022: // STATUS_ACCESS_DENIED
		return 0, false, os.ErrPermission
	default:
		return 0, false, errProtect
	}
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(h, &info) != nil ||
		info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY == 0 && info.NumberOfLinks != 1) {
		syscall.CloseHandle(h)
		return 0, false, errProtect
	}
	return h, info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0, nil
}

func validName(name string) bool {
	return filepath.IsLocal(name) && !strings.ContainsAny(name, "/\\:*?\"<>|\x00") &&
		!strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

// withParent retains all ancestor handles until fn finishes. Accept ordinary
// drive paths only. Reject ambiguous components before Abs can normalize them.
func withParent(path string, mkdir bool, fn func(syscall.Handle, string) error) error {
	path = filepath.FromSlash(path)
	if path == "" || strings.HasPrefix(path, "\\\\") {
		return errProtect
	}
	vol := filepath.VolumeName(path)
	if vol != "" && !filepath.IsAbs(path) {
		return errProtect
	}
	for _, part := range strings.Split(path[len(vol):], "\\") {
		if part != "" && part != "." && !validName(part) {
			return errProtect
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil || len(filepath.VolumeName(abs)) != 2 || len(abs) <= 3 {
		return errProtect
	}
	// A brief sharing conflict on a common ancestor can interrupt an
	// otherwise unrelated repair. Share a small budget across the walk,
	// keeping earlier pins and never retrying individual tree entries.
	retries := 4
	retrySharing := func() bool {
		if retries == 0 {
			return false
		}
		retries--
		time.Sleep(5 * time.Millisecond)
		return true
	}
	h, _, err := openAtWithRetry(0, "\\??\\"+abs[:3], 0, fileOpen, fileDirectory, nil, retrySharing)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	parts := strings.Split(abs[3:], "\\")
	disposition := uint32(fileOpen)
	if mkdir {
		disposition = fileOpenIf
	}
	for _, part := range parts[:len(parts)-1] {
		h, _, err = openAtWithRetry(h, part, 0, disposition, fileDirectory, nil, retrySharing)
		if err != nil {
			return err
		}
		defer syscall.CloseHandle(h)
	}
	return fn(h, parts[len(parts)-1])
}
