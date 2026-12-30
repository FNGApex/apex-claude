package privatefs

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestRetrySharingBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	must(t, os.WriteFile(path, nil, 0600))
	reader, err := os.Open(path)
	must(t, err)
	defer reader.Close()
	synctest.Test(t, func(t *testing.T) {
		b := NewRetryBudget(t.Context())
		start := time.Now()
		h := handle(t, dir, deleteAccess)
		time.AfterFunc(500*time.Millisecond, func() {
			if err := syscall.CloseHandle(h); err != nil {
				t.Error(err)
			}
		})
		must(t, b.ProtectFile(path))
		if time.Since(start) < 500*time.Millisecond {
			t.Fatal("ancestor did not conflict")
		}
		remove := func() error { return os.Remove(path) }
		if err := b.RetrySharing(remove); err != errProtect || time.Since(start) != 2*time.Second {
			t.Fatalf("unexpected combined wait %v or error %v", time.Since(start), err)
		}
		must(t, reader.Close())
		must(t, b.RetrySharing(remove))
		if err := b.RetrySharing(remove); err != os.ErrNotExist {
			t.Fatal("lost missing-file error or exposed path")
		}
	})
}

func TestRetrySharingStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		b := NewRetryBudget(ctx)
		start := time.Now()
		if err := b.RetrySharing(func() error { return syscall.ERROR_ACCESS_DENIED }); err != os.ErrPermission || time.Since(start) != 0 {
			t.Fatal("retried or misreported access denial")
		}
		time.AfterFunc(42*time.Millisecond, cancel)
		err := b.RetrySharing(func() error {
			return &os.PathError{Op: "open", Path: "private", Err: syscall.Errno(32)}
		})
		if err != context.Canceled || time.Since(start) != 42*time.Millisecond {
			t.Fatalf("cancellation after %v: %v", time.Since(start), err)
		}
		if err := b.RetrySharing(func() error { t.Fatal("attempt after cancellation"); return nil }); err != context.Canceled {
			t.Fatal("lost cancellation")
		}
	})
}
