package shell

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"apex/internal/store"
	"apex/internal/swarm"
)

var (
	errHarnessInstallBusy = errors.New("another change to this harness is in progress, try again later")
	errHarnessQuarantined = errors.New("this harness has an incomplete host installation, retry installation on the host first")
)

func (m *HarnessManager) installLockPath(id string) string {
	return filepath.Join(m.root, "install-"+id+".lock")
}

// Keep the lock beside the registry, outside the tree removed by uninstall or
// rollback. Take it before the short registry lock, never in the other order.
func (m *HarnessManager) lockInstall(id string, host bool) (*store.FileLock, error) {
	if !swarm.ValidInstallHarness(id) {
		return nil, swarm.HarnessInstallUnknown
	}
	if err := m.checkInstallRoot(host); err != nil {
		return nil, err
	}
	path := m.installLockPath(id)
	// Lstat rejects links before store.Lock opens the file. Pin an existing
	// file's identity here (Windows obtains it lazily on SameFile).
	before, err := os.Lstat(path)
	if !errors.Is(err, os.ErrNotExist) && (err != nil || !before.Mode().IsRegular() ||
		host && !installPathOwner(path, before) || !os.SameFile(before, before)) {
		return nil, swarm.HarnessInstallPermissions
	}
	lock, err := store.Lock(path, 0)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return nil, swarm.HarnessInstallPermissions
		}
		return nil, errHarnessInstallBusy
	}
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || host && !installPathOwner(path, after) ||
		(before != nil && !os.SameFile(before, after)) {
		lock.Release()
		return nil, swarm.HarnessInstallPermissions
	}
	bin, err := m.privateDir("bin")
	if err != nil {
		lock.Release()
		return nil, swarm.HarnessInstallPermissions
	}
	if host {
		if info, err := os.Lstat(bin); err != nil || !info.IsDir() || !installPathOwner(bin, info) {
			lock.Release()
			return nil, swarm.HarnessInstallPermissions
		}
	}
	return lock, nil
}

// A marker can outlive the lock after a crash. Only daemon recovery can
// establish whether the registry and files belong to the same transaction.
func (m *HarnessManager) lockDesktopInstall(id string) (*store.FileLock, error) {
	lock, err := m.lockInstall(id, false)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	if m.installIncomplete(id) {
		lock.Release()
		return nil, fmt.Errorf("%s: %w", id, errHarnessQuarantined)
	}
	dir := m.installDir(id)
	info, err := os.Lstat(dir)
	if !errors.Is(err, os.ErrNotExist) && (err != nil || !info.IsDir()) {
		lock.Release()
		return nil, fmt.Errorf("%s: %w", id, swarm.HarnessInstallPermissions)
	}
	return lock, nil
}
