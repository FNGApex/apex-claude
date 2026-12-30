package swarm

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDaemonPrivacyDiscoveryWindows(t *testing.T) {
	dir := t.TempDir()
	path := DaemonInfoPath(dir)
	const data = `{"pid":1,"token":"private-fixture","url":"http://127.0.0.1:1"}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "redirect")
	if err := createTestDirLink(t, dir, link); err != nil {
		t.Fatal(err)
	}
	rejectDiscovery(t, link)
	if err := os.Link(path, filepath.Join(dir, "second")); err != nil {
		t.Fatal(err)
	}
	if info, err := ReadDaemonInfo(dir); err != nil || info.Token != "private-fixture" {
		t.Fatal("readable hard link unavailable")
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	release := func() {
		if h != syscall.InvalidHandle {
			syscall.CloseHandle(h)
			h = syscall.InvalidHandle
		}
	}
	defer release()
	rejectDiscovery(t, dir)
	done := make(chan struct{})
	time.AfterFunc(30*time.Millisecond, func() {
		release()
		close(done)
	})
	info, err := ReadDaemonInfo(dir)
	<-done
	if err != nil || info.Token != "private-fixture" {
		t.Fatal("discovery did not recover from a brief sharing conflict")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != data {
		t.Fatal("discovery file changed")
	}
}
