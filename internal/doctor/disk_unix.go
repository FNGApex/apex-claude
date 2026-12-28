//go:build !windows

package doctor

import (
	"path/filepath"
	"syscall"
)

func diskUsageForPath(p string) (freeBytes, totalBytes uint64, volume string, ok bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return 0, 0, "", false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(abs, &st); err != nil {
		return 0, 0, abs, false
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bavail * bsize
	if total == 0 {
		return 0, 0, abs, false
	}
	return free, total, abs, true
}
