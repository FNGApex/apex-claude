package privatefs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func alwaysRead(string) Mode { return SandboxRead }

func TestSandboxRoot(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "alias")
	must(t, os.WriteFile(file, nil, 0600))
	sid, err := sandboxSID()
	must(t, err)
	must(t, ProtectTree(root, alwaysRead))
	checkACL(t, root, true, true, sid)
	checkACL(t, file, false, true, sid)
	must(t, ProtectTree(file, alwaysRead))
	checkACL(t, file, false, true, "")
}

func TestSandboxRead(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"auth.json", "config.toml", "skills/sub/file"} {
		path := filepath.Join(root, file)
		must(t, os.MkdirAll(filepath.Dir(path), 0700))
		must(t, os.WriteFile(path, nil, 0600))
	}
	for _, group := range []string{"S-1-1-0", ""} {
		p, err := newPermissions()
		must(t, err)
		// Use Everyone to exercise the extra ACE even on hosts without Codex.
		p.sandbox = func() (string, error) { return group, nil }
		policy := func(rel string) Mode {
			if strings.Split(rel, "\\")[0] == "skills" || rel == "config.toml" {
				return SandboxRead
			}
			return Private
		}
		must(t, withParent(root, false, func(parent syscall.Handle, name string) error {
			return p.walk(parent, name, ".", policy, true, false)
		}))
		checkACL(t, root, true, true, "")
		checkACL(t, filepath.Join(root, "auth.json"), false, true, "")
		checkACL(t, filepath.Join(root, "config.toml"), false, true, "")
		checkACL(t, filepath.Join(root, "skills"), true, true, group)
		checkACL(t, filepath.Join(root, "skills/sub"), true, true, group)
		checkACL(t, filepath.Join(root, "skills/sub/file"), false, true, group)
	}
}
