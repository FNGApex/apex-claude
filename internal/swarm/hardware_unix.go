//go:build !windows

package swarm

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func prepareProbe(cmd *exec.Cmd) { cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"} }
func nvidiaPath() string         { return "/usr/bin/nvidia-smi" }

func systemOutput(path string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	return strings.TrimSpace(probeCommand(ctx, path, args...))
}

func cpuAndShell() (string, string) {
	shell := "sh"
	if _, err := os.Stat("/bin/bash"); err == nil {
		shell = "bash"
	}
	if runtime.GOOS != "linux" {
		return systemOutput("/usr/sbin/sysctl", "-n", "machdep.cpu.brand_string"), shell
	}
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return "", shell
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, 16384))
	for _, line := range strings.Split(string(data), "\n") {
		k, v, _ := strings.Cut(line, ":")
		if strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v), shell
		}
	}
	return "", shell
}

func safeLoad() (float64, float64, float64) {
	var data string
	if runtime.GOOS == "linux" {
		b, _ := os.ReadFile("/proc/loadavg")
		data = string(b)
	} else {
		data = strings.Trim(systemOutput("/usr/sbin/sysctl", "-n", "vm.loadavg"), "{} ")
	}
	var a, b, c float64
	if n, _ := fmt.Sscan(data, &a, &b, &c); n != 3 {
		return -1, 0, 0
	}
	return a, b, c
}
func updateHostLoad(s *HardwareSnapshot) {}

// Keep the existing macOS memory estimate, with fixed paths and bounded reads.
func safeRAM() (float64, float64) {
	if runtime.GOOS == "linux" {
		return probeRAM()
	}
	total, _ := strconv.ParseFloat(systemOutput("/usr/sbin/sysctl", "-n", "hw.memsize"), 64)
	data := systemOutput("/usr/bin/vm_stat")
	return parseVMStat(total, data)
}

func addProcessCommands(ctx context.Context, ps []ProcessTelemetry) {
	if runtime.GOOS != "linux" {
		return
	}
	for i, p := range ps {
		if ctx.Err() != nil {
			return
		}
		switch p.Name {
		case "go", "git", "npm":
			f, err := os.Open("/proc/" + strconv.Itoa(p.PID) + "/cmdline")
			if err != nil {
				continue
			}
			data, err := io.ReadAll(io.LimitReader(f, 4097))
			f.Close()
			if err == nil {
				ps[i].Command = safeCommand(p.Name, data)
			}
		}
	}
}
func hostProcesses(ctx context.Context) []ProcessTelemetry {
	data := probeCommand(ctx, "/bin/ps", "-A", "-o", "pid=,pcpu=,rss=,comm=")
	var out []ProcessTelemetry
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			continue
		}
		rss, _ := strconv.Atoi(fields[2])
		name := ""
		if len(fields) == 4 {
			name = filepath.Base(fields[3])
		}
		out = append(out, ProcessTelemetry{PID: pid, CPUPct: reading(fields[1], 1000000), MemMB: rss / 1024, Name: name})
	}
	return out
}

func cpuTimer() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}
