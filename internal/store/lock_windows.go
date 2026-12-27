//go:build windows

package store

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
)

var (
	modKernel32StoreLock = syscall.NewLazyDLL("kernel32.dll")
	procStoreLockFileEx  = modKernel32StoreLock.NewProc("LockFileEx")
	procStoreUnlockEx    = modKernel32StoreLock.NewProc("UnlockFileEx")
)

// FileLock holds an exclusive OS-level lock on a lockfile.
type FileLock struct {
	f *os.File
}

// Lock acquires an exclusive OS-level file lock at path, retrying until timeout.
func Lock(path string, timeout time.Duration) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	var f *os.File
	for {
		var err error
		f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		if err == nil {
			break
		}
		if !isTransientPlaceErr(err) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(time.Duration(10+rand.IntN(20)) * time.Millisecond)
	}
	for {
		var ov syscall.Overlapped
		r1, _, e1 := procStoreLockFileEx.Call(
			f.Fd(),
			uintptr(lockfileExclusiveLock|lockfileFailImmediately),
			0,
			1,
			0,
			uintptr(unsafe.Pointer(&ov)),
		)
		if r1 != 0 {
			return &FileLock{f: f}, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("timed out acquiring lock %s: %v", path, e1)
		}
		time.Sleep(time.Duration(5+rand.IntN(15)) * time.Millisecond)
	}
}

// Release unlocks and closes the lockfile.
func (l *FileLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	var ov syscall.Overlapped
	_, _, _ = procStoreUnlockEx.Call(l.f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	_ = l.f.Close()
	l.f = nil
}
