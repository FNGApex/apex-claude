//go:build windows

package shell

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"apex/internal/sandbox"
)

const (
	createSuspended     = 0x00000004
	threadSuspendResume = 0x0002
)

var (
	bgKernel32         = syscall.NewLazyDLL("kernel32.dll")
	procThread32First  = bgKernel32.NewProc("Thread32First")
	procThread32Next   = bgKernel32.NewProc("Thread32Next")
	procOpenThread     = bgKernel32.NewProc("OpenThread")
	procResumeThread   = bgKernel32.NewProc("ResumeThread")
	errNoThreadResumed = errors.New("no thread to resume")
)

// bgProcess is a shell and its descendants, all in one kill-on-close job.
type bgProcess struct {
	cmd      *exec.Cmd
	closeJob func()
}

func bgShellCommand(command string) (string, []string) {
	bin := "powershell.exe"
	if p, err := exec.LookPath("pwsh"); err == nil {
		bin = p
	}
	return bin, []string{"-NoProfile", "-NonInteractive", "-Command", bgPowerShellScript(command)}
}

// bgPowerShellScript wraps command so PowerShell writes UTF-8 without BOM to redirected pipes and preserves both
// explicit PowerShell exit codes (exit 7) and non-zero native exit codes ($LASTEXITCODE), while keeping cmdlet or
// script errors ($? == $false with unset/0 $LASTEXITCODE) at exit code 1.
func bgPowerShellScript(command string) string {
	return "try { [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false) } catch {}\n" +
		"$OutputEncoding = [System.Text.UTF8Encoding]::new($false)\n" +
		"$global:LASTEXITCODE = 0\n" +
		command + "\n" +
		"if (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }"
}

// startBgProcess starts cmd suspended so it cannot have children before it is in the job.
func startBgProcess(cmd *exec.Cmd) (*bgProcess, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | syscall.CREATE_NEW_PROCESS_GROUP | createSuspended,
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	fail := func(err error) (*bgProcess, error) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	closeJob, err := sandbox.AttachJobObject(cmd.Process.Pid)
	if err != nil {
		return fail(fmt.Errorf("assign job object: %w", err))
	}
	if err := resumeProcess(cmd.Process.Pid); err != nil {
		_ = closeJob()
		return fail(fmt.Errorf("resume process: %w", err))
	}
	return &bgProcess{cmd: cmd, closeJob: sync.OnceFunc(func() { _ = closeJob() })}, nil
}

// terminate ends the whole tree; Windows has no graceful signal for a process without a window.
func (p *bgProcess) terminate(bool) { p.closeJob() }

// finish ends the descendants the exited shell left behind.
func (p *bgProcess) finish() { p.closeJob() }

// bgExitCode is unknown for a killed tree: ending a job says nothing about the command.
func bgExitCode(ps *os.ProcessState, killed bool) *int {
	if killed {
		return nil
	}
	code := ps.ExitCode()
	return &code
}

type threadEntry32 struct {
	Size           uint32
	Usage          uint32
	ThreadID       uint32
	OwnerProcessID uint32
	BasePri        int32
	DeltaPri       int32
	Flags          uint32
}

// resumeProcess resumes the threads of a process created suspended; os/exec does not expose its main thread.
func resumeProcess(pid int) error {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(snap)
	resumed := false
	entry := threadEntry32{Size: uint32(unsafe.Sizeof(threadEntry32{}))}
	ok, _, err := procThread32First.Call(uintptr(snap), uintptr(unsafe.Pointer(&entry)))
	for ; ok != 0; ok, _, err = procThread32Next.Call(uintptr(snap), uintptr(unsafe.Pointer(&entry))) {
		if entry.OwnerProcessID != uint32(pid) {
			continue
		}
		h, _, err := procOpenThread.Call(threadSuspendResume, 0, uintptr(entry.ThreadID))
		if h == 0 {
			return fmt.Errorf("OpenThread: %w", err)
		}
		n, _, err := procResumeThread.Call(h)
		_ = syscall.CloseHandle(syscall.Handle(h))
		if uint32(n) == ^uint32(0) {
			return fmt.Errorf("ResumeThread: %w", err)
		}
		resumed = true
	}
	if !resumed {
		return errors.Join(errNoThreadResumed, err)
	}
	return nil
}
