//go:build !windows

package swarmd

import "os/exec"

func hideWindow(*exec.Cmd) {}
