package envexec

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"apex/internal/privatefs"
)

func fileDACL(t *testing.T, path string) []byte {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	var size uint32
	buf := make([]byte, 65536)
	get := syscall.NewLazyDLL("advapi32.dll").NewProc("GetFileSecurityW")
	ok, _, err := get.Call(uintptr(unsafe.Pointer(name)), 4, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		t.Fatal(err)
	}
	return buf[:size]
}

func TestPinnedHostKeyPrivacy(t *testing.T) {
	state := t.TempDir()
	dir, err := createTempEnvDir(state)
	mustPrivacy(t, err)
	defer ZeroAndRemoveAll(dir)
	control := filepath.Join(state, "private")
	mustPrivacy(t, privatefs.WriteFileAtomic(control, nil))
	legacy := filepath.Join(dir, "pinned_known_hosts")
	mustPrivacy(t, os.WriteFile(legacy, []byte("untouched"), 0600))

	key := []byte("fake-wire-key")
	sum := sha256.Sum256(key)
	fp := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
	line := "example.invalid ssh-ed25519 " + base64.StdEncoding.EncodeToString(key) + "\n"
	runner := newFakeRunner()
	runner.handler = func(string, []string, []string) (ExecResult, error) {
		return ExecResult{Stdout: line}, nil
	}
	m := NewManagerWithRunner(state, nil, nil, runner, "windows")
	var previous string
	for range 2 {
		path, err := m.pinHostKey(t.Context(), "example.invalid", 22, fp, dir)
		mustPrivacy(t, err)
		if path == previous || filepath.Dir(path) != dir || !strings.HasPrefix(filepath.Base(path), "pinned_known_hosts-") {
			t.Fatal("expected unique pinned host file")
		}
		previous = path
		data, err := os.ReadFile(path)
		mustPrivacy(t, err)
		if string(data) != line || !bytes.Equal(fileDACL(t, control), fileDACL(t, path)) {
			t.Fatal("unexpected pinned file contents or DACL")
		}
	}
	if data, err := os.ReadFile(legacy); err != nil || string(data) != "untouched" {
		t.Fatal("overwrote legacy pinned file")
	}
}
