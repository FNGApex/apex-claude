package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"apex/internal/exit"
)

func touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIDsIgnoresUnrelatedNames(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"002.json", "010.json", "001.md", ".gitignore", "handoff.md", "per-ticket", "concurrent", "003.brief.md"} {
		touch(t, dir, n)
	}
	if err := os.Mkdir(filepath.Join(dir, "004"), 0o755); err != nil {
		t.Fatal(err)
	}
	ids, err := IDs(dir, ".json")
	if err != nil || !slices.Equal(ids, []int{2, 10}) {
		t.Fatalf("IDs = %v, %v; want [2 10]", ids, err)
	}
	if ids, err := IDs(filepath.Join(dir, "missing"), ".json"); err != nil || ids != nil {
		t.Fatalf("missing dir: %v, %v", ids, err)
	}
}

func TestIDsRejectsNonCanonical(t *testing.T) {
	for _, n := range []string{"0005.md", "000.md", "99999999999999999999.md"} {
		dir := t.TempDir()
		touch(t, dir, n)
		if _, err := IDs(dir, ".md"); !errors.Is(err, exit.Corrupt) {
			t.Errorf("%s: err = %v, want Corrupt", n, err)
		}
	}
	dir := t.TempDir()
	touch(t, dir, "1000.md")
	if ids, err := IDs(dir, ".md"); err != nil || !slices.Equal(ids, []int{1000}) {
		t.Errorf("1000.md: %v, %v", ids, err)
	}
}

func TestWriteLinkRefusesTakenName(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, "001.json", []byte("a"), os.Link); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, "001.json", []byte("b"), os.Link); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second link: err = %v, want ErrExist", err)
	}
	if err := Write(dir, "001.json", []byte("c"), os.Rename); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "001.json")); string(data) != "c" {
		t.Fatalf("content = %q, want c", data)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestWriteRetriesTransientPlaceErrorAndCleansTemp(t *testing.T) {
	origCheck := transientPlaceErr
	origSleep := placeRetrySleep
	t.Cleanup(func() {
		transientPlaceErr = origCheck
		placeRetrySleep = origSleep
	})
	transientPlaceErr = func(err error) bool { return errors.Is(err, os.ErrPermission) }
	sleeps := 0
	placeRetrySleep = func() { sleeps++ }

	dir := t.TempDir()
	attempts := 0
	err := Write(dir, "001.md", []byte("ok"), func(oldpath, newpath string) error {
		attempts++
		if attempts < 4 {
			return os.ErrPermission
		}
		return os.Rename(oldpath, newpath)
	})
	if err != nil {
		t.Fatalf("Write retry failed: %v", err)
	}
	if attempts != 4 || sleeps != 3 {
		t.Fatalf("attempts=%d sleeps=%d, want 4 and 3", attempts, sleeps)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "001.md"))
	if string(data) != "ok" {
		t.Fatalf("content = %q, want ok", data)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}

	// Exhausting retries returns error and removes temp file.
	dirFail := t.TempDir()
	attempts = 0
	sleeps = 0
	err = Write(dirFail, "002.md", []byte("fail"), func(oldpath, newpath string) error {
		attempts++
		return os.ErrPermission
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("exhausted err = %v, want ErrPermission", err)
	}
	if attempts != maxPlaceAttempts || sleeps != maxPlaceAttempts-1 {
		t.Fatalf("exhausted attempts=%d sleeps=%d, want %d and %d", attempts, sleeps, maxPlaceAttempts, maxPlaceAttempts-1)
	}
	entries, _ = os.ReadDir(dirFail)
	if len(entries) != 0 {
		t.Fatalf("temp files left behind on failure: %v", entries)
	}

	// Non-transient error does not retry.
	dirNonTransient := t.TempDir()
	attempts = 0
	err = Write(dirNonTransient, "003.md", []byte("x"), func(oldpath, newpath string) error {
		attempts++
		return os.ErrExist
	})
	if !errors.Is(err, os.ErrExist) || attempts != 1 {
		t.Fatalf("non-transient err=%v attempts=%d, want ErrExist and 1", err, attempts)
	}
	entries, _ = os.ReadDir(dirNonTransient)
	if len(entries) != 0 {
		t.Fatalf("temp files left behind on non-transient failure: %v", entries)
	}
}
