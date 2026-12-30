//go:build !windows

package shell

import "os"

func plainAccountDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

func (m *HarnessManager) prepareAccountSession(harness, id string, needAccount bool) (bool, error) {
	if needAccount {
		_, err := m.privateDir("accounts", harness, id)
		return true, err
	}
	return true, nil
}
