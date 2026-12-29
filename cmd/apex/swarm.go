package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"apex/internal/layout"
	"apex/internal/repo"
	"apex/internal/swarm"
)

func swarmCmd(dir string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 64, usageErr("swarm needs a verb: status, list, board, features, merges, watchdog, hitl, start, request, archive or conclude")
	}
	sub, rest := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return 0, flag.ErrHelp
	}

	fs := flag.NewFlagSet("swarm "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")

	var since, limit *int
	var title, repoFlag, rootThread, reflection *string
	var showAll, archivedFlag *bool

	switch sub {
	case "status", "watchdog":
	case "list":
		archivedFlag = fs.Bool("archived", false, "")
	case "board":
		since = fs.Int("since", 0, "")
		limit = fs.Int("limit", 0, "")
	case "features", "merges":
	case "hitl":
		showAll = fs.Bool("all", false, "")
	case "start":
		title = fs.String("title", "", "")
		repoFlag = fs.String("repo", "", "")
		rootThread = fs.String("root-thread", "", "")
	case "request":
	case "archive":
	case "conclude":
		reflection = fs.String("reflection", "", "")
	default:
		return 64, usageErr("unknown swarm verb %q", sub)
	}

	pos, err := parseInterleaved(fs, rest)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}

	root, stateDir := resolveSwarmPaths(dir)
	st := swarm.NewStore(stateDir)
	client := tryLiveSwarmClient(stateDir)
	ctx := context.Background()

	switch sub {
	case "status":
		if len(pos) != 0 {
			return 64, usageErr("swarm status takes no positional arguments")
		}
		var swarms []swarm.SwarmSnapshot
		daemonUp := false
		if client != nil {
			if err := client.Call(ctx, "swarm.list", nil, &swarms); err == nil {
				daemonUp = true
			}
		}
		if !daemonUp {
			swarms, err = st.ListSwarms()
			if err != nil {
				return 0, err
			}
		}
		wdSnap := swarm.NewWatchdog(swarm.DefaultWatchdogPolicy()).Snapshot(root)
		payload := struct {
			DaemonRunning bool                  `json:"daemonRunning"`
			StateDir      string                `json:"stateDir"`
			Swarms        []swarm.SwarmSnapshot `json:"swarms"`
			Watchdog      swarm.HardwareSnapshot `json:"watchdog"`
		}{
			DaemonRunning: daemonUp,
			StateDir:      stateDir,
			Swarms:        swarms,
			Watchdog:      wdSnap,
		}
		if *asJSON {
			return 0, printJSON(stdout, payload)
		}
		daemonLabel := "offline"
		if daemonUp {
			daemonLabel = "running (" + client.Info().URL + ")"
		}
		fmt.Fprintf(stdout, "apex-swarmd: %s | state: %s | swarms: %d\n", daemonLabel, stateDir, len(swarms))
		fmt.Fprintf(stdout, "host: %d CPU (load/cpu %.2f) | RAM %.1f/%.1f GB (%.1f%%) | disk %.1f GB free | leases %d (waiters %d)\n",
			wdSnap.CPUCount, wdSnap.LoadPerCPU, wdSnap.RAMTotalGB-wdSnap.RAMFreeGB, wdSnap.RAMTotalGB,
			wdSnap.RAMUsedPercent, wdSnap.DiskFreeGB, wdSnap.ActiveLeases, wdSnap.QueuedWaiters)
		for _, sw := range swarms {
			liveStr := "concluded"
			if sw.Live {
				liveStr = "live"
			}
			fmt.Fprintf(stdout, "  %-28s  %-9s  %dw/%dwait/%dk  posts=%d  feats=%d  hitl=%d  %s\n",
				sw.SwarmID, liveStr, sw.WorkingCount, sw.WaitingCount, sw.KilledCount,
				sw.PostCount, len(sw.Features), sw.PendingHITLCount, sw.Title)
		}
		return 0, nil

	case "list":
		if len(pos) != 0 {
			return 64, usageErr("swarm list takes no positional arguments")
		}
		var swarms []swarm.SwarmSnapshot
		if archivedFlag != nil && *archivedFlag {
			if client == nil || client.Call(ctx, "swarm.archived.list", nil, &swarms) != nil {
				swarms, err = st.ListArchivedSwarms()
				if err != nil {
					return 0, err
				}
			}
		} else {
			if client == nil || client.Call(ctx, "swarm.list", nil, &swarms) != nil {
				swarms, err = st.ListSwarms()
				if err != nil {
					return 0, err
				}
			}
		}
		if *asJSON {
			return 0, printJSON(stdout, swarms)
		}
		if len(swarms) == 0 {
			if archivedFlag != nil && *archivedFlag {
				fmt.Fprintln(stdout, "no archived swarms")
			} else {
				fmt.Fprintln(stdout, "no swarms")
			}
			return 0, nil
		}
		for _, sw := range swarms {
			liveStr := "archived"
			if sw.Live {
				liveStr = "live"
			}
			extra := ""
			if !sw.Live && sw.ArchivePath != "" {
				extra = "  [" + sw.ArchivePath + "]"
			}
			fmt.Fprintf(stdout, "%s  %-9s  members=%d  posts=%d  %s%s\n",
				sw.SwarmID, liveStr, len(sw.Members), sw.PostCount, sw.Title, extra)
		}
		return 0, nil

	case "board":
		if len(pos) != 1 {
			return 64, usageErr("swarm board requires <swarmId>")
		}
		swarmID := pos[0]
		var posts []swarm.BoardPost
		rpcParams := map[string]any{"swarmId": swarmID, "since": *since, "limit": *limit}
		if client == nil || client.Call(ctx, "swarm.board", rpcParams, &posts) != nil {
			posts, err = st.ReadBoard(swarmID, *since, *limit, nil)
			if err != nil {
				return 0, err
			}
		}
		if *asJSON {
			return 0, printJSON(stdout, posts)
		}
		for _, p := range posts {
			ch := ""
			if p.Channel != "" {
				ch = " [" + p.Channel + "]"
			}
			fmt.Fprintf(stdout, "#%d %s%s: %s\n", p.Seq, p.Agent, ch, p.Text)
		}
		return 0, nil

	case "features":
		if len(pos) != 1 {
			return 64, usageErr("swarm features requires <swarmId>")
		}
		snap, err := loadSwarmSnapshot(ctx, client, st, pos[0])
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, snap.Features)
		}
		if len(snap.Features) == 0 {
			fmt.Fprintln(stdout, "no features")
			return 0, nil
		}
		for _, f := range snap.Features {
			fmt.Fprintf(stdout, "%s  %-15s  branch=%-20s  fo=%-16s  mr=%-8s  %s\n",
				f.ID, f.Status, f.Branch, f.OrchestratorName, f.MergeRequestID, f.Title)
		}
		return 0, nil

	case "merges":
		if len(pos) != 1 {
			return 64, usageErr("swarm merges requires <swarmId>")
		}
		snap, err := loadSwarmSnapshot(ctx, client, st, pos[0])
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, snap.MergeQueue)
		}
		if len(snap.MergeQueue) == 0 {
			fmt.Fprintln(stdout, "no merge requests")
			return 0, nil
		}
		for _, mr := range snap.MergeQueue {
			fmt.Fprintf(stdout, "%s  %-10s  feat=%-10s  %s -> %s  resolver=%s  %s\n",
				mr.ID, mr.Status, mr.FeatureID, mr.Branch, mr.BaseBranch, mr.ResolverName, mr.VerdictReason)
		}
		return 0, nil

	case "watchdog":
		if len(pos) != 0 {
			return 64, usageErr("swarm watchdog takes no positional arguments")
		}
		var wdSnap swarm.HardwareSnapshot
		if client == nil || client.Call(ctx, "watchdog.status", map[string]any{"repoPath": root}, &wdSnap) != nil {
			wd := swarm.NewWatchdog(swarm.DefaultWatchdogPolicy())
			wdSnap = wd.Snapshot(root)
		}
		if *asJSON {
			return 0, printJSON(stdout, wdSnap)
		}
		status := "ok"
		if wdSnap.Throttled {
			status = "THROTTLED: " + strings.Join(wdSnap.Reasons, "; ")
		}
		fmt.Fprintf(stdout, "watchdog: %s\n", status)
		fmt.Fprintf(stdout, "cpu: %d cores, load=%.2f/%.2f/%.2f (%.2f/cpu, %.1f%%)\n",
			wdSnap.CPUCount, wdSnap.Load1, wdSnap.Load5, wdSnap.Load15, wdSnap.LoadPerCPU, wdSnap.CPUPercent)
		fmt.Fprintf(stdout, "ram: %.2f/%.2f GB used (%.2f GB free, %.1f%%)\n",
			wdSnap.RAMTotalGB-wdSnap.RAMFreeGB, wdSnap.RAMTotalGB, wdSnap.RAMFreeGB, wdSnap.RAMUsedPercent)
		fmt.Fprintf(stdout, "disk (%s): %.2f/%.2f GB free\n", wdSnap.DiskPath, wdSnap.DiskFreeGB, wdSnap.DiskTotalGB)
		fmt.Fprintf(stdout, "leases: %d active, %d waiters, %d checkouts\n",
			wdSnap.ActiveLeases, wdSnap.QueuedWaiters, wdSnap.ActiveCheckouts)
		return 0, nil

	case "hitl":
		if len(pos) != 1 {
			return 64, usageErr("swarm hitl requires <swarmId>")
		}
		swarmID := pos[0]
		var msgs []swarm.HITLMessage
		rpcParams := map[string]any{"swarmId": swarmID, "all": *showAll}
		if client == nil || client.Call(ctx, "swarm.hitl", rpcParams, &msgs) != nil {
			msgs, err = st.ListHITL(swarmID, *showAll)
			if err != nil {
				return 0, err
			}
		}
		if *asJSON {
			return 0, printJSON(stdout, msgs)
		}
		if len(msgs) == 0 {
			fmt.Fprintln(stdout, "no HITL messages")
			return 0, nil
		}
		for _, m := range msgs {
			del := "pending"
			if m.Delivered {
				del = "delivered"
			}
			fmt.Fprintf(stdout, "#%d [%s/%s] %s: %s\n", m.Seq, m.Kind, del, m.From, m.Summary)
		}
		return 0, nil

	case "start":
		if len(pos) != 0 {
			return 64, usageErr("swarm start takes no positional arguments")
		}
		if strings.TrimSpace(*title) == "" {
			return 64, usageErr("swarm start requires --title <title>")
		}
		repos := []string{root}
		if strings.TrimSpace(*repoFlag) != "" {
			repos = []string{strings.TrimSpace(*repoFlag)}
		}
		opts := swarm.CreateSwarmOpts{
			Title:        strings.TrimSpace(*title),
			RootThreadID: strings.TrimSpace(*rootThread),
			RepoPaths:    repos,
		}
		var meta swarm.SwarmMeta
		if client == nil || client.Call(ctx, "swarm.create", opts, &meta) != nil {
			meta, err = st.CreateSwarm(opts)
			if err != nil {
				return 0, err
			}
		}
		if *asJSON {
			return 0, printJSON(stdout, meta)
		}
		fmt.Fprintln(stdout, meta.SwarmID)
		return 0, nil

	case "request":
		if len(pos) < 2 {
			return 64, usageErr("swarm request requires <swarmId> <prompt...>")
		}
		swarmID := pos[0]
		prompt := strings.Join(pos[1:], " ")
		var ft swarm.FeatureTask
		rpcParams := map[string]any{"swarmId": swarmID, "prompt": prompt}
		if client == nil || client.Call(ctx, "swarm.request", rpcParams, &ft) != nil {
			ft, err = st.CreateFeature(swarmID, swarm.CreateFeatureOpts{
				Title:    prompt,
				Prompt:   prompt,
				RepoPath: root,
			})
			if err != nil {
				return 0, err
			}
			_, _ = st.PostMessage(swarmID, swarm.RoleHITL, prompt, "requests")
		}
		if *asJSON {
			return 0, printJSON(stdout, ft)
		}
		fmt.Fprintf(stdout, "%s (%s)\n", ft.ID, ft.Branch)
		return 0, nil

	case "archive":
		if len(pos) != 1 {
			return 64, usageErr("swarm archive requires <swarmId>")
		}
		swarmID := pos[0]
		var cp swarm.ArchiveCheckpoint
		archived := false
		if client != nil {
			var resp struct {
				Archived   bool                    `json:"archived"`
				Checkpoint swarm.ArchiveCheckpoint `json:"checkpoint"`
			}
			if cErr := client.Call(ctx, "swarm.archive.checkpoint", map[string]any{"swarmId": swarmID, "force": true}, &resp); cErr == nil {
				cp = resp.Checkpoint
				archived = resp.Archived
			} else {
				cp, archived, err = st.ArchiveCompletedWork(swarmID, swarm.ArchiveCheckpointOpts{Force: true})
				if err != nil {
					return 0, err
				}
			}
		} else {
			cp, archived, err = st.ArchiveCompletedWork(swarmID, swarm.ArchiveCheckpointOpts{Force: true})
			if err != nil {
				return 0, err
			}
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]any{"archived": archived, "checkpoint": cp})
		}
		if !archived {
			fmt.Fprintf(stdout, "nothing to archive for %s\n", swarmID)
			return 0, nil
		}
		fmt.Fprintf(stdout, "archived %s -> %s (posts=%d features=%d merges=%d hitl=%d)\n",
			swarmID, cp.ArchivePath, cp.ArchivedPosts, cp.ArchivedFeatures, cp.ArchivedMerges, cp.ArchivedHITL)
		return 0, nil

	case "conclude":
		if len(pos) != 1 {
			return 64, usageErr("swarm conclude requires <swarmId>")
		}
		swarmID := pos[0]
		var meta swarm.SwarmMeta
		rpcParams := map[string]any{"swarmId": swarmID, "reflectionId": strings.TrimSpace(*reflection)}
		if client == nil || client.Call(ctx, "swarm.conclude", rpcParams, &meta) != nil {
			meta, err = st.ConcludeSwarm(swarmID, strings.TrimSpace(*reflection))
			if err != nil {
				return 0, err
			}
		}
		if *asJSON {
			return 0, printJSON(stdout, meta)
		}
		if meta.ArchivePath != "" {
			fmt.Fprintf(stdout, "concluded %s (archived to %s)\n", meta.SwarmID, meta.ArchivePath)
		} else {
			fmt.Fprintf(stdout, "concluded %s\n", meta.SwarmID)
		}
		return 0, nil
	}
	return 0, nil
}

func resolveSwarmPaths(dir string) (root, stateDir string) {
	root, err := repo.Main(dir)
	if err != nil || root == "" {
		root = dir
	}
	if env := strings.TrimSpace(os.Getenv("APEX_STATE_DIR")); env != "" {
		return root, env
	}
	return root, layout.ForRepo(root).StateDir(root)
}

func tryLiveSwarmClient(stateDir string) *swarm.Client {
	info, err := swarm.ReadDaemonInfo(stateDir)
	if err != nil {
		return nil
	}
	c := swarm.NewClient(info)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		return nil
	}
	return c
}

func loadSwarmSnapshot(ctx context.Context, client *swarm.Client, st *swarm.Store, swarmID string) (swarm.SwarmSnapshot, error) {
	if client != nil {
		var snap swarm.SwarmSnapshot
		if err := client.Call(ctx, "swarm.get", map[string]any{"swarmId": swarmID}, &snap); err == nil {
			return snap, nil
		}
	}
	return st.LoadSwarm(swarmID)
}
