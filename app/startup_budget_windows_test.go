package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"apex/app/internal/envexec"
	"apex/app/internal/shell"
	"apex/internal/privatefs"
)

// A DELETE handle conflicts with repair opens but leaves the fixture intact.
func holdStartupEntry(t *testing.T, path string) {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	requirePrivacy(t, err)
	const deleteAccess = 0x10000
	h, err := syscall.CreateFile(p, deleteAccess, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	requirePrivacy(t, err)
	t.Cleanup(func() { requirePrivacy(t, syscall.CloseHandle(h)) })
}

func TestStartupSharedRepairBudget(t *testing.T) {
	state := t.TempDir()
	busy := func(path string) {
		t.Helper()
		requirePrivacy(t, os.WriteFile(path, nil, 0600))
		holdStartupEntry(t, path)
	}
	busy(filepath.Join(state, "vault.enc"))
	for i := range 9 {
		busy(filepath.Join(state, fmt.Sprintf(".state-%d.tmp", i)))
	}
	safe := []string{filepath.Join(state, "mcp_servers.json")}
	for _, tree := range []struct {
		name  string
		count int
	}{
		{"cef-cache", 10},
		{"harnesses/accounts", 4},
		{"harnesses/sign-ins", 4},
		{"harnesses/sign-in-backups", 4},
		{"tmp-env", 12},
	} {
		dir := filepath.Join(state, tree.name)
		requirePrivacy(t, os.MkdirAll(dir, 0700))
		for i := range tree.count {
			busy(filepath.Join(dir, fmt.Sprintf("busy-%02d", i)))
		}
		safe = append(safe, filepath.Join(dir, "safe"))
	}
	for _, path := range safe {
		requirePrivacy(t, os.WriteFile(path, nil, 0600))
	}
	secrets := filepath.Join(state, "ephemeral-secrets")
	requirePrivacy(t, os.Mkdir(secrets, 0700))
	holdStartupEntry(t, secrets)

	var warnings bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&warnings)
	synctest.Test(t, func(t *testing.T) {
		repairs := privatefs.NewRepairBudget(t.Context())
		start := time.Now()
		checkWait := func(want time.Duration) {
			t.Helper()
			if got := time.Since(start); got != want {
				t.Fatalf("startup retry time %v, want %v", got, want)
			}
		}
		shell.ProtectStateFilesWithRepairBudget(state, repairs)
		checkWait(500 * time.Millisecond)
		root, cleanup := prepareCEFCache(state, repairs)
		defer cleanup()
		if root != filepath.Join(state, "cef-cache") {
			t.Fatal("busy cache files triggered fallback")
		}
		checkWait(time.Second)
		shell.NewHarnessManagerWithRepairBudget(state, nil, repairs)
		checkWait(1600 * time.Millisecond)
		envexec.NewManagerWithRepairBudget(state, nil, nil, repairs)
		checkWait(2 * time.Second)
		s := shell.NewParityServiceWithRepairBudget(state, nil, nil, repairs)
		defer s.Shutdown()
		checkWait(2 * time.Second)
	})
	for _, path := range safe {
		checkPrivateTree(t, path)
	}
	if strings.Contains(warnings.String(), state) || !strings.Contains(warnings.String(), "some secret files could not be secured") {
		t.Fatal("missing secret sweep warning or leaked startup path")
	}
}
