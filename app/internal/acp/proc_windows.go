//go:build windows

package acp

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
	createNewProcessGroup = 0x00000200
	createNoWindow        = 0x08000000
	createSuspended       = 0x00000004
	threadSuspendResume   = 0x0002
)

var (
	acpKernel32        = syscall.NewLazyDLL("kernel32.dll")
	procThread32First  = acpKernel32.NewProc("Thread32First")
	procThread32Next   = acpKernel32.NewProc("Thread32Next")
	procOpenThread     = acpKernel32.NewProc("OpenThread")
	procResumeThread   = acpKernel32.NewProc("ResumeThread")
	errNoThreadResumed = errors.New("no thread to resume")
)

// setProcAttr suppresses flashing console windows for GUI-spawned ACP harnesses and puts each child in its own
// process group.
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNewProcessGroup | createNoWindow,
	}
}

// startProcess starts cmd suspended, attaches it to a kill-on-close Windows Job Object, and resumes its threads so
// descendants are owned from birth and terminated atomically when closeTree runs.
func startProcess(cmd *exec.Cmd) (closeTree func(), err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | createNewProcessGroup | createSuspended,
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	fail := func(err error) (func(), error) {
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
	return sync.OnceFunc(func() { _ = closeJob() }), nil
}

// terminate has no gentle form on Windows; the stdin close before it is the graceful step.
func terminate(p *os.Process) error { return kill(p) }

func kill(p *os.Process) error {
	if p == nil {
		return nil
	}
	return p.Kill()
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
