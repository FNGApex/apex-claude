//go:build windows

package store

import (
	"errors"
	"os"
	"syscall"
)

const (
	errorAccessDenied     = syscall.Errno(5)
	errorSharingViolation = syscall.Errno(32)
	errorLockViolation    = syscall.Errno(33)
)

func isTransientPlaceErr(err error) bool {
	if err == nil {
		return false
	}
	if os.IsPermission(err) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == errorAccessDenied || errno == errorSharingViolation || errno == errorLockViolation
	}
	return false
}
