//go:build !windows

package worker

import "os"

// isSymlinkOrReparse reports whether info (from os.Lstat) is a symlink.
func isSymlinkOrReparse(info os.FileInfo) bool {
	return info != nil && info.Mode()&os.ModeSymlink != 0
}
