package shell

import "apex/internal/swarm"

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
	return map[string]any{"hosts": hosts}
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
	if redact == nil {
		return snap
	}
	snap.HostID = redact(snap.HostID)
	snap.HostName = redact(snap.HostName)
	snap.Title = redact(snap.Title)
	if len(snap.RepoPaths) > 0 {
		paths := make([]string, len(snap.RepoPaths))
		for i, p := range snap.RepoPaths {
			paths[i] = redact(p)
		}
		snap.RepoPaths = paths
	}
	if snap.Placement != nil {
		p := *snap.Placement
		p.SelectedHostID = redact(p.SelectedHostID)
		p.SelectedHostName = redact(p.SelectedHostName)
		p.Reason = redact(p.Reason)
		p.RemoteHeadCommit = redact(p.RemoteHeadCommit)
		p.RemoteBranch = redact(p.RemoteBranch)
		p.LocalHeadCommit = redact(p.LocalHeadCommit)
		p.RepoSyncNote = redact(p.RepoSyncNote)
		snap.Placement = &p
	}
	return snap
}
