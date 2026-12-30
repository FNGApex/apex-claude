package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"apex/internal/swarm"
)

type hostInstallState struct {
	active  bool
	message string
}

// InstallHarness starts a daemon-owned install. A retry after a disconnect joins the same operation.
func (l *HarnessLogins) InstallHarness(id string) error {
	if !swarm.ValidInstallHarness(id) {
		return swarm.HarnessInstallUnknown
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.open {
		return swarm.HarnessInstallClosed
	}
	if l.installs[id].active {
		return nil
	}
	if h, _ := l.m.harnessInstall(id); h.Installed {
		return swarm.HarnessInstallAlreadyInstalled
	}
	l.installs[id] = hostInstallState{active: true}
	l.installSeq++
	l.running.Add(1)
	go l.runInstall(id)
	return nil
}

func (l *HarnessLogins) runInstall(id string) {
	defer l.running.Done()
	ctx, cancel := context.WithTimeout(l.installCtx, l.installTimeout)
	defer cancel()
	var err error
	defer func() {
		if recover() != nil {
			err = swarm.HarnessInstallFailed
		}
		state := hostInstallState{}
		if err != nil {
			state.message = installMessage(ctx, err)
		}
		l.mu.Lock()
		l.installs[id] = state
		l.installSeq++
		l.mu.Unlock()
		l.publishHarness(id)
	}()
	l.publishHarness(id)
	err = l.m.installOnHost(ctx, id)
}

func installMessage(ctx context.Context, err error) string {
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return swarm.HarnessInstallTimedOut.Error()
	case context.Canceled:
		return swarm.HarnessInstallCancelled.Error()
	}
	// Even a wrapped installer error can include arbitrary output.
	return swarm.SafeInstallError(swarm.SafeHarnessMessage(err, swarm.HarnessInstallFailed.Error()))
}

// hostInstallKey identifies the fresh directory of a daemon installation to the managed installer and command runner.
type hostInstallKey struct{}

func (m *HarnessManager) installMarker(id string) string {
	return filepath.Join(m.root, "bin", "."+id+"-installing")
}

func (m *HarnessManager) installIncomplete(id string) bool {
	if m.root == "" {
		return false
	}
	_, err := os.Lstat(m.installMarker(id))
	return !errors.Is(err, os.ErrNotExist)
}

// The configured state directory is the trust boundary. Check the root itself too: privateDir checks only its children.
func (m *HarnessManager) checkInstallRoot() error {
	if !filepath.IsAbs(m.stateDir) {
		return swarm.HarnessInstallPermissions
	}
	for _, dir := range []string{m.stateDir, m.root} {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() || !installOwner(info) {
			return swarm.HarnessInstallPermissions
		}
	}
	for _, name := range []string{"registry.json", "registry.lock"} {
		info, err := os.Lstat(filepath.Join(m.root, name))
		if !errors.Is(err, os.ErrNotExist) && (err != nil || !info.Mode().IsRegular() || !installOwner(info)) {
			return swarm.HarnessInstallPermissions
		}
	}
	return nil
}

// Install in place: virtual environments can embed the final interpreter path in their launchers.
// Claim a new directory exclusively, never reuse an old package.json or links, and keep a sibling marker
// until both files and registry are ready. A crash or failed cleanup must not expose a partial executable.
func (m *HarnessManager) installOnHost(ctx context.Context, id string) error {
	if err := m.checkInstallRoot(); err != nil {
		return err
	}
	bin, err := m.privateDir("bin")
	if err != nil {
		return swarm.HarnessInstallPermissions
	}
	if info, err := os.Lstat(bin); err != nil || !installOwner(info) {
		return swarm.HarnessInstallPermissions
	}
	marker := m.installMarker(id)
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return swarm.HarnessInstallPermissions
	}
	_ = f.Close()
	dir := m.installDir(id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		_ = os.Remove(marker)
		return swarm.HarnessInstallPermissions
	}
	owned, err := m.ownDir("bin", id)
	if err != nil || !owned.info.IsDir() {
		return swarm.HarnessInstallPermissions
	}
	committed := false
	defer func() {
		if !committed && owned.remove() == nil {
			_ = os.Remove(marker)
		}
	}()
	ctx = context.WithValue(ctx, hostInstallKey{}, owned)
	if _, err := m.InstallHarness(ctx, id, ""); err != nil {
		return err
	}
	committed = true
	if err := os.Remove(marker); err != nil {
		return swarm.HarnessInstallPermissions
	}
	return nil
}

func (d ownDir) validateInstall(binPath string, spec harnessSpec) error {
	if d.m.checkInstallRoot() != nil || d.check() != nil {
		return swarm.HarnessInstallPermissions
	}
	// Allow npm's relative .bin links, but never a target outside this installation.
	root, err := os.OpenRoot(d.path())
	if err != nil {
		return swarm.HarnessInstallPermissions
	}
	defer root.Close()
	paths := []string{binPath}
	if spec.installKind == "claude-sdk" {
		paths = append(paths, claudeSDKEntryPath(d.path()))
	}
	for _, p := range paths {
		rel, err := filepath.Rel(d.path(), p)
		if err != nil {
			return swarm.HarnessInstallPermissions
		}
		if info, err := root.Stat(rel); err != nil || !info.Mode().IsRegular() {
			return swarm.HarnessInstallPermissions
		}
	}
	return nil
}
