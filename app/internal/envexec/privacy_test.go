package envexec

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"apex/app/internal/vault"
)

func mustPrivacy(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSweepStaleTempDirOwnership(t *testing.T) {
	state := t.TempDir()
	mc, err := MaterializeCredential(state, vault.EnvCredentialMaterial{Kind: vault.KindPassword, Password: "dummy"})
	mustPrivacy(t, err)
	defer mc.Cleanup()
	root := filepath.Dir(mc.dir)
	old := time.Now().Add(-48 * time.Hour)
	mustPrivacy(t, os.Chtimes(mc.dir, old, old))
	recent := filepath.Join(root, strings.Repeat("a", 32))
	unknown := filepath.Join(root, "apex-env-invalid-nonce")
	dead := filepath.Join(root, "apex-env-2147483647-nonce")
	for _, path := range []string{recent, unknown, dead} {
		mustPrivacy(t, os.Mkdir(path, 0700))
		mustPrivacy(t, os.WriteFile(filepath.Join(path, "pass"), []byte("dummy"), 0600))
	}
	mustPrivacy(t, os.Chtimes(unknown, old, old))
	ZeroAndRemoveAll(dead)
	if _, err := os.Stat(filepath.Join(dead, "pass")); err != nil {
		t.Fatal("owner cleanup removed another process's files")
	}
	m := NewManagerWithRunner(state, nil, nil, newFakeRunner(), runtime.GOOS)
	m.Shutdown()
	for _, path := range []string{recent, unknown, mc.dir} {
		entries, err := os.ReadDir(path)
		mustPrivacy(t, err)
		if len(entries) == 0 {
			t.Fatal("removed active, ambiguous or recent credentials")
		}
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("missing process was not swept: %v", err)
	}
}

func TestEnvPrivacyRejectUnsafeParent(t *testing.T) {
	state := t.TempDir()
	root := filepath.Join(state, tmpEnvDirName)
	mustPrivacy(t, os.WriteFile(root, []byte("untouched"), 0600))
	_, err := MaterializeCredential(state, vault.EnvCredentialMaterial{Kind: vault.KindPassword, Password: "dummy"})
	if err != errCredentialPrivacy {
		t.Fatalf("wanted fixed privacy error, got %v", err)
	}
	content, err := os.ReadFile(root)
	mustPrivacy(t, err)
	if string(content) != "untouched" {
		t.Fatal("overwrote existing file")
	}
}

func TestEnvPrivacyCleanupRejectsHardLinks(t *testing.T) {
	state := t.TempDir()
	dir, err := createTempEnvDir(state)
	mustPrivacy(t, err)
	target := filepath.Join(state, "outside")
	mustPrivacy(t, os.WriteFile(target, []byte("untouched"), 0600))
	mustPrivacy(t, os.Link(target, filepath.Join(dir, "pass")))
	ZeroAndRemoveAll(dir)
	content, err := os.ReadFile(target)
	mustPrivacy(t, err)
	if string(content) != "untouched" {
		t.Fatal("wiped external hard link target")
	}
}

func TestEnvPrivacyRejectLinkedRoot(t *testing.T) {
	state := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(state, tmpEnvDirName)); err != nil {
		t.Skip(err)
	}
	name := envDirPrefix() + "nonce"
	mustPrivacy(t, os.Mkdir(filepath.Join(target, name), 0700))
	pass := filepath.Join(target, name, "pass")
	mustPrivacy(t, os.WriteFile(pass, []byte("untouched"), 0600))
	SweepStaleTempDir(state)
	ZeroAndRemoveAll(filepath.Join(state, tmpEnvDirName, name))
	_, err := MaterializeCredential(state, vault.EnvCredentialMaterial{Kind: vault.KindPassword, Password: "dummy"})
	if err != errCredentialPrivacy {
		t.Fatalf("linked root accepted or error exposed: %v", err)
	}
	data, err := os.ReadFile(pass)
	mustPrivacy(t, err)
	if string(data) != "untouched" {
		t.Fatal("wiped through link")
	}
}

func TestEnvPrivacyRejectPublicParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	state := t.TempDir()
	root := filepath.Join(state, tmpEnvDirName)
	mustPrivacy(t, os.Mkdir(root, 0700))
	mustPrivacy(t, os.Chmod(root, 0755))
	if _, err := createTempEnvDir(state); err != errCredentialPrivacy {
		t.Fatal("accepted public parent")
	}
}
