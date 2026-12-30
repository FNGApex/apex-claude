package privatefs

import (
	"os"
	"syscall"
	"unsafe"
)

// WithSkillEntry opens a local skill entry without following reparses at any
// component. Pin the entire path through the read. Check the link count again
// before accepting the result: another directory can acquire a hard link
// even when this handle denies write and delete sharing.
func WithSkillEntry(path string, fn func(*os.File) error) error {
	return withParent(path, false, func(parent syscall.Handle, name string) error {
		h, dir, err := openAt(parent, name, 0, fileOpen, 0, nil)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(h), path)
		defer f.Close()
		if err := fn(f); err != nil {
			return err
		}
		if !dir {
			var info syscall.ByHandleFileInformation
			if syscall.GetFileInformationByHandle(h, &info) != nil || info.NumberOfLinks != 1 || info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				return errProtect
			}
		}
		return nil
	})
}

// WithSkillRoot pins the destination and its ancestors during publication.
// New directories inherit from the account. Don't change existing permissions.
func WithSkillRoot(path string, fn func() error) error {
	return withParent(path, true, func(parent syscall.Handle, name string) error {
		h, _, err := openAt(parent, name, 0, fileOpenIf, fileDirectory, nil)
		if err != nil {
			return err
		}
		defer syscall.CloseHandle(h)
		return fn()
	})
}

// RenameSkill moves a marked directory to an unused sibling name. Check the
// marker relative to the very handle being renamed. A concurrent replacement
// or a linked marker must never authorize moving a user-owned directory.
func RenameSkill(path, leaf, marker string) error {
	if !validName(leaf) {
		return errProtect
	}
	return withParent(path, false, func(parent syscall.Handle, name string) error {
		h, _, err := openAt(parent, name, deleteAccess, fileOpen, fileDirectory, nil)
		if err != nil {
			return err
		}
		defer syscall.CloseHandle(h)
		m, _, err := openAt(h, marker, 0, fileOpen, fileNonDirectory, nil)
		if err != nil {
			return errProtect
		}
		syscall.CloseHandle(m)

		// FILE_RENAME_INFORMATION with no replace flag and a sibling leaf.
		const fileRenameInformation = 10
		info := struct {
			replace bool
			root    syscall.Handle
			length  uint32
			name    [syscall.MAX_PATH]uint16
		}{}
		buf, err := syscall.UTF16FromString(leaf)
		if err != nil || len(buf) > len(info.name) {
			return errProtect
		}
		copy(info.name[:], buf)
		info.length = uint32(len(buf)-1) * 2
		var iosb [2]uintptr
		status, _, _ := ntSetInformationFile.Call(uintptr(h), uintptr(unsafe.Pointer(&iosb)), uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), fileRenameInformation)
		if status != 0 {
			return errProtect
		}
		return nil
	})
}
