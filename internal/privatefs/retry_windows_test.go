package privatefs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// Real Windows handles, with virtual time to check the combined allowance
// without depending on host scheduling or waiting through repeated timeouts.
func TestOperationRetryBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	synctest.Test(t, func(t *testing.T) {
		b := NewRetryBudget(t.Context())
		start := time.Now()
		for _, busy := range []string{dir, path} {
			h := handle(t, busy, deleteAccess)
			time.AfterFunc(500*time.Millisecond, func() {
				if err := syscall.CloseHandle(h); err != nil {
					t.Error(err)
				}
			})
			before := time.Now()
			must(t, b.ProtectFile(path))
			if elapsed := time.Since(before); elapsed < 500*time.Millisecond || elapsed > 600*time.Millisecond {
				t.Fatalf("unexpected wait %v", elapsed)
			}
		}
		reader, err := os.Open(path)
		must(t, err)
		defer reader.Close()
		refused(t, b.WritePrivateFileAtomic(path, []byte("blocked")))
		refused(t, b.WriteFileAtomic(path, nil))
		if elapsed := time.Since(start); elapsed != 2*time.Second {
			t.Fatalf("combined retry delay %v", elapsed)
		}
	})
	checkACL(t, path, false, true, "")
	checkACL(t, dir, true, true, "")
	data, err := os.ReadFile(path)
	must(t, err)
	entries, err := os.ReadDir(dir)
	must(t, err)
	if string(data) != "old" || len(entries) != 1 {
		t.Fatal("failed write left changes")
	}
}

func TestRetryCancellation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	reader, err := os.Open(path)
	must(t, err)
	defer reader.Close()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		time.AfterFunc(42*time.Millisecond, cancel)
		err := WriteFileAtomicContext(ctx, path, nil)
		if err != context.Canceled || time.Since(start) != 42*time.Millisecond {
			t.Fatalf("cancelled replace: %v after %v", err, time.Since(start))
		}
		if err := NewRetryBudget(ctx).MkdirAll(filepath.Join(dir, "new")); err != context.Canceled {
			t.Fatalf("cancelled mkdir: %v", err)
		}
	})
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != "file" {
		t.Fatal("cancelled write left changes")
	}
}

func TestNoRetryOnPermanentFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	must(t, os.WriteFile(path, nil, 0600))
	must(t, os.Chmod(path, 0400))
	defer os.Chmod(path, 0600)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		refused(t, WriteFileAtomic(path, nil))
		refused(t, WriteFileAtomic(dir, nil))
		if time.Since(start) != 0 {
			t.Fatal("waited on a permanent failure")
		}
	})
}

func TestRetryRevalidatesDestination(t *testing.T) {
	dir := t.TempDir()
	// The destination directory itself stays pinned against new links.
	alias := filepath.Join(t.TempDir(), "alias")
	path := filepath.Join(dir, "file")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	reader, err := os.Open(path)
	must(t, err)
	defer reader.Close()
	synctest.Test(t, func(t *testing.T) {
		time.AfterFunc(time.Millisecond, func() {
			if err := reader.Close(); err != nil {
				t.Error(err)
			}
			if err := os.Link(path, alias); err != nil {
				t.Error(err)
			}
		})
		start := time.Now()
		refused(t, WriteFileAtomic(path, []byte("new")))
		if time.Since(start) != 5*time.Millisecond {
			t.Fatal("expected one wait before rejecting a new hard link")
		}
	})
	data, err := os.ReadFile(path)
	must(t, err)
	if string(data) != "old" {
		t.Fatal("replaced a hard-linked destination")
	}
}

func TestRepairRetryBudget(t *testing.T) {
	dir := t.TempDir()
	for i := range 48 {
		path := filepath.Join(dir, fmt.Sprintf("busy-%02d", i))
		must(t, os.WriteFile(path, nil, 0600))
		defer syscall.CloseHandle(handle(t, path, deleteAccess))
	}
	safe := filepath.Join(dir, "safe")
	must(t, os.WriteFile(safe, nil, 0600))
	broad(t, safe)
	synctest.Test(t, func(t *testing.T) {
		b := NewRepairBudget(t.Context())
		time.Sleep(time.Minute) // Ordinary startup work consumes no retry time.
		start := time.Now()
		refused(t, b.ProtectFile(filepath.Join(dir, "busy-00")))
		if elapsed := time.Since(start); elapsed != 50*time.Millisecond {
			t.Fatalf("per-file delay %v", elapsed)
		}
		refused(t, b.ProtectMatchingFiles(dir, func(name string) bool { return name != "safe" }))
		if elapsed := time.Since(start); elapsed != 2*time.Second {
			t.Fatalf("total repair delay %v", elapsed)
		}
		refused(t, b.ProtectTree(dir, nil))
		checkACL(t, safe, false, true, "")
		broad(t, safe)
		refused(t, b.ProtectMatchingFiles(dir, func(string) bool { return true }))
		checkACL(t, safe, false, true, "")
		if time.Since(start) != 2*time.Second {
			t.Fatal("exhausted budget waited again")
		}
	})
}

func TestSecretRetryBudget(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		h := handle(t, dir, deleteAccess)
		start := time.Now()
		_, err := CreateSecret(dir, nil)
		refused(t, err)
		if time.Since(start) > 20*time.Millisecond {
			t.Fatal("long wait without explicit budget")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 42*time.Millisecond)
		defer cancel()
		if _, err := NewRetryBudget(ctx).CreateSecret(dir, nil); err != context.DeadlineExceeded {
			t.Fatalf("secret directory open: %v", err)
		}
		time.AfterFunc(500*time.Millisecond, func() {
			if err := syscall.CloseHandle(h); err != nil {
				t.Error(err)
			}
		})
		s, err := NewRetryBudget(t.Context()).CreateSecret(dir, []byte("fake"))
		must(t, err)
		defer s.Remove()
		checkACL(t, s.Path(), false, true, "")
		start = time.Now()
		refused(t, NewRepairBudget(t.Context()).SweepSecrets(dir, time.Now(), func() bool { return false }))
		if time.Since(start) != 0 {
			t.Fatal("waited on live delivery")
		}
		_, err = os.Stat(s.Path())
		must(t, err)
	})
}
