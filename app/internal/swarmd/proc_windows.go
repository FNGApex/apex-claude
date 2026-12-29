//go:build windows

package swarmd

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// hideWindow suppresses flashing console windows for git helper commands launched by detached apex-swarmd.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}
