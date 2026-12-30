package swarm

import (
	"bytes"
	"fmt"
	"path"
	"strings"
)

// Only emit literal commands. Never retain argument values or a partial read.
func safeCommand(name string, data []byte) string {
	if len(data) == 0 || len(data) > 4096 || data[len(data)-1] != 0 {
		return name
	}
	args := bytes.SplitN(data, []byte{0}, 4)
	if len(args) < 3 || path.Base(string(args[0])) != name {
		return name
	}
	switch name {
	case "go":
		switch string(args[1]) {
		case "test":
			return "go test"
		case "build":
			return "go build"
		}
	case "git":
		if string(args[1]) == "status" {
			return "git status"
		}
	case "npm":
		if len(args) == 4 && string(args[1]) == "run" && string(args[2]) == "build" {
			return "npm run build"
		}
	}
	return name
}

// Treat missing macOS page counters as an unknown RAM reading.
func parseVMStat(total float64, data string) (float64, float64) {
	var size, pages uint64
	var free, inactive bool
	for _, line := range strings.Split(data, "\n") {
		if _, v, ok := strings.Cut(line, "page size of "); ok {
			fmt.Sscan(v, &size)
		}
		key, v, _ := strings.Cut(line, ":")
		switch key {
		case "Pages free", "Pages inactive", "Pages speculative":
			var count uint64
			if _, err := fmt.Sscan(strings.TrimSuffix(strings.TrimSpace(v), "."), &count); err != nil {
				return 0, 0
			}
			free = free || key == "Pages free"
			inactive = inactive || key == "Pages inactive"
			pages += count
		}
	}
	if !free || !inactive || size == 0 || !(total > 0) {
		return 0, 0
	}
	return min(total, float64(pages)*float64(size)) / gibBytes, total / gibBytes
}
