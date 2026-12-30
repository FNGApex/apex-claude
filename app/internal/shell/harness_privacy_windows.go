package shell

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
)

func plainAccountDir(path string) bool { return plainAccountPath(path, false) }

// Validate each component before descending even if ACL repair was denied.
func plainAccountPath(path string, file bool) bool {
	path, err := filepath.Abs(path)
	if err != nil || len(filepath.VolumeName(path)) != 2 {
		return false
	}
	dir := path[:3]
	for part := range strings.SplitSeq(path[3:], `\`) {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if file && errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil || !plainInstallObject(info) {
			return false
		}
		if file && dir == path {
			return info.Mode().IsRegular()
		}
		if !info.IsDir() {
			return false
		}
	}
	return true
}

// A failed ACL repair does not invalidate an existing login. In that case
// don't sync into the tree, and still reject missing or redirected homes.
// The daemon's checkHostAccount gate runs before any repair here.
func (m *HarnessManager) prepareAccountSession(harness, id string, _ bool) (bool, error) {
	dir := m.accountDir(harness, id)
	if err := m.prepareAccountSignIn(harness, id); err != nil {
		log.Print(harnessPrivacyWarning)
		if !filepath.IsLocal(id) || id == "." || filepath.Base(id) != id || !plainAccountDir(dir) {
			return false, errCredentialProtection
		}
		for _, name := range accountCredentialNames(harness) {
			if !plainAccountPath(filepath.Join(dir, name), true) {
				return false, errCredentialProtection
			}
		}
		return false, nil
	}
	if harness == "codex" && prepareCodexTools(dir) != nil {
		log.Print(harnessPrivacyWarning)
		return false, nil
	}
	return true, nil
}
