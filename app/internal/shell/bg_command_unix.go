//go:build !windows

package shell

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// bgProcess is a shell and its descendants, all in one process group led by the shell.
type bgProcess struct {
	cmd *exec.Cmd

	mu     sync.Mutex
	termAt time.Time // SIGTERM sent
	done   bool      // the group id may belong to someone else now
}

func bgShellCommand(command string) (string, []string) {
	return "/bin/sh", []string{"-c", command}
}

func startBgProcess(cmd *exec.Cmd) (*bgProcess, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &bgProcess{cmd: cmd}, nil
}

func (p *bgProcess) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	}
}

// terminate sends SIGTERM and, bgStopGrace later, SIGKILL; force skips to SIGKILL.
func (p *bgProcess) terminate(force bool) {
	if force {
		p.kill()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done || !p.termAt.IsZero() {
		return
	}
	p.termAt = time.Now()
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	time.AfterFunc(bgStopGrace, p.kill)
}

// finish ends the descendants the exited shell left behind. After a SIGTERM they keep the rest of their grace period.
func (p *bgProcess) finish() {
	pgid := p.cmd.Process.Pid
	p.mu.Lock()
	termAt := p.termAt
	p.mu.Unlock()
	if !termAt.IsZero() {
		for time.Since(termAt) < bgStopGrace && syscall.Kill(-pgid, 0) == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	p.done = true
}

// bgExitCode follows the shell convention of 128+n for a process ended by signal n.
func bgExitCode(ps *os.ProcessState, _ bool) *int {
	code := ps.ExitCode()
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		code = 128 + int(ws.Signal())
	}
	return &code
}
