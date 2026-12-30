package shell

import (
	"errors"
	"os"
	"path/filepath"

	"apex/internal/swarm"
)

// Check each existing parent before descending. A missing suffix is safe to
// create below the last private directory. Never create paths while probing.
func (m *HarnessManager) checkHostAccount(harnessID, accountID string) error {
	if accountID != "" && (!filepath.IsLocal(accountID) || accountID == "." || filepath.Base(accountID) != accountID) {
		return swarm.HarnessInstallPermissions
	}
	if !swarm.ValidInstallHarness(harnessID) || m.checkInstallRoot(true) != nil {
		return swarm.HarnessInstallPermissions
	}
	dir := m.root
	for _, part := range []string{"accounts", harnessID, accountID} {
		if part == "" {
			break
		}
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !info.IsDir() || !installPathOwner(dir, info) {
			return swarm.HarnessInstallPermissions
		}
	}
	return nil
}

func (m *HarnessManager) checkHostAccountsLocked(id string) error {
	found := false
	for _, a := range m.accounts {
		if a.Harness == id {
			found = true
			if err := m.checkHostAccount(id, a.ID); err != nil {
				return err
			}
		}
	}
	if !found {
		return m.checkHostAccount(id, "")
	}
	return nil
}
