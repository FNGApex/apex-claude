//go:build !windows

package prwatch

import "os/exec"

func hideWindow(*exec.Cmd) {}
