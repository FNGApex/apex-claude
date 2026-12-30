package swarm

import (
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	maxTelemetryAge = 5 * time.Minute

	advisorySeverityCritical = "critical"
	advisorySeverityWarn     = "warn"
	advisorySeverityInfo     = "info"
)

// FleetAlertHost is the normalized per-host input to AnalyzeFleetAdvisories.
type FleetAlertHost struct {
	HostID            string
	Name              string
	Reachable         bool
	LastSeenAt        string
	AutoRouteDisabled bool
	Hardware          *HostHardwareProfile
	Watchdog          *HardwareSnapshot
}

// FleetAdvisory is a single deterministic fleet condition and operator/agent recommendation.
type FleetAdvisory struct {
	Key            string   `json:"key"`
	Condition      string   `json:"condition"`
	Severity       string   `json:"severity"` // "info" | "warn" | "critical"
	HostID         string   `json:"hostId"`
	HostName       string   `json:"hostName"`
	TargetHostID   string   `json:"targetHostId,omitempty"`
	TargetHostName string   `json:"targetHostName,omitempty"`
	Summary        string   `json:"summary"`
	Recommendation string   `json:"recommendation"`
	Evidence       []string `json:"evidence,omitempty"`
}

var gpuCandidateProcesses = map[string]struct{}{
	"blender":      {},
	"python":       {},
	"python3":      {},
	"ffmpeg":       {},
	"whisper":      {},
	"whisper-cli":  {},
	"whisper-cpp":  {},
	"pytorch":      {},
	"torchrun":     {},
	"llama-cli":    {},
	"llama-server": {},
	"ollama":       {},
	"comfyui":      {},
	"handbrake":    {},
	"handbrakecli": {},
}

// AnalyzeFleetAdvisories evaluates deterministic fleet health and placement advisories
// without performing I/O or mutating its input.
func AnalyzeFleetAdvisories(hosts []FleetAlertHost, now time.Time) []FleetAdvisory {
	if len(hosts) == 0 {
		return nil
	}

	byKey := make(map[string]FleetAdvisory)
	emit := func(adv FleetAdvisory) {
		if existing, ok := byKey[adv.Key]; ok && severityRank(existing.Severity) <= severityRank(adv.Severity) {
			return
		}
		byKey[adv.Key] = adv
	}

	for i := range hosts {
		src := hosts[i]
		srcName := alertHostDisplayName(src)

		if !src.Reachable {
			if src.HostID != "local" {
				evidence := []string{"status=unreachable"}
				if ts := strings.TrimSpace(src.LastSeenAt); ts != "" {
					evidence = append(evidence, "last_seen="+ts)
				}
				emit(FleetAdvisory{
					Key:            src.HostID + ":host_unreachable",
					Condition:      "host_unreachable",
					Severity:       advisorySeverityInfo,
					HostID:         src.HostID,
					HostName:       srcName,
					Summary:        fmt.Sprintf("Host %s is currently unreachable.", srcName),
					Recommendation: fmt.Sprintf("Active workload status on %s is unknown from telemetry alone; check swarm or session state before escalating or migrating work.", srcName),
					Evidence:       evidence,
				})
			}
			continue
		}

		if !watchdogFresh(src, now) || lastSeenStale(src, now) {
			continue
		}
		w := src.Watchdog

		// Rule 1: windows_busy_linux_idle
		if src.Hardware != nil && strings.EqualFold(src.Hardware.OS, "windows") && cpuKnown(w) && w.CPUPercent >= 70.0 {
			if target, slot, ok := pickBestLinuxIdleTarget(hosts, src.HostID, now); ok {
				targetName := alertHostDisplayName(target)
				emit(FleetAdvisory{
					Key:            src.HostID + ":windows_busy_linux_idle",
					Condition:      "windows_busy_linux_idle",
					Severity:       advisorySeverityWarn,
					HostID:         src.HostID,
					HostName:       srcName,
					TargetHostID:   target.HostID,
					TargetHostName: targetName,
					Summary:        fmt.Sprintf("Windows host %s is busy at %.1f%% CPU while Linux host %s is at %.1f%% CPU with %d linux_dev slot(s) available.", srcName, w.CPUPercent, targetName, target.Watchdog.CPUPercent, slot.Available),
					Recommendation: fmt.Sprintf("Consider offloading non-Windows dev, test, or search work to %s (%d linux_dev slot(s) available, score %.1f).", targetName, slot.Available, slot.Score),
					Evidence: []string{
						fmt.Sprintf("source_cpu=%.1f%%", w.CPUPercent),
						fmt.Sprintf("target_cpu=%.1f%%", target.Watchdog.CPUPercent),
						fmt.Sprintf("target_linux_dev_available=%d", slot.Available),
						fmt.Sprintf("target_linux_dev_score=%.2f", slot.Score),
					},
				})
			}
		}

		// Rule 2: gpu_work_on_cpu
		if proc, ok := pickGPUCandidateProcess(w.TopProcesses); ok {
			if localGPU, hasLocalIdle := pickBestIdleHealthyGPU(w.GPUs); hasLocalIdle {
				adv := FleetAdvisory{
					Key:       src.HostID + ":gpu_work_on_cpu",
					Condition: "gpu_work_on_cpu",
					Severity:  advisorySeverityWarn,
					HostID:    src.HostID,
					HostName:  srcName,
					Summary:   fmt.Sprintf("Process %s (pid %d) on %s is using %.1f%% per-core CPU with 0 MB GPU memory while local GPU %d is idle (%.1f%% util, %d/%d MB free).", proc.Name, proc.PID, srcName, *proc.CPUPct, localGPU.Index, *localGPU.UtilPct, *localGPU.VRAMFreeMB, localGPU.VRAMTotalMB),
					Recommendation: fmt.Sprintf("Hint: %s on %s may be CPU-bound work suited for a GPU; verify command before migrating because process command lines are not exposed. Local GPU %d on %s is currently idle.",
						proc.Name, srcName, localGPU.Index, srcName),
					Evidence: []string{
						fmt.Sprintf("process=%s", proc.Name),
						fmt.Sprintf("pid=%d", proc.PID),
						fmt.Sprintf("process_cpu_pct=%.1f", *proc.CPUPct),
						"process_gpu_mem_mb=0",
						fmt.Sprintf("idle_gpu=%s:gpu%d", src.HostID, localGPU.Index),
						fmt.Sprintf("idle_gpu_util=%.1f%%", *localGPU.UtilPct),
						fmt.Sprintf("idle_gpu_vram_free_mb=%d", *localGPU.VRAMFreeMB),
						fmt.Sprintf("idle_gpu_temp=%.1fC", *localGPU.TempC),
					},
				}
				if !src.AutoRouteDisabled {
					adv.TargetHostID = src.HostID
					adv.TargetHostName = srcName
				}
				emit(adv)
			} else if target, slot, remoteGPU, hasRemoteIdle := pickBestRemoteIdleGPUTarget(hosts, src.HostID, now); hasRemoteIdle {
				targetName := alertHostDisplayName(target)
				emit(FleetAdvisory{
					Key:            src.HostID + ":gpu_work_on_cpu",
					Condition:      "gpu_work_on_cpu",
					Severity:       advisorySeverityWarn,
					HostID:         src.HostID,
					HostName:       srcName,
					TargetHostID:   target.HostID,
					TargetHostName: targetName,
					Summary:        fmt.Sprintf("Process %s (pid %d) on %s is using %.1f%% per-core CPU with 0 MB GPU memory while GPU %d on %s is idle (%.1f%% util, %d/%d MB free).", proc.Name, proc.PID, srcName, *proc.CPUPct, remoteGPU.Index, targetName, *remoteGPU.UtilPct, *remoteGPU.VRAMFreeMB, remoteGPU.VRAMTotalMB),
					Recommendation: fmt.Sprintf("Hint: %s on %s may be CPU-bound work suited for a GPU; verify command before migrating because process command lines are not exposed. Host %s has %d gpu_cuda slot(s) available.",
						proc.Name, srcName, targetName, slot.Available),
					Evidence: []string{
						fmt.Sprintf("process=%s", proc.Name),
						fmt.Sprintf("pid=%d", proc.PID),
						fmt.Sprintf("process_cpu_pct=%.1f", *proc.CPUPct),
						"process_gpu_mem_mb=0",
						fmt.Sprintf("target_gpu=%s:gpu%d", target.HostID, remoteGPU.Index),
						fmt.Sprintf("target_gpu_util=%.1f%%", *remoteGPU.UtilPct),
						fmt.Sprintf("target_gpu_vram_free_mb=%d", *remoteGPU.VRAMFreeMB),
						fmt.Sprintf("target_gpu_temp=%.1fC", *remoteGPU.TempC),
						fmt.Sprintf("target_gpu_cuda_available=%d", slot.Available),
						fmt.Sprintf("target_gpu_cuda_score=%.2f", slot.Score),
					},
				})
			}
		}

		// Rule 3: gpu_saturated_secondary_idle
		if satGPU, ok := pickMostSaturatedGPU(w.GPUs); ok {
			if target, slot, idleGPU, ok := pickBestRemoteIdleGPUTarget(hosts, src.HostID, now); ok {
				targetName := alertHostDisplayName(target)
				evidence := []string{fmt.Sprintf("source_gpu=%s:gpu%d", src.HostID, satGPU.Index)}
				var satDetail []string
				if gpuUtilKnown(satGPU) {
					evidence = append(evidence, fmt.Sprintf("source_gpu_util=%.1f%%", *satGPU.UtilPct))
					satDetail = append(satDetail, fmt.Sprintf("%.1f%% util", *satGPU.UtilPct))
				}
				if gpuVRAMKnown(satGPU) {
					evidence = append(evidence, fmt.Sprintf("source_gpu_vram_free_mb=%d/%d", *satGPU.VRAMFreeMB, satGPU.VRAMTotalMB))
					satDetail = append(satDetail, fmt.Sprintf("%d/%d MB VRAM free", *satGPU.VRAMFreeMB, satGPU.VRAMTotalMB))
				}
				evidence = append(evidence,
					fmt.Sprintf("target_gpu=%s:gpu%d", target.HostID, idleGPU.Index),
					fmt.Sprintf("target_gpu_util=%.1f%%", *idleGPU.UtilPct),
					fmt.Sprintf("target_gpu_vram_free_mb=%d", *idleGPU.VRAMFreeMB),
					fmt.Sprintf("target_gpu_cuda_available=%d", slot.Available),
					fmt.Sprintf("target_gpu_cuda_score=%.2f", slot.Score),
				)
				emit(FleetAdvisory{
					Key:            src.HostID + ":gpu_saturated_secondary_idle",
					Condition:      "gpu_saturated_secondary_idle",
					Severity:       advisorySeverityWarn,
					HostID:         src.HostID,
					HostName:       srcName,
					TargetHostID:   target.HostID,
					TargetHostName: targetName,
					Summary:        fmt.Sprintf("GPU %d on %s is saturated (%s) while GPU %d on %s is idle (%.1f%% util, %d/%d MB free).", satGPU.Index, srcName, strings.Join(satDetail, ", "), idleGPU.Index, targetName, *idleGPU.UtilPct, *idleGPU.VRAMFreeMB, idleGPU.VRAMTotalMB),
					Recommendation: fmt.Sprintf("Consider spilling the next GPU workload to %s (%d gpu_cuda slot(s) available, GPU %d at %.1f%% util and %d MB free VRAM).", targetName, slot.Available, idleGPU.Index, *idleGPU.UtilPct, *idleGPU.VRAMFreeMB),
					Evidence:       evidence,
				})
			}
		}

		// Rule 4: weak_cpu_overloaded
		if src.Hardware != nil && validCPUScore(src.Hardware.CPUScore) && cpuKnown(w) && w.CPUPercent >= 85.0 {
			if target, slot, ok := pickBestStrongerCPUTarget(hosts, src, now); ok {
				targetName := alertHostDisplayName(target)
				emit(FleetAdvisory{
					Key:            src.HostID + ":weak_cpu_overloaded",
					Condition:      "weak_cpu_overloaded",
					Severity:       advisorySeverityWarn,
					HostID:         src.HostID,
					HostName:       srcName,
					TargetHostID:   target.HostID,
					TargetHostName: targetName,
					Summary:        fmt.Sprintf("Host %s (CPU score %.0f) is overloaded at %.1f%% CPU while faster host %s (CPU score %.0f) is at %.1f%% CPU with %d cpu_heavy slot(s) available.", srcName, src.Hardware.CPUScore, w.CPUPercent, targetName, target.Hardware.CPUScore, target.Watchdog.CPUPercent, slot.Available),
					Recommendation: fmt.Sprintf("Consider offloading CPU-heavy builds, tests, or compute jobs to %s (CPU score %.0f, %d cpu_heavy slot(s) available).", targetName, target.Hardware.CPUScore, slot.Available),
					Evidence: []string{
						fmt.Sprintf("source_cpu=%.1f%%", w.CPUPercent),
						fmt.Sprintf("source_cpu_score=%.0f", src.Hardware.CPUScore),
						fmt.Sprintf("target_cpu=%.1f%%", target.Watchdog.CPUPercent),
						fmt.Sprintf("target_cpu_score=%.0f", target.Hardware.CPUScore),
						fmt.Sprintf("target_cpu_heavy_available=%d", slot.Available),
						fmt.Sprintf("target_cpu_heavy_score=%.2f", slot.Score),
					},
				})
			}
		}

		// Rule 5a: host_throttled
		if w.Throttled {
			emit(FleetAdvisory{
				Key:            src.HostID + ":host_throttled",
				Condition:      "host_throttled",
				Severity:       advisorySeverityWarn,
				HostID:         src.HostID,
				HostName:       srcName,
				Summary:        fmt.Sprintf("Watchdog on %s is currently throttled.", srcName),
				Recommendation: fmt.Sprintf("Avoid placing new heavy work on %s until watchdog pressure clears.", srcName),
				Evidence:       []string{"throttled=true"},
			})
		}

		// Rule 5b: ram_pressure
		if ramKnown(w) && w.RAMFreeGB < 6.0 {
			sev := advisorySeverityWarn
			if w.RAMFreeGB < 3.0 {
				sev = advisorySeverityCritical
			}
			emit(FleetAdvisory{
				Key:            src.HostID + ":ram_pressure",
				Condition:      "ram_pressure",
				Severity:       sev,
				HostID:         src.HostID,
				HostName:       srcName,
				Summary:        fmt.Sprintf("Host %s has low free memory (%.2f GB free of %.1f GB).", srcName, w.RAMFreeGB, w.RAMTotalGB),
				Recommendation: fmt.Sprintf("Avoid launching memory-heavy workloads on %s and free RAM before adding new sessions.", srcName),
				Evidence: []string{
					fmt.Sprintf("ram_free_gb=%.2f", w.RAMFreeGB),
					fmt.Sprintf("ram_total_gb=%.2f", w.RAMTotalGB),
				},
			})
		}

		// Rule 5c: gpu_thermal (at most one per host using hottest GPU)
		if hotGPU, ok := pickHottestThermalGPU(w.GPUs); ok {
			sev := advisorySeverityWarn
			if *hotGPU.TempC >= 85.0 {
				sev = advisorySeverityCritical
			}
			emit(FleetAdvisory{
				Key:            src.HostID + ":gpu_thermal",
				Condition:      "gpu_thermal",
				Severity:       sev,
				HostID:         src.HostID,
				HostName:       srcName,
				Summary:        fmt.Sprintf("GPU %d on %s is running hot at %.1fC.", hotGPU.Index, srcName, *hotGPU.TempC),
				Recommendation: fmt.Sprintf("Avoid scheduling additional GPU work on %s until GPU %d cools below 83C.", srcName, hotGPU.Index),
				Evidence: []string{
					fmt.Sprintf("gpu_index=%d", hotGPU.Index),
					fmt.Sprintf("gpu_temp_c=%.1f", *hotGPU.TempC),
				},
			})
		}

		// Rule 5d: disk_pressure
		if diskKnown(w) && w.DiskFreeGB < 25.0 {
			sev := advisorySeverityWarn
			if w.DiskFreeGB < 10.0 {
				sev = advisorySeverityCritical
			}
			emit(FleetAdvisory{
				Key:            src.HostID + ":disk_pressure",
				Condition:      "disk_pressure",
				Severity:       sev,
				HostID:         src.HostID,
				HostName:       srcName,
				Summary:        fmt.Sprintf("Host %s has low free disk space (%.2f GB free of %.1f GB).", srcName, w.DiskFreeGB, w.DiskTotalGB),
				Recommendation: fmt.Sprintf("Free disk space on %s before creating additional worktrees, builds, or artifacts.", srcName),
				Evidence: []string{
					fmt.Sprintf("disk_free_gb=%.2f", w.DiskFreeGB),
					fmt.Sprintf("disk_total_gb=%.2f", w.DiskTotalGB),
				},
			})
		}
	}

	if len(byKey) == 0 {
		return nil
	}

	out := make([]FleetAdvisory, 0, len(byKey))
	for _, adv := range byKey {
		out = append(out, adv)
	}
	slices.SortFunc(out, func(a, b FleetAdvisory) int {
		if r := severityRank(a.Severity) - severityRank(b.Severity); r != 0 {
			return r
		}
		if c := strings.Compare(a.HostID, b.HostID); c != 0 {
			return c
		}
		return strings.Compare(a.Condition, b.Condition)
	})
	return out
}

func severityRank(s string) int {
	switch s {
	case advisorySeverityCritical:
		return 0
	case advisorySeverityWarn:
		return 1
	case advisorySeverityInfo:
		return 2
	default:
		return 3
	}
}

func alertHostDisplayName(h FleetAlertHost) string {
	if name := strings.TrimSpace(h.Name); name != "" {
		return name
	}
	return h.HostID
}

func parseTelemetryTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, true
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts, true
	}
	return time.Time{}, false
}

func watchdogFresh(h FleetAlertHost, now time.Time) bool {
	if h.Watchdog == nil {
		return false
	}
	if !now.IsZero() && strings.TrimSpace(h.Watchdog.Timestamp) != "" {
		ts, ok := parseTelemetryTime(h.Watchdog.Timestamp)
		if !ok || now.Sub(ts) > maxTelemetryAge {
			return false
		}
	}
	return true
}

func lastSeenStale(h FleetAlertHost, now time.Time) bool {
	if now.IsZero() || strings.TrimSpace(h.LastSeenAt) == "" {
		return false
	}
	ts, ok := parseTelemetryTime(h.LastSeenAt)
	return ok && now.Sub(ts) > maxTelemetryAge
}

func canBeOffloadTarget(h FleetAlertHost, now time.Time) bool {
	if !h.Reachable || h.AutoRouteDisabled || !watchdogFresh(h, now) || lastSeenStale(h, now) {
		return false
	}
	return !h.Watchdog.Throttled
}

func isFiniteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func cpuKnown(w *HardwareSnapshot) bool {
	return w != nil && !w.CPUUnknown && isFiniteFloat(w.CPUPercent) && w.CPUPercent >= 0 && w.CPUPercent <= 100
}

func ramKnown(w *HardwareSnapshot) bool {
	return w != nil && isFiniteFloat(w.RAMTotalGB) && isFiniteFloat(w.RAMFreeGB) && w.RAMTotalGB > 0 && w.RAMFreeGB >= 0 && w.RAMFreeGB <= w.RAMTotalGB
}

func diskKnown(w *HardwareSnapshot) bool {
	return w != nil && isFiniteFloat(w.DiskTotalGB) && isFiniteFloat(w.DiskFreeGB) && w.DiskTotalGB > 0 && w.DiskFreeGB >= 0 && w.DiskFreeGB <= w.DiskTotalGB
}

func validCPUScore(score float64) bool {
	return isFiniteFloat(score) && score > 0
}

func gpuUtilKnown(g GPUInfo) bool {
	return g.UtilPct != nil && isFiniteFloat(*g.UtilPct) && *g.UtilPct >= 0 && *g.UtilPct <= 100
}

func gpuVRAMKnown(g GPUInfo) bool {
	return g.VRAMTotalMB > 0 && g.VRAMFreeMB != nil && *g.VRAMFreeMB >= 0 && *g.VRAMFreeMB <= g.VRAMTotalMB
}

func gpuUtilVRAMKnown(g GPUInfo) bool {
	return gpuVRAMKnown(g) && gpuUtilKnown(g)
}

func gpuTempKnown(g GPUInfo) bool {
	return g.TempC != nil && isFiniteFloat(*g.TempC) && *g.TempC >= 0 && *g.TempC <= 150
}

func findSlot(w *HardwareSnapshot, class WorkloadClass) (WorkloadSlotOffer, bool) {
	if w == nil {
		return WorkloadSlotOffer{}, false
	}
	for _, s := range w.Slots {
		if s.Class == class {
			if !isFiniteFloat(s.Score) {
				return WorkloadSlotOffer{}, false
			}
			return s, true
		}
	}
	return WorkloadSlotOffer{}, false
}

func isIdleHealthyGPU(g GPUInfo) bool {
	return gpuUtilVRAMKnown(g) && gpuTempKnown(g) &&
		*g.UtilPct < 15.0 &&
		g.VRAMTotalMB >= 2048 &&
		*g.VRAMFreeMB >= 2048 &&
		*g.TempC < 80.0
}

func pickBestIdleHealthyGPU(gpus []GPUInfo) (GPUInfo, bool) {
	var best GPUInfo
	found := false
	for _, g := range gpus {
		if !isIdleHealthyGPU(g) {
			continue
		}
		if !found ||
			*g.VRAMFreeMB > *best.VRAMFreeMB ||
			(*g.VRAMFreeMB == *best.VRAMFreeMB && *g.UtilPct < *best.UtilPct) ||
			(*g.VRAMFreeMB == *best.VRAMFreeMB && *g.UtilPct == *best.UtilPct && g.Index < best.Index) {
			best = g
			found = true
		}
	}
	return best, found
}

func isSaturatedGPU(g GPUInfo) bool {
	if gpuUtilKnown(g) && *g.UtilPct >= 85.0 {
		return true
	}
	if gpuVRAMKnown(g) && ((g.VRAMTotalMB >= 2048 && *g.VRAMFreeMB < 1024) || float64(*g.VRAMFreeMB)/float64(g.VRAMTotalMB) < 0.10) {
		return true
	}
	return false
}

func pickMostSaturatedGPU(gpus []GPUInfo) (GPUInfo, bool) {
	var best GPUInfo
	found := false
	for _, g := range gpus {
		if !isSaturatedGPU(g) {
			continue
		}
		if !found || gpuSaturationBetter(g, best) {
			best = g
			found = true
		}
	}
	return best, found
}

func gpuSaturationBetter(a, b GPUInfo) bool {
	aUtil, bUtil := -1.0, -1.0
	if gpuUtilKnown(a) {
		aUtil = *a.UtilPct
	}
	if gpuUtilKnown(b) {
		bUtil = *b.UtilPct
	}
	if aUtil != bUtil {
		return aUtil > bUtil
	}
	aFree, bFree := math.MaxInt, math.MaxInt
	if gpuVRAMKnown(a) {
		aFree = *a.VRAMFreeMB
	}
	if gpuVRAMKnown(b) {
		bFree = *b.VRAMFreeMB
	}
	if aFree != bFree {
		return aFree < bFree
	}
	return a.Index < b.Index
}

func pickHottestThermalGPU(gpus []GPUInfo) (GPUInfo, bool) {
	var best GPUInfo
	found := false
	for _, g := range gpus {
		if !gpuTempKnown(g) || *g.TempC <= 83.0 {
			continue
		}
		if !found || *g.TempC > *best.TempC || (*g.TempC == *best.TempC && g.Index < best.Index) {
			best = g
			found = true
		}
	}
	return best, found
}

func normalizedProcessBaseName(name string) string {
	norm := strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if norm == "" {
		return ""
	}
	base := strings.ToLower(path.Base(norm))
	return strings.TrimSuffix(base, ".exe")
}

func pickGPUCandidateProcess(procs []ProcessTelemetry) (ProcessTelemetry, bool) {
	var best ProcessTelemetry
	found := false
	for _, p := range procs {
		if p.CPUPct == nil || math.IsNaN(*p.CPUPct) || math.IsInf(*p.CPUPct, 0) || *p.CPUPct < 80.0 || p.GPUMemMB != 0 {
			continue
		}
		if _, ok := gpuCandidateProcesses[normalizedProcessBaseName(p.Name)]; !ok {
			continue
		}
		if !found ||
			*p.CPUPct > *best.CPUPct ||
			(*p.CPUPct == *best.CPUPct && p.Name < best.Name) ||
			(*p.CPUPct == *best.CPUPct && p.Name == best.Name && p.PID < best.PID) {
			best = p
			found = true
		}
	}
	return best, found
}

func pickBestLinuxIdleTarget(hosts []FleetAlertHost, srcHostID string, now time.Time) (FleetAlertHost, WorkloadSlotOffer, bool) {
	var bestHost FleetAlertHost
	var bestSlot WorkloadSlotOffer
	found := false
	for _, h := range hosts {
		if h.HostID == srcHostID || !canBeOffloadTarget(h, now) {
			continue
		}
		if h.Hardware == nil || !strings.EqualFold(h.Hardware.OS, "linux") {
			continue
		}
		if !cpuKnown(h.Watchdog) || h.Watchdog.CPUPercent >= 40.0 {
			continue
		}
		slot, ok := findSlot(h.Watchdog, WorkloadLinuxDev)
		if !ok || slot.Available <= 0 {
			continue
		}
		if !found ||
			slot.Score > bestSlot.Score ||
			(slot.Score == bestSlot.Score && h.Watchdog.CPUPercent < bestHost.Watchdog.CPUPercent) ||
			(slot.Score == bestSlot.Score && h.Watchdog.CPUPercent == bestHost.Watchdog.CPUPercent && h.HostID < bestHost.HostID) {
			bestHost = h
			bestSlot = slot
			found = true
		}
	}
	return bestHost, bestSlot, found
}

func pickBestRemoteIdleGPUTarget(hosts []FleetAlertHost, srcHostID string, now time.Time) (FleetAlertHost, WorkloadSlotOffer, GPUInfo, bool) {
	var bestHost FleetAlertHost
	var bestSlot WorkloadSlotOffer
	var bestGPU GPUInfo
	found := false
	for _, h := range hosts {
		if h.HostID == srcHostID || !canBeOffloadTarget(h, now) {
			continue
		}
		slot, ok := findSlot(h.Watchdog, WorkloadGPUCUDA)
		if !ok || slot.Available <= 0 {
			continue
		}
		gpu, ok := pickBestIdleHealthyGPU(h.Watchdog.GPUs)
		if !ok {
			continue
		}
		if !found ||
			slot.Score > bestSlot.Score ||
			(slot.Score == bestSlot.Score && *gpu.VRAMFreeMB > *bestGPU.VRAMFreeMB) ||
			(slot.Score == bestSlot.Score && *gpu.VRAMFreeMB == *bestGPU.VRAMFreeMB && h.HostID < bestHost.HostID) {
			bestHost = h
			bestSlot = slot
			bestGPU = gpu
			found = true
		}
	}
	return bestHost, bestSlot, bestGPU, found
}

func pickBestStrongerCPUTarget(hosts []FleetAlertHost, src FleetAlertHost, now time.Time) (FleetAlertHost, WorkloadSlotOffer, bool) {
	var bestHost FleetAlertHost
	var bestSlot WorkloadSlotOffer
	found := false
	for _, h := range hosts {
		if h.HostID == src.HostID || !canBeOffloadTarget(h, now) {
			continue
		}
		if h.Hardware == nil || !validCPUScore(h.Hardware.CPUScore) || h.Hardware.CPUScore <= src.Hardware.CPUScore {
			continue
		}
		if !cpuKnown(h.Watchdog) || h.Watchdog.CPUPercent >= 60.0 {
			continue
		}
		slot, ok := findSlot(h.Watchdog, WorkloadCPUHeavy)
		if !ok || slot.Available <= 0 {
			continue
		}
		if !found ||
			h.Hardware.CPUScore > bestHost.Hardware.CPUScore ||
			(h.Hardware.CPUScore == bestHost.Hardware.CPUScore && slot.Score > bestSlot.Score) ||
			(h.Hardware.CPUScore == bestHost.Hardware.CPUScore && slot.Score == bestSlot.Score && h.HostID < bestHost.HostID) {
			bestHost = h
			bestSlot = slot
			found = true
		}
	}
	return bestHost, bestSlot, found
}
