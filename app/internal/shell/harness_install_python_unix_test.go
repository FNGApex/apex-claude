//go:build !windows

package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHarnessInstallVibeInterpreterLinks(t *testing.T) {
	root := installTestDir(t)
	dir := filepath.Join(root, "vibe")
	bin := filepath.Join(dir, "venv", "bin")
	shared := filepath.Join(root, "shared")
	for _, path := range []string{bin, shared} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	python := filepath.Join(bin, "python")
	server := filepath.Join(bin, "vibe-app-server")
	if err := os.WriteFile(server, []byte("#!"+python+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	target := mockTool(t, root, "python3")
	if err := os.Symlink("../python3", filepath.Join(shared, "hop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../shared/hop", python); err != nil {
		t.Fatal(err)
	}
	// Model a trusted host root without trusting the system temp directory.
	tree := os.DirFS(root)
	trusted := func(path string) bool {
		rel, ok := strings.CutPrefix(path, root+"/")
		return ok && walkInstallPath(tree, "/"+rel, false)
	}
	if !trustedVibeInterpreter(dir, trusted) {
		t.Fatal("rejected trusted external Python")
	}
	if err := os.Chmod(target, 0600); err != nil {
		t.Fatal(err)
	}
	if trustedVibeInterpreter(dir, trusted) {
		t.Fatal("accepted non-executable Python")
	}
	if err := os.Chmod(target, 0700); err != nil {
		t.Fatal(err)
	}
	// Only the intermediate parent changes. The launcher and Python file
	// are still private regular executables.
	if err := os.Chmod(shared, 0777); err != nil {
		t.Fatal(err)
	}
	if trustedVibeInterpreter(dir, trusted) || validateVibeInterpreter(dir) {
		t.Fatal("accepted a replaceable Python link")
	}
}
