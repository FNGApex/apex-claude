package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"apex/app/internal/shell"
	"apex/internal/privatefs"
)

func TestStartupDaemonRepairBudget(t *testing.T) {
	state := t.TempDir()
	accounts := filepath.Join(state, "harnesses", "accounts")
	if err := os.MkdirAll(accounts, 0700); err != nil {
		t.Fatal(err)
	}
	hold := func(path string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
	}
	for i := range 40 {
		hold(filepath.Join(state, fmt.Sprintf(".state-%d.tmp", i)))
	}
	hold(filepath.Join(accounts, "busy"))
	safe := filepath.Join(accounts, "safe")
	if err := os.WriteFile(safe, nil, 0600); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(state, "control")
	if err := privatefs.WriteFileAtomic(control, nil); err != nil {
		t.Fatal(err)
	}
	want := fileDACL(t, control)
	if bytes.Equal(fileDACL(t, safe), want) {
		t.Fatal("fixture already private")
	}
	synctest.Test(t, func(t *testing.T) {
		repairs := privatefs.NewRepairBudget(t.Context())
		start := time.Now()
		opts, err := parseOptionsWithRepairBudget(nil, state, repairs)
		if err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != 2*time.Second {
			t.Fatalf("state repair waited %v", got)
		}
		shell.NewHarnessManagerWithRepairBudget(opts.cfg.StateDir, nil, repairs)
		if time.Since(start) != 2*time.Second {
			t.Fatal("daemon harness repair restarted the wait budget")
		}
	})
	if !bytes.Equal(fileDACL(t, safe), want) {
		t.Fatal("skipped safe account file after state repairs exhausted the budget")
	}
}
