package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"apex/internal/config"
	"apex/internal/exit"
	"apex/internal/layout"
)

const (
	DefaultReapMinAgeHours = 72.0
	IgnoredLargeThreshold  = 1 << 20 // 1 MiB
	commitTimeChunkSize    = 80
)

// AuditOptions configures the 6-gate worktree auditor and dry-run/apply reaper.
type AuditOptions struct {
	CurrentDir           string
	WorktreesParents     []string
	IntegrationRefs      []string
	ProtectedBranches    []string
	IgnoredAllowlist     []string
	StaleHours           float64 // <= 0 uses config default (72h)
	FullSizes            bool
	ActiveBranches       []string
	ActivePaths          []string
	ActiveThreadsFile    string
	NoActiveThreadsOK    bool // explicit operator/orchestrator confirmation that 0 active threads exist
	Apply                bool // reap only; false = dry-run
	RemoveEmptyOrphans   bool // reap only; remove verified-empty unregistered dirs via non-recursive os.Remove
	Fetch                bool // reap/audit opt-in `git fetch` before ancestry checks
	Now                  func() time.Time
	ProcessInspector     func() ([]ProcessInfo, error)
	ActiveLeaseInspector func(root string) ([]ActiveLeaseRef, error)
}

// ActiveLeaseRef is a minimal read-only summary of an active hardware lease for Gate 2 checks.
type ActiveLeaseRef struct {
	ID    string `json:"id"`
	Pool  string `json:"pool"`
	Owner string `json:"owner"`
	PID   int    `json:"pid"`
	Cmd   string `json:"cmd"`
}

// IgnoredEntry describes one non-allowlisted git-ignored file or directory inside a worktree.
type IgnoredEntry struct {
	Path      string `json:"path"`
	IsDir     bool   `json:"is_dir"`
	SizeBytes int64  `json:"size_bytes"`
	Large     bool   `json:"large,omitempty"` // > 1 MiB
}

// AuditGates records the six fail-closed safety gates for one worktree.
type AuditGates struct {
	Gate1ThreadInactive       string `json:"gate1_thread_inactive"`        // "pass" | "fail" | "pending"
	Gate2NoProcessOrLease     bool   `json:"gate2_no_process_or_lease"`    // true = pass
	Gate3UnlockedUnprotected  bool   `json:"gate3_unlocked_unprotected"`   // true = pass
	Gate4CleanAndIgnoredSafe  bool   `json:"gate4_clean_and_ignored_safe"` // true = pass
	Gate5MergedAndPushed      bool   `json:"gate5_merged_and_pushed"`      // true = pass
	Gate6OldEnough            bool   `json:"gate6_old_enough"`             // true = pass
}

// WorktreeAuditEntry is the audit verdict for one registered git worktree.
type WorktreeAuditEntry struct {
	Name                   string         `json:"name"`
	Path                   string         `json:"path"`
	IsMain                 bool           `json:"is_main"`
	IsCurrent              bool           `json:"is_current"`
	Exists                 bool           `json:"exists"`
	Head                   string         `json:"head,omitempty"`
	Branch                 string         `json:"branch,omitempty"`
	Detached               bool           `json:"detached,omitempty"`
	Locked                 bool           `json:"locked,omitempty"`
	LockedReason           string         `json:"locked_reason,omitempty"`
	Prunable               bool           `json:"prunable,omitempty"`
	DirtyFiles             int            `json:"dirty_files"`
	StatusError            string         `json:"status_error,omitempty"`
	NonAllowlistedIgnored  []IgnoredEntry `json:"non_allowlisted_ignored,omitempty"`
	MergedInto             []string       `json:"merged_into,omitempty"`
	CommitAgeHours         *float64       `json:"commit_age_hours,omitempty"`
	MTimeAgeHours          *float64       `json:"mtime_age_hours,omitempty"`
	EffectiveAgeHours      *float64       `json:"effective_age_hours,omitempty"`
	BlockingProcesses      []string       `json:"blocking_processes,omitempty"`
	BlockingLeases         []string       `json:"blocking_leases,omitempty"`
	Gates                  AuditGates     `json:"gates"`
	FailedGates            []string       `json:"failed_gates,omitempty"`
	Classification         string         `json:"classification"` // protected | locked | candidate_reap | candidate_pending_gate1 | active_or_held
	SizeMiB                *float64       `json:"size_mib,omitempty"`
	FileCount              *int           `json:"file_count,omitempty"`
	HardlinkedFilesWarning bool           `json:"hardlinked_files_warning,omitempty"`
}

// OrphanDirEntry describes an unregistered directory found inside a dedicated worktrees parent folder.
type OrphanDirEntry struct {
	Name      string   `json:"name"`
	Path      string   `json:"path"`
	Empty     bool     `json:"empty"`
	HasDotGit bool     `json:"has_dot_git"`
	AgeHours  *float64 `json:"age_hours,omitempty"`
	SizeMiB   *float64 `json:"size_mib,omitempty"`
	FileCount *int     `json:"file_count,omitempty"`
}

// AuditCounts summarizes worktree audit totals.
type AuditCounts struct {
	TotalRegistered       int `json:"total_registered"`
	Protected             int `json:"protected"`
	Locked                int `json:"locked"`
	Clean                 int `json:"clean"`
	Dirty                 int `json:"dirty"`
	MergedAny             int `json:"merged_any"`
	CandidatesReady       int `json:"candidates_ready"`
	CandidatesPendingGate1 int `json:"candidates_pending_gate1"`
	ActiveOrHeld          int `json:"active_or_held"`
	Orphans               int `json:"orphans"`
	EmptyOrphans          int `json:"empty_orphans"`
}

// AuditReport is the read-only 6-gate audit report across all repo worktrees and orphan dirs.
type AuditReport struct {
	Root                string               `json:"root"`
	TimestampUTC        string               `json:"timestamp_utc"`
	Gate1Provided       bool                 `json:"gate1_provided"`
	Gate1Notice         string               `json:"gate1_notice,omitempty"`
	ProcessCheckError   string               `json:"process_check_error,omitempty"`
	LeaseCheckError     string               `json:"lease_check_error,omitempty"`
	IntegrationRefs     []string             `json:"integration_refs"`
	ProtectedBranches   []string             `json:"protected_branches"`
	WorktreesParents    []string             `json:"worktrees_parents,omitempty"`
	StaleHours          float64              `json:"stale_hours"`
	Counts              AuditCounts          `json:"counts"`
	Worktrees           []WorktreeAuditEntry `json:"worktrees"`
	Orphans             []OrphanDirEntry     `json:"orphans,omitempty"`
	TotalWorktreesMiB   *float64             `json:"total_worktrees_mib,omitempty"`
	TotalOrphansMiB     *float64             `json:"total_orphans_mib,omitempty"`
	ElapsedMS           float64              `json:"elapsed_ms"`
}

// ReapResult reports what `apex worker reap` would remove (dry-run) or removed (`--apply`).
type ReapResult struct {
	DryRun               bool         `json:"dry_run"`
	Audit                *AuditReport `json:"audit"`
	RemovedWorktrees     []string     `json:"removed_worktrees,omitempty"`
	RemovedEmptyOrphans  []string     `json:"removed_empty_orphans,omitempty"`
	SkippedWorktrees     []string     `json:"skipped_worktrees,omitempty"`
	Errors               []string     `json:"errors,omitempty"`
	PrunedMetadata       bool         `json:"pruned_metadata,omitempty"`
}

type porcelainWT struct {
	path           string
	head           string
	branch         string
	detached       bool
	bare           bool
	locked         bool
	lockedReason   string
	prunable       bool
	prunableReason string
}

// AuditWorktrees evaluates all 6 fail-closed safety gates across every registered worktree of root and scans
// dedicated worktree parent folders for unregistered orphan directories. Strictly read-only unless opts.Fetch is set.
func AuditWorktrees(root string, opts AuditOptions) (*AuditReport, error) {
	start := time.Now()
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	cfg, _, err := config.Load(root)
	if err != nil {
		return nil, err
	}

	if opts.Fetch {
		if _, fErr := git(root, "fetch", "--prune", "--quiet"); fErr != nil {
			return nil, fmt.Errorf("fetch before audit: %w", fErr)
		}
	}

	rawWT, err := gitRO(root, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	wts := parsePorcelainWorktrees(rawWT)

	mainCanon := canon(root)
	if len(wts) > 0 {
		mainCanon = canon(wts[0].path)
	}
	currentWTCanon := ""
	if strings.TrimSpace(opts.CurrentDir) != "" {
		if top, err := gitRO(opts.CurrentDir, "rev-parse", "--show-toplevel"); err == nil && top != "" {
			currentWTCanon = canon(top)
		} else {
			currentWTCanon = canon(opts.CurrentDir)
		}
	}

	// Gate 1 active thread inputs (fail closed if omitted).
	gate1Provided, activeBranches, activePaths, err := loadGate1Inputs(opts)
	if err != nil {
		return nil, err
	}

	// Gate 2 host processes & active hardware leases (fail closed on inspection error).
	procInspector := opts.ProcessInspector
	if procInspector == nil {
		procInspector = listHostProcesses
	}
	procs, procErr := procInspector()

	leaseInspector := opts.ActiveLeaseInspector
	if leaseInspector == nil {
		leaseInspector = readActiveLeasesReadOnly
	}
	activeLeases, leaseErr := leaseInspector(root)

	// Gate 3 protected branches.
	protected := []string{"main", "master"}
	if cfg != nil && cfg.Worktrees != nil {
		protected = append(protected, cfg.Worktrees.ProtectedBranches...)
	}
	protected = append(protected, opts.ProtectedBranches...)
	protected = dedupeStrings(protected)

	// Gate 4 ignored allowlist.
	allowlist := append([]string(nil), DefaultIgnoredAllowlist...)
	if cfg != nil && cfg.Worktrees != nil {
		allowlist = append(allowlist, cfg.Worktrees.IgnoredAllowlist...)
	}
	allowlist = append(allowlist, opts.IgnoredAllowlist...)

	// Gate 5 remote integration refs.
	integrationRefs := resolveRemoteIntegrationRefs(root, cfg, opts.IntegrationRefs)

	// Gate 6 stale threshold.
	staleHours := opts.StaleHours
	if staleHours <= 0 {
		if cfg != nil && cfg.Worktrees != nil && cfg.Worktrees.ReapMinAgeHours > 0 {
			staleHours = float64(cfg.Worktrees.ReapMinAgeHours)
		} else {
			staleHours = DefaultReapMinAgeHours
		}
	}

	// Batch commit timestamps (<=80 SHAs per invocation) and deduplicated ancestry checks.
	uniqueSHAs := dedupeSHAs(wts)
	commitTimes := batchCommitTimestamps(root, uniqueSHAs)

	type statusRes struct {
		dirty   int
		ignored []IgnoredEntry
		err     string
	}
	type sizeRes struct {
		bytes int64
		files int
	}

	mergedMap := make(map[string][]string, len(uniqueSHAs))
	var mergedMu sync.Mutex
	statusResults := make([]statusRes, len(wts))
	sizeResults := make([]*sizeRes, len(wts))

	// Discover dedicated worktrees parents & unregistered orphan directories.
	parents := discoverDedicatedParents(root, cfg, wts, opts.WorktreesParents)
	registeredSet := map[string]bool{}
	for _, w := range wts {
		registeredSet[pathKeyFold(canon(w.path))] = true
	}
	orphans := scanOrphanDirs(parents, registeredSet, now)
	orphanSizes := make([]*sizeRes, len(orphans))

	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}

	var tasks []func()
	for _, sha := range uniqueSHAs {
		for _, target := range integrationRefs {
			sha, target := sha, target
			tasks = append(tasks, func() {
				if isAncestor(root, sha, target) {
					mergedMu.Lock()
					mergedMap[sha] = append(mergedMap[sha], target)
					mergedMu.Unlock()
				}
			})
		}
	}
	for i, w := range wts {
		if w.bare {
			continue
		}
		i, w := i, w
		tasks = append(tasks, func() {
			if _, statErr := os.Stat(w.path); statErr != nil {
				statusResults[i] = statusRes{dirty: -1, err: "missing_directory"}
				return
			}
			dirty, nonAllow, sErr := StatusWithIgnored(w.path, allowlist)
			if sErr != nil {
				statusResults[i] = statusRes{dirty: -1, err: sErr.Error()}
				return
			}
			ignoredDetails := inspectIgnoredEntries(w.path, nonAllow, opts.FullSizes)
			statusResults[i] = statusRes{dirty: dirty, ignored: ignoredDetails}
		})
		if opts.FullSizes {
			tasks = append(tasks, func() {
				if _, statErr := os.Stat(w.path); statErr == nil {
					b, f := dirSizeNoLinks(w.path)
					sizeResults[i] = &sizeRes{bytes: b, files: f}
				}
			})
		}
	}
	if opts.FullSizes {
		for i, o := range orphans {
			i, o := i, o
			tasks = append(tasks, func() {
				b, f := dirSizeNoLinks(o.Path)
				orphanSizes[i] = &sizeRes{bytes: b, files: f}
			})
		}
	}
	runBounded(workers, tasks)

	report := &AuditReport{
		Root:              root,
		TimestampUTC:      now.UTC().Format(time.RFC3339),
		Gate1Provided:     gate1Provided,
		IntegrationRefs:   integrationRefs,
		ProtectedBranches: protected,
		WorktreesParents:  parents,
		StaleHours:        staleHours,
		Worktrees:         make([]WorktreeAuditEntry, 0, len(wts)),
	}
	if !gate1Provided {
		report.Gate1Notice = "Gate 1 (active harness thread check) was not provided; pass --active-threads-file, --active-branch/--active-path, or --no-active-threads-confirmed before running `apex worker reap --apply`."
	}
	if procErr != nil {
		report.ProcessCheckError = procErr.Error()
	}
	if leaseErr != nil {
		report.LeaseCheckError = leaseErr.Error()
	}

	var totalWTBytes, totalOrphanBytes int64
	for i, w := range wts {
		wtCanon := canon(w.path)
		_, statErr := os.Stat(w.path)
		exists := statErr == nil
		isMain := i == 0 || samePath(wtCanon, mainCanon)
		isCurrent := currentWTCanon != "" && samePath(wtCanon, currentWTCanon)

		entry := WorktreeAuditEntry{
			Name:         filepath.Base(w.path),
			Path:         w.path,
			IsMain:       isMain,
			IsCurrent:    isCurrent,
			Exists:       exists,
			Head:         w.head,
			Branch:       w.branch,
			Detached:     w.detached,
			Locked:       w.locked,
			LockedReason: w.lockedReason,
			Prunable:     w.prunable,
		}

		// Gate 1: active harness thread check.
		gate1State := "pending"
		if gate1Provided {
			gate1State = "pass"
			if w.branch != "" && activeBranches[w.branch] {
				gate1State = "fail"
			}
			if activePaths[pathKeyFold(wtCanon)] {
				gate1State = "fail"
			}
		}

		// Gate 2: live process & active lease check (fail-closed on error).
		gate2Pass := procErr == nil && leaseErr == nil
		if procErr == nil {
			for _, p := range procs {
				if processReferencesPath(p, w.path, wtCanon) {
					entry.BlockingProcesses = append(entry.BlockingProcesses, fmt.Sprintf("%s(pid=%d)", p.Name, p.PID))
				}
			}
		}
		if leaseErr == nil {
			for _, l := range activeLeases {
				if leaseReferencesWorktree(l, w.path, wtCanon, entry.Name) {
					entry.BlockingLeases = append(entry.BlockingLeases, fmt.Sprintf("%s:%s(pid=%d)", l.Pool, l.Owner, l.PID))
				}
			}
		}
		if len(entry.BlockingProcesses) > 0 || len(entry.BlockingLeases) > 0 {
			gate2Pass = false
		}

		// Gate 3: unlocked, non-main, non-current, non-protected branch.
		isProtected := isMain || isCurrent || matchesAnyBranchPattern(w.branch, protected)
		gate3Pass := !w.locked && !isProtected

		// Gate 4: clean working tree + only allowlisted ignored files.
		sr := statusResults[i]
		entry.DirtyFiles = sr.dirty
		entry.StatusError = sr.err
		entry.NonAllowlistedIgnored = sr.ignored
		gate4Pass := sr.err == "" && sr.dirty == 0 && len(sr.ignored) == 0
		if w.bare {
			gate4Pass = true
		}

		// Gate 5: merged & pushed ancestry into at least one configured remote integration ref.
		merged := append([]string(nil), mergedMap[w.head]...)
		sort.Strings(merged)
		entry.MergedInto = merged
		gate5Pass := len(integrationRefs) > 0 && len(merged) > 0

		// Gate 6: effective age = min(commit_age, root_mtime, gitdir/index_mtime, gitdir/HEAD_mtime).
		var ages []float64
		if ts, ok := commitTimes[w.head]; ok {
			h := round2(math.Max(0, now.Sub(time.Unix(ts, 0)).Hours()))
			entry.CommitAgeHours = &h
			ages = append(ages, h)
		}
		if exists {
			if mAge, ok := worktreeFreshMTimeAgeHours(w.path, now); ok {
				h := round2(mAge)
				entry.MTimeAgeHours = &h
				ages = append(ages, h)
			}
		}
		gate6Pass := false
		if len(ages) > 0 {
			eff := slices.Min(ages)
			entry.EffectiveAgeHours = &eff
			gate6Pass = eff >= staleHours
		}

		entry.Gates = AuditGates{
			Gate1ThreadInactive:      gate1State,
			Gate2NoProcessOrLease:    gate2Pass,
			Gate3UnlockedUnprotected: gate3Pass,
			Gate4CleanAndIgnoredSafe: gate4Pass,
			Gate5MergedAndPushed:     gate5Pass,
			Gate6OldEnough:           gate6Pass,
		}

		if gate1State == "fail" {
			entry.FailedGates = append(entry.FailedGates, "gate1_active_thread")
		} else if gate1State == "pending" {
			entry.FailedGates = append(entry.FailedGates, "gate1_pending_thread_check")
		}
		if !gate2Pass {
			if procErr != nil || leaseErr != nil {
				entry.FailedGates = append(entry.FailedGates, "gate2_inspection_error")
			} else {
				entry.FailedGates = append(entry.FailedGates, "gate2_process_or_lease")
			}
		}
		if !gate3Pass {
			if w.locked {
				entry.FailedGates = append(entry.FailedGates, "gate3_locked")
			} else {
				entry.FailedGates = append(entry.FailedGates, "gate3_protected")
			}
		}
		if !gate4Pass {
			if sr.err != "" {
				entry.FailedGates = append(entry.FailedGates, "gate4_status_error")
			} else if sr.dirty > 0 {
				entry.FailedGates = append(entry.FailedGates, "gate4_dirty")
			}
			if len(sr.ignored) > 0 {
				entry.FailedGates = append(entry.FailedGates, "gate4_non_allowlisted_ignored")
			}
		}
		if !gate5Pass {
			entry.FailedGates = append(entry.FailedGates, "gate5_unmerged_or_unpushed")
		}
		if !gate6Pass {
			entry.FailedGates = append(entry.FailedGates, "gate6_too_recent")
		}

		// Counts & classification.
		report.Counts.TotalRegistered++
		if sr.err == "" && sr.dirty == 0 {
			report.Counts.Clean++
		} else if sr.dirty > 0 {
			report.Counts.Dirty++
		}
		if gate5Pass {
			report.Counts.MergedAny++
		}
		gates2to6 := gate2Pass && gate3Pass && gate4Pass && gate5Pass && gate6Pass
		switch {
		case isProtected:
			report.Counts.Protected++
			entry.Classification = "protected"
		case w.locked:
			report.Counts.Locked++
			entry.Classification = "locked"
		case gates2to6 && gate1State == "pass":
			report.Counts.CandidatesReady++
			entry.Classification = "candidate_reap"
		case gates2to6 && gate1State == "pending":
			report.Counts.CandidatesPendingGate1++
			entry.Classification = "candidate_pending_gate1"
		default:
			report.Counts.ActiveOrHeld++
			entry.Classification = "active_or_held"
		}

		if sizeResults[i] != nil {
			mib := round2(float64(sizeResults[i].bytes) / (1024 * 1024))
			fc := sizeResults[i].files
			entry.SizeMiB = &mib
			entry.FileCount = &fc
			totalWTBytes += sizeResults[i].bytes
			if _, vErr := os.Stat(filepath.Join(w.path, ".venv")); vErr == nil {
				entry.HardlinkedFilesWarning = true
			}
		}
		report.Worktrees = append(report.Worktrees, entry)
	}

	for i := range orphans {
		if orphanSizes[i] != nil {
			mib := round2(float64(orphanSizes[i].bytes) / (1024 * 1024))
			fc := orphanSizes[i].files
			orphans[i].SizeMiB = &mib
			orphans[i].FileCount = &fc
			totalOrphanBytes += orphanSizes[i].bytes
		}
		report.Counts.Orphans++
		if orphans[i].Empty {
			report.Counts.EmptyOrphans++
		}
	}
	report.Orphans = orphans

	if opts.FullSizes {
		wtMiB := round2(float64(totalWTBytes) / (1024 * 1024))
		oMiB := round2(float64(totalOrphanBytes) / (1024 * 1024))
		report.TotalWorktreesMiB = &wtMiB
		report.TotalOrphansMiB = &oMiB
	}
	report.ElapsedMS = round2(float64(time.Since(start).Microseconds()) / 1000.0)
	return report, nil
}

// ReapWorktrees runs a 6-gate audit and either prints candidates (dry-run default) or, when opts.Apply is true,
// re-checks all 6 gates immediately per candidate before running `git worktree remove <path>` (never --force,
// never rm -rf, keeping branches). Optionally removes verified-empty orphan dirs using non-recursive os.Remove.
func ReapWorktrees(root string, opts AuditOptions) (*ReapResult, error) {
	audit, err := AuditWorktrees(root, opts)
	if err != nil {
		return nil, err
	}
	res := &ReapResult{
		DryRun: !opts.Apply,
		Audit:  audit,
	}
	if !opts.Apply {
		return res, nil
	}
	if !audit.Gate1Provided {
		return res, fmt.Errorf("%w: reap --apply refused because Gate 1 (active harness thread check) was not provided; pass --active-threads-file, --active-branch/--active-path, or --no-active-threads-confirmed", exit.Transition)
	}

	m := New(root)
	var tracked []Manifest
	if layout.WorkersEnabled(root) {
		tracked, _ = m.List()
	}

	for _, cand := range audit.Worktrees {
		if cand.Classification != "candidate_reap" {
			continue
		}
		// Re-run all 6 gates immediately before removing this specific worktree.
		recheckOpts := opts
		recheckOpts.Fetch = false
		recheckOpts.FullSizes = false
		fresh, rErr := AuditWorktrees(root, recheckOpts)
		if rErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: recheck failed: %v", cand.Path, rErr))
			res.SkippedWorktrees = append(res.SkippedWorktrees, cand.Path)
			continue
		}
		stillReady := false
		for _, fw := range fresh.Worktrees {
			if samePath(canon(fw.Path), canon(cand.Path)) && fw.Classification == "candidate_reap" {
				stillReady = true
				break
			}
		}
		if !stillReady {
			res.SkippedWorktrees = append(res.SkippedWorktrees, cand.Path)
			continue
		}
		// Never --force, never rm -rf; keep branch.
		if _, gErr := git(root, "worktree", "remove", cand.Path); gErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", cand.Path, gErr))
			res.SkippedWorktrees = append(res.SkippedWorktrees, cand.Path)
			continue
		}
		res.RemovedWorktrees = append(res.RemovedWorktrees, cand.Path)

		// If this worktree matched an active/merged manifest, mark it removed cleanly.
		for _, mf := range tracked {
			if mf.State == StateRemoved {
				continue
			}
			wtPath := m.WorktreePath(mf)
			if wtPath != "" && samePath(canon(wtPath), canon(cand.Path)) {
				mf.State = StateRemoved
				mf.Removed = m.stamp()
				_ = m.write(mf, os.Rename)
			}
		}
	}

	if opts.RemoveEmptyOrphans {
		rawWT, wtErr := gitRO(root, "worktree", "list", "--porcelain")
		regSet := map[string]bool{}
		if wtErr == nil {
			for _, w := range parsePorcelainWorktrees(rawWT) {
				regSet[pathKeyFold(canon(w.path))] = true
			}
		}
		for _, o := range audit.Orphans {
			if !o.Empty {
				continue
			}
			if wtErr != nil || regSet[pathKeyFold(canon(o.Path))] {
				continue
			}
			info, lErr := os.Lstat(o.Path)
			if lErr != nil || !info.IsDir() || isSymlinkOrReparse(info) {
				continue
			}
			ents, rdErr := os.ReadDir(o.Path)
			if rdErr != nil || len(ents) != 0 {
				continue
			}
			// Non-recursive remove: fails if anything appeared concurrently.
			if rmErr := os.Remove(o.Path); rmErr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("orphan %s: %v", o.Path, rmErr))
				continue
			}
			res.RemovedEmptyOrphans = append(res.RemovedEmptyOrphans, o.Path)
		}
	}

	if _, pErr := git(root, "worktree", "prune"); pErr == nil {
		res.PrunedMetadata = true
	} else {
		res.Errors = append(res.Errors, fmt.Sprintf("git worktree prune: %v", pErr))
	}
	return res, nil
}

func parsePorcelainWorktrees(out string) []porcelainWT {
	var list []porcelainWT
	var cur *porcelainWT
	flush := func() {
		if cur != nil {
			list = append(list, *cur)
			cur = nil
		}
	}
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimRight(raw, "\r")
		if line == "" {
			flush()
			continue
		}
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			flush()
			cur = &porcelainWT{path: filepath.Clean(p)}
			continue
		}
		if cur == nil {
			continue
		}
		switch {
		case strings.HasPrefix(line, "HEAD "):
			cur.head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
			cur.branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "detached":
			cur.detached = true
		case line == "bare":
			cur.bare = true
		case line == "locked":
			cur.locked = true
		case strings.HasPrefix(line, "locked "):
			cur.locked = true
			cur.lockedReason = strings.TrimSpace(strings.TrimPrefix(line, "locked "))
		case line == "prunable":
			cur.prunable = true
		case strings.HasPrefix(line, "prunable "):
			cur.prunable = true
			cur.prunableReason = strings.TrimSpace(strings.TrimPrefix(line, "prunable "))
		}
	}
	flush()
	return list
}

func loadGate1Inputs(opts AuditOptions) (provided bool, branches map[string]bool, paths map[string]bool, err error) {
	branches = map[string]bool{}
	paths = map[string]bool{}
	if opts.NoActiveThreadsOK {
		provided = true
	}
	for _, b := range opts.ActiveBranches {
		if b = strings.TrimSpace(b); b != "" {
			provided = true
			branches[strings.TrimPrefix(b, "refs/heads/")] = true
		}
	}
	for _, p := range opts.ActivePaths {
		if p = strings.TrimSpace(p); p != "" {
			provided = true
			paths[pathKeyFold(canon(p))] = true
		}
	}
	if strings.TrimSpace(opts.ActiveThreadsFile) == "" {
		return provided, branches, paths, nil
	}
	data, err := os.ReadFile(opts.ActiveThreadsFile)
	if err != nil {
		return false, nil, nil, fmt.Errorf("%w: read active threads file %s: %v", exit.NotFound, opts.ActiveThreadsFile, err)
	}
	type threadRec struct {
		Branch       string `json:"branch"`
		WorktreePath string `json:"worktreePath"`
		Path         string `json:"path"`
		Cwd          string `json:"cwd"`
		Settled      *bool  `json:"settled"`
		Status       string `json:"status"`
	}
	addRec := func(r threadRec) {
		if r.Settled != nil && *r.Settled {
			return
		}
		if b := strings.TrimSpace(r.Branch); b != "" {
			branches[strings.TrimPrefix(b, "refs/heads/")] = true
		}
		for _, p := range []string{r.WorktreePath, r.Path, r.Cwd} {
			if p = strings.TrimSpace(p); p != "" {
				paths[pathKeyFold(canon(p))] = true
			}
		}
	}
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "[") {
		var arr []threadRec
		if err := json.Unmarshal(data, &arr); err != nil {
			return false, nil, nil, fmt.Errorf("%w: invalid active threads JSON: %v", exit.Corrupt, err)
		}
		for _, r := range arr {
			addRec(r)
		}
		return true, branches, paths, nil
	}
	var obj struct {
		Threads        []threadRec `json:"threads"`
		ActiveBranches []string    `json:"activeBranches"`
		ActivePaths    []string    `json:"activePaths"`
		Thread         *threadRec  `json:"thread"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return false, nil, nil, fmt.Errorf("%w: invalid active threads JSON: %v", exit.Corrupt, err)
	}
	for _, r := range obj.Threads {
		addRec(r)
	}
	if obj.Thread != nil {
		addRec(*obj.Thread)
	}
	for _, b := range obj.ActiveBranches {
		if b = strings.TrimSpace(b); b != "" {
			branches[strings.TrimPrefix(b, "refs/heads/")] = true
		}
	}
	for _, p := range obj.ActivePaths {
		if p = strings.TrimSpace(p); p != "" {
			paths[pathKeyFold(canon(p))] = true
		}
	}
	return true, branches, paths, nil
}

func resolveRemoteIntegrationRefs(root string, cfg *config.Config, extra []string) []string {
	var candidates []string
	candidates = append(candidates, extra...)
	if cfg != nil && cfg.Worktrees != nil {
		candidates = append(candidates, cfg.Worktrees.IntegrationRefs...)
	}
	if len(candidates) == 0 {
		candidates = []string{"origin/main", "origin/master"}
	}
	var existing []string
	seen := map[string]bool{}
	for _, ref := range candidates {
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		// Only remote-tracking refs count as pushed ancestry!
		fullRef := ref
		if !strings.HasPrefix(fullRef, "refs/remotes/") {
			if strings.HasPrefix(fullRef, "refs/") {
				continue // local refs/heads/... never count as pushed
			}
			fullRef = "refs/remotes/" + fullRef
		}
		if _, err := gitRO(root, "rev-parse", "-q", "--verify", fullRef+"^{commit}"); err == nil {
			existing = append(existing, ref)
		}
	}
	return existing
}

func isAncestor(root, sha, ref string) bool {
	if sha == "" {
		return false
	}
	fullRef := ref
	if !strings.HasPrefix(fullRef, "refs/remotes/") {
		fullRef = "refs/remotes/" + ref
	}
	_, err := gitRO(root, "merge-base", "--is-ancestor", sha, fullRef)
	return err == nil
}

func batchCommitTimestamps(root string, shas []string) map[string]int64 {
	res := make(map[string]int64, len(shas))
	for i := 0; i < len(shas); i += commitTimeChunkSize {
		end := i + commitTimeChunkSize
		if end > len(shas) {
			end = len(shas)
		}
		args := append([]string{"log", "--no-walk", "--format=%H %ct"}, shas[i:end]...)
		out, err := gitRO(root, args...)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			if len(f) == 2 {
				if ts, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					res[f[0]] = ts
				}
			}
		}
	}
	return res
}

// worktreeFreshMTimeAgeHours checks root mtime plus worktree gitdir/index and gitdir/HEAD mtimes (O(1) stat calls)
// so subdirectory edits, staging, checkouts, and index refreshes are never missed on NTFS.
func worktreeFreshMTimeAgeHours(wtPath string, now time.Time) (float64, bool) {
	paths := []string{wtPath}
	if gitDir := resolveWorktreeGitDir(wtPath); gitDir != "" {
		paths = append(paths, filepath.Join(gitDir, "index"), filepath.Join(gitDir, "HEAD"))
	}
	var newest time.Time
	found := false
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !found || info.ModTime().After(newest) {
			newest = info.ModTime()
			found = true
		}
	}
	if !found {
		return 0, false
	}
	age := now.Sub(newest).Hours()
	if age < 0 {
		age = 0
	}
	return age, true
}

func resolveWorktreeGitDir(wtPath string) string {
	dotGit := filepath.Join(wtPath, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return dotGit
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	rest, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	gd := strings.TrimSpace(rest)
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(wtPath, gd)
	}
	return filepath.Clean(gd)
}

func inspectIgnoredEntries(wtPath string, relPaths []string, fullSizes bool) []IgnoredEntry {
	if len(relPaths) == 0 {
		return nil
	}
	out := make([]IgnoredEntry, 0, len(relPaths))
	for _, rel := range relPaths {
		full := filepath.Join(wtPath, filepath.FromSlash(strings.TrimSuffix(rel, "/")))
		info, err := os.Lstat(full)
		if err != nil {
			out = append(out, IgnoredEntry{Path: rel})
			continue
		}
		if isSymlinkOrReparse(info) {
			out = append(out, IgnoredEntry{Path: rel, IsDir: info.IsDir(), SizeBytes: 0})
			continue
		}
		if info.IsDir() {
			var sz int64
			if fullSizes {
				sz, _ = dirSizeNoLinks(full)
			} else {
				sz = dirSizeBounded(full, IgnoredLargeThreshold+1)
			}
			out = append(out, IgnoredEntry{Path: rel, IsDir: true, SizeBytes: sz, Large: sz > IgnoredLargeThreshold})
			continue
		}
		sz := info.Size()
		out = append(out, IgnoredEntry{Path: rel, IsDir: false, SizeBytes: sz, Large: sz > IgnoredLargeThreshold})
	}
	return out
}

func dirSizeBounded(root string, stopAfter int64) int64 {
	var total int64
	stack := []string{root}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		ents, err := os.ReadDir(cur)
		if err != nil {
			continue
		}
		for _, e := range ents {
			p := filepath.Join(cur, e.Name())
			info, err := os.Lstat(p)
			if err != nil || isSymlinkOrReparse(info) {
				continue
			}
			if info.IsDir() {
				stack = append(stack, p)
				continue
			}
			total += info.Size()
			if stopAfter > 0 && total >= stopAfter {
				return total
			}
		}
	}
	return total
}

func dirSizeNoLinks(root string) (int64, int) {
	var total int64
	var files int
	stack := []string{root}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		ents, err := os.ReadDir(cur)
		if err != nil {
			continue
		}
		for _, e := range ents {
			p := filepath.Join(cur, e.Name())
			info, err := os.Lstat(p)
			if err != nil || isSymlinkOrReparse(info) {
				continue
			}
			if info.IsDir() {
				stack = append(stack, p)
				continue
			}
			files++
			total += info.Size()
		}
	}
	return total, files
}

func discoverDedicatedParents(root string, cfg *config.Config, wts []porcelainWT, explicit []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		if strings.TrimSpace(dir) == "" {
			return
		}
		clean := filepath.Clean(dir)
		info, err := os.Lstat(clean)
		if err != nil || !info.IsDir() || isSymlinkOrReparse(info) {
			return
		}
		key := pathKeyFold(canon(clean))
		if !seen[key] {
			seen[key] = true
			out = append(out, clean)
		}
	}
	for _, p := range explicit {
		if resolved, err := config.ResolvePath(root, p); err == nil {
			add(resolved)
		}
	}
	if cfg != nil && cfg.Worktrees != nil {
		for _, p := range cfg.Worktrees.ParentDirs {
			if resolved, err := config.ResolvePath(root, p); err == nil {
				add(resolved)
			}
		}
	}
	workersDir := layout.Workers(root)
	add(workersDir)
	for i, w := range wts {
		if i == 0 {
			continue
		}
		parent := filepath.Dir(w.path)
		if isDedicatedWorktreesContainer(parent, workersDir) {
			add(parent)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		t3Default := filepath.Join(home, ".t3", "worktrees", filepath.Base(root))
		add(t3Default)
	}
	sort.Strings(out)
	return out
}

func isDedicatedWorktreesContainer(dir, workersDir string) bool {
	if workersDir != "" && samePath(canon(dir), canon(workersDir)) {
		return true
	}
	norm := strings.ToLower(filepath.ToSlash(filepath.Clean(dir)))
	return strings.Contains(norm, "/.t3/worktrees/") || strings.HasSuffix(norm, "/.apex/workers")
}

func scanOrphanDirs(parents []string, registered map[string]bool, now time.Time) []OrphanDirEntry {
	var orphans []OrphanDirEntry
	for _, parent := range parents {
		ents, err := os.ReadDir(parent)
		if err != nil {
			continue
		}
		for _, e := range ents {
			full := filepath.Join(parent, e.Name())
			info, err := os.Lstat(full)
			if err != nil || !info.IsDir() || isSymlinkOrReparse(info) {
				continue
			}
			if registered[pathKeyFold(canon(full))] {
				continue
			}
			sub, rdErr := os.ReadDir(full)
			empty := rdErr == nil && len(sub) == 0
			_, dotGitErr := os.Lstat(filepath.Join(full, ".git"))
			age := round2(math.Max(0, now.Sub(info.ModTime()).Hours()))
			orphans = append(orphans, OrphanDirEntry{
				Name:      e.Name(),
				Path:      full,
				Empty:     empty,
				HasDotGit: dotGitErr == nil,
				AgeHours:  &age,
			})
		}
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].Path < orphans[j].Path })
	return orphans
}

func readActiveLeasesReadOnly(root string) ([]ActiveLeaseRef, error) {
	repoCfg, _, err := config.Load(root)
	if err != nil {
		return nil, err
	}
	machineCfg, _, err := config.LoadMachine()
	if err != nil {
		return nil, err
	}
	dir, err := config.ResolvedLeaseDir(root, repoCfg, machineCfg)
	if err != nil {
		return nil, err
	}
	statePath := filepath.Join(dir, "leases.json")
	data, err := os.ReadFile(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read leases state %s: %w", statePath, err)
	}
	var st struct {
		Leases []ActiveLeaseRef `json:"leases"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse leases state %s: %w", statePath, err)
	}
	return st.Leases, nil
}

func processReferencesPath(p ProcessInfo, rawPath, canonPath string) bool {
	if p.Cwd != "" {
		cwdCanon := canon(p.Cwd)
		if samePath(cwdCanon, canonPath) || isSubPath(canonPath, cwdCanon) {
			return true
		}
	}
	if p.CmdLine == "" {
		return false
	}
	cmdNorm := strings.ToLower(strings.ReplaceAll(p.CmdLine, `\`, "/"))
	for _, candidate := range []string{rawPath, canonPath} {
		if candidate == "" {
			continue
		}
		needle := strings.ToLower(strings.ReplaceAll(candidate, `\`, "/"))
		if strings.Contains(cmdNorm, needle) {
			return true
		}
	}
	return false
}

func leaseReferencesWorktree(l ActiveLeaseRef, rawPath, canonPath, name string) bool {
	hay := strings.ToLower(strings.ReplaceAll(l.Cmd+" "+l.Owner, `\`, "/"))
	for _, candidate := range []string{rawPath, canonPath} {
		if candidate == "" {
			continue
		}
		if strings.Contains(hay, strings.ToLower(strings.ReplaceAll(candidate, `\`, "/"))) {
			return true
		}
	}
	if name != "" && strings.EqualFold(strings.TrimSpace(l.Owner), name) {
		return true
	}
	return false
}

func isSubPath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func matchesAnyBranchPattern(branch string, patterns []string) bool {
	if branch == "" {
		return false
	}
	for _, pat := range patterns {
		if pat == branch {
			return true
		}
		if strings.HasSuffix(pat, "/*") {
			prefix := strings.TrimSuffix(pat, "*")
			if strings.HasPrefix(branch, prefix) {
				return true
			}
		}
		if ok, _ := path.Match(pat, branch); ok {
			return true
		}
	}
	return false
}

func dedupeSHAs(wts []porcelainWT) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range wts {
		if w.head == "" || seen[w.head] || strings.Trim(w.head, "0") == "" {
			continue
		}
		seen[w.head] = true
		out = append(out, w.head)
	}
	sort.Strings(out)
	return out
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func pathKeyFold(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func runBounded(workers int, tasks []func()) {
	if len(tasks) == 0 {
		return
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}
	ch := make(chan func(), len(tasks))
	for _, fn := range tasks {
		ch <- fn
	}
	close(ch)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fn := range ch {
				fn()
			}
		}()
	}
	wg.Wait()
}
