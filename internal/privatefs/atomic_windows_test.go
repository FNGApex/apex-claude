package privatefs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAtomicStateAndPrivateParent(t *testing.T) {
	dir := t.TempDir()
	broad(t, dir)
	before := security(t, dir)
	path := filepath.Join(dir, "state")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	broad(t, path)
	for _, s := range []string{"first", "second"} {
		must(t, WriteFileAtomic(path, []byte(s)))
		checkACL(t, path, false, true, "")
		data, err := os.ReadFile(path)
		must(t, err)
		if string(data) != s || !bytes.Equal(security(t, dir), before) {
			t.Fatal("replacement failed or root changed")
		}
	}
	child := filepath.Join(dir, "dedicated", "file")
	if err := WritePrivateFileAtomic(child, nil); err != os.ErrNotExist {
		t.Fatal("missing parent accepted")
	}
	must(t, WriteFileAtomic(child, nil))
	broad(t, filepath.Dir(child))
	must(t, WritePrivateFileAtomic(child, []byte("replacement")))
	checkACL(t, child, false, true, "")
	checkACL(t, filepath.Dir(child), true, true, "")
	if !bytes.Equal(security(t, dir), before) {
		t.Fatal("ancestor changed")
	}
}

func TestAtomicIfUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	write := NewRetryBudget(t.Context()).WritePrivateFileAtomicIfUnchanged
	empty := []byte{}
	if err := write(path, []byte("wrong"), empty); err != ErrFileChanged {
		t.Fatalf("missing file matched empty: %v", err)
	}
	must(t, write(path, empty, nil))
	if err := write(path, []byte("wrong"), nil); err != ErrFileChanged {
		t.Fatalf("empty file matched absent: %v", err)
	}
	long := bytes.Repeat([]byte("x"), (32<<10)+1)
	must(t, write(path, long, empty))
	different := bytes.Clone(long)
	different[len(long)-1] = 'y'
	for _, expected := range [][]byte{long[:len(long)-1], different, append(bytes.Clone(long), 'x')} {
		if err := write(path, []byte("wrong"), expected); err != ErrFileChanged {
			t.Fatalf("missed size or content mismatch: %v", err)
		}
	}
	must(t, write(path, []byte("final"), long))
	data, err := os.ReadFile(path)
	must(t, err)
	entries, err := os.ReadDir(dir)
	must(t, err)
	if string(data) != "final" || len(entries) != 1 {
		t.Fatal("wrong destination or leaked temporary file")
	}
	checkACL(t, path, false, true, "")
}

func TestAtomicRejectLinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	path := filepath.Join(outside, "file")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	j := filepath.Join(root, "junction")
	junction(t, j, outside)
	h := filepath.Join(root, "alias")
	must(t, os.Link(path, h))
	beforeDir, beforeFile := security(t, outside), security(t, path)
	refused(t, ProtectFile(outside))
	refused(t, ProtectFile(h))
	refused(t, ProtectMatchingFiles(j, func(string) bool {
		t.Fatal("enumerated a junction")
		return true
	}))
	for _, write := range []func(string, []byte) error{WriteFileAtomic, WritePrivateFileAtomic} {
		refused(t, write(filepath.Join(j, "file"), nil))
		refused(t, write(h, nil))
		refused(t, write(j, nil))
	}
	conditional := NewRetryBudget(t.Context()).WritePrivateFileAtomicIfUnchanged
	refused(t, conditional(filepath.Join(j, "file"), nil, []byte("old")))
	refused(t, conditional(h, nil, []byte("old")))
	entries, err := os.ReadDir(root)
	must(t, err)
	data, err := os.ReadFile(path)
	must(t, err)
	if len(entries) != 2 || string(data) != "old" || !bytes.Equal(beforeFile, security(t, path)) || !bytes.Equal(beforeDir, security(t, outside)) {
		t.Fatal("left temporary file or changed outside target")
	}
}

func TestAtomicSharingAndCleanup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shared")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	reader, err := os.Open(path)
	must(t, err)
	defer reader.Close()
	refused(t, WriteFileAtomic(path, []byte("blocked")))
	entries, err := os.ReadDir(dir)
	must(t, err)
	data, err := os.ReadFile(path)
	must(t, err)
	if len(entries) != 1 || string(data) != "old" {
		t.Fatal("left temporary file or changed existing file")
	}
	done := make(chan error, 1)
	go func() { done <- WriteFileAtomic(path, []byte("new")) }()
	defer func() {
		if done != nil {
			<-done
		}
	}()
	for i := 0; ; i++ {
		entries, err = os.ReadDir(dir)
		must(t, err)
		if len(entries) == 2 {
			break
		}
		if i > 100 {
			t.Fatal("no pending temporary file")
		}
		time.Sleep(time.Millisecond)
	}
	tmp := filepath.Join(dir, entries[0].Name())
	checkACL(t, tmp, false, true, "")
	if os.Rename(tmp, tmp+".moved") == nil || os.Link(tmp, tmp+".alias") == nil {
		t.Fatal("temp file not pinned")
	}
	// Keep a readable destination open past the former 300 ms retry loop.
	time.Sleep(500 * time.Millisecond)
	must(t, reader.Close())
	err = <-done
	done = nil
	must(t, err)
	checkACL(t, path, false, true, "")
}
