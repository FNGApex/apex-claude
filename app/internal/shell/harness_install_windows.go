package shell

import (
	"os"
	"path/filepath"
	"strings"
)

// Windows permissions are ACLs. State is private to the daemon and privateDir rejects junctions.
func installOwner(os.FileInfo) bool { return true }

// Only use system-wide tool installations, including the resolved targets of links.
func trustedInstallPath(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, key := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)"} {
		root := os.Getenv(key)
		if !filepath.IsAbs(root) {
			continue
		}
		if key == "SystemRoot" {
			root = filepath.Join(root, "System32")
		}
		rel, err := filepath.Rel(root, path)
		dest, resolveErr := filepath.Rel(root, resolved)
		if err == nil && resolveErr == nil && filepath.IsLocal(rel) && filepath.IsLocal(dest) {
			return true
		}
	}
	return false
}
