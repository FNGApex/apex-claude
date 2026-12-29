//go:build !windows

package swarm

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const gibBytes = 1024.0 * 1024.0 * 1024.0

func probeLoadAvg() (load1, load5, load15 float64) {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/loadavg"); err == nil {
			fields := strings.Fields(string(data))
			if len(fields) >= 3 {
				l1, _ := strconv.ParseFloat(fields[0], 64)
				l5, _ := strconv.ParseFloat(fields[1], 64)
				l15, _ := strconv.ParseFloat(fields[2], 64)
				return l1, l5, l15
			}
		}
		return 0, 0, 0
	}
	// macOS / BSD: sysctl -n vm.loadavg -> "{ 1.23 2.34 3.45 }"
	if out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output(); err == nil {
		cleaned := strings.Trim(strings.TrimSpace(string(out)), "{}")
		fields := strings.Fields(cleaned)
		if len(fields) >= 3 {
			l1, _ := strconv.ParseFloat(fields[0], 64)
			l5, _ := strconv.ParseFloat(fields[1], 64)
			l15, _ := strconv.ParseFloat(fields[2], 64)
			return l1, l5, l15
		}
	}
	return 0, 0, 0
}

func probeRAM() (freeGB, totalGB float64) {
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0, 0
		}
		var totalKB, availKB, freeKB, buffersKB, cachedKB float64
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
			case "MemFree:":
				freeKB = v
			case "Buffers:":
				buffersKB = v
			case "Cached:":
				cachedKB = v
			}
		}
		if totalKB <= 0 {
			return 0, 0
		}
		if availKB <= 0 {
			availKB = freeKB + buffersKB + cachedKB
		}
		const kbPerGiB = 1024.0 * 1024.0
		return availKB / kbPerGiB, totalKB / kbPerGiB
	}

	// macOS: sysctl -n hw.memsize + vm_stat.
	totalOut, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0, 0
	}
	totalBytes, err := strconv.ParseFloat(strings.TrimSpace(string(totalOut)), 64)
	if err != nil || totalBytes <= 0 {
		return 0, 0
	}
	totalGB = totalBytes / gibBytes

	vmOut, err := exec.Command("vm_stat").Output()
	if err != nil {
		return 0, totalGB
	}
	pageSize := 4096.0
	var freePages, inactivePages, speculativePages float64
	for _, line := range strings.Split(string(vmOut), "\n") {
		if strings.Contains(line, "page size of ") {
			idx := strings.Index(line, "page size of ")
			rest := line[idx+len("page size of "):]
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				if ps, err := strconv.ParseFloat(fields[0], 64); err == nil && ps > 0 {
					pageSize = ps
				}
			}
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		valStr := strings.TrimRight(strings.TrimSpace(line[colon+1:]), ".")
		val, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			continue
		}
		switch key {
		case "Pages free":
			freePages = val
		case "Pages inactive":
			inactivePages = val
		case "Pages speculative":
			speculativePages = val
		}
	}
	availBytes := (freePages + inactivePages + speculativePages) * pageSize
	if availBytes > totalBytes {
		availBytes = totalBytes
	}
	return availBytes / gibBytes, totalGB
}

func probeDisk(path string) (freeGB, totalGB float64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	bsize := float64(st.Bsize)
	return (float64(st.Bavail) * bsize) / gibBytes, (float64(st.Blocks) * bsize) / gibBytes
}

func configureDetachedCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}
