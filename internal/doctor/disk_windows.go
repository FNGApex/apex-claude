//go:build windows

package doctor

import (
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	modKernel32Disk       = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpaceW = modKernel32Disk.NewProc("GetDiskFreeSpaceExW")
)

func diskUsageForPath(p string) (freeBytes, totalBytes uint64, volume string, ok bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return 0, 0, "", false
	}
	vol := filepath.VolumeName(abs)
	if vol != "" {
		volume = vol + `\`
	} else {
		volume = abs
	}
	ptr, err := syscall.UTF16PtrFromString(volume)
	if err != nil {
		return 0, 0, volume, false
	}
	var freeAvail, total, totalFree uint64
	r1, _, _ := procGetDiskFreeSpaceW.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&freeAvail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r1 == 0 || total == 0 {
		return 0, 0, volume, false
	}
	return freeAvail, total, volume, true
}
