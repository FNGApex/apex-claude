package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"apex/app/internal/browser"
	"apex/internal/store"
)

func TestSwarmHostPrivacyCancelRegistryWrite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMP", t.TempDir()) // isolate the store lock too
	path := filepath.Join(dir, swarmHostsFile)
	stateMust(t, os.WriteFile(path, []byte(legacyHosts), 0600))
	reader, err := os.Open(path) // allow reads but prevent replacement
	stateMust(t, err)
	defer reader.Close()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &SwarmService{stateDir: dir, sseCtx: ctx}
		done := make(chan error, 1)
		go func() {
			_, err := s.SetFleetPreferences(FleetPreferences{PreferLinux: false})
			done <- err
		}()
		synctest.Wait()
		lock, err := store.Lock(store.LockPath(dir, "swarm-hosts"), 0)
		if err == nil {
			lock.Release()
			t.Fatal("registry writer lost its exclusive lock")
		}
		prefs, err := s.GetFleetPreferences()
		if err != nil || !prefs.PreferLinux || len(s.hostStatuses()) != 1 {
			t.Fatal("status or registry read failed during replacement")
		}
		start := time.Now()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
			t.Fatalf("registry write returned %v after %v on shutdown", err, time.Since(start))
		}
	})
	stateMust(t, reader.Close())
	if data, err := os.ReadFile(path); err != nil || string(data) != legacyHosts {
		t.Fatal("cancelled update changed saved hosts")
	}
	_, err = (&SwarmService{stateDir: dir}).SetFleetPreferences(FleetPreferences{})
	stateMust(t, err)
}

func TestBrowserMCPStatusDuringTokenWrite(t *testing.T) {
	dir := t.TempDir()
	m := newTestBrowserManager(t, dir, nil, browser.NewMockEngineDriver(), nil)
	before, err := m.RotateBrowserExternalToken()
	stateMust(t, err)
	reader, err := os.Open(filepath.Join(dir, browserMCPConfigFileName))
	stateMust(t, err)
	defer reader.Close()

	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		go func() {
			_, err := m.RotateBrowserExternalToken()
			done <- err
		}()
		synctest.Wait()
		if m.GetBrowserMCPStatus().ExternalToken != before.ExternalToken {
			t.Fatal("status changed before token was persisted")
		}
		time.Sleep(500 * time.Millisecond)
		stateMust(t, reader.Close())
		stateMust(t, <-done)
		if m.GetBrowserMCPStatus().ExternalToken == before.ExternalToken {
			t.Fatal("status did not reflect persisted token")
		}
	})
}
