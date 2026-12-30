package swarmd

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"apex/app/internal/acp"
	"apex/app/internal/shell"
)

func TestHarnessInstallDoesNotFallBackToAmbientCLI(t *testing.T) {
	state, path := t.TempDir(), t.TempDir()
	t.Setenv("HOME", state)
	t.Setenv("USERPROFILE", state)
	t.Setenv("PATH", path)
	manager := shell.NewHarnessManager(state, nil)
	accounts := newAccountUse(shell.NewHarnessLogins(manager))
	bin := filepath.Join(state, "harnesses", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"claude", "codex"} {
		t.Setenv(acp.OverrideEnv(id), "")
		name := map[string]string{"claude": "claude-agent-acp", "codex": "codex-acp"}[id]
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		candidate := filepath.Join(path, name)
		if err := os.WriteFile(candidate, nil, 0700); err != nil {
			t.Fatal(err)
		}
		if cfg, err := acp.Lookup(id); err != nil || cfg.Command != candidate {
			t.Fatalf("missing fallback fixture: %q %v", cfg.Command, err)
		}
		if id == "codex" {
			if err := os.WriteFile(filepath.Join(bin, ".codex-installing"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		cfg, release, err := accounts.launch(manager.ResolveAccountLaunch, id, "")
		release()
		if !errors.Is(err, acp.ErrAccountUnavailable) || !errors.Is(err, shell.ErrHarnessNotInstalled) || cfg.Command != "" {
			t.Errorf("%s: command %q, error %v", id, cfg.Command, err)
		}
	}
}
