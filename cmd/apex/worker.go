package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"apex/internal/config"
	"apex/internal/exit"
	"apex/internal/layout"
	"apex/internal/repo"
	"apex/internal/worker"
)

// workerView is a manifest with its derived worktree path and, unless removed, what git says now.
type workerView struct {
	worker.Manifest
	Worktree string       `json:"worktree"`
	Live     *worker.Live `json:"live,omitempty"`
}

// workerCmd validates every flag and argument before touching git or the disk, so usage errors always exit 64.
func workerCmd(dir string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("worker needs a verb: spawn, adopt, list, status, merge, remove, prune, audit or reap")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("worker "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	var base, skill, item, states, message, slug, sparse, activeThreadsFile *string
	var force, purge, fullSizes, noActiveThreadsOK, applyReap, removeEmptyOrphans, fetchRefs *bool
	var staleHours *float64
	var activeBranches, activePaths, worktreesParents, integrationRefs, protectedBranches stringSliceFlag
	want := 1
	switch sub {
	case "spawn":
		base, skill, item = fs.String("base", "", ""), fs.String("skill", "", ""), fs.String("item", "", "")
		sparse = fs.String("sparse", "", "")
	case "adopt":
		base, skill, item = fs.String("base", "", ""), fs.String("skill", "", ""), fs.String("item", "", "")
		slug = fs.String("slug", "", "")
	case "list":
		states, want = fs.String("state", "active,merged", ""), 0
	case "status":
	case "merge":
		message = fs.String("message", "", "")
	case "remove":
		force, purge = fs.Bool("force", false, ""), fs.Bool("purge", false, "")
	case "prune":
		want = 0
	case "audit", "reap":
		want = 0
		activeThreadsFile = fs.String("active-threads-file", "", "")
		fs.Var(&activeBranches, "active-branch", "")
		fs.Var(&activePaths, "active-path", "")
		fs.Var(&worktreesParents, "worktrees-parent", "")
		fs.Var(&integrationRefs, "integration-ref", "")
		fs.Var(&protectedBranches, "protected-branch", "")
		staleHours = fs.Float64("stale-hours", 0, "")
		fullSizes = fs.Bool("full-sizes", false, "")
		noActiveThreadsOK = fs.Bool("no-active-threads-confirmed", false, "")
		fetchRefs = fs.Bool("fetch", false, "")
		if sub == "reap" {
			applyReap = fs.Bool("apply", false, "")
			removeEmptyOrphans = fs.Bool("remove-empty-orphans", false, "")
		}
	default:
		return usageErr("unknown worker verb %q", sub)
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if len(pos) != want {
		return usageErr("worker %s takes %d argument(s), got %d", sub, want, len(pos))
	}
	var id int
	var skills []string
	var show []string
	switch sub {
	case "spawn":
		err = worker.CheckSlug(pos[0])
		if err == nil {
			skills, err = worker.ParseSkills(*skill)
		}
		if err == nil {
			err = worker.CheckItem(*item)
		}
	case "adopt":
		if pos[0] == "" || strings.ContainsFunc(pos[0], unicode.IsControl) {
			return usageErr("adopt needs a worktree path or branch, got %q", pos[0])
		}
		if *slug != "" {
			err = worker.CheckSlug(*slug)
		}
		if err == nil {
			skills, err = worker.ParseSkills(*skill)
		}
		if err == nil {
			err = worker.CheckItem(*item)
		}
	case "list":
		show, err = parseWorkerStates(*states)
	case "status", "merge", "remove":
		id, err = worker.ParseID(pos[0])
	}
	if err != nil {
		return err
	}

	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	if sub == "audit" || sub == "reap" {
		opts := worker.AuditOptions{
			CurrentDir:        dir,
			WorktreesParents:  []string(worktreesParents),
			IntegrationRefs:   []string(integrationRefs),
			ProtectedBranches: []string(protectedBranches),
			StaleHours:        *staleHours,
			FullSizes:         *fullSizes,
			ActiveBranches:    []string(activeBranches),
			ActivePaths:       []string(activePaths),
			ActiveThreadsFile: *activeThreadsFile,
			NoActiveThreadsOK: *noActiveThreadsOK,
			Fetch:             *fetchRefs,
		}
		if sub == "audit" {
			rep, err := worker.AuditWorktrees(root, opts)
			if err != nil {
				return err
			}
			if *asJSON {
				return printJSON(stdout, rep)
			}
			printAuditReport(stdout, rep)
			return nil
		}
		opts.Apply = *applyReap
		opts.RemoveEmptyOrphans = *removeEmptyOrphans
		res, err := worker.ReapWorktrees(root, opts)
		if *asJSON && res != nil {
			_ = printJSON(stdout, res)
			return err
		}
		if err != nil {
			return err
		}
		printReapResult(stdout, res)
		return nil
	}
	if !layout.WorkersEnabled(root) {
		return errors.New("worker tracking is not enabled in this repo")
	}
	m := worker.New(root)
	view := func(mf worker.Manifest) (workerView, error) {
		v := workerView{Manifest: mf, Worktree: m.WorktreePath(mf)}
		if mf.State != worker.StateRemoved {
			lv, err := m.Live(mf)
			if err != nil {
				return v, err
			}
			v.Live = &lv
		}
		return v, nil
	}
	switch sub {
	case "spawn":
		var sparsePatterns []string
		profile := strings.TrimSpace(*sparse)
		if profile != "" {
			cfg, _, err := config.Load(root)
			if err != nil {
				return err
			}
			if cfg == nil || cfg.Worktrees == nil || len(cfg.Worktrees.SparseProfiles[profile]) == 0 {
				return fmt.Errorf("%w: sparse profile %q is not defined in .apex/config.json worktrees.sparseProfiles", exit.NotFound, profile)
			}
			sparsePatterns = cfg.Worktrees.SparseProfiles[profile]
		}
		mf, err := m.SpawnSparse(dir, pos[0], *base, profile, sparsePatterns, skills, *item)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, workerView{Manifest: mf, Worktree: m.WorktreePath(mf)})
		}
		fmt.Fprintf(stdout, "id: %s\nworktree: %s\nbranch: %s\nbase: %s\n", mf.ID, m.Worktree(mf.ID), mf.Branch, mf.Base)
		if mf.SparseProfile != "" {
			fmt.Fprintf(stdout, "sparse: %s\n", mf.SparseProfile)
		}
		return nil
	case "adopt":
		mf, err := m.Adopt(dir, pos[0], *slug, *base, skills, *item)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, workerView{Manifest: mf, Worktree: m.WorktreePath(mf)})
		}
		wt := m.WorktreePath(mf)
		if wt == "" {
			wt = "(branch only)"
		}
		fmt.Fprintf(stdout, "id: %s\nworktree: %s\nbranch: %s\nbase: %s\n", mf.ID, wt, mf.Branch, mf.Base)
		return nil
	case "list":
		all, err := m.List()
		if err != nil {
			return err
		}
		var selected []worker.Manifest
		counts := map[string]int{}
		for _, mf := range all {
			counts[mf.State]++
			if !slices.Contains(show, mf.State) {
				continue
			}
			selected = append(selected, mf)
		}
		lives, err := m.LiveAll(selected)
		if err != nil {
			return err
		}
		views := make([]workerView, 0, len(selected))
		for i, mf := range selected {
			views = append(views, workerView{Manifest: mf, Worktree: m.WorktreePath(mf), Live: lives[i]})
		}
		if *asJSON {
			return printJSON(stdout, views)
		}
		for _, v := range views {
			fmt.Fprintln(stdout, workerRow(v))
		}
		fmt.Fprintf(stdout, "%d active, %d merged, %d removed\n",
			counts[worker.StateActive], counts[worker.StateMerged], counts[worker.StateRemoved])
		return nil
	case "status":
		mf, err := m.Get(id)
		if err != nil {
			return err
		}
		v, err := view(mf)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, v)
		}
		printWorker(stdout, v)
		return nil
	case "merge":
		mf, err := m.Merge(id, *message)
		var ce *worker.ConflictError
		if errors.As(err, &ce) && *asJSON {
			printJSON(stdout, map[string]any{"id": ce.ID, "conflict": true, "files": ce.Files})
		}
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, workerView{Manifest: mf, Worktree: m.WorktreePath(mf)})
		}
		fmt.Fprintf(stdout, "merged %s into %s at %s\n", mf.ID, mf.Base, mf.MergedSHA)
		return nil
	case "remove":
		mf, err := m.Remove(id, *force, *purge)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, workerView{Manifest: mf, Worktree: m.WorktreePath(mf)})
		}
		fmt.Fprintf(stdout, "removed %s\n", mf.ID)
		return nil
	default: // prune
		removed, skipped, err := m.Prune()
		if *asJSON && err == nil {
			ids := func(ms []worker.Manifest) []string {
				out := []string{}
				for _, mf := range ms {
					out = append(out, mf.ID)
				}
				return out
			}
			return printJSON(stdout, map[string][]string{"removed": ids(removed), "skipped": ids(skipped)})
		}
		for _, mf := range removed {
			fmt.Fprintf(stdout, "removed %s\n", mf.ID)
		}
		for _, mf := range skipped {
			fmt.Fprintf(stdout, "skipped %s (uncommitted or unmerged work)\n", mf.ID)
		}
		if err == nil {
			fmt.Fprintf(stdout, "%d removed, %d skipped\n", len(removed), len(skipped))
		}
		return err
	}
}

func parseWorkerStates(s string) ([]string, error) {
	var show []string
	for _, st := range strings.Split(s, ",") {
		switch st = strings.TrimSpace(st); {
		case st == "all":
			show = append(show, worker.States...)
		case slices.Contains(worker.States, st):
			show = append(show, st)
		default:
			return nil, usageErr("unknown state %q", st)
		}
	}
	return show, nil
}

func workerRow(v workerView) string {
	live := "-"
	if v.Live != nil {
		live = fmt.Sprintf("%-7s  ahead %d  behind %d  dirty %d", v.Live.Worktree, v.Live.Ahead, v.Live.Behind, v.Live.Dirty)
	}
	return fmt.Sprintf("%s  %-7s  %-40s  %s", v.ID, v.State, v.Branch+" <- "+v.Base, live)
}

func printWorker(w io.Writer, v workerView) {
	kv := [][2]string{
		{"id", v.ID}, {"slug", v.Slug}, {"state", v.State}, {"branch", v.Branch}, {"base", v.Base},
		{"base_sha", v.BaseSHA}, {"worktree", v.Worktree}, {"skills", strings.Join(v.Skills, ",")}, {"item", v.Item},
		{"created", v.Created}, {"merged", v.Merged}, {"merged_sha", v.MergedSHA}, {"removed", v.Removed},
	}
	if v.Live != nil {
		kv = append(kv, [2]string{"live", v.Live.Worktree}, [2]string{"head", v.Live.Head},
			[2]string{"dirty", strconv.Itoa(v.Live.Dirty)}, [2]string{"ahead", strconv.Itoa(v.Live.Ahead)},
			[2]string{"behind", strconv.Itoa(v.Live.Behind)})
	}
	for _, p := range kv {
		if p[1] != "" {
			fmt.Fprintf(w, "%s: %s\n", p[0], p[1])
		}
	}
}

func printAuditReport(w io.Writer, rep *worker.AuditReport) {
	fmt.Fprintf(w, "root: %s\n", rep.Root)
	fmt.Fprintf(w, "integration_refs: %s | stale_hours: %.1f | elapsed: %.1f ms\n",
		strings.Join(rep.IntegrationRefs, ", "), rep.StaleHours, rep.ElapsedMS)
	if rep.Gate1Notice != "" {
		fmt.Fprintf(w, "notice: %s\n", rep.Gate1Notice)
	}
	if rep.ProcessCheckError != "" {
		fmt.Fprintf(w, "process_check_error: %s\n", rep.ProcessCheckError)
	}
	if rep.LeaseCheckError != "" {
		fmt.Fprintf(w, "lease_check_error: %s\n", rep.LeaseCheckError)
	}
	for _, wt := range rep.Worktrees {
		age := "-"
		if wt.EffectiveAgeHours != nil {
			age = fmt.Sprintf("%.1fh", *wt.EffectiveAgeHours)
		}
		br := wt.Branch
		if br == "" {
			br = "(detached)"
		}
		extra := ""
		if len(wt.FailedGates) > 0 {
			extra = " [" + strings.Join(wt.FailedGates, ",") + "]"
		}
		fmt.Fprintf(w, "%-24s  %-28s  age %-8s  dirty %-3d  ignored %-2d  %s%s\n",
			wt.Classification, br, age, wt.DirtyFiles, len(wt.NonAllowlistedIgnored), wt.Path, extra)
		var large []worker.IgnoredEntry
		for _, ig := range wt.NonAllowlistedIgnored {
			if ig.Large {
				large = append(large, ig)
			}
		}
		slices.SortFunc(large, func(a, b worker.IgnoredEntry) int {
			if a.SizeBytes != b.SizeBytes {
				if a.SizeBytes > b.SizeBytes {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Path, b.Path)
		})
		const maxLargeHuman = 5
		for i, ig := range large {
			if i >= maxLargeHuman {
				fmt.Fprintf(w, "  ! ... and %d more large ignored (>1 MiB) items (use --json for full list)\n", len(large)-maxLargeHuman)
				break
			}
			fmt.Fprintf(w, "  ! large ignored (>1 MiB): %s (%.2f MiB)\n", ig.Path, float64(ig.SizeBytes)/(1024*1024))
		}
	}
	if len(rep.Orphans) > 0 {
		fmt.Fprintf(w, "orphans (%d total, %d empty):\n", rep.Counts.Orphans, rep.Counts.EmptyOrphans)
		for _, o := range rep.Orphans {
			state := "non-empty"
			if o.Empty {
				state = "empty"
			}
			fmt.Fprintf(w, "  %-10s  %s\n", state, o.Path)
		}
	}
	fmt.Fprintf(w, "summary: %d total, %d ready, %d pending-gate1, %d protected, %d locked, %d active/held, %d orphan(s)\n",
		rep.Counts.TotalRegistered, rep.Counts.CandidatesReady, rep.Counts.CandidatesPendingGate1,
		rep.Counts.Protected, rep.Counts.Locked, rep.Counts.ActiveOrHeld, rep.Counts.Orphans)
}

func printReapResult(w io.Writer, res *worker.ReapResult) {
	if res.DryRun {
		fmt.Fprintln(w, "DRY-RUN (pass --apply to remove ready worktrees):")
		printAuditReport(w, res.Audit)
		return
	}
	for _, p := range res.RemovedWorktrees {
		fmt.Fprintf(w, "removed worktree %s\n", p)
	}
	for _, p := range res.RemovedEmptyOrphans {
		fmt.Fprintf(w, "removed empty orphan %s\n", p)
	}
	for _, p := range res.SkippedWorktrees {
		fmt.Fprintf(w, "skipped %s\n", p)
	}
	for _, e := range res.Errors {
		fmt.Fprintf(w, "error: %s\n", e)
	}
	fmt.Fprintf(w, "%d worktree(s) removed, %d empty orphan(s) removed, %d skipped, %d error(s)\n",
		len(res.RemovedWorktrees), len(res.RemovedEmptyOrphans), len(res.SkippedWorktrees), len(res.Errors))
}
