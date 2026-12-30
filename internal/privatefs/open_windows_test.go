package privatefs

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestAncestorSharing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repair func(string) error
		dir    bool
	}{
		{"open", ProtectFile, false},
		{"openIf", MkdirAll, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			path := filepath.Join(parent, "leaf")
			if tc.dir {
				must(t, os.Mkdir(path, 0700))
			} else {
				must(t, os.WriteFile(path, nil, 0600))
			}
			broad(t, path)
			before := security(t, path)

			// DELETE access conflicts with the required read-only sharing.
			// Virtual time lets us release it during the first retry sleep.
			synctest.Test(t, func(t *testing.T) {
				h := handle(t, parent, deleteAccess)
				start := time.Now()
				err := tc.repair(path)
				must(t, syscall.CloseHandle(h))
				refused(t, err)
				if elapsed := time.Since(start); elapsed <= 0 || elapsed > 100*time.Millisecond {
					t.Fatalf("unexpected retry delay %v", elapsed)
				}
				if !bytes.Equal(before, security(t, path)) {
					t.Fatal("changed the leaf while its parent was busy")
				}

				h = handle(t, parent, deleteAccess)
				release := time.AfterFunc(time.Millisecond, func() {
					if err := syscall.CloseHandle(h); err != nil {
						t.Error(err)
					}
				})
				err = tc.repair(path)
				if release.Stop() {
					must(t, syscall.CloseHandle(h))
					t.Fatal("repair returned before the parent was released")
				}
				must(t, err)
			})
			checkACL(t, path, tc.dir, true, "")
		})
	}
}
