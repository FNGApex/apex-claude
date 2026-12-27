package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupManifestOnlyExistingFiles(t *testing.T) {
	dir := t.TempDir()
	// Init git repo with one commit so handoff freshness can be checked.
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "master")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create .apex layout: LIVE.md, git.md, main/LIVE.md, main/skills/tip.md, and ledger/main/handoff.md.
	// Deliberately omit RULES.md and tiers.md so we verify startup does NOT list missing files.
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(".apex/LIVE.md", "# Shared\n")
	mustWrite(".apex/git.md", "# Git\n")
	mustWrite(".apex/main/LIVE.md", "# Main\n")
	mustWrite(".apex/main/skills/tip.md", "# Tip\n")
	mustWrite(".agents/skills/main/SKILL.md", "---\nname: main\ndescription: main agent\nmetadata:\n  kind: agent\n---\nLoad `state-protocol` and `git-discipline`.\n")
	mustWrite(".agents/skills/git-discipline/SKILL.md", "---\nname: git-discipline\ndescription: git rules\nmetadata:\n  kind: protocol\n---\n")

	runGit("add", ".")
	runGit("commit", "-m", "init")
	head := runGit("rev-parse", "HEAD")

	mustWrite(".apex/ledger/main/handoff.md", "---\ncheckout: "+dir+"\nbranch: master\nhead: "+head+"\n---\n## State\n- ok\n")

	// Add one open ledger item.
	var addOut, addErr bytes.Buffer
	if rc := run(dir, []string{"add", "task", "Test item", "--agent", "main"}, &addOut, &addErr); rc != 0 {
		t.Fatalf("apex add failed (%d): %s", rc, addErr.String())
	}

	// Run apex startup --agent main --json.
	var out, errBuf bytes.Buffer
	rc := run(dir, []string{"startup", "--agent", "main", "--json"}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("apex startup failed (%d): %s", rc, errBuf.String())
	}
	var m startupManifest
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("unmarshal startup json: %v\n%s", err, out.String())
	}

	if m.HandoffStatus != "fresh" {
		t.Fatalf("handoff_status = %q, want fresh", m.HandoffStatus)
	}
	if m.OpenCount != 1 || len(m.LedgerItems) != 1 {
		t.Fatalf("ledger items = %d (open=%d), want 1", len(m.LedgerItems), m.OpenCount)
	}
	// Every listed read_file must exist on disk, and missing RULES.md / tiers.md must NOT appear.
	for _, p := range m.ReadFiles {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("read_files contains non-existent path %q: %v", p, err)
		}
		base := filepath.Base(p)
		if base == "RULES.md" || base == "tiers.md" {
			t.Errorf("read_files should not list missing optional file %q", p)
		}
	}
	// Verify skills resolved.
	foundMain, foundGit := false, false
	for _, s := range m.Skills {
		if _, err := os.Stat(s.Path); err != nil {
			t.Errorf("skill %s path does not exist: %q", s.Name, s.Path)
		}
		if s.Name == "main" {
			foundMain = true
		}
		if s.Name == "git-discipline" {
			foundGit = true
		}
	}
	if !foundMain || !foundGit {
		t.Fatalf("expected main and git-discipline in skills, got %+v", m.Skills)
	}
}
