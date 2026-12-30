//go:build windows

package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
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
	acpKernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemDirectoryW = acpKernel32.NewProc("GetSystemDirectoryW")
	procThread32First       = acpKernel32.NewProc("Thread32First")
	procThread32Next        = acpKernel32.NewProc("Thread32Next")
	procOpenThread          = acpKernel32.NewProc("OpenThread")
	procResumeThread        = acpKernel32.NewProc("ResumeThread")
	errNoThreadResumed      = errors.New("no thread to resume")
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
// For unmanaged process trees (!OwnProcessTree), terminate ends the tree via the system taskkill.exe.
func terminate(p *os.Process) error { return killTree(p) }

// systemTaskkillPath resolves taskkill.exe from the OS system directory via GetSystemDirectoryW
// rather than trusting PATH or SystemRoot environment variables.
func systemTaskkillPath() (string, error) {
	size := uint32(syscall.MAX_PATH)
	for range 2 {
		buf := make([]uint16, size)
		n, _, callErr := procGetSystemDirectoryW.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(size))
		if n == 0 {
			return "", fmt.Errorf("GetSystemDirectoryW: %w", callErr)
		}
		if uint32(n) >= size {
			size = uint32(n) + 1
			continue
		}
		sysDir := syscall.UTF16ToString(buf[:n])
		if sysDir == "" || !filepath.IsAbs(sysDir) {
			return "", fmt.Errorf("GetSystemDirectoryW returned non-absolute path %q", sysDir)
		}
		exe := filepath.Join(sysDir, "taskkill.exe")
		if !filepath.IsAbs(exe) {
			return "", fmt.Errorf("taskkill path %q is not absolute", exe)
		}
		info, err := os.Stat(exe)
		if err != nil {
			return "", fmt.Errorf("stat %q: %w", exe, err)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("taskkill path %q is not a regular file", exe)
		}
		return exe, nil
	}
	return "", errors.New("GetSystemDirectoryW: path buffer too small")
}

// killTree terminates p and its descendants using the Windows system taskkill.exe.
// Used only for forced close when OwnProcessTree is false; falls back to p.Kill() on any error.
func killTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	exe, err := systemTaskkillPath()
	if err != nil {
		return p.Kill()
	}
	sysDir := filepath.Dir(exe)
	sysRoot := filepath.Dir(sysDir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "/T", "/F", "/PID", strconv.Itoa(p.Pid))
	cmd.Dir = sysDir
	cmd.Env = []string{
		"SystemRoot=" + sysRoot,
		"WINDIR=" + sysRoot,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
	if err := cmd.Run(); err != nil {
		return p.Kill()
	}
	return nil
}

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
