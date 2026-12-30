package privatefs

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSecretLockAndCrashRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ephemeral-secrets")
	s, err := CreateSecret(dir, []byte("FAKE"))
	if err != nil {
		t.Fatal(err)
	}
	if !currentSecret.MatchString(filepath.Base(s.Path())) {
		t.Fatal("unrecognized secret name")
	}
	for path, mode := range map[string]os.FileMode{dir: 0700, s.Path(): 0600} {
		info, err := os.Stat(path)
		if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != mode {
			t.Fatal("wrong mode")
		}
	}
	sweep := func() { _ = SweepSecrets(dir, time.Now().Add(48*time.Hour), func() bool { return false }) }
	sweep()
	if data, err := os.ReadFile(s.Path()); err != nil || string(data) != "FAKE" {
		t.Fatal("sweep touched a live secret")
	}
	// Simulate process death by releasing the actual OS lock without cleanup.
	if err := s.file.Close(); err != nil {
		t.Fatal(err)
	}
	if s.parent != nil {
		s.parent.Close()
	}
	sweep()
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Fatal("crash file survived")
	}
}

func TestSecretLegacySweep(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, age := range map[string]time.Duration{
		"secret-0.tmp": 25 * time.Hour, "secret-123.tmp": time.Hour, "secret-42.tmp": -time.Hour,
		"secret-1.tmp.bak": 48 * time.Hour, "secret-1a.tmp": 48 * time.Hour, "secret-v2-AB.tmp": 48 * time.Hour,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("FAKE"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	for _, live := range []bool{true, false} {
		if err := SweepSecrets(dir, now, func() bool { return live }); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]bool{"secret-0.tmp": false, "secret-123.tmp": true, "secret-42.tmp": live, "secret-1.tmp.bak": true, "secret-1a.tmp": true, "secret-v2-AB.tmp": true} {
			info, err := os.Stat(filepath.Join(dir, name))
			if want && err != nil || !want && !os.IsNotExist(err) {
				t.Errorf("legacy policy mismatch for %s", name)
			}
			if err == nil && runtime.GOOS != "windows" && legacySecret.MatchString(name) && info.Mode().Perm() != 0600 {
				t.Fatal("legacy file exposed")
			}
		}
	}
}

func TestSecretSweepRejectsLinksAndDirectories(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("unchanged"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, filepath.Join(dir, "secret-1.tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "secret-2.tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "secret-3.tmp")); err != nil && runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	if err := SweepSecrets(dir, time.Now(), func() bool { return false }); err == nil {
		t.Fatal("links accepted")
	}
	for _, name := range []string{"secret-1.tmp", "secret-2.tmp"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			t.Fatal("link or directory removed")
		}
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "unchanged" {
		t.Fatal("target changed")
	}
}

func TestSecretRejectsReplacement(t *testing.T) {
	s, err := CreateSecret(filepath.Join(t.TempDir(), "private"), []byte("FAKE"))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a replacement between unlocking and a retry. Keep the old
	// inode allocated so identity comparison is independent of ID reuse.
	if runtime.GOOS == "windows" {
		s.file.Close()
	}
	defer s.file.Close()
	if err := os.Rename(s.Path(), s.Path()+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path(), []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.Remove() != ErrSecretReplaced {
		t.Fatal("replacement accepted")
	}
	if data, err := os.ReadFile(s.Path()); err != nil || string(data) != "unchanged" {
		t.Fatal("replacement changed")
	}
}
