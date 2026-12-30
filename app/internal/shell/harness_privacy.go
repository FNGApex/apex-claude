package shell

import (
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
func (m *HarnessManager) repairHarnessPrivacy() {
	if m.root == "" || runtime.GOOS != "windows" {
		return
	}
	for _, name := range []string{"accounts", stagingName, backupsName} {
		var policy func(string) privatefs.Mode
		if name == "accounts" {
			policy = accountPrivacy
		}
		err := privatefs.ProtectTree(filepath.Join(m.root, name), policy)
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
		if err := privatefs.MkdirAll(dir); err != nil {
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

func prepareCredentialParents(dir, name string) error {
	for _, part := range strings.Split(filepath.Dir(name), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		dir = filepath.Join(dir, part)
		if err := privatefs.MkdirAll(dir); err != nil {
			return errCredentialProtection
		}
	}
	return nil
}

func protectExistingCredential(path string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	err := privatefs.Protect(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errCredentialProtection
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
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
	dir, err := m.credentialDir("accounts", harness, id)
	if err != nil || runtime.GOOS != "windows" {
		return err
	}
	for _, name := range accountCredentialNames(harness) {
		if err := prepareCredentialParents(dir, name); err != nil {
			return err
		}
		if err := protectExistingCredential(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// First launch may precede both skill sync and Codex's creation of PATH aliases.
// Refresh these two exceptions before sessions in case the group appeared later.
func prepareCodexTools(dir string) error {
	read := func(string) privatefs.Mode { return privatefs.SandboxRead }
	prepare := func(name string) error {
		path := filepath.Join(dir, name)
		if privatefs.MkdirAll(path) != nil || privatefs.ProtectTree(path, read) != nil {
			return errCredentialProtection
		}
		return nil
	}
	skills := prepare("skills")
	if privatefs.MkdirAll(filepath.Join(dir, "tmp")) != nil {
		return errCredentialProtection
	}
	return errors.Join(skills, prepare(filepath.Join("tmp", "arg0-windows")))
}

// Never write the bytes until the open parent and the temporary file are
// private. Use the same directory handle for cleanup and atomic replacement.
func writeCredential(path string, data []byte) error {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if runtime.GOOS != "windows" {
		return store.WriteMode(dir, name, data, 0o600, os.Rename)
	}
	if err := protectExistingCredential(path); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errCredentialProtection
	}
	defer root.Close()
	tmp, err := privatefs.CreatePrivateTemp(dir, ".tmp-*")
	if err != nil {
		return errCredentialProtection
	}
	base := filepath.Base(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil || retryFile(func() error { return root.Rename(base, name) }) != nil {
		_ = root.Remove(base)
		return errors.New("cannot save the harness credentials")
	}
	return nil
}
