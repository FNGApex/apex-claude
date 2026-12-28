// Package doctor inspects repository Git storage, disk headroom, worktree/lease state, and known Tier-3
// pipeline anti-patterns, and provides quiet-window repository maintenance (`apex repo maintain`).
package doctor

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"apex/internal/config"
	"apex/internal/exit"
	"apex/internal/layout"
	"apex/internal/lease"
	"apex/internal/worker"
)

const (
	DefaultLooseWarn      = 5000
	DefaultLooseCrit      = 6000
	DefaultMinFreeDiskGB  = 100.0
	DefaultMinFreeDiskPct = 15.0
	DefaultMaxWorktrees   = 25
)

// Finding is one warning or critical health alert emitted by `apex doctor`.
type Finding struct {
	Severity string `json:"severity"` // "warn" | "critical"
	Code     string `json:"code"`
	Message  string `json:"message"`
	Fix      string `json:"fix,omitempty"`
}

// DiskStatus summarizes free space on one volume.
type DiskStatus struct {
	Label    string  `json:"label"`
	Volume   string  `json:"volume"`
	FreeGB   float64 `json:"free_gb"`
	TotalGB  float64 `json:"total_gb"`
	FreePct  float64 `json:"free_pct"`
}

// GitStorage summarizes `.git` object store health.
type GitStorage struct {
	CommonGitDir     string   `json:"common_git_dir"`
	LooseCount       int      `json:"loose_count"`
	LooseMiB         float64  `json:"loose_mib"`
	InPack           int      `json:"in_pack"`
	PackCount        int      `json:"pack_count"`
	SizePackGiB      float64  `json:"size_pack_gib"`
	GarbageCount     int      `json:"garbage_count"`
	GarbageWarnings  []string `json:"garbage_warnings,omitempty"`
	MIDXPresent      bool     `json:"midx_present"`
	CommitGraphKind  string   `json:"commit_graph_kind"` // "single" | "split" | "none"
	GCAuto           string   `json:"gc_auto"`
	MaintenanceAuto  string   `json:"maintenance_auto"`
	FetchCommitGraph string   `json:"fetch_write_commit_graph"`
	UntrackedCache   string   `json:"core_untracked_cache"`
	CheckoutWorkers  string   `json:"checkout_workers"`
	FSMonitor        string   `json:"core_fsmonitor"`
	PartialClone     bool     `json:"partial_clone"`
}

// Report is the structured output of `apex doctor`.
type Report struct {
	Root            string       `json:"root"`
	OK              bool         `json:"ok"` // true when zero critical findings
	Git             *GitStorage  `json:"git,omitempty"`
	Disks           []DiskStatus `json:"disks,omitempty"`
	WorktreeCount   int          `json:"worktree_count"`
	ActiveLeases    int          `json:"active_leases"`
	Findings        []Finding    `json:"findings"`
	Recommendations []string     `json:"recommendations,omitempty"`
}

// MaintainOptions controls `apex repo maintain`.
type MaintainOptions struct {
	Apply  bool
	Repack bool
}

// MaintainResult is the structured output of `apex repo maintain`.
type MaintainResult struct {
	Root           string   `json:"root"`
	DryRun         bool     `json:"dry_run"`
	LooseBefore    int      `json:"loose_before"`
	PlannedActions []string `json:"planned_actions"`
	Executed       []string `json:"executed,omitempty"`
}

// Diagnose runs strictly read-only pipeline, Git storage, disk, worktree, lease, and Tier-3 anti-pattern checks.
func Diagnose(root string) (*Report, error) {
	cfg, _, err := config.Load(root)
	if err != nil {
		return nil, err
	}
	machineCfg, _, err := config.LoadMachine()
	if err != nil {
		return nil, err
	}

	looseWarn := DefaultLooseWarn
	looseCrit := DefaultLooseCrit
	minDiskGB := DefaultMinFreeDiskGB
	minDiskPct := DefaultMinFreeDiskPct
	maxWTs := DefaultMaxWorktrees
	if cfg != nil && cfg.Doctor != nil {
		if cfg.Doctor.LooseWarn > 0 {
			looseWarn = cfg.Doctor.LooseWarn
		}
		if cfg.Doctor.LooseCrit > 0 {
			looseCrit = cfg.Doctor.LooseCrit
		}
		if cfg.Doctor.MinFreeDiskGB > 0 {
			minDiskGB = cfg.Doctor.MinFreeDiskGB
		}
		if cfg.Doctor.MinFreeDiskPct > 0 {
			minDiskPct = cfg.Doctor.MinFreeDiskPct
		}
		if cfg.Doctor.MaxWorktrees > 0 {
			maxWTs = cfg.Doctor.MaxWorktrees
		}
	}

	rep := &Report{
		Root:     root,
		OK:       true,
		Findings: []Finding{},
	}

	// Disk space checks (repo volume + scratchDir volume if distinct).
	seenVol := map[string]bool{}
	checkDisk := func(label, p string) {
		freeB, totalB, vol, ok := diskUsageForPath(p)
		if !ok {
			return
		}
		vKey := strings.ToLower(vol)
		if seenVol[vKey] {
			return
		}
		seenVol[vKey] = true
		const gib = 1024.0 * 1024.0 * 1024.0
		freeGB := math.Round((float64(freeB)/gib)*100) / 100
		totalGB := math.Round((float64(totalB)/gib)*100) / 100
		freePct := math.Round((float64(freeB)/float64(totalB))*1000) / 10
		rep.Disks = append(rep.Disks, DiskStatus{Label: label, Volume: vol, FreeGB: freeGB, TotalGB: totalGB, FreePct: freePct})
		if freeGB < minDiskGB || freePct < minDiskPct {
			sev := "warn"
			if freeGB < minDiskGB/2 || freePct < minDiskPct/2 {
				sev = "critical"
			}
			rep.Findings = append(rep.Findings, Finding{
				Severity: sev,
				Code:     "low_disk_space",
				Message:  fmt.Sprintf("%s volume %s has %.1f GiB free (%.1f%%)", label, vol, freeGB, freePct),
				Fix:      "Run `apex worker audit` then `apex worker reap --apply` to reclaim stale worktrees, or offload caches to scratchDir.",
			})
		}
	}
	checkDisk("repo", root)
	if scratch := strings.TrimSpace(os.Getenv("APEX_SCRATCH_DIR")); scratch != "" {
		checkDisk("scratch", scratch)
	} else if machineCfg != nil && strings.TrimSpace(machineCfg.ScratchDir) != "" {
		checkDisk("scratch", machineCfg.ScratchDir)
	}

	// Git storage & config checks (only if inside a git repo).
	if commonDir, err := gitRO(root, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil && commonDir != "" {
		gs := inspectGitStorage(root, filepath.Clean(commonDir))
		rep.Git = gs

		if wtOut, wErr := gitRO(root, "worktree", "list", "--porcelain"); wErr == nil {
			for _, ln := range strings.Split(wtOut, "\n") {
				if strings.HasPrefix(ln, "worktree ") {
					rep.WorktreeCount++
				}
			}
		}

		if gs.LooseCount >= looseCrit {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "critical",
				Code:     "loose_objects_critical",
				Message:  fmt.Sprintf("%d loose git objects (%.1f MiB; threshold %d)", gs.LooseCount, gs.LooseMiB, looseCrit),
				Fix:      "Run `apex repo maintain --apply --repack` in a quiet window (no active workers/leases).",
			})
		} else if gs.LooseCount >= looseWarn {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "loose_objects_warn",
				Message:  fmt.Sprintf("%d loose git objects (%.1f MiB; threshold %d)", gs.LooseCount, gs.LooseMiB, looseWarn),
				Fix:      "Schedule `apex repo maintain --apply --repack` during the next quiet window.",
			})
		}
		if gs.GarbageCount > 0 || len(gs.GarbageWarnings) > 0 {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "git_garbage_files",
				Message:  fmt.Sprintf("%d git garbage file(s) reported by count-objects (%s)", max(gs.GarbageCount, len(gs.GarbageWarnings)), strings.Join(gs.GarbageWarnings, "; ")),
				Fix:      "Inspect and clean stale 0-byte refs/objects in a quiet window.",
			})
		}
		if gs.PackCount > 1 && !gs.MIDXPresent {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "missing_midx",
				Message:  fmt.Sprintf("repo has %d packfiles without a multi-pack-index (MIDX)", gs.PackCount),
				Fix:      "Run `apex repo maintain --apply` in a quiet window to build MIDX and commit-graph.",
			})
		}
		if gs.CommitGraphKind == "none" && gs.InPack > 500 {
			rep.Recommendations = append(rep.Recommendations, "Enable `git config --local fetch.writeCommitGraph true` and run `apex repo maintain --apply`.")
		}
		if rep.WorktreeCount > maxWTs {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "worktree_sprawl",
				Message:  fmt.Sprintf("%d registered worktrees (threshold %d)", rep.WorktreeCount, maxWTs),
				Fix:      "Run `apex worker audit` and reap merged/stale worktrees after confirming Gate 1 active threads.",
			})
		}

		// Tier-3 Rejected Anti-Pattern Checks!
		if runtime.GOOS == "windows" && strings.EqualFold(gs.FSMonitor, "true") {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "critical",
				Code:     "anti_pattern_fsmonitor_windows",
				Message:  "core.fsmonitor=true is enabled on Windows: Git spawns one fsmonitor daemon per worktree, holding directory handles that break `git worktree remove` and leave orphan folders.",
				Fix:      "Disable immediately: `git config --local core.fsmonitor false` and `git fsmonitor--daemon stop`.",
			})
		}
		if rep.WorktreeCount >= 3 && gs.GCAuto != "0" {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "anti_pattern_auto_gc_multi_worktree",
				Message:  fmt.Sprintf("gc.auto is %q with %d worktrees: automatic GC can stall commits for minutes and race across linked worktrees.", emptyAsDefault(gs.GCAuto), rep.WorktreeCount),
				Fix:      "Set `git config --local gc.auto 0` and run `apex repo maintain --apply` in quiet windows when `apex doctor` warns on loose objects.",
			})
		}
		if rep.WorktreeCount >= 3 && strings.EqualFold(gs.MaintenanceAuto, "true") {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "anti_pattern_background_maintenance",
				Message:  "maintenance.auto=true is enabled on a multi-worktree repo and can race with active workers.",
				Fix:      "Disable automatic maintenance (`git config --local maintenance.auto false`) and use quiet-window `apex repo maintain`.",
			})
		}
		if gs.PartialClone {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "anti_pattern_partial_clone",
				Message:  "Repository is a partial/promisor clone: breaks offline worktrees and triggers N-way remote blob-fetch storms across parallel workers.",
				Fix:      "Use full local clones paired with per-worktree sparse-checkout profiles (`apex worker spawn --sparse`).",
			})
		}
		if gs.FetchCommitGraph != "true" {
			rep.Recommendations = append(rep.Recommendations, "Set `git config --local fetch.writeCommitGraph true` for fast history queries.")
		}
		if gs.UntrackedCache != "true" {
			rep.Recommendations = append(rep.Recommendations, "Test `git update-index --test-untracked-cache`; if OK, set `git config --local core.untrackedCache true`.")
		}
		cw := strings.TrimSpace(gs.CheckoutWorkers)
		if cw == "" || cw == "1" {
			rep.Recommendations = append(rep.Recommendations, "Set `git config --local checkout.workers 4` for faster parallel worktree checkouts (2.4–2.7x speedup on large repos).")
		}
	}

	// Windows Store python.exe alias check.
	if runtime.GOOS == "windows" {
		if pyPath, err := exec.LookPath("python"); err == nil && strings.Contains(strings.ToLower(pyPath), `\microsoft\windowsapps\python`) {
			rep.Findings = append(rep.Findings, Finding{
				Severity: "warn",
				Code:     "anti_pattern_windowsapps_python_stub",
				Message:  fmt.Sprintf("`python` on PATH resolves to the Microsoft Store stub (%s), which hangs in non-interactive shells.", pyPath),
				Fix:      "Disable App Execution Aliases for python.exe/python3.exe or put a real Python/uv binary earlier on PATH.",
			})
		}
	}

	// Active lease summary.
	if lm, err := lease.Open(root); err == nil {
		if st, sErr := lm.Status(); sErr == nil {
			rep.ActiveLeases = len(st.Active)
		}
	}

	for _, f := range rep.Findings {
		if f.Severity == "critical" {
			rep.OK = false
			break
		}
	}
	return rep, nil
}

// Maintain runs quiet-window Git maintenance (MIDX + commit-graph + optional repack), refusing if any tracked
// active worker or active hardware lease is currently running.
func Maintain(root string, opts MaintainOptions) (*MaintainResult, error) {
	if _, err := gitRO(root, "rev-parse", "--git-common-dir"); err != nil {
		return nil, fmt.Errorf("not inside a git repository: %w", err)
	}
	// Quiet-window guard: check active workers and active leases.
	if layout.WorkersEnabled(root) {
		m := worker.New(root)
		all, err := m.List()
		if err != nil {
			return nil, err
		}
		activeCount := 0
		for _, mf := range all {
			if mf.State == worker.StateActive {
				activeCount++
			}
		}
		if activeCount > 0 {
			return nil, fmt.Errorf("%w: repo maintain refused: %d active worker(s) tracked; wait for a quiet window", exit.Transition, activeCount)
		}
	}
	if lm, err := lease.Open(root); err == nil {
		if st, sErr := lm.Status(); sErr == nil && len(st.Active) > 0 {
			return nil, fmt.Errorf("%w: repo maintain refused: %d active hardware lease(s) held; wait for a quiet window", exit.Transition, len(st.Active))
		}
	}

	cfg, _, err := config.Load(root)
	if err != nil {
		return nil, err
	}
	looseWarn := DefaultLooseWarn
	if cfg != nil && cfg.Doctor != nil && cfg.Doctor.LooseWarn > 0 {
		looseWarn = cfg.Doctor.LooseWarn
	}
	commonDir, _ := gitRO(root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	gs := inspectGitStorage(root, filepath.Clean(commonDir))

	needRepack := opts.Repack || gs.LooseCount >= looseWarn
	var planned []string
	if needRepack {
		planned = append(planned, "git repack -ad --quiet")
	}
	planned = append(planned,
		"git multi-pack-index write",
		"git multi-pack-index verify",
		"git commit-graph write --reachable",
	)

	res := &MaintainResult{
		Root:           root,
		DryRun:         !opts.Apply,
		LooseBefore:    gs.LooseCount,
		PlannedActions: planned,
	}
	if !opts.Apply {
		return res, nil
	}

	steps := [][]string{}
	if needRepack {
		steps = append(steps, []string{"repack", "-ad", "--quiet"})
	}
	steps = append(steps,
		[]string{"multi-pack-index", "write"},
		[]string{"multi-pack-index", "verify"},
		[]string{"commit-graph", "write", "--reachable"},
	)
	for _, s := range steps {
		if err := gitMut(root, s...); err != nil {
			return res, err
		}
		res.Executed = append(res.Executed, "git "+strings.Join(s, " "))
	}
	return res, nil
}

func inspectGitStorage(root, commonDir string) *GitStorage {
	gs := &GitStorage{
		CommonGitDir:    commonDir,
		CommitGraphKind: "none",
	}
	// Capture BOTH stdout and stderr of count-objects -v so `warning: garbage file ...` paths are surfaced!
	stdout, stderr, _ := gitROBoth(root, "count-objects", "-v")
	counts := map[string]int{}
	for _, stream := range []string{stdout, stderr} {
		for _, raw := range strings.Split(stream, "\n") {
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			if strings.HasPrefix(strings.ToLower(line), "warning:") {
				gs.GarbageWarnings = append(gs.GarbageWarnings, line)
				continue
			}
			if k, v, ok := strings.Cut(line, ":"); ok {
				if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					counts[strings.TrimSpace(k)] = n
				}
			}
		}
	}
	gs.LooseCount = counts["count"]
	gs.LooseMiB = math.Round((float64(counts["size"])/1024.0)*100) / 100
	gs.InPack = counts["in-pack"]
	gs.PackCount = counts["packs"]
	gs.SizePackGiB = math.Round((float64(counts["size-pack"])/(1024.0*1024.0))*1000) / 1000
	gs.GarbageCount = counts["garbage"]

	packDir := filepath.Join(commonDir, "objects", "pack")
	if _, err := os.Stat(filepath.Join(packDir, "multi-pack-index")); err == nil {
		gs.MIDXPresent = true
	}
	infoDir := filepath.Join(commonDir, "objects", "info")
	if _, err := os.Stat(filepath.Join(infoDir, "commit-graph")); err == nil {
		gs.CommitGraphKind = "single"
	} else if _, err := os.Stat(filepath.Join(infoDir, "commit-graphs", "commit-graph-chain")); err == nil {
		gs.CommitGraphKind = "split"
	}

	gs.GCAuto, _ = gitRO(root, "config", "--get", "gc.auto")
	gs.MaintenanceAuto, _ = gitRO(root, "config", "--get", "maintenance.auto")
	gs.FetchCommitGraph, _ = gitRO(root, "config", "--get", "fetch.writeCommitGraph")
	gs.UntrackedCache, _ = gitRO(root, "config", "--get", "core.untrackedCache")
	gs.CheckoutWorkers, _ = gitRO(root, "config", "--get", "checkout.workers")
	gs.FSMonitor, _ = gitRO(root, "config", "--get", "core.fsmonitor")

	if out, err := gitRO(root, "config", "--get-regexp", `^(remote\..*\.promisor|extensions\.partialclone)$`); err == nil && strings.TrimSpace(out) != "" {
		gs.PartialClone = true
	}
	return gs
}

func emptyAsDefault(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(unset/default enabled)"
	}
	return s
}

func gitRO(dir string, args ...string) (string, error) {
	out, _, err := gitROBoth(dir, args...)
	return strings.TrimSpace(out), err
}

func gitROBoth(dir string, args ...string) (string, string, error) {
	full := make([]string, 0, len(args)+3)
	full = append(full, "--no-optional-locks", "-C", dir)
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func gitMut(dir string, args ...string) error {
	full := make([]string, 0, len(args)+2)
	full = append(full, "-C", dir)
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
