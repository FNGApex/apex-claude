//go:build !windows

package shell

import (
	"os"
	"path/filepath"
	"strings"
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

func TestHarnessInstallLateExecutableLink(t *testing.T) {
	for _, tc := range []struct{ installer, name, initial string }{
		{"npm", "node", "dangling"},
		{"npm", "node", "nonexec"},
		{"sh", "bash", "dangling"},
		{"sh", "curl", "dangling"},
	} {
		t.Run(tc.name+"/"+tc.initial, func(t *testing.T) {
			root := installTestDir(t)
			early := filepath.Join(root, "early")
			good := filepath.Join(root, "good")
			shared := filepath.Join(root, "shared")
			for _, dir := range []string{early, good, shared} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(shared, 0777); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../shared/tool", filepath.Join(early, tc.name)); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(shared, "tool")
			if tc.initial == "nonexec" {
				if err := os.WriteFile(target, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"npm", "node", "bash", "curl"} {
				mockTool(t, good, name)
			}
			t.Setenv("PATH", early+":"+good)
			tree := os.DirFS(root)
			m := &HarnessManager{trustToolPath: func(path string) bool {
				rel, ok := strings.CutPrefix(path, root+"/")
				return ok && walkInstallPath(tree, "/"+rel, false)
			}}
			cmd, err := m.hostTools().hostInstallerCommand(tc.installer)
			if err != nil {
				t.Fatal(err)
			}
			// The child searches by name after preflight. Simulate that lookup
			// without running the installer or any of the mock executables.
			if err := os.Rename(mockTool(t, shared, "new"), target); err != nil {
				t.Fatal(err)
			}
			if got := findHostTool(filepath.SplitList(os.Getenv("PATH")), tc.name, nil); got != filepath.Join(early, tc.name) {
				t.Fatalf("fixture did not shadow trusted tool: %q", got)
			}
			for _, pair := range cmd.Env {
				if path, ok := strings.CutPrefix(pair, "PATH="); ok {
					if got := findHostTool(filepath.SplitList(path), tc.name, nil); got != filepath.Join(good, tc.name) {
						t.Fatalf("child resolved %s to %q", tc.name, got)
					}
					return
				}
			}
			t.Fatal("missing child PATH")
		})
	}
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
