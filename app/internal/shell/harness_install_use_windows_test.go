package shell

import (
	"syscall"
	"testing"
)

// Delegate write access on the file alone, keeping its parent private.
func createDelegatedFile(t *testing.T, path string) {
	t.Helper()
	acl := installTestSecurity(t, "D:P(A;;FA;;;"+installUserSID()+")(A;;0x2;;;S-1-5-21-1-2-3-1001)")
	name, err := syscall.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_WRITE, 0, acl, syscall.CREATE_NEW, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.CloseHandle(handle); err != nil {
		t.Fatal(err)
	}
}
