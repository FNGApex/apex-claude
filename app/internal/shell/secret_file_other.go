//go:build !windows

package shell

import (
	"os/exec"
	"strconv"
	"strings"
)

func otherApexProcess() bool {
	out, err := exec.Command("/bin/ps", "-A", "-o", "pid=", "-o", "comm=").Output()
	if err != nil || len(out) == 0 {
		return true
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pid, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		id, err := strconv.Atoi(pid)
		if !ok || err != nil || apexProcess(strings.TrimSpace(name), id) {
			return true
		}
	}
	return false
}
