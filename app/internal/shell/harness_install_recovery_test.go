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

// Leave an actual committed registry and marker behind without running any installer.
func pendingInstallCleanup(t *testing.T) *HarnessManager {
	t.Helper()
	r, _ := newInstallRig(t)
	m := r.m
	m.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return nil, mockInstallFile(m, "claude")
	}
	attempted := false
	m.unlinkMarker = func(string) error {
		attempted = true
		return os.ErrPermission
	}
	if err := m.installOnHost(t.Context(), "claude"); err != swarm.HarnessInstallPermissions || !attempted {
		t.Fatalf("expected final unlink failure, got %v (attempted=%v)", err, attempted)
	}
	m.unlinkMarker = os.Remove
	if h, _ := m.harnessInstall("claude"); h.Installed || m.ActiveAccountID("claude") == "" {
		t.Fatal("expected a committed account and hidden installation")
	}
	return m
}

func TestHarnessInstallRecovery(t *testing.T) {
	for _, test := range []string{"retry", "restart", "missing SDK", "wrong nonce", "legacy marker", "linked marker", "stale registry"} {
		t.Run(test, func(t *testing.T) {
			m := pendingInstallCleanup(t)
			account := m.ActiveAccountID("claude")
			marker := m.installMarker("claude")
			switch test {
			case "legacy marker":
				if err := os.Truncate(marker, 0); err != nil {
					t.Fatal(err)
				}
			case "wrong nonce":
				data, err := os.ReadFile(marker)
				if err != nil || len(data) == 0 {
					t.Fatalf("missing nonce: %v", err)
				}
				data[0] ^= 1
				if err := os.WriteFile(marker, data, 0600); err != nil {
					t.Fatal(err)
				}
			case "linked marker":
				target := filepath.Join(installTestDir(t), "marker")
				if err := os.Rename(marker, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, marker); err != nil {
					// Windows can create a junction without symlink privilege.
					if err := linkDir(filepath.Dir(target), marker); err != nil {
						t.Skip(err)
					}
				}
				if matchesInstallMarker(marker, m.installs["claude"].Nonce) {
					t.Fatal("accepted a linked marker")
				}
			case "stale registry":
				other := NewHarnessManager(m.stateDir, nil)
				if err := other.change(func() error {
					delete(other.installs, "claude")
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			case "missing SDK":
				if err := os.Remove(claudeSDKEntryPath(m.installDir("claude"))); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "restart":
				m = NewHarnessManager(m.stateDir, nil)
			}
			m.runCmd = func(context.Context, string, ...string) ([]byte, error) {
				t.Fatal("recovery invoked the installer")
				return nil, nil
			}
			if h, _ := NewHarnessManager(m.stateDir, nil).harnessInstall("claude"); h.Installed {
				t.Fatal("published before recovery")
			}
			err := m.installOnHost(t.Context(), "claude")
			h, _ := m.harnessInstall("claude")
			if test == "retry" || test == "restart" {
				if err != nil || !h.Installed || m.installIncomplete("claude") {
					t.Fatalf("recovery failed: %+v, %v", h, err)
				}
			} else if err != swarm.HarnessInstallPermissions || h.Installed || !m.installIncomplete("claude") {
				t.Fatalf("lost quarantine: %+v, %v", h, err)
			}
			if m.ActiveAccountID("claude") != account || len(m.ListAccountsMeta()) != 1 {
				t.Fatal("recovery changed the default account")
			}
		})
	}
}

func TestHarnessInstallRegistryPanic(t *testing.T) {
	r, events := newInstallRig(t)
	m := r.m
	if _, err := m.AddAccount("codex", "Existing"); err != nil {
		t.Fatal(err)
	}
	m.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return nil, mockInstallFile(m, "grok")
	}
	// The clock is called for the install record, then inside newAccountLocked.
	panicked := false
	m.now = func() time.Time {
		if m.installs["grok"].Installed {
			panicked = true
			panic(mockToken)
		}
		return time.Now()
	}
	if err := r.l.InstallHarness("grok"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "grok", true)
	if h := installEvent(t, events, "grok", false); !panicked || h.Installed || h.InstallError != swarm.HarnessInstallFailed.Error() {
		t.Fatalf("unexpected result: %+v", h)
	}
	if _, err := os.Lstat(m.installDir("grok")); !errors.Is(err, os.ErrNotExist) || m.installIncomplete("grok") {
		t.Fatal("panic left install files or marker")
	}
	m.now = time.Now
	// A subsequent change sees the same registry bytes and will reuse the cache.
	if _, err := m.AddAccount("codex", "Another"); err != nil {
		t.Fatal(err)
	}
	restarted := NewHarnessManager(m.stateDir, nil)
	if _, ok := restarted.installs["grok"]; ok || len(restarted.accounts) != 2 || restarted.nextAccountID != 2 {
		t.Fatal("an unrelated change persisted the aborted transaction")
	}
}
