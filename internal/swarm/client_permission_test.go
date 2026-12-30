package swarm

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

func TestEnsureDaemonPermissionDenied(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantStarts int
	}{
		{"before launch", 0},
		{"while waiting for readiness", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reads, starts := 0, 0
			read := func(path string) ([]byte, error) {
				if path != DaemonInfoPath(dir) {
					t.Fatal("unexpected discovery path")
				}
				reads++
				if reads > tc.wantStarts+1 {
					t.Fatal("retried discovery after permission denial")
				}
				if tc.wantStarts == 1 && reads == 1 {
					return nil, os.ErrNotExist
				}
				return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
			}
			start := func(*exec.Cmd) error {
				starts++
				return nil
			}
			client, info, err := ensureDaemon(t.Context(), dir, filepath.Join(dir, "fake-swarmd"), read, start)
			if starts != tc.wantStarts || reads != tc.wantStarts+1 {
				t.Fatalf("reads=%d starts=%d, want %d and %d", reads, starts, tc.wantStarts+1, tc.wantStarts)
			}
			if client != nil || !reflect.DeepEqual(info, DaemonInfo{}) {
				t.Fatal("returned daemon data after denied discovery")
			}
			if !errors.Is(err, os.ErrPermission) || err.Error() != "cannot read swarmd.json: permission denied" {
				t.Fatalf("got %v, want fixed permission error", err)
			}
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				t.Fatal("permission error retained private path")
			}
		})
	}
}
