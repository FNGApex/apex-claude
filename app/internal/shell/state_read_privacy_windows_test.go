package shell

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"apex/app/internal/browser"
)

// Simulate both kinds of sharing conflict. Release before trying updates so
// a failed write cannot mask a manager that forgot its startup read failure.
func holdStateFile(t *testing.T, path string, share uint32) func() {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	stateMust(t, err)
	h, err := syscall.CreateFile(name, syscall.GENERIC_WRITE, share, nil, syscall.OPEN_EXISTING, 0, 0)
	stateMust(t, err)
	closeFile := func() {
		if h != syscall.InvalidHandle {
			stateMust(t, syscall.CloseHandle(h))
			h = syscall.InvalidHandle
		}
	}
	t.Cleanup(closeFile)
	return closeFile
}

func TestStateReadPrivacy(t *testing.T) {
	token := strings.Repeat("a1", 32)
	for _, tc := range []struct{ name, feature, contents string }{
		{"mcp_servers.json", "global MCP servers", `{"version":1,"servers":[{"name":"example","enabled":true,"command":"fixture"}]}`},
		{vaultMCPConfigFileName, "vault MCP", `{"version":1,"config":{"internalEnabled":true},"externalToken":"` + token + `"}`},
		{browserMCPConfigFileName, "browser MCP", `{"version":1,"config":{"internalEnabled":true,"engine":"mock"},"externalToken":"` + token + `"}`},
	} {
		for _, mode := range []string{"busy", "hardlink", "unreadable", "symlink", "junction", "malformed"} {
			t.Run(tc.feature+"/"+mode, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, tc.name)
				target := path
				if mode == "hardlink" || mode == "symlink" || mode == "junction" {
					target = filepath.Join(t.TempDir(), "target")
				}
				contents := tc.contents
				if mode == "malformed" {
					contents = `{"version":"` + token + `"}`
				}
				stateMust(t, os.WriteFile(target, []byte(contents), 0600))
				release := func() {}
				switch mode {
				case "busy":
					release = holdStateFile(t, path, syscall.FILE_SHARE_READ)
				case "unreadable":
					release = holdStateFile(t, path, 0)
				case "hardlink":
					stateMust(t, os.Link(target, path))
				case "junction":
					stateMust(t, linkDir(filepath.Dir(target), path))
				case "symlink":
					if err := os.Symlink(target, path); errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
						t.Skip("symlink privilege unavailable")
					} else {
						stateMust(t, err)
					}
				}
				var logs bytes.Buffer
				defer log.SetOutput(log.Writer())
				defer log.SetFlags(log.Flags())
				log.SetFlags(0)
				log.SetOutput(&logs)
				ProtectStateFiles(dir)
				readable := mode == "busy" || mode == "hardlink"
				switch tc.name {
				case "mcp_servers.json":
					s := NewMCPStore(dir)
					release()
					if (len(s.ForSession(true, true)) == 1) != readable {
						t.Fatal("unexpected global MCP availability")
					}
					if !readable {
						if _, err := s.Save(GlobalMCPServer{Name: "new", Command: "fixture", Enabled: true}); err == nil || len(s.List()) != 0 {
							t.Fatal("accepted updates after failed load")
						}
					}
				case vaultMCPConfigFileName:
					m, store := newTestVaultManager(t, dir, nil)
					release()
					st := m.GetVaultMCPStatus()
					if m.Store() != store || !store.Status().Initialized || st.InternalEnabled != readable || (st.ExternalToken == token) != readable {
						t.Fatal("unexpected vault availability or config")
					}
					if !readable {
						_, update := m.UpdateVaultMCPConfig(VaultMCPConfig{ExternalEnabled: true})
						_, rotate := m.RotateExternalToken()
						if update == nil || rotate == nil || m.server != nil || m.extTok != "" {
							t.Fatal("vault MCP accepted changes after failed load")
						}
					}
				case browserMCPConfigFileName:
					// Legacy seeding must only happen for an absent browser file.
					vm := &VaultManager{cfg: VaultMCPConfig{BrowserInternalEnabled: true}}
					m := newTestBrowserManager(t, dir, vm, browser.NewMockEngineDriver(), nil)
					release()
					st := m.GetBrowserMCPStatus()
					if m.browser == nil || st.InternalEnabled != readable || (st.ExternalToken == token) != readable {
						t.Fatal("unexpected browser availability or config")
					}
					if !readable {
						_, update := m.UpdateBrowserMCPConfig(BrowserMCPConfig{ExternalEnabled: true})
						_, rotate := m.RotateBrowserExternalToken()
						if update == nil || rotate == nil || m.server != nil || m.extTok != "" {
							t.Fatal("browser MCP accepted changes after failed load")
						}
					}
				}
				want := ""
				if mode != "malformed" {
					want = stateProtectionWarning + "\n"
				}
				if !readable {
					want += "apexcode: " + tc.feature + " disabled because "
					if tc.name == "mcp_servers.json" {
						want += "their"
					} else {
						want += "its"
					}
					want += " configuration could not be read\n"
				}
				if logs.String() != want {
					t.Fatal("expected only fixed, feature-specific warnings")
				}
				b, err := os.ReadFile(target)
				stateMust(t, err)
				if string(b) != contents {
					t.Fatal("configuration changed")
				}
				if mode == "symlink" || mode == "junction" {
					if _, err := os.Readlink(path); err != nil {
						t.Fatal("link replaced")
					}
				}
			})
		}
	}
}
