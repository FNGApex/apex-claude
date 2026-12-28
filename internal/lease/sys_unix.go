//go:build !windows

package lease

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

func getRAMGB() (availGB, totalGB float64) {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/meminfo"); err == nil {
			var totalKB, availKB float64
			for _, line := range strings.Split(string(data), "\n") {
				f := strings.Fields(line)
				if len(f) < 2 {
					continue
				}
				v, err := strconv.ParseFloat(f[1], 64)
				if err != nil {
					continue
				}
				switch f[0] {
				case "MemTotal:":
					totalKB = v
				case "MemAvailable:":
					availKB = v
				}
			}
			if totalKB > 0 {
				const kbPerGiB = 1024.0 * 1024.0
				return availKB / kbPerGiB, totalKB / kbPerGiB
			}
		}
	}
	return 64.0, 64.0
}

func processStartTime(pid int) int64 {
	if pid <= 0 || runtime.GOOS != "linux" {
		return 0
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	// Field 2 (comm) is in parens and may contain spaces; find last ')'.
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[idx+2:])
	// Field 22 in /proc/pid/stat is index 19 after ')'.
	if len(fields) <= 19 {
		return 0
	}
	v, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func processAlive(pid int, expectedStart int64) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && err != syscall.EPERM {
		return false
	}
	if expectedStart > 0 && runtime.GOOS == "linux" {
		actual := processStartTime(pid)
		if actual > 0 && actual != expectedStart {
			return false
		}
	}
	return true
}

func configureChildCommand(cmd *exec.Cmd, priority string) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	_ = priority
}

func attachProcessTree(pid int) func() {
	return func() {}
}

func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	// Kill entire process group when Setpgid was enabled, then fallback to pid.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
