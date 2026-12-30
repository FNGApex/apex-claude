package vault

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestVaultPrivacyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key := NewMemoryKeyProvider()
	store, err := NewStore(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.saveEncryptedLocked(); err != nil {
			t.Fatal(err)
		}
		if _, err := NewStore(dir, key); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(filepath.Join(dir, vaultFilename)); err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("wrong vault mode")
		}
	}
}

func TestVaultPrivacyWriteFailures(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, NewMemoryKeyProvider())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{vaultFilename, "vault.key.dpapi"} {
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if name == vaultFilename {
			err = store.saveEncryptedLocked()
		} else {
			err = persistDPAPIKey(path, "dummy-value")
			if !errors.Is(err, ErrKeyUnavailable) {
				t.Fatal("missing key failure")
			}
		}
		if err == nil || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "dummy-value") {
			t.Fatal("expected fixed write error")
		}
	}
}
