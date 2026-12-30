package privatefs

import (
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// ProtectFile is like Protect but rejects directories on the same open handle.
func ProtectFile(path string) error {
	p, err := newPermissions()
	if err != nil {
		return err
	}
	return withParent(path, false, p.protectFileAt)
}

func (p *permissions) protectFileAt(parent syscall.Handle, name string) error {
	h, _, err := openAt(parent, name, repairAccess, fileOpen, fileNonDirectory, nil)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	d, err := p.descriptor(false, false)
	if err != nil {
		return err
	}
	return d.apply(h, p.user)
}

// ProtectMatchingFiles repairs selected direct children without changing the
// directory. Keep processing siblings on failure and tolerate vanished entries.
func ProtectMatchingFiles(dir string, match func(name string) bool) error {
	p, err := newPermissions()
	if err != nil {
		return err
	}
	return withParent(dir, false, func(parent syscall.Handle, name string) error {
		h, _, err := openAt(parent, name, 0, fileOpen, fileDirectory, nil)
		if err != nil {
			return err
		}
		root := os.NewFile(uintptr(h), name)
		defer root.Close()
		names, err := root.Readdirnames(-1)
		result := safeError(err)
		for _, child := range names {
			if match(child) {
				if err := p.protectFileAt(h, child); err != nil && err != os.ErrNotExist {
					result = errProtect
				}
			}
		}
		return result
	})
}

const deleteAccess = 0x10000

var ntSetInformationFile = ntdll.NewProc("NtSetInformationFile")

// Cleanup by handle only. Never unlink a name that could have been reused.
func discardTemp(h syscall.Handle) {
	const fileDispositionInformation = 13
	remove := byte(1)
	var iosb [2]uintptr
	ntSetInformationFile.Call(uintptr(h), uintptr(unsafe.Pointer(&iosb)), uintptr(unsafe.Pointer(&remove)), 1, fileDispositionInformation)
}

// WriteFileAtomic syncs a private temporary file and replaces path. Ancestors
// remain pinned from creation through rename and retain their original ACLs.
func WriteFileAtomic(path string, data []byte) error {
	p, err := newPermissions()
	if err != nil {
		return err
	}
	return withParent(path, true, func(parent syscall.Handle, name string) error {
		return p.writeAtomicAt(parent, filepath.Dir(path), name, data)
	})
}

// WritePrivateFileAtomic also protects the existing dedicated parent of path.
// Never use it for shared application roots.
func WritePrivateFileAtomic(path string, data []byte) error {
	dir, name := filepath.Split(path)
	if !validName(name) {
		return errProtect
	}
	p, err := newPermissions()
	if err != nil {
		return err
	}
	return p.withTempDir(dir, true, func(root syscall.Handle) error {
		return p.writeAtomicAt(root, dir, name, data)
	})
}

func (p *permissions) writeAtomicAt(parent syscall.Handle, dir, name string, data []byte) error {
	if !validName(name) {
		return errProtect
	}
	tmp, err := p.createTempAt(parent, dir, "."+name+"-*.tmp", deleteAccess)
	if err != nil {
		return err
	}
	defer tmp.Close()
	h := syscall.Handle(tmp.Fd())
	if _, err := tmp.Write(data); err != nil || tmp.Sync() != nil {
		discardTemp(h)
		return errProtect
	}
	if err := p.replaceFile(h, parent, name); err != nil {
		discardTemp(h)
		return err
	}
	return nil
}

// A bare leaf and NULL RootDirectory rename within the open file's directory.
// Supplying the parent again would require a conflicting write share on it.
// A rename replaces the entry itself, never writing through a destination link.
func (p *permissions) replaceFile(h, parent syscall.Handle, name string) error {
	const fileRenameInformation = 10
	info := struct {
		replace bool
		root    syscall.Handle
		length  uint32
		leaf    [syscall.MAX_PATH]uint16
	}{replace: true}
	leaf, err := syscall.UTF16FromString(name)
	if err != nil || len(leaf) > len(info.leaf) {
		return errProtect
	}
	copy(info.leaf[:], leaf)
	info.length = uint32(len(leaf)-1) * 2
	for attempt := 0; attempt <= 20; attempt++ {
		if attempt > 0 {
			time.Sleep(15 * time.Millisecond)
		}
		// Reject existing links, directories and unexpected owners. Readers
		// may briefly deny sharing, including between validation and rename.
		dst, _, err := openAt(parent, name, readControl, fileOpen, fileNonDirectory, nil)
		if err == nil {
			sd, err := queryDescriptor(dst)
			syscall.CloseHandle(dst)
			if err != nil || !sd.trustedOwner(p.user) {
				return errProtect
			}
		} else if err != os.ErrNotExist {
			continue
		}
		var iosb [2]uintptr
		status, _, _ := ntSetInformationFile.Call(uintptr(h), uintptr(unsafe.Pointer(&iosb)),
			uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), fileRenameInformation)
		if uint32(status) == 0 {
			return nil
		}
	}
	return errProtect
}
