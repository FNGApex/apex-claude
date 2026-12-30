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
	checkACL(t, s.lock.Name(), false, true, "")
	if info, err := s.lock.Stat(); err != nil || info.Size() != 0 || !secretLock.MatchString(filepath.Base(s.lock.Name())) {
		t.Fatal("expected an empty companion")
	}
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

func sweepTestSecrets(dir string) error {
	return SweepSecrets(dir, time.Now().Add(48*time.Hour), func() bool { return false })
}

func TestSecretCreationCrashWindows(t *testing.T) {
	dir := t.TempDir()
	// A creator dying before companion creation can only leave an empty file.
	stub, err := CreatePrivateTemp(dir, "secret-v3-*.new")
	must(t, err)
	_ = sweepTestSecrets(dir)
	_, err = os.Stat(stub.Name())
	must(t, err)
	must(t, stub.Close())
	must(t, sweepTestSecrets(dir))
	if _, err := os.Stat(stub.Name()); !os.IsNotExist(err) {
		t.Fatal("unclaimed stub survived")
	}

	// Even an empty live delivery must survive a stale directory listing.
	s, err := CreateSecret(dir, nil)
	must(t, err)
	defer s.lock.Close()
	must(t, withSecretDir(dir, func(root *secretDir) error {
		return sweepCompanions(root, []string{filepath.Base(s.Path())})
	}))
	_, err = os.Stat(s.Path())
	must(t, err)
	must(t, s.lock.Close())
	must(t, sweepTestSecrets(dir))
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("empty crash pair survived")
	}
}

func TestSecretOrphanLockAndV2Windows(t *testing.T) {
	dir := t.TempDir()
	s, err := CreateSecret(dir, []byte("FAKE"))
	must(t, err)
	defer s.lock.Close()
	must(t, os.Remove(s.Path()))
	v2, err := CreatePrivateTemp(dir, "secret-v2-*.tmp")
	must(t, err)
	defer v2.Close()
	_, err = v2.WriteString("FAKE")
	must(t, err)
	_ = sweepTestSecrets(dir)
	for _, path := range []string{v2.Name(), s.lock.Name()} {
		_, err := os.Stat(path)
		must(t, err)
	}
	must(t, v2.Close())
	must(t, s.lock.Close())
	must(t, sweepTestSecrets(dir))
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("orphan companion or stale v2 survived")
	}
}

func TestSecretCrashSweepRejectsReplacement(t *testing.T) {
	dir := t.TempDir()
	s, err := CreateSecret(dir, []byte("FAKE"))
	must(t, err)
	must(t, s.lock.Close())
	must(t, os.Rename(s.Path(), s.Path()+".moved"))
	must(t, os.WriteFile(s.Path(), nil, 0600))
	must(t, ProtectFile(s.Path()))
	before := security(t, s.Path())
	must(t, sweepTestSecrets(dir))
	must(t, sweepTestSecrets(dir))
	if data, err := os.ReadFile(s.Path()); err != nil || len(data) != 0 || !bytes.Equal(before, security(t, s.Path())) {
		t.Fatal("replacement modified")
	}
	if _, err := os.Stat(s.lock.Name()); !os.IsNotExist(err) {
		t.Fatal("orphan lock survived")
	}
}

func TestSecretCompanionLinks(t *testing.T) {
	for _, kind := range []string{"data link", "lock link", "junction", "nonempty lock"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			s, err := CreateSecret(dir, []byte("FAKE"))
			must(t, err)
			must(t, s.lock.Close())
			path := s.lock.Name()
			if kind == "data link" {
				path = s.Path()
			}
			switch kind {
			case "junction":
				must(t, os.Remove(path))
				junction(t, path, t.TempDir())
			case "nonempty lock":
				must(t, os.WriteFile(path, []byte("unchanged"), 0600))
			default:
				must(t, os.Link(path, filepath.Join(t.TempDir(), "alias")))
			}
			refused(t, sweepTestSecrets(dir))
			if data, err := os.ReadFile(s.Path()); err != nil || string(data) != "FAKE" {
				t.Fatal("data touched despite unsafe pair")
			}
			if _, err := os.Lstat(s.lock.Name()); err != nil {
				t.Fatal("companion removed despite unsafe pair")
			}
		})
	}
}

func TestSecretRetryRejectsReplacement(t *testing.T) {
	dir := t.TempDir()
	s, err := CreateSecret(dir, []byte("FAKE"))
	must(t, err)
	defer s.lock.Close()
	reader, err := os.Open(s.Path())
	must(t, err)
	refused(t, s.Remove())
	must(t, reader.Close())
	must(t, os.Rename(s.Path(), s.Path()+".moved"))
	must(t, os.WriteFile(s.Path(), []byte("unchanged"), 0600))
	// Deny delete but permit write, forcing the fallback truncation path.
	replacement, err := os.Open(s.Path())
	must(t, err)
	defer replacement.Close()
	if s.Remove() != ErrSecretReplaced {
		t.Fatal("retry accepted a replacement")
	}
	if data, err := os.ReadFile(s.Path()); err != nil || string(data) != "unchanged" {
		t.Fatal("retry truncated a replacement")
	}
	if _, err := os.Stat(s.lock.Name()); !os.IsNotExist(err) {
		t.Fatal("terminal retry left its companion")
	}
}
