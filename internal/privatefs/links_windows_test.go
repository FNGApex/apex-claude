package privatefs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Create a real directory junction, including on hosts without symlink rights.
func junction(t *testing.T, link, target string) {
	must(t, os.Mkdir(link, 0700))
	h := handle(t, link, syscall.GENERIC_WRITE)
	defer syscall.CloseHandle(h)
	path, err := syscall.UTF16FromString("\\??\\" + target)
	must(t, err)
	// REPARSE_DATA_BUFFER with a mount point and empty print name.
	b := make([]byte, 16+2*len(path)+2)
	binary.LittleEndian.PutUint32(b, 0xa0000003)
	binary.LittleEndian.PutUint16(b[4:], uint16(len(b)-8))
	binary.LittleEndian.PutUint16(b[10:], uint16(2*(len(path)-1)))
	binary.LittleEndian.PutUint16(b[12:], uint16(2*len(path)))
	for i, ch := range path {
		binary.LittleEndian.PutUint16(b[16+i*2:], ch)
	}
	var n uint32
	const fsctlSetReparsePoint = 0x900a4
	must(t, syscall.DeviceIoControl(h, fsctlSetReparsePoint, &b[0], uint32(len(b)), nil, 0, &n, nil))
}

func refused(t *testing.T, err error) {
	t.Helper()
	if err != errProtect && err != os.ErrPermission {
		t.Fatalf("expected fixed failure, got %v", err)
	}
}

func TestPinnedHandles(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	must(t, os.Mkdir(parent, 0700))
	file := filepath.Join(parent, "file")
	must(t, os.WriteFile(file, nil, 0600))
	must(t, withParent(file, false, func(h syscall.Handle, leaf string) error {
		if err := os.Rename(parent, filepath.Join(root, "moved")); err == nil {
			t.Fatal("could rename open parent")
		}
		child, _, err := openAt(h, leaf, repairAccess, fileOpen, 0, nil)
		must(t, err)
		defer syscall.CloseHandle(child)
		if err := os.Rename(file, filepath.Join(parent, "moved")); err == nil {
			t.Fatal("could rename open file")
		}
		if err := os.Link(file, filepath.Join(parent, "alias")); err == nil {
			t.Fatal("could hardlink open file")
		}
		return nil
	}))
}

func TestJunction(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	broad(t, root)
	file := filepath.Join(outside, "auth.json")
	must(t, os.WriteFile(file, nil, 0600))
	link := filepath.Join(root, "junction")
	junction(t, link, outside)
	_, err := os.Stat(filepath.Join(link, "auth.json"))
	must(t, err)
	oldLink, oldDir, oldFile := security(t, link), security(t, outside), security(t, file)
	refused(t, Protect(link))
	refused(t, Protect(filepath.Join(link, "auth.json")))
	refused(t, ProtectTree(link, nil))
	refused(t, MkdirAll(filepath.Join(link, "sub", "private")))
	f, err := CreateTemp(link, "secret-*")
	if f != nil {
		f.Close()
		t.Fatal("created through a junction")
	}
	refused(t, err)
	f, err = CreatePrivateTemp(link, "secret-*")
	if f != nil {
		f.Close()
		t.Fatal("created through a junction")
	}
	refused(t, err)
	refused(t, ProtectTree(root, nil))
	if !bytes.Equal(oldLink, security(t, link)) || !bytes.Equal(oldDir, security(t, outside)) || !bytes.Equal(oldFile, security(t, file)) {
		t.Fatal("junction or its target changed")
	}
	entries, err := os.ReadDir(outside)
	must(t, err)
	if len(entries) != 1 {
		t.Fatal("created entries through junction")
	}
}

func TestSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(target, nil, 0600))
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
		t.Skip("creating a symlink requires privileges")
	} else {
		must(t, err)
	}
	before := security(t, target)
	refused(t, Protect(link))
	refused(t, ProtectTree(root, nil))
	if !bytes.Equal(before, security(t, target)) {
		t.Fatal("followed symlink")
	}
}

func TestHardlinkAndSiblings(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(outside, nil, 0600))
	link := filepath.Join(root, "a")
	must(t, os.Link(outside, link))
	sibling := filepath.Join(root, "z")
	must(t, os.WriteFile(sibling, nil, 0600))
	before := security(t, outside)
	refused(t, Protect(link))
	refused(t, ProtectTree(root, nil))
	if !bytes.Equal(before, security(t, outside)) {
		t.Fatal("modified hardlink")
	}
	checkACL(t, sibling, false, true, "")
}

func TestMissingChildIsPartialFailure(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "remove")
	must(t, os.WriteFile(child, nil, 0600))
	refused(t, ProtectTree(root, func(rel string) Mode {
		if rel == "remove" {
			must(t, os.Remove(child))
		}
		return Private
	}))
}
