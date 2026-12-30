package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"apex/internal/swarm"
)

func assertDesktopChangesBlocked(t *testing.T, m *HarnessManager, id string, want error) {
	t.Helper()
	if _, err := m.InstallHarness(t.Context(), id, ""); !errors.Is(err, want) {
		t.Fatalf("install: got %v, want %v", err, want)
	}
	if _, err := m.UpdateHarness(t.Context(), id); !errors.Is(err, want) {
		t.Fatalf("update: got %v, want %v", err, want)
	}
	if err := m.UninstallHarness(id); !errors.Is(err, want) {
		t.Fatalf("uninstall: got %v, want %v", err, want)
	}
}

func TestHarnessInstallLockSharedWithDesktop(t *testing.T) {
	r, events := newInstallRig(t)
	desktop := NewHarnessManager(r.stateDir, nil)
	desktop.probeAuth = nil
	started, release := make(chan struct{}), make(chan struct{})
	r.m.runCmd = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		if err := mockInstallFile(r.m, "codex"); err != nil {
			return nil, err
		}
		close(started)
		select {
		case <-release:
			return nil, errors.New("mock rollback")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := r.l.InstallHarness("codex"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "codex", true)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("installer did not start")
	}

	// The other harness can reach its installer. While the desktop holds that
	// lock the daemon cannot even claim a marker for it.
	mockStop := errors.New("mock desktop installer")
	desktop.runCmd = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		id := filepath.Base(args[2])
		if err := r.m.installOnHost(ctx, id); !errors.Is(err, errHarnessInstallBusy) {
			t.Fatalf("daemon raced desktop install of %s: %v", id, err)
		}
		if r.m.installIncomplete(id) {
			t.Fatal("contending daemon left a marker")
		}
		return nil, mockStop
	}
	assertDesktopChangesBlocked(t, desktop, "codex", errHarnessInstallBusy)
	if _, err := desktop.InstallHarness(t.Context(), "claude", ""); !errors.Is(err, mockStop) {
		t.Fatalf("independent desktop install: %v", err)
	}
	close(release)
	if h := installEvent(t, events, "codex", false); h.InstallError != swarm.HarnessInstallFailed.Error() {
		t.Fatalf("expected rollback: %+v", h)
	}
	if _, err := os.Lstat(desktop.installDir("codex")); !errors.Is(err, os.ErrNotExist) || desktop.installIncomplete("codex") {
		t.Fatal("partial install survived rollback")
	}
	if _, err := desktop.InstallHarness(t.Context(), "codex", ""); !errors.Is(err, mockStop) {
		t.Fatalf("desktop retry after rollback: %v", err)
	}
}

func TestHarnessInstallLockQuarantineAndPublication(t *testing.T) {
	m := pendingInstallCleanup(t)
	desktop := NewHarnessManager(m.stateDir, nil)
	desktop.probeAuth = nil
	desktop.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("desktop tried to modify a quarantined installation")
		return nil, nil
	}
	assertDesktopChangesBlocked(t, desktop, "claude", errHarnessQuarantined)
	m.unlinkMarker = func(path string) error {
		// The registry already holds the nonce. Keep the install lock through
		// the last step of publication, even when recovering after a restart.
		lock, err := desktop.lockDesktopInstall("claude")
		defer lock.Release()
		if !errors.Is(err, errHarnessInstallBusy) {
			t.Fatalf("unlocked before publication: %v", err)
		}
		return os.Remove(path)
	}
	if err := m.installOnHost(t.Context(), "claude"); err != nil {
		t.Fatal(err)
	}
	if err := desktop.UninstallHarness("claude"); err != nil {
		t.Fatalf("uninstall after publication: %v", err)
	}
}

func TestHarnessInstallLockRefusesLinks(t *testing.T) {
	r, _ := newInstallRig(t)
	path := r.m.installLockPath("codex")
	outside := installTestDir(t)
	if err := os.Symlink(filepath.Join(outside, "missing"), path); err != nil {
		if err := linkDir(outside, path); err != nil {
			t.Skip(err)
		}
	}
	if err := r.m.installOnHost(t.Context(), "codex"); err != swarm.HarnessInstallPermissions {
		t.Fatalf("daemon accepted linked lock: %v", err)
	}
	desktop := NewHarnessManager(r.stateDir, nil)
	desktop.runCmd = r.m.runCmd
	assertDesktopChangesBlocked(t, desktop, "codex", swarm.HarnessInstallPermissions)
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatal("created a lock through a link")
	}
}

func TestHarnessInstallLockLegacyDesktop(t *testing.T) {
	r, _ := newInstallRig(t)
	m := NewHarnessManager(r.stateDir, nil)
	m.probeAuth = nil
	const id = "codex"
	if err := mockInstallFile(m, id); err != nil {
		t.Fatal(err)
	}
	acc, err := m.AddAccount(id, "Existing")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(m.installLockPath(id)); !errors.Is(err, os.ErrNotExist) || m.installIncomplete(id) {
		t.Fatal("legacy state should have neither marker nor lock")
	}
	// Supply package metadata so version detection never runs an executable.
	spec, _ := specByID(id)
	pkg := filepath.Join(m.installDir(id), "node_modules", spec.npmPackage)
	if err := os.MkdirAll(pkg, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"version":"1.0.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	m.runCmd = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	if _, err := m.UpdateHarness(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := m.UninstallHarness(id); err != nil {
		t.Fatal(err)
	}
	// OS locks disappear on process exit, but the file remains on disk.
	if _, err := os.Lstat(m.installLockPath(id)); err != nil {
		t.Fatal(err)
	}
	r.m.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return nil, mockInstallFile(r.m, id)
	}
	if err := r.m.installOnHost(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if got := m.ActiveAccountID(id); got != acc.ID {
		t.Fatalf("lost existing account: %q", got)
	}
}

func TestHarnessInstallLockAccountSaveFailure(t *testing.T) {
	for _, scenario := range []string{"empty", "nonempty", "replaced"} {
		t.Run(scenario, func(t *testing.T) {
			r, _ := newInstallRig(t)
			m := r.m
			var path string
			err := m.changeWithAccount(func(created *ownDir) error {
				if _, err := m.newAccountLocked("codex", "Default", created, true); err != nil {
					t.Fatal(err)
				}
				path = created.path()
				switch scenario {
				case "nonempty":
					if err := os.WriteFile(filepath.Join(path, "keep"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				case "replaced":
					if err := os.Rename(path, path+"-old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				// Force the real save to fail after allocation.
				if err := os.Mkdir(m.registryPath(), 0700); err != nil {
					t.Fatal(err)
				}
				return nil
			})
			if err == nil || len(m.accounts) != 0 || m.nextAccountID != 0 {
				t.Fatalf("registry did not roll back: %v", err)
			}
			_, err = os.Lstat(path)
			if scenario == "empty" && !errors.Is(err, os.ErrNotExist) || scenario != "empty" && err != nil {
				t.Fatalf("wrong account cleanup: %v", err)
			}
		})
	}
}

func TestHarnessInstallLockUnsafeAccount(t *testing.T) {
	for _, part := range []string{"accounts", "harness", "account"} {
		t.Run(part, func(t *testing.T) {
			r, _ := newInstallRig(t)
			m := r.m
			a, err := m.AddAccount("codex", "Existing")
			if err != nil {
				t.Fatal(err)
			}
			path := a.ConfigDir
			if part != "account" {
				path = filepath.Dir(path)
			}
			if part == "accounts" {
				path = filepath.Dir(path)
			}
			if err := os.Rename(path, path+"-old"); err != nil {
				t.Fatal(err)
			}
			makeWritableAccountDir(t, path)
			if err := m.installOnHost(t.Context(), "codex"); err != swarm.HarnessInstallPermissions {
				t.Fatalf("install with unsafe account: %v", err)
			}
			if _, err := m.ResolveAccountLaunch("codex", a.ID); !errors.Is(err, swarm.HarnessInstallPermissions) {
				t.Fatalf("launch with unsafe account: %v", err)
			}
			if err := m.RemoveAccount("codex", a.ID); !errors.Is(err, swarm.HarnessInstallPermissions) {
				t.Fatalf("removed unsafe account: %v", err)
			}
			if part != "account" {
				if _, err := m.AddAccount("codex", "New"); !errors.Is(err, swarm.HarnessInstallPermissions) {
					t.Fatalf("added account in unsafe parent: %v", err)
				}
			}
			if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 || m.ActiveAccountID("codex") != a.ID {
				t.Fatal("modified unsafe account or registry")
			}
		})
	}
}
