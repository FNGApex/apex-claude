package shell

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestVibePrivacyBeforeCommand(t *testing.T) {
	// Keep the mock install under a trusted ancestor even on hosts with shared TEMP.
	app, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOTMPDIR", app)
	r, id := newDesktopVibeRig(t, "ok")
	dir := r.m.accountDir("vibe", id)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	installTestACLDir(t, dir, "FR")
	paths := []string{dir}
	for _, name := range []string{"env.json", "oidc_tokens.json", "auth_mechanism.json"} {
		paths = append(paths, oldAccountFile(t, dir, name))
	}

	// Inspect the DACLs at the first PATH check, before loginCommand resolves the mock.
	t.Setenv("PATH", t.TempDir())
	checked := false
	r.m.trustToolPath = func(string) bool {
		checked = true
		t.Run("permissions", func(t *testing.T) {
			for _, path := range paths {
				assertPrivacy(t, path, true, false)
			}
		})
		return false
	}
	result, err := r.m.LaunchAccountSignIn("vibe", id)
	if err != nil || !result.Launched || !checked {
		t.Fatal("mock sign-in did not reach command lookup and launch")
	}
	r.m.vibeLogins.cancelAccount(id)
	r.waitVibeDone(id)
}

func TestVibePrivacyRefusal(t *testing.T) {
	for _, scenario := range []string{"linked", "busy", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			m, acc := privacyAccount(t, "vibe")
			t.Setenv("PATH", t.TempDir())
			m.trustToolPath = func(string) bool {
				t.Error("attempted command lookup")
				return false
			}
			m.openURL = func(string) error {
				t.Error("attempted browser launch")
				return nil
			}

			busy := func(t *testing.T, name string) *os.File {
				t.Helper()
				path := oldAccountFile(t, acc.ConfigDir, name)
				f, err := os.OpenFile(path, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { f.Close() })
				return f
			}
			synctest.Test(t, func(t *testing.T) {
				var want time.Duration
				switch scenario {
				case "linked":
					target := oldAccountFile(t, t.TempDir(), "outside")
					if err := os.Link(target, filepath.Join(acc.ConfigDir, "oidc_tokens.json")); err != nil {
						t.Fatal(err)
					}
				case "busy":
					// A transient first conflict must consume part of the same budget.
					first := busy(t, "env.json")
					busy(t, "auth_mechanism.json")
					time.AfterFunc(500*time.Millisecond, func() { first.Close() })
					want = 2 * time.Second
				case "cancel":
					busy(t, "oidc_tokens.json")
					want = 100 * time.Millisecond
					time.AfterFunc(want, func() { m.vibeLogins.cancelAccount(acc.ID) })
				}
				start := time.Now()
				result, err := m.LaunchAccountSignIn("vibe", acc.ID)
				if !errors.Is(err, errCredentialProtection) || result != (SignInResult{}) {
					t.Error("unsafe sign-in was not refused with the credential error")
				}
				if elapsed := time.Since(start); elapsed != want {
					t.Errorf("preflight waited %v, want %v", elapsed, want)
				}
			})
			m.vibeLogins.mu.Lock()
			active := m.vibeLogins.active[acc.ID]
			m.vibeLogins.mu.Unlock()
			if active != nil {
				t.Fatal("failed login still active")
			}
			lock, err := m.lockAccount("vibe", acc.ID, 0)
			if err != nil {
				t.Fatal("failed login held the account lock")
			}
			lock.Release()
		})
	}
}
