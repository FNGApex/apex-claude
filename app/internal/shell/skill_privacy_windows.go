package shell

import (
	"errors"
	"os"
	"path/filepath"

	"apex/internal/privatefs"
)

func withPlainSkill(path string, fn func(*os.File) error) error {
	return privatefs.WithSkillEntry(path, fn)
}

func withSkillRoot(path string, fn func() error) error { return privatefs.WithSkillRoot(path, fn) }

func skillMarker(path string) (bool, error) {
	err := withPlainSkill(filepath.Join(path, accountSyncedMarker), regularSkillFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func checkSkillTree(path string) error { return privatefs.ProtectTree(path, nil) }

func renameSkill(path, leaf string) error {
	return privatefs.RenameSkill(path, leaf, accountSyncedMarker)
}
