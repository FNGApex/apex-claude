//go:build !windows

package privatefs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestSecretRejectsSymlinkParentAndFIFO(t *testing.T) {
	dir := t.TempDir()
	target := t.TempDir()
	link := filepath.Join(dir, "ephemeral-secrets")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateSecret(link, []byte("FAKE")); err == nil {
		t.Fatal("accepted symlink directory")
	}
	if _, err := CreateSecret(filepath.Join(link, "child"), []byte("FAKE")); err == nil {
		t.Fatal("accepted symlink ancestor")
	}
	if files, err := os.ReadDir(target); err != nil || len(files) != 0 {
		t.Fatal("wrote through symlink")
	}
	pipe := filepath.Join(dir, "secret-123.tmp")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	if SweepSecrets(dir, time.Now().Add(48*time.Hour), func() bool { return false }) == nil {
		t.Fatal("accepted FIFO")
	}
	if info, err := os.Lstat(pipe); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("FIFO removed")
	}
}

func TestSecretRemovalUsesPinnedParent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ephemeral-secrets")
	s, err := CreateSecret(dir, []byte("FAKE"))
	if err != nil {
		t.Fatal(err)
	}
	moved := dir + ".moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path(), []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(s.Path()); err != nil || string(data) != "unchanged" {
		t.Fatal("parent replacement changed")
	}
	if files, err := os.ReadDir(moved); err != nil || len(files) != 0 {
		t.Fatal("original secret survived")
	}
}

func TestSecretExpiryWithOpenReader(t *testing.T) {
	dir := t.TempDir()
	s, err := CreateSecret(dir, []byte("FAKE"))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	alias := filepath.Join(dir, "alias")
	if err := os.Link(s.Path(), alias); err != nil {
		t.Fatal(err)
	}
	if s.Remove() == nil {
		t.Fatal("accepted hardlink")
	}
	if data, err := os.ReadFile(alias); err != nil || string(data) != "FAKE" {
		t.Fatal("truncated linked file")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(); err != nil {
		t.Fatal(err)
	}
	if info, err := reader.Stat(); err != nil || info.Size() != 0 {
		t.Fatal("expired bytes accessible through open reader")
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Fatal("expired name survived")
	}
}
