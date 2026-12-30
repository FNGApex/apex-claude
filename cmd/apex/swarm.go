package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"

	"apex/internal/exit"
	"apex/internal/layout"
	"apex/internal/repo"
	"apex/internal/swarm"
)

const swarmVerbs = "status, list, board, features, merges, watchdog, hitl, start, request, archive, conclude, sleep, wake, lock or host-info"

// swarmCmd runs an "apex swarm" verb, keeping bearer tokens out of any error it returns.
func swarmCmd(dir string, args []string, stdout, stderr io.Writer) (int, error) {
	secrets := []string{strings.TrimSpace(os.Getenv("APEX_SWARM_TOKEN"))}
	for i, a := range args {
		name, val, hasVal := strings.Cut(a, "=")
		if name != "--token" && name != "-token" {
			continue
		}
		if !hasVal && i+1 < len(args) {
			val = args[i+1]
		}
		secrets = append(secrets, strings.TrimSpace(val))
	}
	rc, err := runSwarm(dir, args, stdout, &secrets, swarm.ReadDaemonInfo)
	if err == nil {
		return rc, nil
	}
	err = classifyRPCError(err)
	msg := err.Error()
	for _, secret := range secrets {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[redacted]")
		}
	}
	if msg != err.Error() {
		err = &redactedError{msg: msg, err: err}
	}
	return rc, err
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// classedError gives err the exit class the same failure has without a daemon.
type classedError struct {
	msg        string
	err, class error
}

func (e *classedError) Error() string   { return e.msg }
func (e *classedError) Unwrap() []error { return []error{e.err, e.class} }

// classifyRPCError classifies a daemon's refusal by its error code, or by the class named in its data; never by its
// message. Other errors are returned unchanged.
func classifyRPCError(err error) error {
	var rpcErr *swarm.RPCError
	if !errors.As(err, &rpcErr) {
		return err
	}
	var data struct {
		Class string `json:"class"`
	}
	_ = json.Unmarshal(rpcErr.Data, &data)
	var class error
	switch {
	case rpcErr.Code == swarm.RPCCodeLocked:
		class = exit.Transition
	case data.Class == exit.NotFound.Error():
		class = exit.NotFound
	default:
		return err
	}
	return &classedError{msg: strings.Replace(err.Error(), rpcErr.Error(), rpcErr.Message, 1), err: err, class: class}
}

func runSwarm(dir string, args []string, stdout io.Writer, secrets *[]string, readInfo func(string) (swarm.DaemonInfo, error)) (int, error) {
	// --host, --token and --json are also accepted ahead of the verb.
	global := flag.NewFlagSet("swarm", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	hostFlag := global.String("host", "", "")
	tokenFlag := global.String("token", "", "")
	asJSON := global.Bool("json", false, "")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, err
		}
		return 64, usageErr("%v", err)
	}
	args = global.Args()
	if len(args) == 0 {
		return 64, usageErr("swarm needs a verb: %s", swarmVerbs)
	}
	sub, rest := args[0], args[1:]

	fs := flag.NewFlagSet("swarm "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(asJSON, "json", *asJSON, "")
	fs.StringVar(hostFlag, "host", *hostFlag, "")
	fs.StringVar(tokenFlag, "token", *tokenFlag, "")

	var since, limit, ttl *int
	var title, repoFlag, rootThread, reflection, reason, lockID, clientID, label *string
	var showAll, archivedFlag, acquire, release, lockStatus, force *bool

	switch sub {
	case "status", "watchdog", "host-info":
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
	case "request", "archive":
		lockID = fs.String("lock", "", "")
	case "conclude":
		reflection = fs.String("reflection", "", "")
		lockID = fs.String("lock", "", "")
	case "sleep":
		reason = fs.String("reason", "", "")
		lockID = fs.String("lock", "", "")
	case "wake":
		lockID = fs.String("lock", "", "")
	case "lock":
		acquire = fs.Bool("acquire", false, "")
		release = fs.Bool("release", false, "")
		lockStatus = fs.Bool("status", false, "")
		force = fs.Bool("force", false, "")
		clientID = fs.String("client", "", "")
		label = fs.String("label", "", "")
		ttl = fs.Int("ttl", 0, "")
		lockID = fs.String("lock", "", "")
	default:
		return 64, usageErr("unknown swarm verb %q (want %s)", sub, swarmVerbs)
	}

	pos, err := parseInterleaved(fs, rest)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}

	// Validate the new verbs before any connection is made.
	switch sub {
	case "sleep", "wake":
		if len(pos) != 1 {
			return 64, usageErr("swarm %s requires <swarmId>", sub)
		}
	case "host-info":
		if len(pos) != 0 {
			return 64, usageErr("swarm host-info takes no positional arguments")
		}
	case "lock":
		if len(pos) != 1 {
			return 64, usageErr("swarm lock requires <swarmId>")
		}
		if *acquire && *release || *lockStatus && (*acquire || *release || *force) {
			return 64, usageErr("swarm lock takes one of --acquire, --release or --status (--force modifies --acquire or --release)")
		}
		if *ttl < 0 {
			return 64, usageErr("--ttl must not be negative")
		}
		if *release && !*force && strings.TrimSpace(*lockID) == "" {
			return 64, usageErr("swarm lock --release requires --lock <lockId> or --force")
		}
	}

	host, hostSet := strings.TrimSpace(*hostFlag), false
	tokenSet := false
	for _, set := range []*flag.FlagSet{global, fs} {
		set.Visit(func(f *flag.Flag) {
			hostSet = hostSet || f.Name == "host"
			tokenSet = tokenSet || f.Name == "token"
		})
	}
	if hostSet && host == "" {
		return 64, usageErr("--host needs a URL")
	}
	if !hostSet {
		host = strings.TrimSpace(os.Getenv("APEX_SWARM_URL"))
	}
	token := strings.TrimSpace(*tokenFlag)
	if !tokenSet {
		token = strings.TrimSpace(os.Getenv("APEX_SWARM_TOKEN"))
	}

	ctx := context.Background()
	// With a host, nothing below may read local daemon metadata, state or repository: st stays nil.
	var b swarmBackend
	if host != "" {
		client, err := remoteSwarmClient(host, token)
		if err != nil {
			return 64, err
		}
		b = swarmBackend{client: client, remote: true}
	} else {
		b.root, b.stateDir = resolveSwarmPaths(dir)
		var daemonErr error
		b.client, daemonErr = tryLiveSwarmClient(readInfo(b.stateDir))
		if b.client != nil {
			*secrets = append(*secrets, b.client.Info().Token)
		}
		if daemonErr != nil {
			// Denied discovery must not look like an offline daemon, even for reads.
			if errors.Is(daemonErr, swarm.ErrDaemonInfoPermission) {
				return 2, daemonErr
			}
			mutates := false
			switch sub {
			case "start", "request", "archive", "conclude", "sleep", "wake":
				mutates = true
			case "lock":
				mutates = *acquire || *release || *force
			}
			// An unreachable daemon may still own the state. Only allow local reads.
			if mutates || sub == "host-info" {
				return 2, fmt.Errorf("cannot verify local apex-swarmd status: %w", daemonErr)
			}
		}
		b.st = swarm.NewStore(b.stateDir)
	}
	client, st := b.client, b.st

	switch sub {
	case "status":
		if len(pos) != 0 {
			return 64, usageErr("swarm status takes no positional arguments")
		}
		var swarms []swarm.SwarmSnapshot
		var wdSnap swarm.HardwareSnapshot
		daemonUp := false
		if client != nil {
			err := client.Call(ctx, "swarm.list", nil, &swarms)
			switch {
			case err == nil:
				daemonUp = true
			case b.remote || !isMethodNotFound(err):
				return 0, err
			}
		}
		if !daemonUp {
			swarms, err = st.ListSwarms()
			if err != nil {
				return 0, err
			}
		}
		if b.remote {
			if err := client.Call(ctx, "watchdog.status", nil, &wdSnap); err != nil {
				return 0, err
			}
		} else {
			wdSnap = swarm.NewWatchdog(swarm.DefaultWatchdogPolicy()).Snapshot(b.root)
		}
		prepareSnapshots(swarms)
		var remoteURL string
		if b.remote {
			remoteURL = client.Info().URL
		}
		payload := struct {
			DaemonRunning bool                   `json:"daemonRunning"`
			Host          string                 `json:"host,omitempty"`
			StateDir      string                 `json:"stateDir,omitempty"`
			Swarms        []swarm.SwarmSnapshot  `json:"swarms"`
			Watchdog      swarm.HardwareSnapshot `json:"watchdog"`
		}{
			DaemonRunning: daemonUp,
			Host:          remoteURL,
			StateDir:      b.stateDir,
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
		where := "state: " + b.stateDir
		if b.remote {
			where = "remote"
		}
		fmt.Fprintf(stdout, "apex-swarmd: %s | %s | swarms: %d\n", daemonLabel, where, len(swarms))
		fmt.Fprintf(stdout, "host: %d CPU (load/cpu %.2f) | RAM %.1f/%.1f GB (%.1f%%) | disk %.1f GB free | leases %d (waiters %d)\n",
			wdSnap.CPUCount, wdSnap.LoadPerCPU, wdSnap.RAMTotalGB-wdSnap.RAMFreeGB, wdSnap.RAMTotalGB,
			wdSnap.RAMUsedPercent, wdSnap.DiskFreeGB, wdSnap.ActiveLeases, wdSnap.QueuedWaiters)
		for _, sw := range swarms {
			liveStr := "concluded"
			if sw.Live {
				liveStr = "live"
			}
			fmt.Fprintf(stdout, "  %-28s  %-9s  %dw/%dwait/%dk  posts=%d  feats=%d  hitl=%d  %s%s\n",
				sw.SwarmID, liveStr, sw.WorkingCount, sw.WaitingCount, sw.KilledCount,
				sw.PostCount, len(sw.Features), sw.PendingHITLCount, sw.Title, powerAndLock(sw))
		}
		return 0, nil

	case "list":
		if len(pos) != 0 {
			return 64, usageErr("swarm list takes no positional arguments")
		}
		var swarms []swarm.SwarmSnapshot
		method, fromDisk := "swarm.list", (*swarm.Store).ListSwarms
		if *archivedFlag {
			method, fromDisk = "swarm.archived.list", (*swarm.Store).ListArchivedSwarms
		}
		if err := b.call(func() error { return client.Call(ctx, method, nil, &swarms) }, func() error {
			swarms, err = fromDisk(st)
			return err
		}); err != nil {
			return 0, err
		}
		prepareSnapshots(swarms)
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
			fmt.Fprintf(stdout, "%s  %-9s  members=%d  posts=%d  %s%s%s\n",
				sw.SwarmID, liveStr, len(sw.Members), sw.PostCount, sw.Title, extra, powerAndLock(sw))
		}
		return 0, nil

	case "board":
		if len(pos) != 1 {
			return 64, usageErr("swarm board requires <swarmId>")
		}
		swarmID := pos[0]
		var posts []swarm.BoardPost
		rpcParams := map[string]any{"swarmId": swarmID, "since": *since, "limit": *limit}
		if err := b.call(func() error { return client.Call(ctx, "swarm.board", rpcParams, &posts) }, func() error {
			posts, err = st.ReadBoard(swarmID, *since, *limit, nil)
			return err
		}); err != nil {
			return 0, err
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
		snap, err := loadSwarmSnapshot(ctx, b, pos[0])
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
		snap, err := loadSwarmSnapshot(ctx, b, pos[0])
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
		var params any
		if !b.remote {
			params = map[string]any{"repoPath": b.root}
		}
		if err := b.call(func() error { return client.Call(ctx, "watchdog.status", params, &wdSnap) }, func() error {
			wdSnap = swarm.NewWatchdog(swarm.DefaultWatchdogPolicy()).Snapshot(b.root)
			return nil
		}); err != nil {
			return 0, err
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
		if err := b.call(func() error { return client.Call(ctx, "swarm.hitl", rpcParams, &msgs) }, func() error {
			msgs, err = st.ListHITL(swarmID, *showAll)
			return err
		}); err != nil {
			return 0, err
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
		// A remote host picks its own default repository; the local path means nothing there.
		var repos []string
		if !b.remote {
			repos = []string{b.root}
		}
		if strings.TrimSpace(*repoFlag) != "" {
			repos = []string{strings.TrimSpace(*repoFlag)}
		}
		opts := swarm.CreateSwarmOpts{
			Title:        strings.TrimSpace(*title),
			RootThreadID: strings.TrimSpace(*rootThread),
			RepoPaths:    repos,
		}
		var meta swarm.SwarmMeta
		if err := b.call(func() error { return client.Call(ctx, "swarm.create", opts, &meta) }, func() error {
			meta, err = st.CreateSwarm(opts)
			return err
		}); err != nil {
			return 0, err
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
		lock := strings.TrimSpace(*lockID)
		rpcParams := map[string]any{"swarmId": swarmID, "prompt": prompt, "lockId": lock}
		if err := b.call(func() error { return client.Call(ctx, "swarm.request", rpcParams, &ft) }, func() error {
			if err := st.ValidateLock(swarmID, lock); err != nil {
				return err
			}
			ft, err = st.CreateFeature(swarmID, swarm.CreateFeatureOpts{
				Title:    prompt,
				Prompt:   prompt,
				RepoPath: b.root,
			})
			if err != nil {
				return err
			}
			_, _ = st.PostMessage(swarmID, swarm.RoleHITL, prompt, "requests")
			return nil
		}); err != nil {
			return 0, err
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
		lock := strings.TrimSpace(*lockID)
		if err := b.call(func() error {
			var resp struct {
				Archived   bool                    `json:"archived"`
				Checkpoint swarm.ArchiveCheckpoint `json:"checkpoint"`
			}
			if err := client.Call(ctx, "swarm.archive.checkpoint", map[string]any{"swarmId": swarmID, "force": true, "lockId": lock}, &resp); err != nil {
				return err
			}
			cp, archived = resp.Checkpoint, resp.Archived
			return nil
		}, func() error {
			if err := st.ValidateLock(swarmID, lock); err != nil {
				return err
			}
			cp, archived, err = st.ArchiveCompletedWork(swarmID, swarm.ArchiveCheckpointOpts{Force: true})
			return err
		}); err != nil {
			return 0, err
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
		lock := strings.TrimSpace(*lockID)
		rpcParams := map[string]any{"swarmId": swarmID, "reflectionId": strings.TrimSpace(*reflection), "lockId": lock}
		if err := b.call(func() error { return client.Call(ctx, "swarm.conclude", rpcParams, &meta) }, func() error {
			if err := st.ValidateLock(swarmID, lock); err != nil {
				return err
			}
			meta, err = st.ConcludeSwarm(swarmID, strings.TrimSpace(*reflection))
			return err
		}); err != nil {
			return 0, err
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

	case "sleep", "wake":
		swarmID := pos[0]
		lock := strings.TrimSpace(*lockID)
		var meta swarm.SwarmMeta
		// New verbs never fall back beneath a live daemon, even one too old to know them.
		if client != nil {
			if sub == "sleep" {
				meta, err = client.SleepSwarm(ctx, swarmID, strings.TrimSpace(*reason), lock)
			} else {
				meta, err = client.WakeSwarm(ctx, swarmID, lock)
			}
		} else if sub == "sleep" {
			meta, err = st.SleepSwarmWithLock(swarmID, strings.TrimSpace(*reason), lock)
		} else {
			meta, err = st.WakeSwarmWithLock(swarmID, lock)
		}
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, meta)
		}
		state := meta.PowerState
		if state == "" {
			state = swarm.PowerStateAwake
		}
		fmt.Fprintf(stdout, "%s is %s\n", meta.SwarmID, state)
		return 0, nil

	case "lock":
		swarmID := pos[0]
		holder, lock := strings.TrimSpace(*clientID), strings.TrimSpace(*lockID)
		switch {
		case *release:
			if client != nil {
				err = client.ReleaseLock(ctx, swarmID, lock, holder, *force)
			} else {
				err = st.ReleaseLock(swarmID, lock, holder, *force)
			}
			if err != nil {
				return 0, err
			}
			if *asJSON {
				return 0, printJSON(stdout, map[string]any{"released": true, "swarmId": swarmID})
			}
			fmt.Fprintf(stdout, "released %s\n", swarmID)
		case *acquire || *force:
			if holder == "" {
				holder = defaultLockClient()
			}
			var l swarm.SwarmLock
			if client != nil {
				l, err = client.AcquireLockWithID(ctx, swarmID, lock, holder, strings.TrimSpace(*label), "", *ttl, *force)
			} else {
				l, err = st.AcquireLockWithID(swarmID, lock, holder, strings.TrimSpace(*label), "", *ttl, *force)
			}
			if err != nil {
				var rpcErr *swarm.RPCError
				if errors.Is(err, swarm.ErrSwarmLocked) || errors.As(err, &rpcErr) && rpcErr.Code == swarm.RPCCodeLocked {
					err = fmt.Errorf("%w; renew your own lease with --acquire --lock <lockId>, or take it over with --force", err)
				}
				return 0, err
			}
			if *asJSON {
				return 0, printJSON(stdout, l)
			}
			printLock(stdout, swarmID, &l)
		default:
			var l *swarm.SwarmLock
			if client != nil {
				l, err = client.GetLock(ctx, swarmID)
			} else {
				l, err = st.GetLock(swarmID)
			}
			if err != nil {
				return 0, err
			}
			// Status may describe another client's lease, whose id authorizes mutations.
			l = l.Redacted()
			if *asJSON {
				return 0, printJSON(stdout, l)
			}
			printLock(stdout, swarmID, l)
		}
		return 0, nil

	case "host-info":
		if client == nil {
			return 0, errors.New("swarm host-info needs a running apex-swarmd (or --host)")
		}
		info, err := client.PingInfo(ctx)
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, info)
		}
		fmt.Fprintf(stdout, "host: %s (%s/%s)\nversion: %s  pid: %d\nurl: %s  advertise: %s  mode: %s\nswarms: %d\ncapabilities: %s\n",
			info.HostName, info.OS, info.Arch, info.Version, info.PID,
			info.URL, info.AdvertiseURL, info.NetworkMode, info.SwarmCount, strings.Join(info.Capabilities, ", "))
		return 0, nil
	}
	return 0, nil
}

// swarmBackend is where a swarm verb is served from: a remote host, the local daemon or the local store.
type swarmBackend struct {
	client         *swarm.Client
	remote         bool
	st             *swarm.Store // nil when remote
	root, stateDir string       // empty when remote
}

// call runs rpc against the daemon, if any. disk runs only with no daemon, or when a local daemon
// predates the method; every other daemon error is the answer.
func (b swarmBackend) call(rpc, disk func() error) error {
	if b.client != nil {
		if err := rpc(); err == nil || b.remote || !isMethodNotFound(err) {
			return err
		}
	}
	return disk()
}

func isMethodNotFound(err error) bool {
	var rpcErr *swarm.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32601
}

func remoteSwarmClient(host, token string) (*swarm.Client, error) {
	info, err := swarm.ResolveRemoteInfo(host, token)
	if err != nil {
		return nil, usageErr("%v", err)
	}
	return swarm.NewClient(info), nil
}

// prepareSnapshots fills the power state older hosts omit and drops lock ids, which listings must not reveal.
func prepareSnapshots(swarms []swarm.SwarmSnapshot) {
	for i := range swarms {
		if swarms[i].Live && swarms[i].PowerState == "" {
			swarms[i].PowerState = swarm.PowerStateAwake
		}
		swarms[i].Lock = swarms[i].Lock.Redacted()
	}
}

// powerAndLock is the suffix status and list put after a swarm's title.
func powerAndLock(sw swarm.SwarmSnapshot) string {
	var out string
	if sw.PowerState != "" {
		out = "  " + sw.PowerState
	}
	if sw.Lock != nil {
		out += "  locked by " + lockHolder(sw.Lock)
	}
	if sw.LockError != "" {
		out += "  lock unreadable (repair with: swarm lock " + sw.SwarmID + " --force)"
	}
	return out
}

func lockHolder(l *swarm.SwarmLock) string {
	if l.ClientLabel != "" {
		return l.ClientLabel
	}
	return l.ClientID
}

func printLock(w io.Writer, swarmID string, l *swarm.SwarmLock) {
	if l == nil {
		fmt.Fprintf(w, "%s is unlocked\n", swarmID)
		return
	}
	id := ""
	if l.LockID != "" {
		id = "  lock=" + l.LockID
	}
	fmt.Fprintf(w, "%s locked by %s%s  token=%d  expires=%s\n", swarmID, lockHolder(l), id, l.FencingToken, l.ExpiresAt)
}

// defaultLockClient names this machine as the holder. Every CLI here shares it and listings show it, so it grants
// nothing on its own: repeating --acquire while the lease is live conflicts unless --lock carries the lease's id.
func defaultLockClient() string {
	name, err := os.Hostname()
	if err != nil || name == "" {
		name = "local"
	}
	return "apex-cli@" + name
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

// tryLiveSwarmClient returns (nil, nil) only when local store writes are safe.
func tryLiveSwarmClient(info swarm.DaemonInfo, err error) (*swarm.Client, error) {
	if errors.Is(err, os.ErrPermission) {
		return nil, swarm.ErrDaemonInfoPermission
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot read or parse swarmd.json")
	}
	if _, err := swarm.ValidateHostURL(info.URL); err != nil {
		return nil, fmt.Errorf("invalid URL in swarmd.json: %w", err)
	}
	c := swarm.NewClient(info)
	timeout := 500 * time.Millisecond
	if runtime.GOOS == "windows" {
		// Winsock retries a closed loopback port before reporting refusal.
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err = c.Ping(ctx)
	if err == nil {
		return c, nil
	}
	// Windows reports WSAECONNREFUSED separately from syscall.ECONNREFUSED.
	const wsaConnRefused = syscall.Errno(10061)
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" && (errors.Is(op, syscall.ECONNREFUSED) ||
		runtime.GOOS == "windows" && errors.Is(op, wsaConnRefused)) {
		return nil, nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("ping timed out")
	}
	// Transport errors and daemon responses can contain credentials.
	return nil, errors.New("ping failed")
}

func loadSwarmSnapshot(ctx context.Context, b swarmBackend, swarmID string) (swarm.SwarmSnapshot, error) {
	var snap swarm.SwarmSnapshot
	err := b.call(func() error {
		return b.client.Call(ctx, "swarm.get", map[string]any{"swarmId": swarmID}, &snap)
	}, func() (err error) {
		snap, err = b.st.LoadSwarm(swarmID)
		return err
	})
	return snap, err
}
