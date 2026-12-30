//go:build !windows

package acp

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// setProcAttr puts the agent in its own process group, so ending it also ends the tools it spawned.
func setProcAttr(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// startProcess starts cmd in its own process group and returns a once-called killer for the group.
func startProcess(cmd *exec.Cmd) (closeTree func(), err error) {
	setProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	return sync.OnceFunc(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }), nil
}

func terminate(p *os.Process) error { return signalGroup(p, syscall.SIGTERM) }

func kill(p *os.Process) error { return signalGroup(p, syscall.SIGKILL) }

func signalGroup(p *os.Process, sig syscall.Signal) error {
	if err := syscall.Kill(-p.Pid, sig); err != nil {
		return p.Signal(sig)
	}
	return nil
}
