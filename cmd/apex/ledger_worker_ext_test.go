package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/config"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t",
	} {
		t.Setenv(k, v)
	}
	runGitIn(t, root, "init", "-q", "-b", "main")
	runGitIn(t, root, "config", "core.autocrlf", "false")
	if err := os.WriteFile(filepath.Join(root, "init.txt"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, root, "add", "init.txt")
	runGitIn(t, root, "commit", "-q", "-m", "init")
	return root
}

func runGitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func addTestAgent(t *testing.T, root, name string) {
	t.Helper()
	dir := filepath.Join(root, ".agents", "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: test\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerShowLogSetAndFixEOLCLI(t *testing.T) {
	root := initTestGitRepo(t)
	addTestAgent(t, root, "orchestrator")

	code, _, errs := apex(t, root, "add", "task", "cli verbs", "--agent", "orchestrator")
	if code != 0 {
		t.Fatalf("add: exit %d: %s", code, errs)
	}
	if code, _, errs := apex(t, root, "set", "1", "--section", "goal", "From: user\r\nDone cleanly.", "--agent", "orchestrator"); code != 0 {
		t.Fatalf("set goal: exit %d: %s", code, errs)
	}
	if code, _, errs := apex(t, root, "log", "1", "ran check", "--agent", "orchestrator"); code != 0 {
		t.Fatalf("log: exit %d: %s", code, errs)
	}
	code, out, errs := apex(t, root, "show", "1", "--agent", "orchestrator", "--json")
	if code != 0 {
		t.Fatalf("show: exit %d: %s", code, errs)
	}
	var view struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Body  string `json:"body"`
		Path  string `json:"path"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatal(err)
	}
	if view.ID != "001" || !strings.Contains(view.Body, "Done cleanly.") || !strings.Contains(view.Body, "- ran check") {
		t.Fatalf("show json = %+v", view)
	}

	// Inject CRLF and repair via `apex ledger fix-eol`.
	raw, _ := os.ReadFile(view.Path)
	if err := os.WriteFile(view.Path, []byte(strings.ReplaceAll(string(raw), "\n", "\r\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := apex(t, root, "list", "--agent", "orchestrator"); code != 4 {
		t.Fatalf("list on CRLF: exit %d, want 4", code)
	}
	code, out, errs = apex(t, root, "ledger", "fix-eol", "--agent", "orchestrator", "--json")
	if code != 0 || !strings.Contains(out, `"count": 1`) {
		t.Fatalf("ledger fix-eol: exit %d %s\n%s", code, errs, out)
	}
	if code, _, errs := apex(t, root, "list", "--agent", "orchestrator"); code != 0 {
		t.Fatalf("list after fix-eol: exit %d: %s", code, errs)
	}
}

func TestWorkerSpawnSparseAndDomainSkillCLI(t *testing.T) {
	root := initTestGitRepo(t)
	if err := os.MkdirAll(filepath.Join(root, ".apex", "workers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "art"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "art", "big.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "code.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, root, "add", "art/big.png", "code.txt")
	runGitIn(t, root, "commit", "-q", "-m", "assets")

	if _, err := config.Save(root, &config.Config{
		Version: config.CurrentVersion,
		Worktrees: &config.WorktreesConfig{
			SparseProfiles: map[string][]string{
				"code-only": {"/*", "!/art/**/*.png"},
			},
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	// Unknown profile returns exit 1 (not found).
	if code, _, _ := apex(t, root, "worker", "spawn", "bad", "--sparse", "nope"); code != 1 {
		t.Fatalf("unknown sparse profile: exit %d, want 1", code)
	}

	code, out, errs := apex(t, root, "worker", "spawn", "lane", "--sparse", "code-only", "--skill", "code/implement,review/mod-review", "--json")
	if code != 0 {
		t.Fatalf("worker spawn --sparse: exit %d: %s", code, errs)
	}
	var wv workerView
	if err := json.Unmarshal([]byte(out), &wv); err != nil {
		t.Fatal(err)
	}
	if wv.SparseProfile != "code-only" || len(wv.Skills) != 2 || wv.Skills[0] != "code/implement" {
		t.Fatalf("spawn view = %+v", wv)
	}
	if _, err := os.Stat(filepath.Join(wv.Worktree, "art", "big.png")); !os.IsNotExist(err) {
		t.Fatalf("expected big.png excluded in sparse worktree")
	}
	if _, err := os.Stat(filepath.Join(wv.Worktree, "code.txt")); err != nil {
		t.Fatalf("expected code.txt present in sparse worktree: %v", err)
	}
}

func TestClaimAndReleaseCLI(t *testing.T) {
	root := initTestGitRepo(t)
	addTestAgent(t, root, "orchestrator")

	if code, _, errs := apex(t, root, "add", "task", "claimable work", "--agent", "orchestrator"); code != 0 {
		t.Fatalf("add: exit %d: %s", code, errs)
	}
	code, out, errs := apex(t, root, "claim", "1", "--owner", "coord-ui", "--ttl", "10m", "--start", "--json", "--agent", "orchestrator")
	if code != 0 {
		t.Fatalf("claim: exit %d: %s", code, errs)
	}
	if !strings.Contains(out, `"claimed_by": "coord-ui"`) || !strings.Contains(out, `"status": "in-progress"`) {
		t.Fatalf("claim json = %s", out)
	}
	// Competing owner fails with exit 3 (ErrTransition).
	if code, _, _ := apex(t, root, "claim", "1", "--owner", "coord-api", "--agent", "orchestrator"); code != 3 {
		t.Fatalf("competing claim exit = %d, want 3", code)
	}
	// Release by wrong owner fails with exit 3; release by owner succeeds.
	if code, _, _ := apex(t, root, "release", "1", "--owner", "coord-api", "--agent", "orchestrator"); code != 3 {
		t.Fatalf("foreign release exit = %d, want 3", code)
	}
	if code, _, errs := apex(t, root, "release", "1", "--owner", "coord-ui", "--agent", "orchestrator"); code != 0 {
		t.Fatalf("owner release exit %d: %s", code, errs)
	}
}
