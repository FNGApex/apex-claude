//go:build windows

package quota

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// hideWindow suppresses flashing console windows when probing CLIs from the GUI on Windows.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}
