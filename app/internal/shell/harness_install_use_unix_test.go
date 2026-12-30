//go:build !windows

package shell

import (
	"os"
	"testing"
)

func createDelegatedFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0720); err != nil {
		t.Fatal(err)
	}
}
