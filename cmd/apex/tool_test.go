package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/globalstore"
)

func TestToolPromotePinListAndSearchCLI(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "apex-store")
	t.Setenv(globalstore.EnvStoreDir, storeDir)
	root := initTestGitRepo(t)

	if code, _, errs := apex(t, root, "state", "init"); code != 0 {
		t.Fatalf("state init: %d %s", code, errs)
	}
	script := filepath.Join(root, "scripts", "gen_atlas.py")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("print('atlas')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errs := apex(t, root, "tool", "promote", "scripts/gen_atlas.py", "--description", "Pack sprite sheets into texture atlases.", "--tag", "2d,sprites", "--json")
	if code != 0 || !strings.Contains(out, `"name": "gen-atlas"`) {
		t.Fatalf("tool promote: %d %s\n%s", code, errs, out)
	}
	if code, _, errs := apex(t, root, "state", "sync"); code != 0 {
		t.Fatalf("state sync: %d %s", code, errs)
	}
	code, out, errs = apex(t, root, "tool", "pin", "HEAD", "--json")
	if code != 0 || !strings.Contains(out, `"pinned":`) {
		t.Fatalf("tool pin: %d %s\n%s", code, errs, out)
	}
	// Discoverable from a completely unrelated repo via apex skill search!
	other := initTestGitRepo(t)
	code, out, errs = apex(t, other, "skill", "search", "atlas")
	if code != 0 || !strings.Contains(out, "gen-atlas") {
		t.Fatalf("cross-repo skill search atlas: %d %s\n%s", code, errs, out)
	}
}
