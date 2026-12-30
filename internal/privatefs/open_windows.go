package privatefs

import (
	"errors"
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
	return (*RetryBudget)(nil).openAt(parent, name, access, disposition, options, d)
}

const statusSharingViolation = 0xc0000043

// Internal only. Never expose NTSTATUS or the path to callers.
var errSharing = errors.New("privatefs: sharing violation")

type backoff struct {
	delay, spent time.Duration
}

// No shared mutex: the budget belongs to the operation. Charge actual
// timer time (including scheduling delays), never successful filesystem work.
func (r *backoff) wait(b *RetryBudget) error {
	if b == nil || b.remaining <= 0 || r.spent >= b.perEntry {
		return errProtect
	}
	if r.delay == 0 {
		r.delay = 5 * time.Millisecond
	} else {
		r.delay = min(2*r.delay, 100*time.Millisecond)
	}
	delay := min(r.delay, b.remaining, b.perEntry-r.spent)
	var done <-chan struct{}
	if b.ctx != nil {
		done = b.ctx.Done()
	}
	start := time.Now()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	elapsed := time.Since(start)
	b.remaining -= elapsed
	r.spent += elapsed
	return b.err()
}

func (b *RetryBudget) openAt(parent syscall.Handle, name string, access, disposition, options uint32, d descriptor) (syscall.Handle, bool, error) {
	var retry backoff
	for {
		if err := b.err(); err != nil {
			return 0, false, err
		}
		h, dir, err := openAtOnce(parent, name, access, disposition, options, d)
		if err != errSharing {
			return h, dir, err
		}
		if err := retry.wait(b); err != nil {
			return 0, false, err
		}
	}
}

func openAtOnce(parent syscall.Handle, name string, access, disposition, options uint32, d descriptor) (syscall.Handle, bool, error) {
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
	status, _, _ := ntCreateFile.Call(
		uintptr(unsafe.Pointer(&h)), uintptr(access), uintptr(unsafe.Pointer(&oa)),
		uintptr(unsafe.Pointer(&iosb)), 0, 0, syscall.FILE_SHARE_READ,
		uintptr(disposition), uintptr(options), 0, 0)
	switch uint32(status) {
	case statusSharingViolation:
		return 0, false, errSharing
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
	return shortBudget().withParent(path, mkdir, fn)
}

func (b *RetryBudget) withParent(path string, mkdir bool, fn func(syscall.Handle, string) error) error {
	if b == nil {
		b = shortBudget()
	}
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
	h, _, err := b.openAt(0, "\\??\\"+abs[:3], 0, fileOpen, fileDirectory, nil)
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
		h, _, err = b.openAt(h, part, 0, disposition, fileDirectory, nil)
		if err != nil {
			return err
		}
		defer syscall.CloseHandle(h)
	}
	return fn(h, parts[len(parts)-1])
}
