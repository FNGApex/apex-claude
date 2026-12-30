package privatefs

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unsafe"
)

type secretDir = os.File

func withSecretDir(dir string, fn func(*os.File) error) error {
	return shortBudget().withSecretDir(dir, fn)
}

func (b *RetryBudget) withSecretDir(dir string, fn func(*os.File) error) error {
	p, err := b.newPermissions()
	if err != nil {
		return err
	}
	d, err := p.descriptor(true, false)
	if err != nil {
		return err
	}
	return b.withParent(dir, false, func(parent syscall.Handle, name string) error {
		h, _, err := b.openAt(parent, name, repairAccess, fileOpenIf, fileDirectory, d)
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

// Older sweepers assume a v2 file without an open writer has been abandoned.
// Use a new namespace before releasing that writer for ordinary readers.
var (
	pendingSecret = regexp.MustCompile(`^secret-v3-[A-Z2-7]{26}\.new$`)
	currentSecret = regexp.MustCompile(`^secret-v3-[A-Z2-7]{26}\.tmp$`)
	secretLock    = regexp.MustCompile(`^(secret-v3-[A-Z2-7]{26}\.tmp)\.[a-f0-9]{32}\.lock$`)
)

// Bind even a post-crash sweep to the original file. The tag covers only
// random and filesystem metadata, never the contents or the directory.
func companionName(h syscall.Handle, name string) (string, error) {
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(h, &info) != nil || info.NumberOfLinks != 1 ||
		info.FileAttributes&(syscall.FILE_ATTRIBUTE_REPARSE_POINT|syscall.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return "", errProtect
	}
	tag := sha256.Sum256(fmt.Appendf(nil, "%s:%x:%x:%x:%x", name, info.VolumeSerialNumber,
		info.FileIndexHigh, info.FileIndexLow, info.CreationTime.Nanoseconds()))
	return fmt.Sprintf("%s.%x.lock", name, tag[:16]), nil
}

func (b *RetryBudget) createSecretAt(root *os.File) (*SecretFile, *os.File, error) {
	p, err := b.newPermissions()
	if err != nil {
		return nil, nil, err
	}
	d, err := p.descriptor(false, false)
	if err != nil {
		return nil, nil, err
	}
	// Keep the empty staging file pinned against sweep until the lock
	// exists and the final name has been published without replacement.
	parent := syscall.Handle(root.Fd())
	f, err := p.createTempAt(parent, root.Name(), "secret-v3-*.new", deleteAccess)
	if err != nil {
		return nil, nil, err
	}
	h := syscall.Handle(f.Fd())
	committed := false
	defer func() {
		if !committed {
			discardTemp(h)
			f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, errProtect
	}
	name := strings.TrimSuffix(filepath.Base(f.Name()), ".new") + ".tmp"
	lockName, err := companionName(h, name)
	if err != nil {
		return nil, nil, err
	}
	lock, _, err := b.openAt(parent, lockName, readControl|deleteAccess, fileCreate, fileNonDirectory, d)
	if err != nil {
		return nil, nil, err
	}
	if d.verify(lock, p.user) != nil || b.publishSecret(h, name) != nil {
		discardTemp(lock)
		syscall.CloseHandle(lock)
		return nil, nil, errProtect
	}
	committed = true
	return &SecretFile{
		lock: os.NewFile(uintptr(lock), filepath.Join(root.Name(), lockName)),
		path: filepath.Join(root.Name(), name),
		info: info,
	}, f, nil
}

// FileRenameInformation with a bare leaf stays in the pinned directory.
// Unlike atomic configuration writes, a collision must never replace a file.
func (b *RetryBudget) publishSecret(h syscall.Handle, name string) error {
	const fileRenameInformation = 10
	info := struct {
		replace bool
		root    syscall.Handle
		length  uint32
		leaf    [syscall.MAX_PATH]uint16
	}{}
	leaf, err := syscall.UTF16FromString(name)
	if err != nil || !currentSecret.MatchString(name) || len(leaf) > len(info.leaf) {
		return errProtect
	}
	copy(info.leaf[:], leaf)
	info.length = uint32(len(leaf)-1) * 2
	var retry backoff
	for {
		if err := b.err(); err != nil {
			return err
		}
		var iosb [2]uintptr
		status, _, _ := ntSetInformationFile.Call(uintptr(h), uintptr(unsafe.Pointer(&iosb)),
			uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), fileRenameInformation)
		switch uint32(status) {
		case 0:
			return nil
		case statusSharingViolation:
			if err := retry.wait(b); err != nil {
				return err
			}
		default:
			return errProtect
		}
	}
}

// Keep the companion locked across retries. Once the original data is gone
// (or replaced), only dispose of our own lock, always through its handle.
func (s *SecretFile) Remove() error {
	err := withParent(s.Path(), false, func(parent syscall.Handle, name string) error {
		return removeDelivery(parent, name, filepath.Base(s.lock.Name()), s.info)
	})
	if err != nil && !os.IsNotExist(err) && err != ErrSecretReplaced {
		return safeError(err)
	}
	if deleteSecret(syscall.Handle(s.lock.Fd())) != nil {
		return errProtect
	}
	s.lock.Close()
	if err == ErrSecretReplaced {
		return err
	}
	return nil
}

// The caller holds the companion for the entire check and disposition.
// If a reader shares writes but denies delete, still clear the bytes after
// checking the very same handle. More restrictive readers require a retry.
func removeDelivery(parent syscall.Handle, name, lock string, expected os.FileInfo) error {
	h, _, err := openAt(parent, name, readControl|deleteAccess, fileOpen, fileNonDirectory, nil)
	truncate := err != nil && !os.IsNotExist(err)
	if truncate {
		h, _, err = openAt(parent, name, readControl|syscall.GENERIC_WRITE, fileOpen, fileNonDirectory, nil)
	}
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), name)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errProtect
	}
	actual, err := companionName(h, name)
	if err != nil {
		return err
	}
	if actual != lock || (expected != nil && !os.SameFile(expected, info)) {
		return ErrSecretReplaced
	}
	if truncate {
		_ = f.Truncate(0)
		return errProtect
	}
	return deleteSecret(h)
}

// Only companions authorize touching a published file. A stale listing
// containing just the data name cannot endanger an active delivery or a
// replacement. A crash before publication leaves at most two empty entries.
func sweepCompanions(root *os.File, names []string) error {
	p, err := newPermissions()
	if err != nil {
		return err
	}
	var result error
	for _, name := range names {
		var dataName string
		if m := secretLock.FindStringSubmatch(name); m != nil {
			dataName = m[1]
		} else if !pendingSecret.MatchString(name) {
			continue
		}
		if err := p.sweepCompanion(syscall.Handle(root.Fd()), name, dataName); err != nil && !os.IsNotExist(err) {
			result = errProtect
		}
	}
	return result
}

// A live owner denies delete sharing on its companion from creation until
// cleanup completes. Claim it before opening the data, even for inspection.
func (p *permissions) sweepCompanion(parent syscall.Handle, name, dataName string) error {
	h, _, err := openAt(parent, name, readControl|deleteAccess, fileOpen, fileNonDirectory, nil)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), name)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		return errProtect
	}
	d, err := p.descriptor(false, false)
	if err != nil || d.verify(h, p.user) != nil {
		return errProtect
	}
	if dataName != "" {
		err := removeDelivery(parent, dataName, name, nil)
		if err != nil && !os.IsNotExist(err) && err != ErrSecretReplaced {
			return err
		}
	}
	return deleteSecret(h)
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
