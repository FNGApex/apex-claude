package shell

import (
	"syscall"
	"unsafe"
)

func otherApexProcess() bool {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return true
	}
	defer syscall.CloseHandle(snap)
	var p syscall.ProcessEntry32
	p.Size = uint32(unsafe.Sizeof(p))
	for err = syscall.Process32First(snap, &p); err == nil; err = syscall.Process32Next(snap, &p) {
		if apexProcess(syscall.UTF16ToString(p.ExeFile[:]), int(p.ProcessID)) {
			return true
		}
	}
	return err != syscall.ERROR_NO_MORE_FILES
}
