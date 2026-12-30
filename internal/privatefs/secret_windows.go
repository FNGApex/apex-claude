package privatefs

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

type secretDir = os.File

func withSecretDir(dir string, fn func(*os.File) error) error {
	p, err := newPermissions()
	if err != nil {
		return err
	}
	d, err := p.descriptor(true, false)
	if err != nil {
		return err
	}
	return withParent(dir, false, func(parent syscall.Handle, name string) error {
		h, _, err := openAt(parent, name, repairAccess, fileOpenIf, fileDirectory, d)
		if err != nil {
			return err
		}
		root := os.NewFile(uintptr(h), dir)
		defer root.Close()
		if err := d.apply(h, p.user); err != nil {
			return err
		}
		return fn(root)
	})
}

func createSecretAt(root *os.File) (*os.File, *os.Root, error) {
	p, err := newPermissions()
	if err != nil {
		return nil, nil, err
	}
	// Keep write access and share read only. Readers can open the file but
	// another openAt (including a sweep) cannot acquire it until we close.
	f, err := p.createTempAt(syscall.Handle(root.Fd()), root.Name(), "secret-v2-*.tmp", 0)
	return f, nil, err
}

// Remove releases the delivery lock, then verifies the original identity
// on the pinned handle used for disposition. Never reopen for writing.
func (s *SecretFile) Remove() error {
	// Clear the content through the original locked handle before releasing
	// it. Even a reader which denies delete sharing cannot delay this step.
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(syscall.Handle(s.file.Fd()), &info) == nil &&
		info.NumberOfLinks == 1 && info.FileAttributes&(syscall.FILE_ATTRIBUTE_REPARSE_POINT|syscall.FILE_ATTRIBUTE_DIRECTORY) == 0 {
		_ = s.file.Truncate(0)
	}
	_ = s.file.Close()
	err := withParent(s.Path(), false, func(parent syscall.Handle, name string) error {
		h, _, err := openAt(parent, name, readControl|deleteAccess, fileOpen, fileNonDirectory, nil)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(h), name)
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return errProtect
		}
		if !os.SameFile(s.info, info) {
			return ErrSecretReplaced
		}
		return deleteSecret(h)
	})
	if os.IsNotExist(err) {
		return nil
	}
	if err == ErrSecretReplaced {
		return err
	}
	return safeError(err)
}

func sweepSecretAt(root *os.File, name string, expired func(os.FileInfo) bool) error {
	p, err := newPermissions()
	if err != nil {
		return err
	}
	h, _, err := openAt(syscall.Handle(root.Fd()), name, repairAccess|deleteAccess, fileOpen, fileNonDirectory, nil)
	if err != nil {
		// A legacy reader can deny deletion yet permit immediate DACL repair.
		if legacySecret.MatchString(name) {
			_ = p.protectFileAt(syscall.Handle(root.Fd()), name)
		}
		return err
	}
	f := os.NewFile(uintptr(h), filepath.Join(root.Name(), name))
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errProtect
	}
	d, err := p.descriptor(false, false)
	if err != nil || d.apply(h, p.user) != nil {
		return errProtect
	}
	if !expired(info) {
		return nil
	}
	return deleteSecret(h)
}

func deleteSecret(h syscall.Handle) error {
	const fileDispositionInformation = 13
	remove := byte(1)
	var iosb [2]uintptr
	status, _, _ := ntSetInformationFile.Call(uintptr(h), uintptr(unsafe.Pointer(&iosb)), uintptr(unsafe.Pointer(&remove)), 1, fileDispositionInformation)
	if status != 0 {
		return errProtect
	}
	return nil
}
