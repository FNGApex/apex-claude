package precommit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/config"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestPrecommitIndexCRScopeAndRouting(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "config", "core.autocrlf", "false")

	// Unborn HEAD: staged LF file passes, staged CRLF file fails (even if working tree is fixed!).
	if err := os.MkdirAll(filepath.Join(dir, "mods", "Foo"), 0o755); err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(dir, "mods", "Foo", "good.xml")
	if err := os.WriteFile(p1, []byte("<root>\n</root>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "mods/Foo/good.xml")
	res, err := Run(dir, Options{Owned: []string{"mods/Foo"}})
	if err != nil || !res.OK || res.StagedCount != 1 {
		t.Fatalf("unborn LF staged = (%+v, %v)", res, err)
	}

	// Stage a CRLF file, then overwrite working tree with LF without re-staging: MUST STILL FAIL from index!
	p2 := filepath.Join(dir, "mods", "Foo", "bad.xml")
	if err := os.WriteFile(p2, []byte("<root>\r\n</root>\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "mods/Foo/bad.xml")
	if err := os.WriteFile(p2, []byte("<root>\n</root>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = Run(dir, Options{Owned: []string{"mods/Foo"}})
	if err != nil || res.OK || len(res.Failures) != 1 || !strings.Contains(res.Failures[0], "CR byte") {
		t.Fatalf("index CRLF check = (%+v, %v), want CR failure", res, err)
	}

	// Fix staged file, commit baseline, then verify outside --owned and binary PNG are handled accurately.
	runGit(t, dir, "add", "mods/Foo/bad.xml")
	runGit(t, dir, "commit", "-q", "-m", "init")

	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Binary .png containing \r bytes must NOT fail CR check.
	if err := os.WriteFile(filepath.Join(dir, "art", "tex.png"), []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x00}, 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "art/tex.png")
	res, err = Run(dir, Options{Owned: []string{"mods/Foo"}})
	if err != nil || res.OK || !strings.Contains(res.Failures[0], "outside --owned") {
		t.Fatalf("outside --owned = (%+v, %v)", res, err)
	}
	res, err = Run(dir, Options{Owned: []string{"art/**/*.png"}})
	if err != nil || !res.OK {
		t.Fatalf("binary png with glob owned = (%+v, %v)", res, err)
	}

	// Verify check routing: skip-only binary route skips checks; unknown path fails safe and runs all!
	routes := []config.CheckRoute{
		{Name: "art-bin", WhenChanged: []string{"art/**/*.png", "art/**/*.blend"}, SkipChecks: true},
		{Name: "mods", WhenChanged: []string{"mods/**"}, Commands: []string{"echo mod-check"}},
		{Name: "full", WhenChanged: []string{"tools/**"}, Commands: []string{"echo full-check"}, MergeGateOnly: true},
	}
	cmds, matched, skipped := ResolveCheckCommands([]string{"art/tex.png"}, routes, false)
	if !skipped || len(cmds) != 0 || len(matched) != 1 || matched[0] != "art-bin" {
		t.Fatalf("art-bin route = (%v, %v, %v)", cmds, matched, skipped)
	}
	cmds, _, skipped = ResolveCheckCommands([]string{"unknown/file.go"}, routes, false)
	if skipped || len(cmds) != 1 || cmds[0] != "echo mod-check" {
		t.Fatalf("unknown path inner-loop route = (%v, %v)", cmds, skipped)
	}
	cmds, _, skipped = ResolveCheckCommands([]string{"unknown/file.go"}, routes, true)
	if skipped || len(cmds) != 2 {
		t.Fatalf("unknown path merge-gate route = (%v, %v)", cmds, skipped)
	}
}
