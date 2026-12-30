package privatefs

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// ProtectFile is like Protect but rejects directories on the same open handle.
func (b *RetryBudget) ProtectFile(path string) error {
	p, err := b.newPermissions()
	if err != nil {
		return err
	}
	return b.withParent(path, false, p.protectFileAt)
}

func (p *permissions) protectFileAt(parent syscall.Handle, name string) error {
	h, _, err := p.budget.openAt(parent, name, repairAccess, fileOpen, fileNonDirectory, nil)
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
func (b *RetryBudget) ProtectMatchingFiles(dir string, match func(name string) bool) error {
	p, err := b.newPermissions()
	if err != nil {
		return err
	}
	return b.withParent(dir, false, func(parent syscall.Handle, name string) error {
		h, _, err := p.budget.openAt(parent, name, 0, fileOpen, fileDirectory, nil)
		if err != nil {
			return err
		}
		root := os.NewFile(uintptr(h), name)
		defer root.Close()
		names, err := root.Readdirnames(-1)
		result := safeError(err)
		for _, child := range names {
			if err := b.err(); err != nil {
				return err
			}
			if match(child) {
				if err := p.protectFileAt(h, child); err != nil && err != os.ErrNotExist {
					result = errProtect
				}
			}
		}
		if err := b.err(); err != nil {
			return err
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
func (b *RetryBudget) WriteFileAtomic(path string, data []byte) error {
	p, err := b.newPermissions()
	if err != nil {
		return err
	}
	return b.withParent(path, true, func(parent syscall.Handle, name string) error {
		return p.writeAtomicAt(parent, filepath.Dir(path), name, data, nil)
	})
}

// WritePrivateFileAtomic also protects the existing dedicated parent of path.
// Never use it for shared application roots.
func (b *RetryBudget) WritePrivateFileAtomic(path string, data []byte) error {
	return b.writePrivateFileAtomic(path, data, nil)
}

// WritePrivateFileAtomicIfUnchanged checks the destination before each Windows
// rename. A nil expectation requires absence, an empty slice an empty file.
// Existing files must be unpinned for rename, so this is not a filesystem CAS.
func (b *RetryBudget) WritePrivateFileAtomicIfUnchanged(path string, data, expected []byte) error {
	return b.writePrivateFileAtomic(path, data, &expected)
}

func (b *RetryBudget) writePrivateFileAtomic(path string, data []byte, expected *[]byte) error {
	dir, name := filepath.Split(path)
	if !validName(name) {
		return errProtect
	}
	p, err := b.newPermissions()
	if err != nil {
		return err
	}
	return p.withTempDir(dir, true, func(root syscall.Handle) error {
		return p.writeAtomicAt(root, dir, name, data, expected)
	})
}

func (p *permissions) writeAtomicAt(parent syscall.Handle, dir, name string, data []byte, expected *[]byte) error {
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
	if err := p.replaceFile(h, parent, name, expected); err != nil {
		discardTemp(h)
		return err
	}
	return nil
}

// Compare through the same handle that excludes writes and passed the link
// and owner checks. Bound the work even if the destination grew unexpectedly.
func matchesDestination(dst syscall.Handle, expected []byte) error {
	if expected == nil {
		return ErrFileChanged
	}
	var buf [32 << 10]byte
	for {
		var n uint32
		if err := syscall.ReadFile(dst, buf[:], &n, nil); err != nil {
			return errProtect
		}
		if n == 0 {
			break
		}
		if int(n) > len(expected) || !bytes.Equal(buf[:n], expected[:n]) {
			return ErrFileChanged
		}
		expected = expected[n:]
	}
	if len(expected) != 0 {
		return ErrFileChanged
	}
	return nil
}

func (p *permissions) checkDestination(parent syscall.Handle, name string, expected *[]byte) error {
	dst, _, err := p.budget.openAt(parent, name, readControl, fileOpen, fileNonDirectory, nil)
	if err == os.ErrNotExist {
		if expected != nil && *expected != nil {
			return ErrFileChanged
		}
		return nil
	}
	if err != nil {
		if cancel := p.budget.err(); cancel != nil {
			return cancel
		}
		return errProtect
	}
	defer syscall.CloseHandle(dst)
	sd, err := queryDescriptor(dst)
	if err != nil || !sd.trustedOwner(p.user) {
		return errProtect
	}
	if expected != nil {
		return matchesDestination(dst, *expected)
	}
	return nil
}

// A bare leaf and NULL RootDirectory rename within the open file's directory.
// Supplying the parent again would require a conflicting write share on it.
// A rename replaces the entry itself, never writing through a destination link.
func (p *permissions) replaceFile(h, parent syscall.Handle, name string, expected *[]byte) error {
	const fileRenameInformation = 10
	info := struct {
		replace bool
		root    syscall.Handle
		length  uint32
		leaf    [syscall.MAX_PATH]uint16
	}{replace: expected == nil || *expected != nil}
	leaf, err := syscall.UTF16FromString(name)
	if err != nil || len(leaf) > len(info.leaf) {
		return errProtect
	}
	copy(info.leaf[:], leaf)
	info.length = uint32(len(leaf)-1) * 2
	var retry backoff
	for {
		// Reject existing links, directories and unexpected owners. Readers
		// may briefly deny sharing, including between validation and rename.
		if err := p.checkDestination(parent, name, expected); err != nil {
			return err
		}
		if err := p.budget.err(); err != nil {
			return err
		}
		var iosb [2]uintptr
		status, _, _ := ntSetInformationFile.Call(uintptr(h), uintptr(unsafe.Pointer(&iosb)),
			uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), fileRenameInformation)
		switch uint32(status) {
		case 0:
			return nil
		case 0xc0000035: // STATUS_OBJECT_NAME_COLLISION after checking absence
			if !info.replace {
				return ErrFileChanged
			}
			return errProtect
		case statusSharingViolation:
		case 0xc0000022, 0xc0000121: // STATUS_ACCESS_DENIED, STATUS_CANNOT_DELETE
			// A readable destination may still deny delete sharing. Confirm a
			// real sharing violation before treating either status as transient.
			probe, _, err := openAtOnce(parent, name, readControl|deleteAccess, fileOpen, fileNonDirectory, nil)
			if err == nil {
				syscall.CloseHandle(probe)
			}
			if err != errSharing {
				return errProtect
			}
		default:
			return errProtect
		}
		if err := retry.wait(p.budget); err != nil {
			return err
		}
	}
}
