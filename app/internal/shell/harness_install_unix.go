//go:build !windows

package shell

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func installPathOwner(_ string, info os.FileInfo) bool {
	return trustedInstallUID(info) && info.Mode()&(os.ModeSymlink|0o022) == 0
}

func trustedInstallUID(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || stat.Uid == uint32(os.Geteuid()))
}

// Keep the original path for invocation: /snap/bin/uv's basename selects the app.
func trustedInstallPath(path string) bool {
	return walkInstallPath(os.DirFS("/"), path, false)
}

func trustedManagedInstallPath(root, rel string) bool {
	info, err := os.Lstat(root)
	return err == nil && info.IsDir() && walkInstallPath(os.DirFS(root), rel, true)
}

// Check each parent before looking up its children. Resolving a chain in one
// step can hide a replaceable link, even in a target containing "..".
func walkInstallPath(root fs.FS, path string, managed bool) bool {
	if filepath.Clean(path) != path || (managed && !filepath.IsLocal(path)) || (!managed && !filepath.IsAbs(path)) {
		return false
	}
	dir := "."
	info, err := fs.Lstat(root, dir)
	if err != nil || !installPathOwner(dir, info) {
		return false
	}
	links := 0
	for path != "" {
		part, rest, more := strings.Cut(path, "/")
		path = rest
		switch part {
		case "", ".":
			continue
		case "..":
			if managed && dir == "." {
				return false
			}
			dir = filepath.Dir(dir)
			continue
		}
		next := filepath.Join(dir, part)
		info, err := fs.Lstat(root, next)
		if err != nil {
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			// Link mode bits are ignored. Its checked parent protects the entry.
			links++
			if links > 40 || !trustedInstallUID(info) {
				return false
			}
			target, err := fs.ReadLink(root, next)
			if err != nil || target == "" {
				return false
			}
			if filepath.IsAbs(target) {
				if managed {
					return false
				}
				dir = "."
			}
			path = target
			if more {
				path += "/" + rest
			}
			continue
		}
		if !installPathOwner(next, info) || (more && !info.IsDir()) {
			return false
		}
		if !more {
			return info.Mode().IsRegular() || (!managed && info.IsDir())
		}
		dir = next
	}
	return !managed
}
