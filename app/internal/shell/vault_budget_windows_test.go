package shell

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"apex/app/internal/vault"
	"apex/app/internal/vaultmcp"
)

// The state privacy fixture writes a standalone manager without a listener.
func (m *VaultManager) persistConfigLocked() error {
	return m.persistConfig(m.cfg, m.extTok)
}

// Wait for privatefs to stage the replacement before probing responsiveness.
func waitVaultWrite(t *testing.T, path string) {
	t.Helper()
	pattern := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if files, _ := filepath.Glob(pattern); len(files) != 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("write did not reach busy replacement")
}

func TestVaultBudgetBusyImport(t *testing.T) {
	dir := t.TempDir()
	m, _ := newTestVaultManager(t, dir, nil)
	old, err := m.SaveCredential(vault.CredentialInput{
		Name: "fixture", Kind: vault.KindPassword, Username: "user", Domains: []string{"example.test"}, Password: "old",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "vault.enc")
	release := holdStateFile(t, path, syscall.FILE_SHARE_READ)
	done := make(chan error, 1)
	go func() {
		_, err := m.ImportBrowserPasswords(vault.BrowserImportRequest{
			DuplicateMode: "update",
			CSVText:       "name,url,username,password\nfixture,https://example.test,user,new\nsecond,https://second.test,user,dummy\n",
		})
		done <- err
	}()
	waitVaultWrite(t, path)
	read := make(chan bool, 1)
	go func() {
		got, err := m.RevealCredential(old.ID)
		read <- err == nil && got.Password == "old" && len(m.ListCredentials("")) == 1 && len(m.ListAudit(10)) == 1
	}()
	select {
	case ok := <-read:
		if !ok {
			t.Fatal("uncommitted import visible or audit unavailable")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("busy vault blocked reads or audit")
	}
	// A queued update omitting the password must preserve the imported one.
	updated := make(chan error, 1)
	go func() {
		_, err := m.SaveCredential(vault.CredentialInput{ID: old.ID, Name: "renamed", Domains: []string{"example.test"}})
		updated <- err
	}()
	time.Sleep(500 * time.Millisecond)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
	got, err := m.RevealCredential(old.ID)
	if err != nil || got.Name != "renamed" || got.Password != "new" || len(m.ListCredentials("")) != 2 {
		t.Fatal("concurrent update lost imported changes")
	}
}

func TestVaultBudgetBusyRotation(t *testing.T) {
	m, _ := newTestVaultManager(t, t.TempDir(), nil)
	before, err := m.RotateExternalToken()
	if err != nil {
		t.Fatal(err)
	}
	release := holdStateFile(t, m.configPath(), syscall.FILE_SHARE_READ)
	done := make(chan error, 1)
	go func() {
		_, err := m.RotateExternalToken()
		done <- err
	}()
	waitVaultWrite(t, m.configPath())
	read := make(chan bool, 1)
	go func() {
		_, ok := m.MCPServerForThread("fixture")
		read <- ok && m.GetVaultMCPStatus() == before
	}()
	select {
	case ok := <-read:
		if !ok {
			t.Fatal("busy rotation changed status or disabled another session")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("rotation blocked status or another session")
	}
	release()
	if err := <-done; err != nil || m.GetVaultMCPStatus().ExternalToken == before.ExternalToken {
		t.Fatal("rotation did not commit")
	}
}

func TestVaultBudgetBusyDotEnv(t *testing.T) {
	dir := t.TempDir()
	m, _ := newTestVaultManager(t, dir, nil)
	old, err := m.SaveCredential(vault.CredentialInput{Name: "old", Kind: vault.KindSecret, EnvVar: "OLD", Value: "dummy"})
	if err != nil {
		t.Fatal(err)
	}
	release := holdStateFile(t, filepath.Join(dir, "vault.enc"), syscall.FILE_SHARE_READ)
	start := time.Now()
	res, err := m.ImportDotEnv(vault.DotEnvImportRequest{DuplicateMode: "update", EnvText: "OLD=changed\nNEW=dummy\nMORE=dummy\n"})
	elapsed := time.Since(start)
	release()
	if err != nil || res.Skipped != 3 || len(res.Warnings) != 3 || elapsed < time.Second || elapsed > 3500*time.Millisecond {
		t.Fatalf("expected three failed rows within one retry budget, took %v", elapsed)
	}
	if got, err := m.RevealCredential(old.ID); err != nil || got.Value != "dummy" || len(m.ListCredentials("")) != 1 {
		t.Fatal("busy import changed credentials")
	}
}

func TestVaultBudgetCancelApproval(t *testing.T) {
	dir := t.TempDir()
	m, _ := newTestVaultManager(t, dir, nil)
	if _, err := m.SaveCredential(vault.CredentialInput{Name: "old", Kind: vault.KindSecret, EnvVar: "OLD", Value: "dummy"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "vault.enc")
	release := holdStateFile(t, path, syscall.FILE_SHARE_READ)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 2)
	go func() {
		_, err := m.RequestVaultEntry(ctx, vaultmcp.VaultEntryRequest{Name: "new", Kind: vault.KindSecret, EnvVar: "NEW"})
		done <- err
	}()
	req := waitForPendingVaultRequest(t, NewVaultService(m))
	go func() {
		_, err := m.ResolvePendingRequest(ResolveVaultRequestInput{RequestID: req.ID, Approved: true, Credential: &vault.CredentialInput{Value: "dummy"}})
		done <- err
	}()
	waitVaultWrite(t, path)
	cancel()
	for range 2 {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal("request or approval did not honor cancellation")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("cancelled approval kept waiting")
		}
	}
	release()
	if len(m.ListCredentials("")) != 1 || len(m.ListPendingRequests()) != 0 {
		t.Fatal("cancelled approval persisted or stayed pending")
	}
}
