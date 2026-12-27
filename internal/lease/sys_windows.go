//go:build windows

package lease

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"apex/internal/sandbox"
)

const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259
	idlePriorityClass              = 0x00000040
	belowNormalPriorityClass       = 0x00004000
	normalPriorityClass            = 0x00000020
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
	modKernel32Sys         = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemoryStatus = modKernel32Sys.NewProc("GlobalMemoryStatusEx")
)

func getRAMGB() (availGB, totalGB float64) {
	var st memoryStatusEx
	st.Length = uint32(unsafe.Sizeof(st))
	r1, _, _ := procGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&st)))
	if r1 != 0 && st.TotalPhys > 0 {
		const gib = 1024.0 * 1024.0 * 1024.0
		return float64(st.AvailPhys) / gib, float64(st.TotalPhys) / gib
	}
	return 64.0, 64.0
}

func processStartTime(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	var ct, et, kt, ut syscall.Filetime
	if err := syscall.GetProcessTimes(h, &ct, &et, &kt, &ut); err != nil {
		return 0
	}
	return (int64(ct.HighDateTime) << 32) | int64(ct.LowDateTime)
}

// processAlive verifies pid is running and, when expectedStart > 0, matches its creation timestamp so Windows PID
// recycling cannot spoof a live holder or waiter. ERROR_ACCESS_DENIED (5) means the process is alive under higher privilege.
func processAlive(pid int, expectedStart int64) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		var errno syscall.Errno
		if unwrapErrno(err, &errno) && errno == errorAccessDenied {
			return true
		}
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil || code != stillActive {
		return false
	}
	if expectedStart > 0 {
		var ct, et, kt, ut syscall.Filetime
		if err := syscall.GetProcessTimes(h, &ct, &et, &kt, &ut); err == nil {
			actual := (int64(ct.HighDateTime) << 32) | int64(ct.LowDateTime)
			if actual != expectedStart {
				return false
			}
		}
	}
	return true
}

func configureChildCommand(cmd *exec.Cmd, priority string) {
	var flags uint32
	switch strings.ToLower(strings.TrimSpace(priority)) {
	case "idle", "low":
		flags = idlePriorityClass
	case "below_normal":
		flags = belowNormalPriorityClass
	case "normal":
		flags = normalPriorityClass
	}
	if flags != 0 {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.CreationFlags |= flags
	}
}

func attachProcessTree(pid int) func() {
	cleanup, err := sandbox.AttachJobObject(pid)
	if err != nil {
		return func() {}
	}
	return func() { _ = cleanup() }
}

func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Start()
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
}
