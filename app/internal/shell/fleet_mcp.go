package shell

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"apex/app/internal/mcpbroker"
	"apex/internal/swarm"
)

// FleetSyncEnabled is narrower than telemetry access. An agent-launched
// thread can have no parent or role, but is not an operator session.
func (m *SessionManager) FleetSyncEnabled(id string) bool {
	return m.fleetSyncCaller(id) != nil
}

func (m *SessionManager) fleetSyncCaller(id string) *thread {
	t, err := m.get(id)
	if err != nil || m.swarmService() == nil {
		return nil
	}
	t.mu.Lock()
	allowed := !t.closed && !t.agentStarted && t.parentThreadID == "" && t.workerID == "" &&
		(t.role == "" || t.role == RoleOrchestrator)
	t.mu.Unlock()
	if !allowed {
		return nil
	}
	if isolated, _, _, _ := m.threadIsolationContext(t); isolated {
		return nil
	}
	return t
}

// Both MCP sync paths operate on a local checkout within the caller's
// workspace (or cwd for projectless sessions). Preserve the specified
// worktree's HEAD, but also check authority over its shared repository.
func (m *SessionManager) authorizeFleetSyncRepo(ctx context.Context, id, path string) (root, gitDir, commonDir string, err error) {
	denied := errors.New("fleet sync requires an authorized local repository root")
	t := m.fleetSyncCaller(id)
	if t == nil {
		return "", "", "", errors.New("fleet sync unavailable for this thread")
	}
	t.mu.Lock()
	ws, cwd := t.workspaceID, t.cwd
	t.mu.Unlock()
	if (ws != "" && m.workspaces == nil) || !filepath.IsAbs(path) || strings.HasPrefix(filepath.ToSlash(path), "//") {
		return "", "", "", denied
	}
	dir, err := m.resolveSessionCwd(ws, cwd, path)
	if err != nil {
		return "", "", "", denied
	}
	root, err = swarm.ResolveGitRepoPath(path, []string{dir})
	if err != nil {
		return "", "", "", denied
	}
	gitDir, commonDir, err = swarm.ResolveFleetGitDirs(ctx, root)
	if err != nil {
		return "", "", "", denied
	}
	for _, metadata := range []string{gitDir, commonDir} {
		if authorized, err := m.resolveSessionCwd(ws, cwd, metadata); err != nil || authorized != metadata {
			return "", "", "", denied
		}
	}
	return root, gitDir, commonDir, nil
}

func (m *SessionManager) fleetSyncRepo(id, path string) (string, error) {
	root, _, _, err := m.authorizeFleetSyncRepo(context.Background(), id, path)
	return root, err
}

func bindFleetGitDirs(ctx context.Context, gitDir, commonDir string) context.Context {
	if gitDir == "" && commonDir == "" {
		return ctx
	}
	return swarm.WithFleetGitDirs(ctx, gitDir, commonDir)
}

// FleetSyncBranch implements mcpbroker.FleetSyncBackend. Only the UI can
// request implicit branch resolution using an expected placement commit.
func (m *SessionManager) FleetSyncBranch(ctx context.Context, id string, args mcpbroker.FleetSyncBranchArgs) (any, error) {
	if swarm.ValidateGitBranchName(args.Branch) != nil {
		return nil, errors.New("fleet sync requires a valid explicit branch name")
	}
	root, gitDir, commonDir, err := m.authorizeFleetSyncRepo(ctx, id, args.RepoPath)
	if err != nil {
		return nil, err
	}
	svc := m.swarmService()
	if svc == nil || ctx.Err() != nil {
		return nil, errors.New("fleet sync unavailable")
	}
	result, err := svc.SyncFleetBranch(FleetSyncBranchRequest{
		Direction: args.Direction, HostID: args.HostID, RepoPath: root, Branch: args.Branch,
		fleetGitDir: gitDir, fleetCommonDir: commonDir,
	})
	if err != nil {
		if errors.Is(err, errFleetRepoApproval) {
			redact := svc.currentRedactor()
			return FleetSyncBranchResult{
				Direction: args.Direction, HostID: redact(args.HostID), Branch: redact(args.Branch),
				Summary: errFleetRepoApproval.Error(),
			}, errFleetRepoApproval
		}
		return nil, sanitizeSwarmErrorForMCP(err, svc.currentRedactor(), svc.stateDir, root)
	}
	return result, nil
}

// Explicitly project nested fields too. Process arguments, paths, diagnostic
// text and future daemon fields must not enter a model's context.
func fleetForMCP(snapshot FleetTelemetrySnapshot) map[string]any {
	hosts := make([]map[string]any, 0, len(snapshot.Hosts))
	for _, h := range snapshot.Hosts {
		row := map[string]any{"hostId": h.HostID, "name": h.Name, "reachable": h.Reachable}
		hosts = append(hosts, row)
		if h.LastSeenAt != "" {
			row["lastSeenAt"] = h.LastSeenAt
		}
		if p := h.Hardware; p != nil {
			hw := map[string]any{"os": p.OS, "arch": p.Arch, "shell": p.Shell, "cpuModel": p.CPUModel, "gpus": fleetGPUs(p.GPUs), "tags": p.Tags, "readyHarnesses": p.ReadyHarnesses}
			if p.CPUCores > 0 {
				hw["cpuCores"] = p.CPUCores
			}
			if p.CPUScore > 0 {
				hw["cpuScore"] = p.CPUScore
			}
			if p.RAMTotalGB > 0 {
				hw["ramTotalGb"] = p.RAMTotalGB
			}
			if p.DiskTotalGB > 0 {
				hw["diskTotalGb"] = p.DiskTotalGB
				hw["diskFreeGb"] = p.DiskFreeGB
			}
			row["hardware"] = hw
		}
		if w := h.Watchdog; w != nil {
			wd := map[string]any{"timestamp": w.Timestamp, "throttled": w.Throttled, "gpus": fleetGPUs(w.GPUs)}
			if !w.CPUUnknown {
				wd["cpuPercent"] = w.CPUPercent
			}
			if w.RAMTotalGB > 0 {
				wd["ramTotalGb"] = w.RAMTotalGB
				wd["ramFreeGb"] = w.RAMFreeGB
			}
			if w.DiskTotalGB > 0 {
				wd["diskTotalGb"] = w.DiskTotalGB
				wd["diskFreeGb"] = w.DiskFreeGB
			}
			slots := make([]map[string]any, 0, len(w.Slots))
			for _, slot := range w.Slots {
				slots = append(slots, map[string]any{"class": slot.Class, "max": slot.Max, "available": slot.Available, "pressure": slot.Pressure, "score": slot.Score, "reason": slot.Reason})
			}
			wd["slots"] = slots
			var processes []map[string]any
			for _, p := range w.TopProcesses {
				stat := map[string]any{"pid": p.PID, "name": p.Name}
				if p.CPUPct != nil {
					stat["cpuPct"] = *p.CPUPct
				}
				if p.MemMB > 0 {
					stat["memMb"] = p.MemMB
				}
				if p.GPUMemMB > 0 {
					stat["gpuMemMb"] = p.GPUMemMB
				}
				processes = append(processes, stat)
				if len(processes) == 5 {
					break
				}
			}
			if len(processes) > 0 {
				wd["topProcesses"] = processes
			}
			row["watchdog"] = wd
		}
	}
	advisories := make([]map[string]any, 0, len(snapshot.Advisories))
	for _, a := range snapshot.Advisories {
		adv := map[string]any{
			"key":            a.Key,
			"condition":      a.Condition,
			"severity":       a.Severity,
			"hostId":         a.HostID,
			"hostName":       a.HostName,
			"summary":        a.Summary,
			"recommendation": a.Recommendation,
		}
		if a.TargetHostID != "" {
			adv["targetHostId"] = a.TargetHostID
		}
		if a.TargetHostName != "" {
			adv["targetHostName"] = a.TargetHostName
		}
		if len(a.Evidence) > 0 {
			ev := make([]string, len(a.Evidence))
			copy(ev, a.Evidence)
			adv["evidence"] = ev
		}
		advisories = append(advisories, adv)
	}
	return map[string]any{"hosts": hosts, "advisories": advisories}
}

func fleetGPUs(gpus []swarm.GPUInfo) []map[string]any {
	out := make([]map[string]any, 0, len(gpus))
	for _, g := range gpus {
		gpu := map[string]any{"index": g.Index, "name": g.Name}
		if g.VRAMTotalMB > 0 {
			gpu["vramTotalMb"] = g.VRAMTotalMB
		}
		if g.VRAMFreeMB != nil && g.VRAMTotalMB > 0 {
			gpu["vramFreeMb"] = *g.VRAMFreeMB
		}
		if g.TempC != nil {
			gpu["tempC"] = *g.TempC
		}
		if g.UtilPct != nil {
			gpu["utilPct"] = *g.UtilPct
		}
		out = append(out, gpu)
	}
	return out
}

func fleetSelectionForMCP(decision swarm.PlacementDecision) map[string]any {
	candidates := make([]map[string]any, 0, len(decision.Candidates))
	for _, c := range decision.Candidates {
		row := map[string]any{
			"hostId":         c.HostID,
			"name":           c.Name,
			"eligible":       c.Eligible,
			"score":          c.Score,
			"availableSlots": c.AvailableSlots,
		}
		if c.RejectReason != "" {
			row["rejectReason"] = c.RejectReason
		}
		candidates = append(candidates, row)
	}
	return map[string]any{
		"selectedHostId":   decision.SelectedHostID,
		"selectedHostName": decision.SelectedHostName,
		"workloadClass":    decision.WorkloadClass,
		"score":            decision.Score,
		"reason":           decision.Reason,
		"fallbackUsed":     decision.FallbackUsed,
		"candidates":       candidates,
	}
}

func sanitizeSwarmErrorForMCP(err error, redact hostInfoRedactor, localPaths ...string) error {
	return scrubSwarmMCPError(err, redact, localPaths...)
}

func sanitizeSwarmSnapshotForMCP(snap swarm.SwarmSnapshot, redact hostInfoRedactor) swarm.SwarmSnapshot {
	clean := func(s string) string {
		if redact == nil {
			return s
		}
		return redact(s)
	}
	snap.HostID = clean(snap.HostID)
	snap.HostName = clean(snap.HostName)
	snap.Title = clean(snap.Title)
	snap.ArchivePath = clean(snap.ArchivePath)
	snap.SleepReason = clean(snap.SleepReason)
	snap.LockError = clean(snap.LockError)
	snap.HostSessionID = clean(snap.HostSessionID)
	if len(snap.RepoPaths) > 0 {
		paths := make([]string, len(snap.RepoPaths))
		for i, p := range snap.RepoPaths {
			paths[i] = clean(p)
		}
		snap.RepoPaths = paths
	}
	if snap.Placement != nil {
		p := *snap.Placement
		p.SelectedHostID = clean(p.SelectedHostID)
		p.SelectedHostName = clean(p.SelectedHostName)
		p.Reason = clean(p.Reason)
		p.RemoteHeadCommit = clean(p.RemoteHeadCommit)
		p.RemoteBranch = clean(p.RemoteBranch)
		p.LocalHeadCommit = clean(p.LocalHeadCommit)
		p.RepoSyncNote = clean(p.RepoSyncNote)
		snap.Placement = &p
	}
	if snap.Watchdog != nil {
		w := *snap.Watchdog
		w.Timestamp = clean(w.Timestamp)
		w.DiskPath = ""
		w.PausedPools = nil
		w.Reasons = nil
		w.TopProcesses = swarm.ProjectProcesses(w.TopProcesses)
		for i := range w.TopProcesses {
			if clean(w.TopProcesses[i].Name) != w.TopProcesses[i].Name {
				w.TopProcesses[i].Name = "process"
			}
		}
		if len(w.GPUs) > 0 {
			gpus := make([]swarm.GPUInfo, len(w.GPUs))
			for i, g := range w.GPUs {
				g.Name = clean(g.Name)
				g.DriverVersion = clean(g.DriverVersion)
				g.CUDAVersion = clean(g.CUDAVersion)
				gpus[i] = g
			}
			w.GPUs = gpus
		}
		if len(w.Slots) > 0 {
			slots := make([]swarm.WorkloadSlotOffer, len(w.Slots))
			for i, slot := range w.Slots {
				slot.Class = swarm.WorkloadClass(clean(string(slot.Class)))
				slot.Pressure = clean(slot.Pressure)
				slot.Reason = clean(slot.Reason)
				slots[i] = slot
			}
			w.Slots = slots
		}
		snap.Watchdog = &w
	}
	if len(snap.Members) > 0 {
		members := make([]swarm.Member, len(snap.Members))
		for i, m := range snap.Members {
			m.Name = clean(m.Name)
			m.Task = clean(m.Task)
			m.LastPostSnippet = clean(m.LastPostSnippet)
			m.WorktreePath = clean(m.WorktreePath)
			m.RepoPath = clean(m.RepoPath)
			m.Branch = clean(m.Branch)
			m.AccountID = clean(m.AccountID)
			m.Model = clean(m.Model)
			m.ReflectionID = clean(m.ReflectionID)
			members[i] = m
		}
		snap.Members = members
	}
	if len(snap.Features) > 0 {
		features := make([]swarm.FeatureTask, len(snap.Features))
		for i, f := range snap.Features {
			features[i] = sanitizeFeatureTaskForMCP(f, redact)
		}
		snap.Features = features
	}
	if len(snap.Posts) > 0 {
		snap.Posts = sanitizeBoardPostsForMCP(snap.Posts, redact)
	}
	if len(snap.MergeQueue) > 0 {
		mq := make([]swarm.MergeRequest, len(snap.MergeQueue))
		for i, mr := range snap.MergeQueue {
			mr.RepoPath = clean(mr.RepoPath)
			mr.Branch = clean(mr.Branch)
			mr.BaseBranch = clean(mr.BaseBranch)
			mr.SubmittedBy = clean(mr.SubmittedBy)
			mr.ResolverName = clean(mr.ResolverName)
			mr.VerdictReason = clean(mr.VerdictReason)
			mr.MergeCommit = clean(mr.MergeCommit)
			mq[i] = mr
		}
		snap.MergeQueue = mq
	}
	if len(snap.Screenshots) > 0 {
		shots := make([]swarm.Screenshot, len(snap.Screenshots))
		for i, sc := range snap.Screenshots {
			sc.Agent = clean(sc.Agent)
			sc.Path = clean(sc.Path)
			sc.Caption = clean(sc.Caption)
			shots[i] = sc
		}
		snap.Screenshots = shots
	}
	if snap.Plan != nil {
		pl := *snap.Plan
		if pl.Goal != nil {
			g := *pl.Goal
			g.Title = clean(g.Title)
			g.Line = clean(g.Line)
			pl.Goal = &g
		}
		if len(pl.Tasks) > 0 {
			tasks := make(map[string]string, len(pl.Tasks))
			for k, v := range pl.Tasks {
				tasks[clean(k)] = clean(v)
			}
			pl.Tasks = tasks
		}
		if len(pl.Threads) > 0 {
			threads := make([]swarm.PlanThread, len(pl.Threads))
			for i, pt := range pl.Threads {
				pt.Title = clean(pt.Title)
				pt.Goal = clean(pt.Goal)
				if len(pt.Tasks) > 0 {
					tCopy := make([]string, len(pt.Tasks))
					for j, t := range pt.Tasks {
						tCopy[j] = clean(t)
					}
					pt.Tasks = tCopy
				}
				threads[i] = pt
			}
			pl.Threads = threads
		}
		snap.Plan = &pl
	}
	if snap.Lock != nil {
		lk := *snap.Lock
		lk.ClientID = clean(lk.ClientID)
		lk.ClientLabel = clean(lk.ClientLabel)
		lk.SessionID = clean(lk.SessionID)
		snap.Lock = &lk
	}
	return snap
}

func sanitizeFeatureTaskForMCP(ft swarm.FeatureTask, redact hostInfoRedactor) swarm.FeatureTask {
	if redact == nil {
		return ft
	}
	ft.Title = redact(ft.Title)
	ft.Prompt = redact(ft.Prompt)
	ft.Summary = redact(ft.Summary)
	ft.RepoPath = redact(ft.RepoPath)
	ft.WorktreePath = redact(ft.WorktreePath)
	ft.Branch = redact(ft.Branch)
	ft.OrchestratorName = redact(ft.OrchestratorName)
	ft.ReflectionID = redact(ft.ReflectionID)
	if len(ft.WorkerNames) > 0 {
		names := make([]string, len(ft.WorkerNames))
		for i, n := range ft.WorkerNames {
			names[i] = redact(n)
		}
		ft.WorkerNames = names
	}
	return ft
}

func sanitizeBoardPostForMCP(post swarm.BoardPost, redact hostInfoRedactor) swarm.BoardPost {
	if redact == nil {
		return post
	}
	post.Agent = redact(post.Agent)
	post.Text = redact(post.Text)
	post.Channel = redact(post.Channel)
	post.Kind = redact(post.Kind)
	post.RequestID = redact(post.RequestID)
	if len(post.Mentions) > 0 {
		mentions := make([]string, len(post.Mentions))
		for i, m := range post.Mentions {
			mentions[i] = redact(m)
		}
		post.Mentions = mentions
	}
	return post
}

func sanitizeBoardPostsForMCP(posts []swarm.BoardPost, redact hostInfoRedactor) []swarm.BoardPost {
	if len(posts) == 0 || redact == nil {
		return posts
	}
	out := make([]swarm.BoardPost, len(posts))
	for i, p := range posts {
		out[i] = sanitizeBoardPostForMCP(p, redact)
	}
	return out
}

func sanitizePostResultForMCP(res swarm.PostResult, redact hostInfoRedactor) swarm.PostResult {
	if redact == nil {
		return res
	}
	res.Post = sanitizeBoardPostForMCP(res.Post, redact)
	if len(res.WakeTargets) > 0 {
		targets := make([]string, len(res.WakeTargets))
		for i, t := range res.WakeTargets {
			targets[i] = redact(t)
		}
		res.WakeTargets = targets
	}
	if len(res.Screenshots) > 0 {
		shots := make([]swarm.Screenshot, len(res.Screenshots))
		for i, sc := range res.Screenshots {
			sc.Agent = redact(sc.Agent)
			sc.Path = redact(sc.Path)
			sc.Caption = redact(sc.Caption)
			shots[i] = sc
		}
		res.Screenshots = shots
	}
	return res
}

func sanitizeSwarmMetaForMCP(meta swarm.SwarmMeta, redact hostInfoRedactor) swarm.SwarmMeta {
	if redact == nil {
		return meta
	}
	meta.Title = redact(meta.Title)
	meta.ArchivePath = redact(meta.ArchivePath)
	meta.ReflectionID = redact(meta.ReflectionID)
	meta.SleepReason = redact(meta.SleepReason)
	meta.HostSessionID = redact(meta.HostSessionID)
	if len(meta.RepoPaths) > 0 {
		paths := make([]string, len(meta.RepoPaths))
		for i, p := range meta.RepoPaths {
			paths[i] = redact(p)
		}
		meta.RepoPaths = paths
	}
	return meta
}
