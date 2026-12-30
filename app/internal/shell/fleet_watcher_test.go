package shell

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckFleetWatcherSkill(t *testing.T) {
	writeSkill := func(t *testing.T, skillsRoot string) {
		t.Helper()
		dir := filepath.Join(skillsRoot, fleetWatcherSkillName)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# skill\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("missing everywhere", func(t *testing.T) {
		rootA := filepath.Join(t.TempDir(), "gemini-skills")
		rootB := filepath.Join(t.TempDir(), "agents-skills")
		stateDir := t.TempDir()

		st := checkFleetWatcherSkill(stateDir, []string{rootA, rootB})
		if st.Installed {
			t.Fatalf("expected not installed, got %+v", st)
		}
		if st.SkillName != "fleet-hardware-agent" {
			t.Fatalf("skillName = %q", st.SkillName)
		}
		if !strings.Contains(st.InstallHint, "scripts/install.ps1") || !strings.Contains(st.InstallHint, "scripts/install.sh") {
			t.Fatalf("unexpected installHint: %q", st.InstallHint)
		}
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{rootA, rootB, stateDir} {
			if strings.Contains(string(raw), path) {
				t.Fatalf("leaked local path %q in %s", path, raw)
			}
		}
	})

	t.Run("directory named SKILL.md does not count", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "agents-skills")
		if err := os.MkdirAll(filepath.Join(root, fleetWatcherSkillName, "SKILL.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		if st := checkFleetWatcherSkill(t.TempDir(), []string{root}); st.Installed {
			t.Fatalf("directory named SKILL.md must not count as installed: %+v", st)
		}
	})

	t.Run("installed in agents skills root", func(t *testing.T) {
		geminiRoot := filepath.Join(t.TempDir(), "gemini-skills")
		agentsRoot := filepath.Join(t.TempDir(), "agents-skills")
		writeSkill(t, agentsRoot)

		st := checkFleetWatcherSkill(t.TempDir(), []string{geminiRoot, agentsRoot})
		if !st.Installed {
			t.Fatalf("expected installed from agents skills root: %+v", st)
		}
	})

	t.Run("installed in GEMINI_CONFIG_DIR skills root", func(t *testing.T) {
		cfgDir := t.TempDir()
		writeSkill(t, filepath.Join(cfgDir, "skills"))
		t.Setenv("GEMINI_CONFIG_DIR", cfgDir)

		svc := &SwarmService{stateDir: t.TempDir()}
		st := svc.CheckFleetWatcherSkill()
		if !st.Installed || st.SkillName != "fleet-hardware-agent" {
			t.Fatalf("expected installed from GEMINI_CONFIG_DIR: %+v", st)
		}
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), cfgDir) {
			t.Fatalf("leaked local path in status JSON: %s", raw)
		}
	})

	t.Run("installed in managed agy account config skills", func(t *testing.T) {
		stateDir := t.TempDir()
		accountSkills := filepath.Join(stateDir, "harnesses", "accounts", "agy", "acc-1", "config", "skills")
		writeSkill(t, accountSkills)

		st := checkFleetWatcherSkill(stateDir, []string{filepath.Join(t.TempDir(), "empty")})
		if !st.Installed {
			t.Fatalf("expected installed from managed agy account dir: %+v", st)
		}
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), stateDir) {
			t.Fatalf("leaked stateDir path in status JSON: %s", raw)
		}
	})
}
