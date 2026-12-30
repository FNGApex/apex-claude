//go:build !windows

package shell

import (
	"os"
	"path/filepath"
	"testing"
)

func installTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInstallPathSymlinkHops(t *testing.T) {
	root := installTestDir(t)
	for _, name := range []string{"snap/bin", "usr/bin", "shared"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "usr/bin/snap"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"snap/bin/uv":      "/usr/bin/snap",
		"snap/bin/node":    "../../shared/hop",
		"shared/hop":       "../usr/bin/snap",
		"snap/bin/dotdot":  "../../shared/../usr/bin/snap",
		"snap/bin/loop":    "loop",
		"snap/bin/escape":  "../../../usr/bin/snap",
		"snap/bin/missing": "missing-target",
		"bin":              "usr/bin",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	tree := os.DirFS(root)
	for _, path := range []string{"/snap/bin/uv", "/snap/bin/node", "/snap/bin/dotdot", "/bin/snap", "/bin"} {
		if !walkInstallPath(tree, path, false) {
			t.Errorf("rejected trusted path %s", path)
		}
	}
	if !trustedManagedInstallPath(root, "snap/bin/node") || !trustedManagedInstallPath(root, "bin/snap") {
		t.Error("rejected contained relative link")
	}
	for _, path := range []string{"snap/bin/uv", "snap/bin/escape", "/usr/bin/snap", "../outside", "bin"} {
		if trustedManagedInstallPath(root, path) {
			t.Errorf("accepted unsafe managed path %s", path)
		}
	}
	if err := os.Chmod(filepath.Join(root, "shared"), 0777); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/snap/bin/node", "/snap/bin/dotdot", "/shared", "/snap/bin/loop", "/snap/bin/missing", "bin/snap", "/bin/../bin/snap"} {
		if walkInstallPath(tree, path, false) {
			t.Errorf("accepted unsafe path %s", path)
		}
	}
	if err := os.Chmod(filepath.Join(root, "usr/bin/snap"), 0720); err != nil {
		t.Fatal(err)
	}
	if walkInstallPath(tree, "/snap/bin/uv", false) {
		t.Error("accepted group-writable target")
	}
}
