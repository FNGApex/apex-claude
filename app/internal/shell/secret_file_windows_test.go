package shell

import (
	"io"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestSecretWindowsReaderRetries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		share uint32
	}{
		{"read-only sharing at expiry", syscall.FILE_SHARE_READ}, // File.ReadAllText
		{"exclusive at shutdown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s := NewParityService(dir, nil, nil)
				defer s.Shutdown()
				path := testSecretPath(t, s, "one")
				name, err := syscall.UTF16PtrFromString(path)
				if err != nil {
					t.Fatal(err)
				}
				h, err := syscall.CreateFile(name, syscall.GENERIC_READ, tc.share, nil, syscall.OPEN_EXISTING, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				reader := os.NewFile(uintptr(h), path)
				defer reader.Close()
				if data, err := io.ReadAll(reader); err != nil || string(data) != "FAKE" {
					t.Fatal("ordinary reader could not read the delivery")
				}
				if tc.share == 0 {
					s.Shutdown()
				} else {
					time.Sleep(15 * time.Minute)
				}
				time.Sleep(500 * time.Millisecond)
				synctest.Wait()
				entry := s.ephemeralFiles[path]
				if entry == nil || !entry.expired || entry.retry < 200*time.Millisecond {
					t.Fatal("blocked deletion was not retried")
				}
				if files, err := os.ReadDir(s.secretDir()); err != nil || len(files) != 2 {
					t.Fatal("lost file or companion during retry")
				}
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if files, err := os.ReadDir(s.secretDir()); err != nil || len(files) != 0 || len(s.ephemeralFiles) != 0 {
					t.Fatal("delivery survived reader close and retry")
				}
			})
		})
	}
}
