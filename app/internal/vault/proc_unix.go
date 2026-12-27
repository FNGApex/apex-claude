//go:build !windows

package vault

import "os/exec"

func hideWindow(*exec.Cmd) {}
