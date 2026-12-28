//go:build !windows

package worker

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// ProcessInfo describes one live host process for Gate 2 worktree conflict checks.
type ProcessInfo struct {
	PID     int    `json:"pid"`
	Name    string `json:"name"`
	CmdLine string `json:"cmdline"`
	Cwd     string `json:"cwd,omitempty"`
}

func listHostProcesses() ([]ProcessInfo, error) {
	self := os.Getpid()
	ppid := os.Getppid()
	if runtime.GOOS == "linux" {
		if procs, err := listLinuxProcFS(self, ppid); err == nil {
			return procs, nil
		}
	}
	cmd := exec.Command("ps", "-axo", "pid=,comm=,args=")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspect processes: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var procs []ProcessInfo
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == self || pid == ppid {
			continue
		}
		procs = append(procs, ProcessInfo{
			PID:     pid,
			Name:    fields[1],
			CmdLine: strings.Join(fields[2:], " "),
		})
	}
	return procs, nil
}

func listLinuxProcFS(self, ppid int) ([]ProcessInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var procs []ProcessInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid == ppid {
			continue
		}
		rawCmd, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		cmdline := strings.TrimSpace(strings.ReplaceAll(string(rawCmd), "\x00", " "))
		nameBytes, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		cwd, _ := os.Readlink(filepath.Join("/proc", e.Name(), "cwd"))
		procs = append(procs, ProcessInfo{
			PID:     pid,
			Name:    strings.TrimSpace(string(nameBytes)),
			CmdLine: cmdline,
			Cwd:     cwd,
		})
	}
	return procs, nil
}
