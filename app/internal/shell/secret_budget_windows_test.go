package shell

import (
	"context"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// A DELETE handle conflicts with the private directory open, which
// intentionally denies delete sharing. Keep all handles inside t.TempDir.
func holdSecretDir(t *testing.T, s *ParityService) *os.File {
	t.Helper()
	path, err := syscall.UTF16PtrFromString(s.secretDir())
	if err != nil {
		t.Fatal(err)
	}
	const deleteAccess = 0x10000
	h, err := syscall.CreateFile(path, deleteAccess, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal("failed to hold test directory")
	}
	return os.NewFile(uintptr(h), s.secretDir())
}

func TestSecretCreationBudget(t *testing.T) {
	for _, action := range []string{"release", "persistent", "cancel", "timeout", "revoke", "replace", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			m := &SessionManager{}
			if action == "replace" || action == "revoke" {
				if err := m.StartMCPBroker(); err != nil {
					t.Fatal(err)
				}
				defer m.broker.Close()
				if _, err := m.issueMCPServer("one"); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				s := NewParityService(dir, nil, nil)
				defer s.Shutdown()
				m.SetParityService(s)
				if action == "timeout" {
					s.secretTimeout = 200 * time.Millisecond
				}
				hold := holdSecretDir(t, s)
				defer hold.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				request := queueTestSecret(ctx, s, "first", "one")
				submit := make(chan error, 1)
				start := time.Now()
				go func() { submit <- s.SubmitSecret("first", "FAKE") }()
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				if len(submit) != 0 || len(request) != 0 || len(s.ListPendingSecrets()) != 1 {
					t.Fatal("approval did not wait for the directory")
				}
				if s.SubmitSecret("first", "OTHER") != errSecretNotFound || s.DenySecret("first", "") != errSecretNotFound {
					t.Fatal("duplicate resolution accepted")
				}
				other := queueTestSecret(t.Context(), s, "second", "two")
				if s.DenySecret("second", "declined") != nil || (<-other).result.Reason != "declined" || time.Since(start) != 100*time.Millisecond {
					t.Fatal("unrelated prompt blocked behind file creation")
				}

				want := errParityClosed
				elapsed := 100 * time.Millisecond
				switch action {
				case "release":
					time.Sleep(400 * time.Millisecond)
					if hold.Close() != nil || <-submit != nil {
						t.Fatal("approval failed after conflict cleared")
					}
					out := <-request
					if out.err != nil || !out.result.Approved || time.Since(start) > 600*time.Millisecond {
						t.Fatal("expected timely delivery after 500ms conflict")
					}
					checkSecretExists(t, out.result.FilePath, true)
					s.Shutdown()
					checkSecretDirEmpty(t, s)
					return
				case "persistent":
					want, elapsed = errSecretProtection, 2*time.Second
				case "cancel":
					cancel()
					want = context.Canceled
				case "timeout":
					want, elapsed = context.DeadlineExceeded, s.secretTimeout
				case "revoke":
					m.revokeMCPToken("one")
				case "replace":
					if _, err := m.issueMCPServer("one"); err != nil {
						t.Fatal("replacement failed")
					}
				case "shutdown":
					s.Shutdown()
				}
				err := <-submit
				out := <-request
				if out.err != want || out.result != (SecretDeliveryResult{}) || time.Since(start) != elapsed {
					t.Fatalf("unexpected resolution or delay after %v", time.Since(start))
				}
				if err != want && (err != errSecretNotFound || action == "persistent") {
					t.Fatal("unexpected submission error")
				}
				hold.Close()
				checkSecretDirEmpty(t, s)
			})
		})
	}
}

func TestSecretCreationLateDeleteRetry(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := NewParityService(dir, nil, nil)
		defer s.Shutdown()
		done := queueTestSecret(t.Context(), s, "first", "one")
		p := s.pendingSecrets["first"]
		file, err := s.createSecret(p.ctx, "FAKE")
		if err != nil {
			t.Fatal("failed to create test delivery")
		}
		reader, err := os.Open(file.Path())
		if err != nil {
			t.Fatal("failed to hold test delivery")
		}
		defer reader.Close()
		s.Shutdown()
		<-done
		s.secretMu.Lock()
		current := s.finishSecretLocked(p, file, nil)
		s.secretMu.Unlock()
		entry := s.ephemeralFiles[file.Path()]
		if current || entry == nil || !entry.expired || entry.retry == 0 {
			t.Fatal("late file lost cleanup retry")
		}
		reader.Close()
		time.Sleep(time.Second)
		checkSecretDirEmpty(t, s)
	})
}
