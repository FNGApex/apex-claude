package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"apex/internal/bench"
	"apex/internal/doctor"
	"apex/internal/precommit"
	"apex/internal/repo"
)

func precommitCmd(dir string, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("precommit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var owned stringSliceFlag
	fs.Var(&owned, "owned", "")
	allowProtected := fs.Bool("allow-protected", false, "")
	runChecks := fs.Bool("run-checks", false, "")
	mergeGate := fs.Bool("merge-gate", false, "")
	asJSON := fs.Bool("json", false, "")

	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}
	if len(pos) != 0 {
		return 64, usageErr("precommit takes no positional arguments, got %d", len(pos))
	}

	res, err := precommit.Run(dir, precommit.Options{
		Owned:          []string(owned),
		AllowProtected: *allowProtected,
		RunChecks:      *runChecks,
		MergeGate:      *mergeGate,
	})
	if err != nil {
		return 2, err
	}
	if *asJSON {
		if err := printJSON(stdout, res); err != nil {
			return 2, err
		}
		if !res.OK {
			return 1, nil
		}
		return 0, nil
	}
	if !res.OK {
		for _, f := range res.Failures {
			fmt.Fprintln(stderr, f)
		}
		fmt.Fprintf(stderr, "precommit FAIL: %d issue(s) across %d staged file(s)\n", len(res.Failures), res.StagedCount)
		return 1, nil
	}
	fmt.Fprintf(stdout, "precommit PASS: %d staged file(s) OK (0 CR regressions, ownership OK)\n", res.StagedCount)
	if res.SkippedChecks {
		fmt.Fprintf(stdout, "checks: skipped (matched skip-only route: %s)\n", strings.Join(res.MatchedRoutes, ", "))
	} else if len(res.CheckRuns) > 0 {
		fmt.Fprintf(stdout, "checks: %d command(s) passed (%s)\n", len(res.CheckRuns), strings.Join(res.MatchedRoutes, ", "))
	}
	return 0, nil
}

func doctorCmd(dir string, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	strict := fs.Bool("strict", false, "")

	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}
	if len(pos) != 0 {
		return 64, usageErr("doctor takes no positional arguments, got %d", len(pos))
	}
	root, err := repo.Main(dir)
	if err != nil {
		return 2, err
	}
	rep, err := doctor.Diagnose(root)
	if err != nil {
		return 0, err
	}
	if *asJSON {
		if err := printJSON(stdout, rep); err != nil {
			return 2, err
		}
		if *strict && !rep.OK {
			return 1, nil
		}
		return 0, nil
	}
	fmt.Fprintf(stdout, "root: %s\n", rep.Root)
	if rep.Git != nil {
		fmt.Fprintf(stdout, "git: loose=%d (%.1f MiB) packs=%d (%.2f GiB) garbage=%d midx=%v commit-graph=%s gc.auto=%q worktrees=%d\n",
			rep.Git.LooseCount, rep.Git.LooseMiB, rep.Git.PackCount, rep.Git.SizePackGiB,
			rep.Git.GarbageCount, rep.Git.MIDXPresent, rep.Git.CommitGraphKind, rep.Git.GCAuto, rep.WorktreeCount)
	}
	for _, d := range rep.Disks {
		fmt.Fprintf(stdout, "disk (%s): %s %.1f/%.1f GiB free (%.1f%%)\n", d.Label, d.Volume, d.FreeGB, d.TotalGB, d.FreePct)
	}
	fmt.Fprintf(stdout, "active leases: %d\n", rep.ActiveLeases)
	if len(rep.Findings) == 0 {
		fmt.Fprintln(stdout, "findings: none (healthy)")
	} else {
		for _, f := range rep.Findings {
			fmt.Fprintf(stdout, "[%s] %s: %s\n", strings.ToUpper(f.Severity), f.Code, f.Message)
			if f.Fix != "" {
				fmt.Fprintf(stdout, "  fix: %s\n", f.Fix)
			}
		}
	}
	for _, rec := range rep.Recommendations {
		fmt.Fprintf(stdout, "tip: %s\n", rec)
	}
	if *strict && !rep.OK {
		return 1, nil
	}
	return 0, nil
}

func repoCmd(dir string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("repo needs a verb: maintain")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	if sub != "maintain" {
		return usageErr("unknown repo verb %q", sub)
	}
	fs := flag.NewFlagSet("repo maintain", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "")
	dryRun := fs.Bool("dry-run", false, "")
	repack := fs.Bool("repack", false, "")
	asJSON := fs.Bool("json", false, "")

	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if len(pos) != 0 {
		return usageErr("repo maintain takes no positional arguments, got %d", len(pos))
	}
	if *apply && *dryRun {
		return usageErr("repo maintain: pass --apply or --dry-run, not both")
	}
	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	res, err := doctor.Maintain(root, doctor.MaintainOptions{Apply: *apply, Repack: *repack})
	if *asJSON && res != nil {
		_ = printJSON(stdout, res)
		return err
	}
	if err != nil {
		return err
	}
	if res.DryRun {
		fmt.Fprintf(stdout, "DRY-RUN (loose=%d; pass --apply to execute):\n", res.LooseBefore)
		for _, a := range res.PlannedActions {
			fmt.Fprintf(stdout, "  would run: %s\n", a)
		}
		return nil
	}
	for _, e := range res.Executed {
		fmt.Fprintf(stdout, "ran: %s\n", e)
	}
	fmt.Fprintf(stdout, "repo maintain complete (%d step(s))\n", len(res.Executed))
	return nil
}

func benchCmd(dir string, args []string, stdout io.Writer) (int, error) {
	var tail []string
	if idx := slices.Index(args, "--"); idx >= 0 {
		tail = args[idx+1:]
		args = args[:idx]
	}
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	warmup := fs.Int("warmup", 1, "")
	runs := fs.Int("runs", 3, "")
	timeoutSec := fs.Int("timeout", 120, "")
	asJSON := fs.Bool("json", false, "")

	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}
	if len(tail) == 0 {
		tail = pos
	} else if len(pos) > 0 {
		return 64, usageErr("bench: place command after --")
	}
	if len(tail) == 0 {
		return 64, usageErr("bench requires a command after --")
	}
	if *runs < 1 {
		return 64, usageErr("--runs must be >= 1")
	}
	if *warmup < 0 {
		return 64, usageErr("--warmup must be >= 0")
	}
	rep, err := bench.Run(bench.Options{
		Dir:     dir,
		Warmup:  *warmup,
		Runs:    *runs,
		Timeout: time.Duration(*timeoutSec) * time.Second,
		Cmd:     tail,
	})
	if err != nil {
		return 2, err
	}
	if *asJSON {
		if err := printJSON(stdout, rep); err != nil {
			return 2, err
		}
		if !rep.OK {
			return 1, nil
		}
		return 0, nil
	}
	cpuStr := "n/a"
	if rep.MedianCPUMS != nil {
		cpuStr = fmt.Sprintf("%.1f ms", *rep.MedianCPUMS)
	}
	wrStr := "n/a"
	if rep.WaitRatio != nil {
		wrStr = fmt.Sprintf("%.2fx", *rep.WaitRatio)
	}
	fmt.Fprintf(stdout, "cmd: %s\n", strings.Join(rep.Command, " "))
	fmt.Fprintf(stdout, "runs: %d (warmup discarded: %d) | ok: %v\n", rep.Runs, rep.WarmupRuns, rep.OK)
	fmt.Fprintf(stdout, "wall: min=%.1f ms median=%.1f ms mean=%.1f ms max=%.1f ms\n", rep.MinMS, rep.MedianMS, rep.MeanMS, rep.MaxMS)
	fmt.Fprintf(stdout, "cpu:  median=%s | wait_ratio=%s\n", cpuStr, wrStr)
	if rep.HighWaitWarning {
		fmt.Fprintln(stdout, "note: wait_ratio > 2.0x indicates Defender/AV scanning, I/O wait, or child subprocesses (not pure CPU regression)")
	}
	if !rep.OK {
		return 1, nil
	}
	return 0, nil
}
