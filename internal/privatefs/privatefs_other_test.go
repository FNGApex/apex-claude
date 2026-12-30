//go:build !windows

package privatefs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPreservePermissions(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "parent", "private")
	if err := MkdirAll(dir); err != nil {
		t.Fatal(err)
	}
	f, err := CreateTemp(dir, "private-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	check := func(path string, want os.FileMode) {
		t.Helper()
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("want mode %o, got %v, %v", want, st, err)
		}
	}
	check(dir, 0700)
	check(filepath.Dir(dir), 0700)
	check(f.Name(), 0600)
	if err := os.Chmod(f.Name(), 0640); err != nil {
		t.Fatal(err)
	}
	if err := Protect(f.Name()); err != nil {
		t.Fatal(err)
	}
	if err := ProtectTree(dir, func(string) Mode { t.Fatal("unexpected policy call"); return SandboxRead }); err != nil {
		t.Fatal(err)
	}
	check(f.Name(), 0640)
	temp, err := CreatePrivateTemp(dir, "file-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	if err := temp.Close(); err != nil {
		t.Fatal(err)
	}
	check(temp.Name(), 0600)
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := CreatePrivateTemp(link, "file"); err == nil {
		t.Fatal("accepted symlink")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := CreatePrivateTemp(dir, "file"); err == nil {
		t.Fatal("accepted public directory")
	}
	check(dir, 0755)
}
