package swarm

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"
)

// Inspect the actual DACL independently of privatefs, including protection
// and inheritance flags, using the Windows SDDL representation.
func daemonDACL(t *testing.T, path string) string {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		t.Fatal(err)
	}
	const fileObject, daclInformation = 1, 4
	advapi := syscall.NewLazyDLL("advapi32.dll")
	var sd syscall.Handle
	status, _, _ := advapi.NewProc("GetNamedSecurityInfoW").Call(
		uintptr(unsafe.Pointer(name)), fileObject, daclInformation, 0, 0, 0, 0, uintptr(unsafe.Pointer(&sd)))
	if status != 0 {
		t.Fatal(syscall.Errno(status))
	}
	defer syscall.LocalFree(sd)
	var sddl *uint16
	var size uint32
	ok, _, err := advapi.NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW").Call(
		uintptr(sd), 1, daclInformation, uintptr(unsafe.Pointer(&sddl)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		t.Fatal(err)
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(sddl)))
	return syscall.UTF16ToString(unsafe.Slice(sddl, size))
}

func TestDaemonPrivacyDACL(t *testing.T) {
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid, err := user.User.Sid.String()
	if err != nil {
		t.Fatal(err)
	}
	want := "D:P(A;;FA;;;" + sid + ")(A;;FA;;;SY)(A;;FA;;;BA)"
	dir := t.TempDir()
	parent := daemonDACL(t, dir)
	for _, value := range []string{"fake-initial", "fake-replacement"} {
		info := DaemonInfo{URL: "http://127.0.0.1:42", Token: value}
		if err := WriteDaemonInfo(dir, info); err != nil {
			t.Fatal(err)
		}
		if daemonDACL(t, DaemonInfoPath(dir)) != want {
			t.Fatal("expected protected full access only for the user, SYSTEM and Administrators")
		}
		if daemonDACL(t, dir) != parent {
			t.Fatal("shared state directory DACL changed")
		}
		if got, err := ReadDaemonInfo(dir); err != nil || got.Token != value {
			t.Fatal("wrong discovery data")
		}
	}
}

func TestDaemonPrivacyRejectReparseParent(t *testing.T) {
	outside := t.TempDir()
	link := filepath.Join(t.TempDir(), "redirect")
	if err := createTestDirLink(t, outside, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{link, filepath.Join(link, "missing")} {
		if err := WriteDaemonInfo(dir, DaemonInfo{Token: "fake"}); err == nil {
			t.Fatal("accepted redirected state directory")
		}
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatal("created a file or directory through a reparse point")
	}
}
