package shell

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"apex/app/internal/browser"
	"apex/app/internal/browsermcp"
)

// A hard-linked file remains readable on Windows, but privatefs refuses replacement.
func blockMCPReplacement(t *testing.T, path string) func() {
	t.Helper()
	link := filepath.Join(t.TempDir(), "linked")
	stateMust(t, os.Link(path, link))
	return func() { stateMust(t, os.Remove(link)) }
}

func checkMCPWriteFailure(t *testing.T, err error) {
	t.Helper()
	if err == nil || err.Error() != "privatefs: cannot secure filesystem entry" {
		t.Fatal("expected fixed protected write error")
	}
}

func checkBrowserPing(t *testing.T, url, token string, want int) {
	t.Helper()
	code, _ := callBrowserMCP(t, url, token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if code != want {
		t.Fatalf("browser ping returned %d, want %d", code, want)
	}
}

func checkBrowserFile(t *testing.T, path string, want browserMCPFile) {
	t.Helper()
	data, err := os.ReadFile(path)
	stateMust(t, err)
	var saved browserMCPFile
	if json.Unmarshal(data, &saved) != nil || saved != want {
		t.Fatal("saved browser settings differ from expected commit")
	}
}

func TestBrowserMCPFailedWriteKeepsRunningListener(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, browserMCPConfigFileName)
	cfg := BrowserMCPConfig{InternalEnabled: true, ExternalEnabled: true, ExternalPort: freeLocalPort(t), Engine: "mock"}
	saved := browserMCPFile{Version: browserMCPFileVersion, Config: cfg, ExternalToken: strings.Repeat("a1", 32)}
	stateMust(t, writePrivateJSON(path, saved))
	unblock := blockMCPReplacement(t, path)
	em := &fakeEmitter{}
	m := newTestBrowserManager(t, dir, nil, browser.NewMockEngineDriver(), em)
	before := m.GetBrowserMCPStatus()
	if !before.ExternalRunning || before.ExternalToken != saved.ExternalToken || before.InternalURL == "" {
		t.Fatal("readable settings did not start both listeners")
	}
	checkBrowserPing(t, before.ExternalURL, saved.ExternalToken, http.StatusOK)

	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	disabled := DefaultBrowserMCPConfig()
	for _, change := range []func() (BrowserMCPStatus, error){
		m.RotateBrowserExternalToken,
		func() (BrowserMCPStatus, error) { return m.UpdateBrowserMCPConfig(disabled) },
	} {
		result, err := change()
		checkMCPWriteFailure(t, err)
		if result.ExternalToken != "" || em.count(EventBrowserConfigChanged) != 0 || logs.Len() != 0 {
			t.Fatal("failed write returned a token, broadcast a change or wrote to the log")
		}
		if !reflect.DeepEqual(m.GetBrowserMCPStatus(), before) || m.GetBrowserStatus().ConfiguredEngine != cfg.Engine {
			t.Fatal("failed write changed status, engine or listeners")
		}
		checkBrowserPing(t, before.ExternalURL, saved.ExternalToken, http.StatusOK)
		checkBrowserFile(t, path, saved)
	}

	unblock()
	rotated, err := m.RotateBrowserExternalToken()
	stateMust(t, err)
	if !rotated.ExternalRunning || !browsermcp.IsValidToken(rotated.ExternalToken) || rotated.ExternalToken == saved.ExternalToken {
		t.Fatal("rotation did not recover")
	}
	checkBrowserPing(t, before.ExternalURL, saved.ExternalToken, http.StatusUnauthorized)
	checkBrowserPing(t, before.ExternalURL, rotated.ExternalToken, http.StatusOK)
	saved.ExternalToken = rotated.ExternalToken
	checkBrowserFile(t, path, saved)
	event, ok := em.last(EventBrowserConfigChanged)
	if !ok || event.payload.(BrowserMCPStatus).ExternalToken != "" {
		t.Fatal("missing redacted rotation event")
	}

	after, err := m.UpdateBrowserMCPConfig(disabled)
	stateMust(t, err)
	if after.ExternalRunning || after.InternalURL != "" || after.ExternalToken != saved.ExternalToken || m.GetBrowserStatus().ConfiguredEngine != disabled.Engine {
		t.Fatal("listener and engine update did not recover")
	}
	saved.Config = disabled
	checkBrowserFile(t, path, saved)
}

func TestBrowserMCPFailedStartupTokenWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, browserMCPConfigFileName)
	cfg := BrowserMCPConfig{InternalEnabled: true, ExternalEnabled: true, ExternalPort: freeLocalPort(t), Engine: "mock"}
	saved := browserMCPFile{Version: browserMCPFileVersion, Config: cfg}
	stateMust(t, writePrivateJSON(path, saved))
	unblock := blockMCPReplacement(t, path)
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	defer log.SetFlags(log.Flags())
	log.SetFlags(0)
	log.SetOutput(&logs)
	m := newTestBrowserManager(t, dir, nil, browser.NewMockEngineDriver(), nil)
	const warning = "Browser MCP could not save its external token"
	before := m.GetBrowserMCPStatus()
	if before.ExternalError != warning || logs.String() != warning+"\n" || !before.ExternalEnabled || before.InternalURL == "" ||
		before.ExternalRunning || before.ExternalToken != "" || before.ExternalURL != "" {
		t.Fatal("startup exposed an unsaved token, changed listeners or emitted an unexpected error")
	}
	result, err := m.UpdateBrowserMCPConfig(cfg)
	checkMCPWriteFailure(t, err)
	if result.ExternalToken != "" || !reflect.DeepEqual(m.GetBrowserMCPStatus(), before) {
		t.Fatal("update exposed an unsaved token or changed running status")
	}
	checkBrowserFile(t, path, saved)

	unblock()
	after, err := m.UpdateBrowserMCPConfig(cfg)
	stateMust(t, err)
	if !after.ExternalRunning || !browsermcp.IsValidToken(after.ExternalToken) || after.ExternalError != "" {
		t.Fatal("external listener did not recover")
	}
	saved.ExternalToken = after.ExternalToken
	checkBrowserFile(t, path, saved)
	checkBrowserPing(t, after.ExternalURL, after.ExternalToken, http.StatusOK)
}

func TestMCPStoreFailedWritesKeepCommittedServers(t *testing.T) {
	dir := t.TempDir()
	s := NewMCPStore(dir)
	active := GlobalMCPServer{Name: "active", Command: "original", Enabled: true}
	_, err := s.Save(active)
	stateMust(t, err)
	before, err := s.Save(GlobalMCPServer{Name: "disabled", Command: "disabled"})
	stateMust(t, err)
	unblock := blockMCPReplacement(t, s.filePath())
	add := GlobalMCPServer{Name: "new", Command: "uncommitted", Enabled: true}
	replace := before[0]
	replace.Command = "replacement"
	for _, edit := range []func() ([]GlobalMCPServer, error){
		func() ([]GlobalMCPServer, error) { return s.Save(add) },
		func() ([]GlobalMCPServer, error) { return s.Save(replace) },
		func() ([]GlobalMCPServer, error) { return s.SetEnabled(before[1].ID, true) },
		func() ([]GlobalMCPServer, error) { return s.Delete(before[0].ID) },
	} {
		result, err := edit()
		checkMCPWriteFailure(t, err)
		if result != nil {
			t.Fatal("failed edit returned an unpublished snapshot")
		}
		for _, store := range []*MCPStore{s, NewMCPStore(dir)} {
			live := store.ForSession(true, true)
			if !reflect.DeepEqual(store.List(), before) || len(live) != 1 || live[0].Command != active.Command {
				t.Fatal("failed edit changed committed servers or session injection")
			}
		}
	}
	unblock()
	list, err := s.Save(add)
	stateMust(t, err)
	if len(list) != 3 || list[2].ID != "mcp-3" || !reflect.DeepEqual(NewMCPStore(dir).List(), list) {
		t.Fatal("recovery lost a server or consumed an ID on failure")
	}
	list[2].Command = "caller-edit"
	if !reflect.DeepEqual(NewMCPStore(dir).List(), s.List()) {
		t.Fatal("caller could mutate committed snapshot")
	}
}

func TestMCPStoreReadsDuringWriteRetry(t *testing.T) {
	dir := t.TempDir()
	s := NewMCPStore(dir)
	before, err := s.Save(GlobalMCPServer{Name: "first", Command: "original", Enabled: true})
	stateMust(t, err)
	reader, err := os.Open(s.filePath()) // allow reads but deny replacement
	stateMust(t, err)
	defer reader.Close()
	done := make(chan error, 2)
	go func() {
		_, err := s.Save(GlobalMCPServer{Name: "second", Command: "new", Enabled: true})
		done <- err
	}()
	waitVaultWrite(t, s.filePath())
	go func() {
		_, err := s.SetEnabled(before[0].ID, false)
		done <- err
	}()
	read := make(chan bool, 1)
	go func() {
		live := s.ForSession(true, true)
		read <- len(live) == 1 && live[0].Command == "original" && reflect.DeepEqual(s.List(), before)
	}()
	select {
	case ok := <-read:
		if !ok {
			t.Fatal("uncommitted server visible during retry")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("busy settings file blocked list or session injection")
	}
	select {
	case <-done:
		t.Fatal("writer finished before replacement was possible")
	case <-time.After(500 * time.Millisecond):
	}
	stateMust(t, reader.Close())
	stateMust(t, <-done)
	stateMust(t, <-done)
	live := s.ForSession(true, true)
	if len(live) != 1 || live[0].Command != "new" || len(s.List()) != 2 || !reflect.DeepEqual(NewMCPStore(dir).List(), s.List()) {
		t.Fatal("queued edit lost the first write or diverged from disk")
	}
}
