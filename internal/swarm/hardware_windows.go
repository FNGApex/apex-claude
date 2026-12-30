package swarm

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

func safeLoad() (float64, float64, float64) { return -1, 0, 0 }
func safeRAM() (float64, float64)           { return probeRAM() }

func prepareProbe(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }
func nvidiaPath() string {
	var buf [512]uint16
	n, _, _ := modKernel32.NewProc("GetSystemDirectoryW").Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 || n >= uintptr(len(buf)) {
		return ""
	}
	return filepath.Join(syscall.UTF16ToString(buf[:]), "nvidia-smi.exe")
}

func cpuAndShell() (string, string) {
	key, _ := syscall.UTF16PtrFromString("HARDWARE\\DESCRIPTION\\System\\CentralProcessor\\0")
	name, _ := syscall.UTF16PtrFromString("ProcessorNameString")
	var h syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, key, 0, syscall.KEY_QUERY_VALUE, &h) != nil {
		return "", "pwsh"
	}
	defer syscall.RegCloseKey(h)
	var buf [256]uint16
	size := uint32(unsafe.Sizeof(buf))
	if syscall.RegQueryValueEx(h, name, nil, nil, (*byte)(unsafe.Pointer(&buf[0])), &size) != nil {
		return "", "pwsh"
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf[:])), "pwsh"
}

func updateHostLoad(s *HardwareSnapshot) {
	proc := modKernel32.NewProc("GetSystemTimes")
	sample := func() (idle, total uint64) {
		var k, u uint64
		ok, _, _ := proc.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
		if ok == 0 {
			return 0, 0
		}
		return idle, k + u
	}
	i, t := sample()
	time.Sleep(50 * time.Millisecond)
	j, u := sample()
	s.CPUUnknown = t == 0 || u <= t || j-i > u-t
	if !s.CPUUnknown {
		s.CPUPercent = round2(100 * (1 - float64(j-i)/float64(u-t)))
	}
}

type processMemory struct {
	size, faults uint32
	peak, rss    uintptr
	rest         [6]uintptr
}

func hostProcesses(ctx context.Context) []ProcessTelemetry {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(snap)
	mem := modKernel32.NewProc("K32GetProcessMemoryInfo")
	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	type sample struct {
		h     syscall.Handle
		ticks uint64
		at    time.Time
		p     ProcessTelemetry
	}
	ticks := func(h syscall.Handle) (uint64, bool) {
		var c, e, k, u syscall.Filetime
		if syscall.GetProcessTimes(h, &c, &e, &k, &u) != nil {
			return 0, false
		}
		return (uint64(k.HighDateTime)<<32 | uint64(k.LowDateTime)) + (uint64(u.HighDateTime)<<32 | uint64(u.LowDateTime)), true
	}
	var samples []sample
	for err = syscall.Process32First(snap, &entry); err == nil && len(samples) < 2048 && ctx.Err() == nil; err = syscall.Process32Next(snap, &entry) {
		h, err := syscall.OpenProcess(0x1000, false, entry.ProcessID) // PROCESS_QUERY_LIMITED_INFORMATION
		if err != nil {
			continue
		}
		p := ProcessTelemetry{PID: int(entry.ProcessID), Name: syscall.UTF16ToString(entry.ExeFile[:])}
		var m processMemory
		m.size = uint32(unsafe.Sizeof(m))
		if ok, _, _ := mem.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.size)); ok != 0 {
			p.MemMB = int(m.rss >> 20)
		}
		start, ok := ticks(h)
		if !ok {
			syscall.CloseHandle(h)
			continue
		}
		samples = append(samples, sample{h, start, time.Now(), p})
	}
	select {
	case <-time.After(100 * time.Millisecond):
	case <-ctx.Done():
	}
	var out []ProcessTelemetry
	for _, v := range samples {
		if ctx.Err() == nil {
			end, ok := ticks(v.h)
			if ok && end >= v.ticks {
				pct := round2(float64(end-v.ticks) * 10000 / float64(time.Since(v.at)))
				v.p.CPUPct = &pct
			}
			out = append(out, v.p)
		}
		syscall.CloseHandle(v.h)
	}
	return out
}

func addProcessCommands(context.Context, []ProcessTelemetry) {}

// Windows time.Now can quantize sub-millisecond trials to a full clock tick.
func cpuTimer() func() time.Duration {
	counter := modKernel32.NewProc("QueryPerformanceCounter")
	var freq, base int64
	ok, _, _ := modKernel32.NewProc("QueryPerformanceFrequency").Call(uintptr(unsafe.Pointer(&freq)))
	if ok == 0 || freq <= 0 {
		return func() time.Duration { return 0 }
	}
	counter.Call(uintptr(unsafe.Pointer(&base)))
	return func() time.Duration {
		var now int64
		counter.Call(uintptr(unsafe.Pointer(&now)))
		return time.Duration((now - base) * int64(time.Second) / freq)
	}
}
