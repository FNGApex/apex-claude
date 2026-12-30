package shell

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"
)

// Some sandboxes delegate Modify on TEMP to additional accounts. In that
// case create a disposable fixture in the private checkout instead.
func installTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if checkInstallACLs(dir, dir) {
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
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	if !checkInstallACLs(dir, dir) {
		t.Fatal("need a private test directory")
	}
	return dir
}

// Give a synthetic account a specific right on a new fixture only. The
// child file inherits just the current user's full control.
func installTestACLDir(t *testing.T, dir, right string) {
	t.Helper()
	sddl, err := syscall.UTF16PtrFromString("D:P(A;OICI;FA;;;" + installUserSID() +
		")(A;;" + right + ";;;S-1-5-21-1-2-3-1001)")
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
	defer syscall.LocalFree(syscall.Handle(attributes.SecurityDescriptor))
	name, err := syscall.UTF16PtrFromString(`\\?\` + dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.CreateDirectory(name, &attributes); err != nil {
		t.Fatal(err)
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
