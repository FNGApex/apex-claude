package shell

import (
	"os"
	"path/filepath"
	"testing"

	"apex/app/internal/browser"
)

func TestBrowserMCPUnreadableSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, browserMCPConfigFileName)
	const saved = `{"version":1,"config":{"engine":"private-fixture"},"externalToken":"fixture-token"}`
	if err := os.WriteFile(path, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	svc := NewBrowserService(newTestBrowserManager(t, dir, nil, browser.NewMockEngineDriver(), nil))
	_, update := svc.UpdateBrowserMCPConfig(BrowserMCPConfig{InternalEnabled: true})
	_, rotate := svc.RotateBrowserExternalToken()
	const want = "Browser MCP is disabled because ApexCode can't read its saved settings file"
	if update == nil || update.Error() != want || rotate == nil || rotate.Error() != want {
		t.Fatal("expected fixed Browser MCP settings errors")
	}
	st := svc.GetBrowserMCPStatus()
	if st.ExternalError != want || st.ExternalToken != "" || st.InternalEnabled || st.ExternalRunning {
		t.Fatal("unexpected Browser MCP state after failed load")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != saved {
		t.Fatal("unreadable browser settings changed")
	}
}

func TestBrowserMCPUnavailable(t *testing.T) {
	svc := NewBrowserService(nil)
	_, update := svc.UpdateBrowserMCPConfig(BrowserMCPConfig{})
	_, rotate := svc.RotateBrowserExternalToken()
	const want = "browser is unavailable"
	if update == nil || update.Error() != want || rotate == nil || rotate.Error() != want {
		t.Fatal("missing browser misreported as a settings failure")
	}
}

func TestMCPStoreUnreadableSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp_servers.json")
	const saved = `{"version":"private-fixture"}`
	if err := os.WriteFile(path, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	svc := &AppService{mcpStore: NewMCPStore(dir)}
	_, save := svc.SaveMCPServer(GlobalMCPServer{Name: "fixture", Command: "fixture"})
	_, toggle := svc.ToggleMCPServer("private-id", true)
	_, remove := svc.DeleteMCPServer("private-id")
	for _, err := range []error{save, toggle, remove} {
		if err == nil || err.Error() != "Global MCP servers are disabled because ApexCode can't read their saved settings file" {
			t.Fatal("expected fixed global MCP server settings error")
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != saved || len(svc.ListMCPServers()) != 0 {
		t.Fatal("unreadable global MCP settings changed")
	}
}
