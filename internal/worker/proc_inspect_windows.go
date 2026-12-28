//go:build windows

package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	shell := "pwsh"
	if _, err := exec.LookPath(shell); err != nil {
		shell = "powershell"
	}
	script := `Get-CimInstance Win32_Process | ForEach-Object { [pscustomobject]@{ pid = [int]$_.ProcessId; name = [string]$_.Name; cmdline = [string]$_.CommandLine } } | ConvertTo-Json -Compress`
	cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", script)
	hideWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspect processes: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var raw []ProcessInfo
	if trimmed[0] == '{' {
		var single ProcessInfo
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, err
		}
		raw = []ProcessInfo{single}
	} else {
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return nil, err
		}
	}
	self := os.Getpid()
	ppid := os.Getppid()
	filtered := make([]ProcessInfo, 0, len(raw))
	for _, p := range raw {
		if p.PID == self || p.PID == ppid {
			continue
		}
		filtered = append(filtered, p)
	}
	return filtered, nil
}
