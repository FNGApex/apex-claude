package privatefs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestReadFilePrivacy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if _, err := ReadFile(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	must(t, os.WriteFile(path, []byte("test"), 0600))
	writer, err := os.OpenFile(path, os.O_WRONLY, 0)
	must(t, err)
	t.Cleanup(func() { writer.Close() })
	refused(t, ProtectFile(path))
	if b, err := ReadFileLimit(path, 4); err != nil || string(b) != "test" {
		t.Fatalf("busy read: %v", err)
	}
	must(t, writer.Close())
	if b, err := ReadFileLimit(path, 3); err == nil || b != nil {
		t.Fatal("accepted oversized file")
	}
	alias := filepath.Join(dir, "alias")
	must(t, os.Link(path, alias))
	refused(t, ProtectFile(alias))
	if b, err := ReadFile(alias); err != nil || string(b) != "test" {
		t.Fatalf("hardlink read: %v", err)
	}
	f, err := openRead(path)
	must(t, err)
	defer f.Close()
	must(t, os.Rename(path, filepath.Join(dir, "old")))
	must(t, os.WriteFile(path, []byte("replacement"), 0600))
	if b, err := io.ReadAll(f); err != nil || string(b) != "test" {
		t.Fatal("read did not stay on validated handle")
	}
}

func TestReadFilePrivacyLinks(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	j := filepath.Join(dir, "junction")
	junction(t, j, outside)
	target := filepath.Join(outside, "target")
	must(t, os.WriteFile(target, []byte("test"), 0600))
	for _, path := range []string{j, filepath.Join(j, "target"), filepath.Join(j, "missing")} {
		_, err := ReadFile(path)
		refused(t, err)
	}
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
			t.Skip("symlink privilege unavailable")
		} else {
			must(t, err)
		}
		_, err := ReadFile(link)
		refused(t, err)
		must(t, os.Remove(target))
		_, err = ReadFile(link)
		refused(t, err)
	})
}
