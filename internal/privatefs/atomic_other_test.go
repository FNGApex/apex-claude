//go:build !windows

package privatefs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFileAtomic(path, nil); err == nil {
		t.Fatal("accepted public directory")
	}
	if err := WriteFileAtomic(path, []byte("state")); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0755 {
		t.Fatal("changed shared directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFileAtomic(path, []byte("account")); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("wrong private file mode")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "account" {
		t.Fatal("replacement failed")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFileAtomic(link, nil); err == nil {
		t.Fatal("accepted symlink")
	}
	hardlink := filepath.Join(dir, "alias")
	if err := os.Link(path, hardlink); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(dir, parent); err != nil {
		t.Fatal(err)
	}
	for _, write := range []func(string, []byte) error{WriteFileAtomic, WritePrivateFileAtomic} {
		if write(hardlink, nil) == nil || write(filepath.Join(parent, "other"), nil) == nil {
			t.Fatal("accepted hard link or linked directory")
		}
	}
}
