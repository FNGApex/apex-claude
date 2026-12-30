package main

import (
	"os"
	"path/filepath"
	"testing"

	"apex/internal/privatefs"
)

func TestCachePrivacyReuse(t *testing.T) {
	state := t.TempDir()
	root := testCache(t, state)
	profile := prepareCEFProfile(root)
	if root != filepath.Join(state, "cef-cache") || profile != filepath.Join(root, "workspace-profile") {
		t.Fatal("private cache unavailable")
	}
	file := filepath.Join(profile, "Cookies")
	for range 2 {
		if err := os.WriteFile(file, []byte("dummy"), 0600); err != nil {
			t.Fatal(err)
		}
		if testCache(t, state) != root || prepareCEFProfile(root) != profile {
			t.Fatal("profile changed on reuse")
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "dummy" {
			t.Fatalf("cache contents lost: %v", err)
		}
	}
}

func testCache(t *testing.T, state string) string {
	t.Helper()
	path, cleanup := prepareCEFCache(state, privatefs.NewRepairBudget(t.Context()))
	t.Cleanup(cleanup)
	return path
}
