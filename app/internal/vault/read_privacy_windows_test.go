package vault

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestVaultReadPrivacyMissingKey(t *testing.T) {
	dir := t.TempDir()
	if _, found, err := readDPAPIKey(dir); err != nil || found {
		t.Fatal("new vault could not initialize")
	}
	if err := os.WriteFile(filepath.Join(dir, vaultFilename), []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readDPAPIKey(dir); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatal("allowed key creation beside existing ciphertext")
	}
}

func TestVaultReadPrivacy(t *testing.T) {
	for _, name := range []string{"vault.key.dpapi", vaultFilename} {
		for _, mode := range []string{"hardlink", "unreadable", "symlink", "junction"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, name)
				target := filepath.Join(t.TempDir(), name)
				key := bytes.Repeat([]byte{1}, vaultKeySize)
				contents := []byte("ZmFrZQ==")
				if name == vaultFilename {
					var err error
					contents, err = encryptEnvelope(key, []byte(`{"version":1,"credentials":[{"id":"fixture"}]}`))
					if err != nil {
						t.Fatal(err)
					}
				}
				if mode == "unreadable" {
					target = path
				}
				if err := os.WriteFile(target, contents, 0600); err != nil {
					t.Fatal(err)
				}
				unlock := func() {}
				switch mode {
				case "hardlink":
					if err := os.Link(target, path); err != nil {
						t.Fatal(err)
					}
				case "junction":
					// Existing valid bytes beneath a linked parent must not
					// be read, even when file symlink privileges are absent.
					dir = filepath.Join(dir, "junction")
					if err := exec.Command("cmd", "/d", "/c", "mklink", "/J", dir, filepath.Dir(target)).Run(); err != nil {
						t.Fatal(err)
					}
				case "unreadable":
					ptr, err := syscall.UTF16PtrFromString(path)
					if err != nil {
						t.Fatal(err)
					}
					h, err := syscall.CreateFile(ptr, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
					if err != nil {
						t.Fatal(err)
					}
					unlock = func() {
						if h != syscall.InvalidHandle {
							syscall.CloseHandle(h)
							h = syscall.InvalidHandle
						}
					}
					t.Cleanup(unlock)
				case "symlink":
					if err := os.Symlink(target, path); errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
						t.Skip("symlink privilege unavailable")
					} else if err != nil {
						t.Fatal(err)
					}
				}
				if name == vaultFilename {
					provider := &MemoryKeyProvider{}
					if mode == "hardlink" {
						provider.key = key
					}
					store, err := NewStore(dir, provider)
					if mode == "hardlink" {
						if err != nil || store.Status().CredentialCount != 1 {
							t.Fatal("lost existing credential")
						}
					} else if store != nil || err == nil || strings.Contains(err.Error(), dir) || provider.key != nil {
						t.Fatal("failed vault read should stop before key acquisition")
					}
				} else {
					// Stop before any OS provider call. Only a missing key with
					// no existing vault may enter the generation branch.
					data, found, err := readDPAPIKey(dir)
					if mode == "hardlink" {
						if err != nil || !found || !bytes.Equal(data, contents) {
							t.Fatal("encoded key changed")
						}
					} else if data != nil || found || !errors.Is(err, ErrKeyUnavailable) || strings.Contains(err.Error(), dir) {
						t.Fatal("failed key read treated as usable or missing")
					}
				}
				unlock()
				if after, err := os.ReadFile(target); err != nil || !bytes.Equal(after, contents) {
					t.Fatal("fixture changed")
				}
				if mode == "symlink" {
					if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
						t.Fatal("replaced link")
					}
				}
				if mode == "junction" {
					if _, err := os.Readlink(dir); err != nil {
						t.Fatal("replaced junction")
					}
				}
			})
		}
	}
}
