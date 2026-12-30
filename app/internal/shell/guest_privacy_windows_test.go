package shell

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/envexec"
	"apex/internal/config"
)

func TestGuestPrivacyAccountJunction(t *testing.T) {
	t.Setenv(acp.OverrideEnv("claude"), "")
	t.Setenv(acp.EnvCommandOverride, "")
	rec := &recorder{}
	reg := NewWorkspaceRegistry(rec)
	reg.branch = func(string) string { return "" }
	reg.toplevel = func(string) (string, bool) { return "", false }
	root := t.TempDir()
	if _, err := config.Save(root, &config.Config{
		Version: config.CurrentVersion,
		Environment: config.EnvironmentConfig{
			Target: config.EnvVM, Host: "example.invalid", User: "dev", WorkDir: "/srv/remote",
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	ws, err := reg.Add(AddWorkspaceRequest{Name: "vm", Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	env := envexec.NewManagerWithRunner(t.TempDir(), nil, rec, &stubEnvRunner{}, "windows")
	t.Cleanup(env.Shutdown)
	h, acc := privacyAccount(t, "claude")
	m := NewSessionManager(rec, reg)
	m.SetHarnessManager(h)
	m.SetEnvManager(env)
	t.Cleanup(m.Shutdown)

	if err := h.SetAccountAPIKey("claude", acc.ID, "dummy-guest"); err != nil {
		t.Fatal(err)
	}
	// An incomplete installation returns before preparing the account.
	marker := h.installMarker("claude")
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := m.resolveAgentForWorkspace(ws.ID, "claude", acc.ID)
	if err != nil || cfg.Command != "claude" || !slices.Contains(cfg.Env, "ANTHROPIC_API_KEY=dummy-guest") {
		t.Fatal("missing host binary lost the safe guest fallback")
	}

	target := filepath.Join(t.TempDir(), "redirect")
	if err := os.Rename(acc.ConfigDir, target); err != nil {
		t.Fatal(err)
	}
	if err := linkDir(target, acc.ConfigDir); err != nil {
		t.Fatal(err)
	}
	cfg, err = m.resolveAgentForWorkspace(ws.ID, "claude", acc.ID)
	if err != nil || cfg.Command != "claude" || len(cfg.Env) != 0 {
		t.Fatal("early guest fallback failed or imported a redirected environment")
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	cfg, err = m.resolveAgentForWorkspace(ws.ID, "claude", acc.ID)
	if !errors.Is(err, errCredentialProtection) || !errors.Is(err, acp.ErrAccountUnavailable) ||
		cfg.Command != "" || len(cfg.Env) != 0 {
		t.Fatal("guest fallback bypassed the account refusal")
	}
	if strings.Contains(err.Error(), acc.ConfigDir) || strings.Contains(err.Error(), "dummy-guest") {
		t.Fatal("credential error exposed account details")
	}
}

func TestAccountEnvBusyAncestor(t *testing.T) {
	m, acc := privacyAccount(t, "grok")
	path := filepath.Join(acc.ConfigDir, "env.json")
	ancestor, err := syscall.UTF16PtrFromString(`\\?\` + filepath.Dir(acc.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key          string
		holdAncestor bool
		holdFile     bool
	}{
		{"dummy-first", false, false},
		{"dummy-blocked-dir", true, false},
		{"dummy-blocked-file", false, true},
	} {
		synctest.Test(t, func(t *testing.T) {
			if tc.holdFile {
				// Block replacement even after the ancestor becomes available.
				reader, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
			}
			const deleteAccess = 0x10000
			const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
			h, err := syscall.CreateFile(ancestor, deleteAccess, share, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
			if err != nil {
				t.Fatal(err)
			}
			closeAncestor := sync.OnceFunc(func() {
				if err := syscall.CloseHandle(h); err != nil {
					t.Error(err)
				}
			})
			defer closeAncestor()
			if !tc.holdAncestor {
				timer := time.AfterFunc(500*time.Millisecond, func() {
					if !m.mu.TryLock() {
						t.Error("manager locked during retry")
					} else {
						m.mu.Unlock()
					}
					closeAncestor()
				})
				defer timer.Stop()
			}
			start := time.Now()
			err = m.SetAccountAPIKey("grok", acc.ID, tc.key)
			elapsed := time.Since(start)
			if tc.holdAncestor || tc.holdFile {
				if !errors.Is(err, errCredentialProtection) || elapsed != 2*time.Second {
					t.Fatal("directory and write did not share one retry budget")
				}
			} else if err != nil || elapsed < 500*time.Millisecond {
				t.Fatal("save did not wait for the busy ancestor")
			}
		})
		if readAccountEnvFile(acc.ConfigDir)["XAI_API_KEY"] != "dummy-first" {
			t.Fatal("first saved key missing or overwritten")
		}
	}
}
