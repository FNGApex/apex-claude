package shell

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVaultMCPUnreadableSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, vaultMCPConfigFileName)
	const damaged = "{broken"
	if err := os.WriteFile(path, []byte(damaged), 0600); err != nil {
		t.Fatal(err)
	}
	m, _ := newTestVaultManager(t, dir, nil)
	svc := NewVaultService(m)
	_, update := svc.UpdateVaultMCPConfig(DefaultVaultMCPConfig())
	_, rotate := svc.RotateExternalToken()
	const want = "Vault MCP is disabled because its saved settings file can't be read"
	for _, err := range []error{update, rotate} {
		if err == nil || err.Error() != want {
			t.Fatal("expected fixed Vault MCP settings error")
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != damaged || m.server != nil || m.extTok != "" {
		t.Fatal("changed unreadable configuration or started server")
	}
	if _, err := (&VaultManager{}).RotateExternalToken(); err == nil || err.Error() != "vault is unavailable" {
		t.Fatal("unexpected unavailable error")
	}
}

func TestVaultMCPFailedWritesKeepStatus(t *testing.T) {
	dir := t.TempDir()
	em := &fakeEmitter{}
	m, _ := newTestVaultManager(t, dir, em)
	before := m.GetVaultMCPStatus()
	if err := os.Mkdir(m.configPath(), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateVaultMCPConfig(VaultMCPConfig{ExternalEnabled: true, ExternalPort: freeLocalPort(t)}); err == nil {
		t.Fatal("settings save succeeded")
	}
	if _, err := m.RotateExternalToken(); err == nil {
		t.Fatal("rotation succeeded")
	}
	if _, sent := em.last(EventVaultConfigChanged); sent || m.GetVaultMCPStatus() != before {
		t.Fatal("failed save published status, listener or token")
	}
}
