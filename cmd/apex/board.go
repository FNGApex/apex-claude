package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"apex/internal/board"
	"apex/internal/repo"
)

func boardCmd(dir string, args []string, stdout io.Writer) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		return flag.ErrHelp
	}
	if len(args) > 0 && (args[0] == "need" || args[0] == "resolve") {
		return boardAttentionCmd(dir, args[0], args[1:], stdout)
	}
	fs := flag.NewFlagSet("board", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	watch := fs.Bool("watch", false, "")
	intervalStr := fs.String("interval", "2s", "")
	coordinator := fs.String("coordinator", "", "")
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if len(pos) != 0 {
		return usageErr("board takes no positional arguments (or subcommand need|resolve), got %d", len(pos))
	}
	interval, err := time.ParseDuration(strings.TrimSpace(*intervalStr))
	if err != nil || interval <= 0 {
		return usageErr("invalid --interval %q", *intervalStr)
	}
	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	st, err := board.Open(root)
	if err != nil {
		return err
	}
	renderOnce := func() error {
		snap, err := st.Snapshot(strings.TrimSpace(*coordinator))
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, snap)
		}
		board.RenderText(stdout, snap)
		return nil
	}
	if !*watch {
		return renderOnce()
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if !*asJSON {
			fmt.Fprint(stdout, "\033[H\033[2J")
		}
		if err := renderOnce(); err != nil {
			return err
		}
		select {
		case <-sigCh:
			return nil
		case <-ticker.C:
		}
	}
}

func boardAttentionCmd(dir, sub string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("board "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	var coordinator, kind, item, note *string
	if sub == "need" {
		coordinator = fs.String("coordinator", "", "")
		kind = fs.String("kind", "blocker", "")
		item = fs.String("item", "", "")
	} else {
		note = fs.String("note", "", "")
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	st, err := board.Open(root)
	if err != nil {
		return err
	}
	if sub == "need" {
		if len(pos) < 1 {
			return usageErr("board need requires a summary")
		}
		if strings.TrimSpace(*coordinator) == "" {
			return usageErr("--coordinator is required")
		}
		entry, err := st.PostNeed(*coordinator, *kind, strings.Join(pos, " "), *item)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, entry)
		}
		fmt.Fprintf(stdout, "%s [%s] %s: %s\n", entry.ID, entry.Kind, entry.Coordinator, entry.Summary)
		return nil
	}
	if len(pos) != 1 {
		return usageErr("board resolve requires <id>")
	}
	entry, err := st.ResolveNeed(pos[0], *note)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(stdout, entry)
	}
	fmt.Fprintf(stdout, "resolved %s\n", entry.ID)
	return nil
}

func ownCmd(dir string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("own", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	coordinator := fs.String("coordinator", "", "")
	item := fs.String("item", "", "")
	ttlStr := fs.String("ttl", "4h", "")
	asJSON := fs.Bool("json", false, "")
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if strings.TrimSpace(*coordinator) == "" {
		return usageErr("--coordinator is required")
	}
	if len(pos) == 0 {
		return usageErr("own requires at least one path prefix or glob")
	}
	ttl, err := time.ParseDuration(strings.TrimSpace(*ttlStr))
	if err != nil || ttl <= 0 {
		return usageErr("invalid --ttl %q", *ttlStr)
	}
	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	st, err := board.Open(root)
	if err != nil {
		return err
	}
	claim, overlaps, err := st.ClaimPaths(*coordinator, *item, pos, ttl)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(stdout, map[string]any{
			"claim":    claim,
			"overlaps": overlaps,
		})
	}
	fmt.Fprintf(stdout, "%s owns: %s (until %s)\n", claim.Coordinator, strings.Join(claim.Paths, ", "), claim.ExpiresAt)
	for _, ov := range overlaps {
		fmt.Fprintf(stdout, "WARNING overlap: %s (%s) <-> %s (%s)\n", ov.CoordinatorA, ov.PathA, ov.CoordinatorB, ov.PathB)
	}
	return nil
}

func unownCmd(dir string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("unown", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	coordinator := fs.String("coordinator", "", "")
	asJSON := fs.Bool("json", false, "")
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if strings.TrimSpace(*coordinator) == "" {
		return usageErr("--coordinator is required")
	}
	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	st, err := board.Open(root)
	if err != nil {
		return err
	}
	if err := st.ReleasePaths(*coordinator, pos); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(stdout, map[string]any{"coordinator": *coordinator, "released": pos})
	}
	fmt.Fprintf(stdout, "released paths for %s\n", *coordinator)
	return nil
}

func mergeQueueCmd(dir string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("merge-queue needs a verb: enqueue, list, next, complete, fail, or cancel")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("merge-queue "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	var coordinator, branch, base, item, checkCmd, note *string
	var showAll *bool
	switch sub {
	case "enqueue":
		coordinator = fs.String("coordinator", "", "")
		branch = fs.String("branch", "", "")
		base = fs.String("base", "master", "")
		item = fs.String("item", "", "")
		checkCmd = fs.String("check", "", "")
	case "list":
		showAll = fs.Bool("all", false, "")
	case "next":
	case "complete", "fail", "cancel":
		note = fs.String("note", "", "")
	default:
		return usageErr("unknown merge-queue verb %q", sub)
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	st, err := board.Open(root)
	if err != nil {
		return err
	}
	switch sub {
	case "enqueue":
		if len(pos) != 0 {
			return usageErr("merge-queue enqueue takes no positional args")
		}
		if strings.TrimSpace(*coordinator) == "" {
			return usageErr("--coordinator is required")
		}
		e, err := st.EnqueueMerge(*coordinator, *branch, *base, *item, *checkCmd)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, e)
		}
		fmt.Fprintf(stdout, "%s queued: %s -> %s (%s)\n", e.ID, e.Branch, e.Base, e.Coordinator)
		return nil
	case "list":
		list, err := st.ListMergeQueue(*showAll)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, list)
		}
		if len(list) == 0 {
			fmt.Fprintln(stdout, "(empty)")
			return nil
		}
		for _, e := range list {
			fmt.Fprintf(stdout, "%-6s [%-9s] %-14s %s -> %s\n", e.ID, e.Status, e.Coordinator, e.Branch, e.Base)
		}
		return nil
	case "next":
		e, err := st.NextMerge()
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, e)
		}
		fmt.Fprintf(stdout, "%s running: %s -> %s (%s)\n", e.ID, e.Branch, e.Base, e.Coordinator)
		return nil
	case "complete", "fail", "cancel":
		if len(pos) != 1 {
			return usageErr("merge-queue %s requires <id>", sub)
		}
		status := board.MergeMerged
		if sub == "fail" {
			status = board.MergeFailed
		} else if sub == "cancel" {
			status = board.MergeCancelled
		}
		e, err := st.UpdateMerge(pos[0], status, *note)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, e)
		}
		fmt.Fprintf(stdout, "%s -> %s\n", e.ID, e.Status)
		return nil
	}
	return nil
}
