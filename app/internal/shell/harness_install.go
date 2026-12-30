package shell

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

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
	if errors.Is(err, errHarnessInstallBusy) {
		return swarm.HarnessInstallUnavailable.Error()
	}
	// Even a wrapped installer error can include arbitrary output.
	return swarm.SafeInstallError(swarm.SafeHarnessMessage(err, swarm.HarnessInstallFailed.Error()))
}

// hostInstallKey identifies the fresh directory of a daemon installation to the managed installer and command runner.
type hostInstallKey struct{}

type hostInstall struct {
	ownDir
	nonce string
}

const installNonceBytes = 16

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
func (m *HarnessManager) checkInstallRoot(host bool) error {
	if m.root == "" || host && !filepath.IsAbs(m.stateDir) {
		return swarm.HarnessInstallPermissions
	}
	for _, dir := range []string{filepath.Clean(m.stateDir), m.root} {
		// Desktop state may be initialized here. The daemon requires an
		// existing, privately owned state tree before accepting writes.
		if !host {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return swarm.HarnessInstallPermissions
			}
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() || host && !installPathOwner(dir, info) {
			return swarm.HarnessInstallPermissions
		}
	}
	for _, name := range []string{"registry.json", "registry.lock"} {
		path := filepath.Join(m.root, name)
		info, err := os.Lstat(path)
		if !errors.Is(err, os.ErrNotExist) && (err != nil || !info.Mode().IsRegular() || host && !installPathOwner(path, info)) {
			return swarm.HarnessInstallPermissions
		}
	}
	return nil
}

// Install in place: virtual environments can embed the final interpreter path in their launchers.
// Claim a new directory exclusively, never reuse an old package.json or links, and keep a sibling marker
// until both files and registry are ready. A crash or failed cleanup must not expose a partial executable.
func (m *HarnessManager) installOnHost(ctx context.Context, id string) error {
	if !swarm.ValidInstallHarness(id) {
		return swarm.HarnessInstallUnknown
	}
	lock, err := m.lockInstall(id, true)
	if err != nil {
		return err
	}
	defer lock.Release()

	m.mu.Lock()
	err = m.reloadLocked()
	if err == nil {
		err = m.checkHostAccountsLocked(id)
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}

	marker := m.installMarker(id)
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		// A previous attempt may have committed before losing the final unlink.
		return m.finishHostInstall(id)
	}
	if err != nil {
		return swarm.HarnessInstallPermissions
	}
	var random [installNonceBytes]byte
	rand.Read(random[:])
	nonce := hex.EncodeToString(random[:])
	_, err = f.WriteString(nonce)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		_ = os.Remove(marker)
		return swarm.HarnessInstallPermissions
	}
	dir := m.installDir(id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		_ = os.Remove(marker)
		return swarm.HarnessInstallPermissions
	}
	owned, err := m.ownDir("bin", id)
	if err != nil || !owned.info.IsDir() || !installPathOwner(dir, owned.info) {
		return swarm.HarnessInstallPermissions
	}
	committed := false
	defer func() {
		if !committed && owned.remove() == nil {
			_ = os.Remove(marker)
		}
	}()
	// The permission to reuse this lock ends before it is released.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx = context.WithValue(ctx, hostInstallKey{}, hostInstall{owned, nonce})
	if _, err := m.InstallHarness(ctx, id, ""); err != nil {
		return err
	}
	committed = true
	return m.finishHostInstall(id)
}

// Only the registry transaction that saved the install and its accounts can
// authorize publication. Serialize retries with other registry writers, and
// recheck the files even when recovering after a restart.
func (m *HarnessManager) finishHostInstall(id string) error {
	err := m.withRegistryLocked(func() error {
		spec, ok := specByID(id)
		rec := m.installs[id]
		if !ok || !rec.Installed || len(rec.Nonce) != 2*installNonceBytes ||
			m.validateHostInstall(rec.BinPath, spec) != nil || m.checkHostAccountsLocked(id) != nil {
			return swarm.HarnessInstallPermissions
		}
		marker := m.installMarker(id)
		if !matchesInstallMarker(marker, rec.Nonce) {
			return swarm.HarnessInstallPermissions
		}
		return m.unlinkMarker(marker)
	})
	if err != nil {
		return swarm.HarnessInstallPermissions
	}
	return nil
}

func matchesInstallMarker(path, nonce string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(nonce)) || !installPathOwner(path, info) {
		return false
	}
	if !os.SameFile(info, info) { // Pin the identity before opening on Windows.
		return false
	}
	f, err := os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return false
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(nonce)+1)))
	if err != nil || string(data) != nonce {
		return false
	}
	current, err := os.Lstat(path)
	return err == nil && current.Mode().IsRegular() && os.SameFile(info, current)
}

func (d ownDir) validateInstall(binPath string, spec harnessSpec) error {
	if d.check() != nil {
		return swarm.HarnessInstallPermissions
	}
	return d.m.validateHostInstall(binPath, spec)
}

// Check both the recorded program and the auxiliary programs actually used by
// probes, logins and sessions. A pre-existing installation gets the same checks
// as a fresh one. Missing optional CLIs disable sign-in, never enable PATH lookup.
func (m *HarnessManager) validateHostInstall(binPath string, spec harnessSpec) error {
	if m.checkInstallRoot(true) != nil {
		return swarm.HarnessInstallPermissions
	}
	dir := m.installDir(spec.id)
	for _, path := range []string{filepath.Dir(dir), dir} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() || !installPathOwner(path, info) {
			return swarm.HarnessInstallPermissions
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return swarm.HarnessInstallPermissions
	}
	defer root.Close()
	paths := []string{binPath}
	switch spec.id {
	case "claude":
		paths = append(paths, claudeSDKEntryPath(dir))
		if cli := resolveManagedClaudeCLI(dir); cli != "" {
			paths = append(paths, cli)
		}
	case "codex":
		if cli := resolveManagedBin(dir, filepath.Join("node_modules", ".bin", "codex")); cli != "" {
			paths = append(paths, cli)
		}
		for _, path := range []string{codexCLIPath(dir), codexACPIndexPath(dir)} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				paths = append(paths, path)
			}
		}
	case "vibe":
		if !validateVibeInterpreter(dir) {
			return swarm.HarnessInstallPermissions
		}
		paths = append(paths, vibeServerPath(dir))
		bridge := filepath.Join(dir, "vibe-app-server-acp.mjs")
		if _, err := os.Lstat(bridge); !errors.Is(err, os.ErrNotExist) {
			paths = append(paths, bridge)
		}
	}
	for _, p := range paths {
		if !trustedManagedProgram(root, p) {
			return swarm.HarnessInstallPermissions
		}
	}
	if spec.id == "vibe" && runtime.GOOS != "windows" {
		if _, err := exec.LookPath(vibeServerPath(dir)); err != nil {
			return swarm.HarnessInstallPermissions
		}
	}
	return nil
}

// Allow npm's relative .bin links, but never a target outside this installation.
func trustedManagedProgram(root *os.Root, path string) bool {
	rel, err := filepath.Rel(root.Name(), path)
	if err != nil || filepath.Clean(path) != path || !filepath.IsLocal(rel) || !trustedManagedInstallPath(root.Name(), rel) {
		return false
	}
	info, err := root.Stat(rel)
	return err == nil && info.Mode().IsRegular()
}

// Optional programs can appear after validateHostInstall. Check the exact
// selection again for daemon callers, including the script passed to node.
func (t harnessTools) canUseProgram(dir, path string) bool {
	if t.trusted == nil {
		return true
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	return trustedManagedProgram(root, path)
}
