//go:build !windows

package quota

import "os/exec"

func hideWindow(*exec.Cmd) {}
