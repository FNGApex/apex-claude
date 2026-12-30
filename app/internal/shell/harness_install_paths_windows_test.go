package shell

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// Some sandboxes delegate Modify on TEMP to additional accounts. In that
// case create a disposable fixture in the private checkout instead.
func installTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if checkInstallACLs(dir, dir) {
		removeSettled(t, dir)
		return dir
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// The package directory itself can also be shared with a sandbox.
	base := filepath.Clean(filepath.Join(cwd, "..", ".."))
	if _, err := os.Stat(filepath.Join(base, "go.mod")); err != nil {
		t.Fatal(err)
	}
	dir, err = os.MkdirTemp(base, "harness_install_paths-")
	if err != nil {
		t.Fatal(err)
	}
	removeSettled(t, dir)
	if !checkInstallACLs(dir, dir) {
		t.Fatal("need a private test directory")
	}
	return dir
}

// removeSettled removes dir at the end of the test. Ending the job of a mock CLI does not wait for its processes, and
// Windows denies the removal of a program until they are gone.
func removeSettled(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		deadline := time.Now().Add(30 * time.Second)
		for {
			err := os.RemoveAll(dir)
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Error(err)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

func installTestSecurity(t *testing.T, descriptor string) *syscall.SecurityAttributes {
	t.Helper()
	sddl, err := syscall.UTF16PtrFromString(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	var attributes syscall.SecurityAttributes
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	convert := installAdvapi.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	ok, _, callErr := convert.Call(uintptr(unsafe.Pointer(sddl)), 1, uintptr(unsafe.Pointer(&attributes.SecurityDescriptor)), 0)
	if ok == 0 {
		t.Fatal(callErr)
	}
	t.Cleanup(func() { syscall.LocalFree(syscall.Handle(attributes.SecurityDescriptor)) })
	return &attributes
}

// Give a synthetic account a specific right on a new fixture only. The
// child file inherits just the current user's full control.
func installTestACLDir(t *testing.T, dir, right string) {
	t.Helper()
	attributes := installTestSecurity(t, "D:P(A;OICI;FA;;;"+installUserSID()+
		")(A;;"+right+";;;S-1-5-21-1-2-3-1001)")
	name, err := syscall.UTF16PtrFromString(`\\?\` + dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.CreateDirectory(name, attributes); err != nil {
		t.Fatal(err)
	}
}

func TestInstallPathServiceACLs(t *testing.T) {
	// Keep grants to actual service identities entirely in memory.
	getDACL := installAdvapi.NewProc("GetSecurityDescriptorDacl")
	for _, sid := range []string{"S-1-5-19", "S-1-5-20"} {
		current := sid == installUserSID()
		if trustedInstallSID(sid) != current {
			t.Errorf("unexpected trust for owner %s", sid)
		}
		for _, right := range []string{"FR", "0x2", "0x40", "SD"} {
			attributes := installTestSecurity(t, "D:P(A;;"+right+";;;"+sid+")")
			var present, defaulted uint32
			var acl *installACL
			ok, _, err := getDACL.Call(attributes.SecurityDescriptor, uintptr(unsafe.Pointer(&present)),
				uintptr(unsafe.Pointer(&acl)), uintptr(unsafe.Pointer(&defaulted)))
			if ok == 0 || present == 0 || acl == nil || acl.count != 1 {
				t.Fatalf("invalid test DACL: %v", err)
			}
			var ace *installACE
			ok, _, err = installGetAce.Call(uintptr(unsafe.Pointer(acl)), 0, uintptr(unsafe.Pointer(&ace)))
			if ok == 0 {
				t.Fatal(err)
			}
			if ace.trusted(true) != (current || right == "FR") {
				t.Errorf("unexpected trust for %s grant to %s", right, sid)
			}
		}
	}
}

func TestInstallPathACLs(t *testing.T) {
	root := installTestDir(t)
	t.Setenv("ProgramFiles", root)
	if !trustedInstallPath(root+`\`) || trustedInstallPath(filepath.Dir(root)) {
		t.Fatal("unexpected trust decision for a PATH directory")
	}
	for _, right := range []string{"FR", "0x2", "0x4", "0x10", "0x40", "0x100", "SD", "WD", "WO", "GW", "GA"} {
		t.Run(right, func(t *testing.T) {
			dir := filepath.Join(root, right)
			installTestACLDir(t, dir, right)
			path := filepath.Join(dir, "node.exe")
			if err := os.WriteFile(path, nil, 0700); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			want := right == "FR"
			if installPathOwner(dir, info) != want || trustedInstallPath(dir) != want ||
				trustedInstallPath(path) != want || trustedManagedInstallPath(root, filepath.Join(right, "node.exe")) != want {
				t.Fatalf("unexpected trust decision for delegated %s, want %v", right, want)
			}
		})
	}
	if trustedInstallSID("S-1-5-32-545") || trustedInstallSID("S-1-1-0") || trustedInstallSID("") {
		t.Error("trusted an unrelated owner")
	}
}

func TestInstallPathRejectsJunction(t *testing.T) {
	root := installTestDir(t)
	t.Setenv("ProgramFiles", root)
	dir := filepath.Join(root, "tools")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "uv.exe"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := linkDir(dir, link); err != nil {
		t.Fatal(err)
	}
	if trustedInstallPath(filepath.Join(link, "uv.exe")) || trustedManagedInstallPath(root, "link/uv.exe") {
		t.Fatal("accepted a junction inside the tool root")
	}
}
