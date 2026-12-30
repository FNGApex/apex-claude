package shell

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"apex/internal/privatefs"
	"apex/internal/store"
)

var errCredentialProtection = errors.New("cannot secure the harness credentials")

const harnessPrivacyWarning = "apexcode: could not secure all managed harness account files"

// Repair even unregistered accounts and interrupted sign-ins. A single bad
// entry must not prevent startup or the repair of another tree.
func (m *HarnessManager) repairHarnessPrivacy(repairs *privatefs.RetryBudget) {
	if m.root == "" || runtime.GOOS != "windows" {
		return
	}
	for _, name := range []string{"accounts", stagingName, backupsName} {
		path := filepath.Join(m.root, name)
		var err error
		if name == "accounts" {
			err = repairAccountTree(repairs, path)
		} else {
			err = repairs.ProtectTree(path, nil)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Print(harnessPrivacyWarning)
		}
	}
}

// A glob would descend through linked backup directories after repair refused them.
func (m *HarnessManager) hasLoginBackups() bool {
	root := filepath.Join(m.root, backupsName)
	if !plainAccountDir(root) {
		return false
	}
	accounts, _ := os.ReadDir(root)
	for _, account := range accounts {
		dir := filepath.Join(root, account.Name())
		if !account.IsDir() || !plainAccountDir(dir) {
			continue
		}
		backups, _ := os.ReadDir(dir)
		for _, backup := range backups {
			if strings.HasPrefix(backup.Name(), backupPrefix) {
				return true
			}
		}
	}
	return false
}

// Relative to accounts, never to a staging directory or a backup.
func accountPrivacy(rel string) privatefs.Mode {
	parts := strings.SplitN(filepath.ToSlash(rel), "/", 5)
	if len(parts) >= 3 && parts[0] == "codex" {
		switch parts[2] {
		case ".sandbox", ".sandbox-bin", ".sandbox-secrets":
			return privatefs.SkipTree
		case "skills":
			return privatefs.SandboxRead
		case "tmp":
			if len(parts) >= 4 && parts[3] == "arg0-windows" {
				return privatefs.SandboxRead
			}
		}
	}
	return privatefs.Private
}

// privateDir is also used for installed programs and cleanup. Only callers
// preparing credential storage require private ACLs on every component.
func (m *HarnessManager) credentialDir(parts ...string) (string, error) {
	return m.credentialDirWith(privatefs.MkdirAll, parts...)
}

func (m *HarnessManager) credentialDirWith(mkdir func(string) error, parts ...string) (string, error) {
	if runtime.GOOS != "windows" {
		return m.privateDir(parts...)
	}
	if m.root == "" {
		return "", errCredentialProtection
	}
	dir := m.root
	for _, part := range parts {
		if !filepath.IsLocal(part) || filepath.Base(part) != part || part == "." {
			return "", errCredentialProtection
		}
		dir = filepath.Join(dir, part)
		if err := mkdir(dir); err != nil {
			return "", errCredentialProtection
		}
	}
	return dir, nil
}

// A unique account or staging directory must still be claimed exclusively.
func protectCredentialDir(dir string) error {
	if err := privatefs.Protect(dir); err != nil {
		return errCredentialProtection
	}
	return nil
}

func prepareCredentialParents(b *privatefs.RetryBudget, dir, name string) error {
	for _, part := range strings.Split(filepath.Dir(name), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		dir = filepath.Join(dir, part)
		if err := b.MkdirAll(dir); err != nil {
			return errCredentialProtection
		}
	}
	return nil
}

func protectExistingCredential(b *privatefs.RetryBudget, path string) error {
	if err := b.ProtectFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errCredentialProtection
	}
	return nil
}

func accountCredentialNames(harness string) []string {
	names := append([]string{"env.json"}, loginSpecs[harness].files...)
	switch harness {
	case "claude":
		names = append(names, claudeStateFile)
	case "codex":
		names = append(names, "config.toml")
	}
	return names
}

// The interactive CLI writes directly in the account. In particular, Codex
// inherits the parent defaults on first login but copies an existing auth.json DACL.
func (m *HarnessManager) prepareAccountSignIn(harness, id string) error {
	return m.prepareAccountSignInContext(context.Background(), harness, id)
}

func (m *HarnessManager) prepareAccountSignInContext(ctx context.Context, harness, id string) error {
	b := privatefs.NewRetryBudget(ctx)
	dir, err := m.credentialDirWith(b.MkdirAll, "accounts", harness, id)
	if err != nil || runtime.GOOS != "windows" {
		return err
	}
	for _, name := range accountCredentialNames(harness) {
		if err := prepareCredentialParents(b, dir, name); err != nil {
			return err
		}
		if err := protectExistingCredential(b, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// First launch may precede both skill sync and Codex's creation of PATH aliases.
// Refresh these two exceptions before sessions in case the group appeared later.
func prepareCodexTools(dir string) error {
	skills := filepath.Join(dir, "skills")
	var result error
	if privatefs.MkdirAll(skills) != nil {
		result = errCredentialProtection
	} else if privatefs.ProtectTree(skills, skillPrivacyPolicy(skills, false)) != nil {
		// A linked child must not suppress refresh of its safe siblings. Sync
		// pins the root again and checks every destination independently.
		log.Print(harnessPrivacyWarning)
	}
	aliases := filepath.Join(dir, "tmp", "arg0-windows")
	read := func(string) privatefs.Mode { return privatefs.SandboxRead }
	if privatefs.MkdirAll(filepath.Dir(aliases)) != nil || privatefs.MkdirAll(aliases) != nil || privatefs.ProtectTree(aliases, read) != nil {
		return errCredentialProtection
	}
	return result
}

func writeCredential(path string, data []byte) error {
	return writeCredentialWith(privatefs.NewRetryBudget(context.Background()), path, data, nil)
}

// A nil expected pointer is unconditional. A pointer to a nil slice means the
// Windows destination must still be absent.
func writeCredentialWith(b *privatefs.RetryBudget, path string, data []byte, expected *[]byte) error {
	if runtime.GOOS != "windows" {
		return store.WriteMode(filepath.Dir(path), filepath.Base(path), data, 0o600, os.Rename)
	}
	// Repair the old file too, in case replacement fails and it stays in use.
	if err := protectExistingCredential(b, path); err != nil {
		return err
	}
	var err error
	if expected == nil {
		err = b.WritePrivateFileAtomic(path, data)
	} else {
		err = b.WritePrivateFileAtomicIfUnchanged(path, data, *expected)
	}
	if errors.Is(err, privatefs.ErrFileChanged) {
		return errLoginFilesChanged
	}
	if err != nil {
		return errCredentialProtection
	}
	return nil
}
