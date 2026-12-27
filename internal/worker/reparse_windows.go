//go:build windows

package worker

import (
	"os"
	"syscall"
)

const fileAttributeReparsePoint = 0x0400

// isSymlinkOrReparse reports whether info (from os.Lstat) is a symlink, NTFS junction, or other reparse point.
func isSymlinkOrReparse(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && data != nil {
		return data.FileAttributes&fileAttributeReparsePoint != 0
	}
	return false
}
