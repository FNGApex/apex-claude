package toolbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/globalstore"
	"apex/internal/layout"
	"apex/internal/skills"
)

func TestPromoteDiscoverOverrideAndPin(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "apex-store")
	t.Setenv(globalstore.EnvStoreDir, storeDir)
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t",
	} {
		t.Setenv(k, v)
	}
	if _, err := globalstore.Init("", "main"); err != nil {
		t.Fatal(err)
	}

	// Project A has a script to promote.
	projA := t.TempDir()
	scriptPath := filepath.Join(projA, "tools", "mesh_check.py")
	if err := os.MkdirAll(filepath.Dir(scriptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptPath, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Promote(projA, PromoteOptions{
		SrcPath:     "tools/mesh_check.py",
		Description: "Validate 3D mesh topology and normals.",
		Tags:        []string{"3d", "assets"},
	})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if res.Name != "mesh-check" || !res.Scaffolded || res.CopiedFiles != 1 {
		t.Fatalf("PromoteResult = %+v", res)
	}

	// Unrelated Project B automatically discovers the promoted tool via layout.SkillRoots!
	projB := t.TempDir()
	all, _ := skills.Discover(layout.SkillRoots(projB))
	found := skills.Find(all, "mesh-check")
	if found == nil || found.Source != "toolbox" {
		t.Fatalf("Project B discovery = %+v, want source=toolbox", found)
	}

	// Local override in Project B wins over shared toolbox.
	localSkill := filepath.Join(projB, ".agents", "skills", "mesh-check")
	if err := os.MkdirAll(localSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localSkill, "SKILL.md"), []byte("---\nname: mesh-check\ndescription: local override\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	allOverride, _ := skills.Discover(layout.SkillRoots(projB))
	over := skills.Find(allOverride, "mesh-check")
	if over == nil || over.Source != "repo" || over.Description != "local override" {
		t.Fatalf("local override = %+v, want source=repo", over)
	}

	// Pinning records HEAD SHA and detects drift when toolbox advances.
	if _, err := globalstore.Sync(globalstore.SyncOptions{Message: "add mesh-check", NoPull: true, NoPush: true}); err != nil {
		t.Fatal(err)
	}
	pinRes, err := Pin(projA, "HEAD", false)
	if err != nil || pinRes.Pinned == "" {
		t.Fatalf("Pin = (%+v, %v)", pinRes, err)
	}
	st1, err := Status(projA)
	if err != nil || st1.Drifted || st1.Pinned != pinRes.Pinned {
		t.Fatalf("Status before drift = (%+v, %v)", st1, err)
	}
	// Advance global store HEAD -> Status reports drift!
	if _, err := globalstore.AppendNote("GLOBAL.md", "advance toolbox"); err != nil {
		t.Fatal(err)
	}
	if _, err := globalstore.Sync(globalstore.SyncOptions{Message: "advance", NoPull: true, NoPush: true}); err != nil {
		t.Fatal(err)
	}
	st2, err := Status(projA)
	if err != nil || !st2.Drifted || !strings.Contains(strings.Join(st2.Tools, ","), "mesh-check") {
		t.Fatalf("Status after drift = (%+v, %v)", st2, err)
	}
}
