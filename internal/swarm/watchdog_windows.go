//go:build windows

package swarm

import (
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	gibBytes               = 1024.0 * 1024.0 * 1024.0
	createNewProcessGroup  = 0x00000200
	detachedProcess        = 0x00000008
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

var (
	modKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemoryStatus = modKernel32.NewProc("GlobalMemoryStatusEx")
	procGetDiskFreeSpaceEx = modKernel32.NewProc("GetDiskFreeSpaceExW")
)

func probeLoadAvg() (load1, load5, load15 float64) {
	// Windows does not expose POSIX loadavg without PDH/cgo; safe zero fallback.
	return 0, 0, 0
}

func probeRAM() (freeGB, totalGB float64) {
	var st memoryStatusEx
	st.Length = uint32(unsafe.Sizeof(st))
	r1, _, _ := procGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&st)))
	if r1 != 0 && st.TotalPhys > 0 {
		return float64(st.AvailPhys) / gibBytes, float64(st.TotalPhys) / gibBytes
	}
	return 0, 0
}

func probeDisk(path string) (freeGB, totalGB float64) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0
	}
	var freeBytesAvail, totalBytes, totalFreeBytes uint64
	r1, _, _ := procGetDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeBytesAvail)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFreeBytes)),
	)
	if r1 == 0 {
		return 0, 0
	}
	return float64(freeBytesAvail) / gibBytes, float64(totalBytes) / gibBytes
}

func configureDetachedCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup | detachedProcess
	cmd.SysProcAttr.HideWindow = true
}
