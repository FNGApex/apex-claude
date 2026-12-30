package shell

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	fleetWatcherSkillName   = "fleet-hardware-agent"
	fleetWatcherInstallHint = "Run scripts/install.ps1 -Integration apexcode (Windows) or scripts/install.sh --integration apexcode (macOS/Linux), then refresh."
)

// FleetWatcherSkillStatus reports whether the fleet-hardware-agent skill is installed
// without exposing local filesystem paths.
type FleetWatcherSkillStatus struct {
	Installed   bool   `json:"installed"`
	SkillName   string `json:"skillName"`
	InstallHint string `json:"installHint"`
}

// CheckFleetWatcherSkill checks standard skill locations and managed AGY account config
// directories for fleet-hardware-agent/SKILL.md.
func (s *SwarmService) CheckFleetWatcherSkill() FleetWatcherSkillStatus {
	stateDir := ""
	if s != nil {
		stateDir = s.stateDir
	}
	var roots []string
	home, homeErr := os.UserHomeDir()
	if cfgDir := strings.TrimSpace(os.Getenv("GEMINI_CONFIG_DIR")); cfgDir != "" {
		roots = append(roots, filepath.Join(cfgDir, "skills"))
	} else if homeErr == nil && strings.TrimSpace(home) != "" {
		roots = append(roots, filepath.Join(home, ".gemini", "config", "skills"))
	}
	if homeErr == nil && strings.TrimSpace(home) != "" {
		roots = append(roots, filepath.Join(home, ".agents", "skills"))
	}
	return checkFleetWatcherSkill(stateDir, roots)
}

func checkFleetWatcherSkill(stateDir string, roots []string) FleetWatcherSkillStatus {
	status := FleetWatcherSkillStatus{
		SkillName:   fleetWatcherSkillName,
		InstallHint: fleetWatcherInstallHint,
	}
	for _, root := range roots {
		if hasRegularSkillFile(root, fleetWatcherSkillName) {
			status.Installed = true
			return status
		}
	}
	if sd := strings.TrimSpace(stateDir); sd != "" {
		agyRoot := filepath.Join(sd, "harnesses", "accounts", "agy")
		entries, err := os.ReadDir(agyRoot)
		if err == nil {
			for _, entry := range entries {
				skillsDir := filepath.Join(agyRoot, entry.Name(), "config", "skills")
				if hasRegularSkillFile(skillsDir, fleetWatcherSkillName) {
					status.Installed = true
					return status
				}
			}
		}
	}
	return status
}

func hasRegularSkillFile(skillsRoot, skillName string) bool {
	if strings.TrimSpace(skillsRoot) == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(skillsRoot, skillName, "SKILL.md"))
	return err == nil && info.Mode().IsRegular()
}
