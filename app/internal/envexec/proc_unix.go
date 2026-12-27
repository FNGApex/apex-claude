//go:build !windows

package envexec

import "os/exec"

func hideWindow(*exec.Cmd) {}
