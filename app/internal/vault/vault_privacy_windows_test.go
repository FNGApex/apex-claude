package vault

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"

	"apex/internal/privatefs"
)

func vaultDACL(t *testing.T, path string) []byte {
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

func TestVaultPrivacyReplacementDACL(t *testing.T) {
	dir := t.TempDir()
	rootBefore := vaultDACL(t, dir)
	control := filepath.Join(dir, "private")
	if err := os.WriteFile(control, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := privatefs.ProtectFile(control); err != nil {
		t.Fatal(err)
	}
	want := vaultDACL(t, control)
	store, err := NewStore(dir, NewMemoryKeyProvider())
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "vault.key.dpapi")
	for _, path := range []string{key, filepath.Join(dir, vaultFilename)} {
		if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(want, vaultDACL(t, path)) {
			t.Fatal("fixture already protected")
		}
	}
	for range 2 {
		if err := store.saveEncryptedLocked(); err != nil {
			t.Fatal(err)
		}
		if err := persistDPAPIKey(key, " dummy-encoded-key\r\n"); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(key); err != nil || string(data) != "dummy-encoded-key" {
			t.Fatal("DPAPI file format changed")
		}
		if !bytes.Equal(want, vaultDACL(t, key)) || !bytes.Equal(want, vaultDACL(t, filepath.Join(dir, vaultFilename))) {
			t.Fatal("vault replacement lost its private DACL")
		}
	}
	if !bytes.Equal(rootBefore, vaultDACL(t, dir)) {
		t.Fatal("vault write changed shared state root DACL")
	}
}
