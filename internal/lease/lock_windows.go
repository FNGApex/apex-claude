//go:build windows

package lease

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

const (
	lockfileExclusiveLock   = 0x00000002
	lockfileFailImmediately = 0x00000001
	errorLockViolation      = syscall.Errno(33)
	errorSharingViolation   = syscall.Errno(32)
	errorAccessDenied       = syscall.Errno(5)
)

var (
	modKernel32Lock = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx  = modKernel32Lock.NewProc("LockFileEx")
	procUnlockFileEx = modKernel32Lock.NewProc("UnlockFileEx")
)

type fileLock struct {
	f *os.File
}

func acquireFileLock(path string, timeout time.Duration) (*fileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		var ov syscall.Overlapped
		r1, _, e1 := procLockFileEx.Call(
			f.Fd(),
			uintptr(lockfileExclusiveLock|lockfileFailImmediately),
			0,
			1,
			0,
			uintptr(unsafe.Pointer(&ov)),
		)
		if r1 != 0 {
			return &fileLock{f: f}, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("timed out acquiring lock %s: %v", path, e1)
		}
		sleepMS := 25 + rand.IntN(35)
		time.Sleep(time.Duration(sleepMS) * time.Millisecond)
	}
}

func (l *fileLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	var ov syscall.Overlapped
	_, _, _ = procUnlockFileEx.Call(l.f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	_ = l.f.Close()
	l.f = nil
}

func isTransientRenameErr(err error) bool {
	if err == nil {
		return false
	}
	if os.IsPermission(err) {
		return true
	}
	var errno syscall.Errno
	if ok := unwrapErrno(err, &errno); ok {
		return errno == errorAccessDenied || errno == errorSharingViolation || errno == errorLockViolation
	}
	return false
}

func unwrapErrno(err error, dst *syscall.Errno) bool {
	for err != nil {
		if e, ok := err.(syscall.Errno); ok {
			*dst = e
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
