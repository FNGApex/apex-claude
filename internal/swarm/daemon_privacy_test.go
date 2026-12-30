package swarm

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestDaemonPrivacyWireFormat(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "state")
	path := filepath.Join(dir, "swarmd.json")
	info := DaemonInfo{
		PID: 42, URL: "http://127.0.0.1:42", Token: "fake-token", Version: "test",
		StartedAt: "2026-01-02T03:04:05Z", Capabilities: []string{"ping"},
	}
	const legacy = `{
  "pid": 42,
  "url": "http://127.0.0.1:42",
  "token": "fake-token",
  "version": "test",
  "startedAt": "2026-01-02T03:04:05Z",
  "capabilities": [
    "ping"
  ]
}
`
	if err := WriteDaemonInfo(dir, info); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != legacy {
		t.Fatal("discovery file differs from the legacy format")
	}
	if runtime.GOOS != "windows" {
		// Compare with an ordinary state directory under the same umask.
		ref := filepath.Join(t.TempDir(), "reference")
		if err := os.Mkdir(ref, 0755); err != nil {
			t.Fatal(err)
		}
		mode, err := os.Stat(ref)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.Stat(dir); err != nil || got.Mode().Perm() != mode.Mode().Perm() {
			t.Fatal("state directory mode changed")
		}
		if got, err := os.Stat(path); err != nil || got.Mode().Perm() != 0600 {
			t.Fatal("expected private discovery file")
		}
	}
	if err := WriteFileAtomic(path, []byte(legacy)); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadDaemonInfo(dir); err != nil || !reflect.DeepEqual(got, info) {
		t.Fatal("legacy discovery file did not round-trip")
	}
}

func TestDaemonPrivacyRejectHardlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, DaemonInfoPath(dir)); err != nil {
		t.Fatal(err)
	}
	if err := WriteDaemonInfo(dir, DaemonInfo{Token: "fake"}); err == nil {
		t.Fatal("accepted hardlinked discovery file")
	}
	if data, err := os.ReadFile(DaemonInfoPath(dir)); err != nil || string(data) != "original" {
		t.Fatal("hardlink changed")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("temporary discovery file left behind")
	}
}
