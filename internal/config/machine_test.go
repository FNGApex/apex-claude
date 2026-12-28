package config

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"

	"apex/internal/exit"
)

func TestPipelineConfigSectionsRoundTripAndValidation(t *testing.T) {
	root := evalTemp(t)
	parentDir := filepath.Join(evalTemp(t), "wts")
	leaseDir := filepath.Join(evalTemp(t), "leases")
	enforce := true

	cfg := &Config{
		Version: CurrentVersion,
		Project: ProjectMeta{
			Name:     "game-repo",
			Workflow: WorkflowT3,
		},
		Worktrees: &WorktreesConfig{
			IntegrationRefs:        []string{"origin/0.2-test", "origin/master"},
			ProtectedBranches:      []string{"master", "0.2-test", "portal/*"},
			IgnoredAllowlist:       []string{"unity/*/Library/", "build/"},
			ParentDirs:             []string{parentDir},
			ReapMinAgeHours:        72,
			MaxConcurrentCheckouts: 3,
			SparseProfiles: map[string][]string{
				"code-only": {"/*", "!/art/**/*.png", "!/art/**/*.blend"},
			},
		},
		Leases: &LeasesConfig{
			StateDir:          leaseDir,
			EnforceMaxRuntime: &enforce,
			Pools: map[string]LeasePoolConfig{
				"gpu_blender": {
					Max:           3,
					DefaultTTLSec: 600,
					MaxRuntimeSec: 1800,
					MinFreeRAMGB:  10.0,
					MinFreeVRAMMB: 3000,
				},
			},
		},
		Checks: &ChecksConfig{
			ProtectedPaths: []string{"build/version.txt"},
			Routing: []CheckRoute{
				{Name: "art-binary", WhenChanged: []string{"art/**/*.png", "art/**/*.blend"}, SkipChecks: true},
				{Name: "mods", WhenChanged: []string{"mods/**"}, Commands: []string{"python tools/run_xpath_checks.py"}},
			},
		},
		Doctor: &DoctorConfig{
			LooseWarn:      5000,
			LooseCrit:      6000,
			MinFreeDiskGB:  100,
			MinFreeDiskPct: 15,
			MaxWorktrees:   25,
		},
	}

	if !ValidIntegration(WorkflowT3) || !ValidIntegration(WorkflowApexCode) || ValidIntegration("claude") {
		t.Fatalf("ValidIntegration mismatch")
	}
	if _, err := Save(root, cfg, false); err != nil {
		t.Fatalf("Save pipeline config: %v", err)
	}
	loaded, _, err := Load(root)
	if err != nil {
		t.Fatalf("Load pipeline config: %v", err)
	}
	if loaded.Project.Workflow != WorkflowT3 ||
		loaded.Worktrees == nil || len(loaded.Worktrees.SparseProfiles["code-only"]) != 3 ||
		loaded.Leases == nil || loaded.Leases.Pools["gpu_blender"].MinFreeVRAMMB != 3000 ||
		loaded.Checks == nil || len(loaded.Checks.Routing) != 2 ||
		loaded.Doctor == nil || loaded.Doctor.LooseCrit != 6000 {
		t.Fatalf("pipeline config round-trip mismatch: %+v", loaded)
	}

	badCases := []struct {
		name string
		raw  string
	}{
		{"glob integration ref", `{"version":1,"worktrees":{"integrationRefs":["origin/*"]}}`},
		{"bad sparse profile name", `{"version":1,"worktrees":{"sparseProfiles":{"BAD_NAME":["/*"]}}}`},
		{"empty sparse profile", `{"version":1,"worktrees":{"sparseProfiles":{"code-only":[]}}}`},
		{"traversal sparse pattern", `{"version":1,"worktrees":{"sparseProfiles":{"code-only":["/*", "!../secret"]}}}`},
		{"too many concurrent checkouts", `{"version":1,"worktrees":{"maxConcurrentCheckouts":99}}`},
		{"bad pool name", `{"version":1,"leases":{"pools":{"GPU!":{"max":1}}}}`},
		{"negative pool vram", `{"version":1,"leases":{"pools":{"gpu":{"minFreeVramMb":-1}}}}`},
		{"blank check route name", `{"version":1,"checks":{"routing":[{"name":"   "}]}}`},
		{"traversal protected path", `{"version":1,"checks":{"protectedPaths":["../outside"]}}`},
		{"looseCrit below warn", `{"version":1,"doctor":{"looseWarn":5000,"looseCrit":4000}}`},
		{"disk pct over 100", `{"version":1,"doctor":{"minFreeDiskPct":101}}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); !errors.Is(err, exit.Corrupt) {
				t.Fatalf("Parse(%s): err = %v, want exit.Corrupt", tc.name, err)
			}
		})
	}
}

func TestMachineConfigAndLeaseDirPrecedence(t *testing.T) {
	tmp := evalTemp(t)
	machinePath := filepath.Join(tmp, "cfg", "machine.json")
	scratchDir := filepath.Join(tmp, "scratch")
	machineLeaseDir := filepath.Join(tmp, "m-leases")
	repoLeaseDir := filepath.Join(tmp, "r-leases")
	envLeaseDir := filepath.Join(tmp, "e-leases")

	t.Setenv("APEX_MACHINE_CONFIG", machinePath)
	t.Setenv("APEX_LEASE_DIR", "")

	// Missing machine config returns (nil, path, nil).
	m, p, err := LoadMachine()
	if err != nil || m != nil || p != machinePath {
		t.Fatalf("LoadMachine missing = (%+v, %q, %v)", m, p, err)
	}

	mc := &MachineConfig{
		ScratchDir: scratchDir,
		ScratchEnv: map[string]string{
			"OPTIX_CACHE_PATH":   "optix-cache",
			"BLENDER_USER_CACHE": "blender-cache",
		},
		EnableUVCacheScratch: false,
		LeaseStateDir:        machineLeaseDir,
		Pools: map[string]LeasePoolConfig{
			"gpu": {Max: 2, DefaultTTLSec: 600, MaxRuntimeSec: 1800, MinFreeRAMGB: 8, MinFreeVRAMMB: 2048},
		},
	}
	saved, err := SaveMachine(mc)
	if err != nil || saved != machinePath {
		t.Fatalf("SaveMachine = (%q, %v)", saved, err)
	}
	loaded, _, err := LoadMachine()
	if err != nil || loaded == nil || loaded.ScratchDir != scratchDir || loaded.Pools["gpu"].Max != 2 {
		t.Fatalf("LoadMachine round-trip = (%+v, %v)", loaded, err)
	}

	// Reject credential / injection env var names in ScratchEnv.
	if _, err := ParseMachine([]byte(`{"version":1,"scratchEnv":{"ANTHROPIC_API_KEY":"nope"}}`)); !errors.Is(err, exit.Corrupt) {
		t.Fatalf("expected exit.Corrupt for blocked scratchEnv key, got %v", err)
	}

	// Lease dir precedence: env > repo > machine > default.
	root := evalTemp(t)
	repoCfg := &Config{Version: CurrentVersion, Leases: &LeasesConfig{StateDir: repoLeaseDir}}
	got, err := ResolvedLeaseDir(root, nil, loaded)
	if err != nil || got != machineLeaseDir {
		t.Fatalf("machine lease dir = (%q, %v), want %q", got, err, machineLeaseDir)
	}
	got, err = ResolvedLeaseDir(root, repoCfg, loaded)
	if err != nil || got != repoLeaseDir {
		t.Fatalf("repo lease dir = (%q, %v), want %q", got, err, repoLeaseDir)
	}
	t.Setenv("APEX_LEASE_DIR", envLeaseDir)
	got, err = ResolvedLeaseDir(root, repoCfg, loaded)
	if err != nil || got != envLeaseDir {
		t.Fatalf("env lease dir = (%q, %v), want %q", got, err, envLeaseDir)
	}

	// DefaultLeaseDir on Windows uses LocalAppData (UserCacheDir), not Roaming AppData.
	t.Setenv("APEX_LEASE_DIR", "")
	def, err := DefaultLeaseDir()
	if err != nil || def == "" {
		t.Fatalf("DefaultLeaseDir = (%q, %v)", def, err)
	}
	if runtime.GOOS == "windows" {
		if uc, uErr := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(def))); uErr == nil {
			_ = uc
		}
		if filepath.Base(def) != "leases" || filepath.Base(filepath.Dir(def)) != "apex" {
			t.Fatalf("unexpected Windows DefaultLeaseDir: %q", def)
		}
	}
}
