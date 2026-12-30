//go:build !windows

package shell

import (
	"os"
	"path/filepath"
	"syscall"
)

func installOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || stat.Uid == uint32(os.Geteuid())) && info.Mode().Perm()&0o022 == 0
}

// Require trusted ownership along both the lookup path and its resolved target. Keep the original
// executable path for invocation: /snap/bin/uv is a symlink whose basename selects the app.
func trustedInstallPath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, p := range []string{path, resolved} {
		for {
			info, err := os.Stat(p)
			if err != nil || !installOwner(info) {
				return false
			}
			if p == "/" {
				break
			}
			p = filepath.Dir(p)
		}
	}
	return true
}
