package privatefs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSecretDACLAndLockedLegacy(t *testing.T) {
	dir := t.TempDir()
	broad(t, dir)
	legacy := filepath.Join(dir, "secret-456.tmp")
	must(t, os.WriteFile(legacy, []byte("FAKE"), 0600))
	broad(t, legacy)
	must(t, SweepSecrets(dir, time.Now(), func() bool { return true }))
	checkACL(t, dir, true, true, "")
	checkACL(t, legacy, false, true, "")
	s, err := CreateSecret(dir, []byte("FAKE"))
	must(t, err)
	checkACL(t, s.Path(), false, true, "")
	must(t, s.Remove())
	broad(t, legacy)
	locked, err := os.Open(legacy)
	must(t, err)
	if SweepSecrets(dir, time.Now().Add(48*time.Hour), func() bool { return false }) == nil {
		t.Fatal("expected sharing violation")
	}
	checkACL(t, legacy, false, true, "")
	_, err = os.Stat(legacy)
	must(t, err)
	must(t, locked.Close())
	must(t, SweepSecrets(dir, time.Now().Add(48*time.Hour), func() bool { return false }))
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("unlocked legacy file survived")
	}
}

func TestSecretRejectsJunction(t *testing.T) {
	outside := t.TempDir()
	link := filepath.Join(t.TempDir(), "ephemeral-secrets")
	junction(t, link, outside)
	before := security(t, outside)
	_, err := CreateSecret(link, []byte("FAKE"))
	refused(t, err)
	refused(t, SweepSecrets(link, time.Now(), func() bool { return false }))
	entries, err := os.ReadDir(outside)
	must(t, err)
	if len(entries) != 0 || !bytes.Equal(before, security(t, outside)) {
		t.Fatal("junction target changed")
	}
}
