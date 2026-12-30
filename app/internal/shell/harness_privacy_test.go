package shell

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"apex/internal/privatefs"
)

func TestHarnessPrivacyPolicy(t *testing.T) {
	for path, want := range map[string]privatefs.Mode{
		".":                                   privatefs.Private,
		"codex/acc-1":                         privatefs.Private,
		"codex/acc-1/auth.json":               privatefs.Private,
		"codex/acc-1/config.toml":             privatefs.Private,
		"codex/acc-1/skills":                  privatefs.SandboxRead,
		"codex/acc-1/skills/example/SKILL.md": privatefs.SandboxRead,
		"codex/acc-1/tmp":                     privatefs.Private,
		"codex/acc-1/tmp/arg0-windows":        privatefs.SandboxRead,
		"codex/acc-1/tmp/arg0-windows/codex-arg0-A/apply_patch.bat": privatefs.SandboxRead,
		"codex/acc-1/tmp/arg0-windows-old":                          privatefs.Private,
		"codex/acc-1/.sandbox":                                      privatefs.SkipTree,
		"codex/acc-1/.sandbox-bin/runner":                           privatefs.SkipTree,
		"codex/acc-1/.sandbox-secrets":                              privatefs.SkipTree,
		"codex/acc-1/.sandbox-other":                                privatefs.Private,
		"codex/acc-1/nested/.sandbox":                               privatefs.Private,
		"claude/acc-1/skills":                                       privatefs.Private,
		"grok/acc-1/tmp/arg0-windows":                               privatefs.Private,
		"agy/acc-1/.sandbox":                                        privatefs.Private,
	} {
		if got := accountPrivacy(filepath.FromSlash(path)); got != want {
			t.Errorf("%s: got %v, want %v", path, got, want)
		}
	}
}

func privacyAccount(t *testing.T, harness string) (*HarnessManager, HarnessAccount) {
	t.Helper()
	state := t.TempDir()
	if err := privatefs.Protect(state); err != nil {
		t.Fatal(err)
	}
	m := NewHarnessManager(state, nil)
	acc, err := m.AddAccount(harness, "test")
	if err != nil {
		t.Fatal(err)
	}
	return m, acc
}

func TestHarnessPrivacyLogin(t *testing.T) {
	if runtime.GOOS == "windows" {
		// checkHostAccount rejects shared TEMP ancestors. Keep the disposable
		// fixture under the checkout as in installTestDir, using t.TempDir.
		app, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("GOTMPDIR", app)
	}
	m, acc := privacyAccount(t, "agy")
	budget := privatefs.NewRetryBudget(t.Context())
	staged, err := m.newStagedDir(budget, "agy")
	if err != nil {
		t.Fatal(err)
	}
	target := loginTarget{harness: "agy", accDir: acc.ConfigDir, spec: loginSpecs["agy"]}
	const old = `{"token":{"access_token":"fake-old"}}`
	const next = `{"token":{"access_token":"fake-new"}}`
	for dir, contents := range map[string]string{acc.ConfigDir: old, staged.path(): next} {
		for _, name := range target.spec.files {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	p := loginPromotion{m: m, t: target, account: acc.ID}
	if err := p.promote(budget, staged); err != nil {
		t.Fatal(err)
	}
	if !m.hasLoginBackups() {
		t.Fatal("missing interrupted sign-in warning")
	}
	check := func(path, want string) {
		t.Helper()
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("wrong login in %s: %v", filepath.Base(path), err)
		}
		if runtime.GOOS != "windows" {
			for path, mode := range map[string]os.FileMode{path: 0600, filepath.Dir(path): 0700} {
				if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
					t.Errorf("expected %o on %s", mode, path)
				}
			}
		}
	}
	for _, name := range target.spec.files {
		check(filepath.Join(acc.ConfigDir, name), next)
		check(filepath.Join(p.backup.path(), filepath.Base(name)), old)
	}
	if err := p.undo(); err != nil {
		t.Fatal(err)
	}
	for _, name := range target.spec.files {
		check(filepath.Join(acc.ConfigDir, name), old)
	}
}

func TestHarnessPrivacyLinkedDirectories(t *testing.T) {
	for _, name := range []string{"accounts", stagingName, backupsName} {
		t.Run(name, func(t *testing.T) {
			m := NewHarnessManager(t.TempDir(), nil)
			if err := os.Mkdir(m.root, 0700); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			if err := linkDir(outside, filepath.Join(m.root, name)); err != nil {
				t.Fatal(err)
			}
			NewHarnessManager(m.stateDir, nil)
			if name == backupsName {
				if err := os.MkdirAll(filepath.Join(outside, "old", backupPrefix+"1"), 0700); err != nil {
					t.Fatal(err)
				}
				if m.hasLoginBackups() {
					t.Fatal("discovered backups through a link")
				}
			}
			if _, err := m.credentialDir(name, "child"); err == nil {
				t.Fatal("accepted redirected credential directory")
			}
			if _, err := os.Lstat(filepath.Join(outside, "child")); !os.IsNotExist(err) {
				t.Fatal("wrote through a link")
			}
		})
	}
}
