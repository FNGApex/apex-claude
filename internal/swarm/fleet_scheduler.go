package swarm

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
)

// WorkloadLinuxOnly uses linux_dev capacity but never falls back to Windows.
const WorkloadLinuxOnly WorkloadClass = "linux_only"

// ValidWorkloadClass reports whether c is one of the supported fleet placement workload classes.
func ValidWorkloadClass(c WorkloadClass) bool {
	switch c {
	case WorkloadLinuxDev,
		WorkloadLinuxOnly,
		WorkloadCPUHeavy,
		WorkloadRAMHeavy,
		WorkloadGPUCUDA,
		WorkloadGeneral,
		WorkloadWindowsOnly:
		return true
	default:
		return false
	}
}

// PlacementRequest specifies workload requirements and constraints for SelectFleetHost.
type PlacementRequest struct {
	WorkloadClass      WorkloadClass `json:"workloadClass,omitempty"`
	RequiredHarness    string        `json:"requiredHarness,omitempty"`
	MinRAMFreeGB       float64       `json:"minRamFreeGb,omitempty"`
	MinVRAMFreeMB      int           `json:"minVramFreeMb,omitempty"`
	RequiredTags       []string      `json:"requiredTags,omitempty"`
	PreferredTags      []string      `json:"preferredTags,omitempty"`
	ExcludeHostIDs     []string      `json:"excludeHostIds,omitempty"`
	AllowLocalFallback *bool         `json:"allowLocalFallback,omitempty"`
}

// PlacementCandidate summarizes a single host's eligibility and ranking for a placement request.
type PlacementCandidate struct {
	HostID         string  `json:"hostId"`
	Name           string  `json:"name"`
	Eligible       bool    `json:"eligible"`
	Score          float64 `json:"score"`
	AvailableSlots int     `json:"availableSlots"`
	RejectReason   string  `json:"rejectReason,omitempty"`
}

// PlacementDecision is the deterministic outcome of SelectFleetHost.
type PlacementDecision struct {
	SelectedHostID   string               `json:"selectedHostId"`
	SelectedHostName string               `json:"selectedHostName"`
	WorkloadClass    WorkloadClass        `json:"workloadClass"`
	Score            float64              `json:"score"`
	Reason           string               `json:"reason"`
	FallbackUsed     bool                 `json:"fallbackUsed"`
	Candidates       []PlacementCandidate `json:"candidates"`
}

// FleetHostCandidate supplies a host's identity, reachability, and telemetry to SelectFleetHost.
type FleetHostCandidate struct {
	HostID          string
	Name            string
	IsLocal         bool
	Reachable       bool
	Hardware        *HostHardwareProfile
	Watchdog        *HardwareSnapshot
	PreRejectReason string
}

// FleetHostPreferences holds per-host routing overrides and descriptive tags.
type FleetHostPreferences struct {
	Tags              []string
	CPUWeight         float64
	MaxCPUHeavySlots  int
	MaxAgentSlots     int
	AutoRouteDisabled bool
}

// FleetSchedulerPreferences holds fleet-wide scheduling preferences.
type FleetSchedulerPreferences struct {
	PreferLinux bool
	Hosts       map[string]FleetHostPreferences
}

const (
	// linuxPreferenceBonus guarantees that when PreferLinux is enabled for general/unspecified
	// workloads, any eligible Linux host with open slots outranks non-Linux hosts (max non-Linux
	// base + tag score is 100), while preserving relative ordering among Linux hosts.
	linuxPreferenceBonus = 100.0

	// preferredTagStep and preferredTagCap give a modest deterministic tie-breaking bonus
	// for matched preferred tags without overriding major hardware differences.
	preferredTagStep = 5.0
	preferredTagCap  = 10.0

	minCUDAVRAMMB = 2048
	maxHealthyGPU = 85.0 // °C
	maxGPUUtilPct = 95.0 // %
)

type evaluatedCandidate struct {
	raw        FleetHostCandidate
	pref       FleetHostPreferences
	cand       PlacementCandidate
	cpuKnown   bool
	cpuPercent float64
	isLinux    bool
	slotClass  WorkloadClass
}

// SelectFleetHost deterministically chooses the best host for req from candidates using prefs.
// It performs no I/O, reads no clock, uses no randomness, and produces identical results
// regardless of input slice order.
//
// WorkloadWindowsOnly has no dedicated WorkloadSlotOffer class of its own; it requires
// Hardware.OS == "windows" and evaluates capacity using the host's general slot offer.
func SelectFleetHost(candidates []FleetHostCandidate, prefs FleetSchedulerPreferences, req PlacementRequest) PlacementDecision {
	if req.WorkloadClass != "" && !ValidWorkloadClass(req.WorkloadClass) {
		out := make([]PlacementCandidate, 0, len(candidates))
		for _, c := range candidates {
			out = append(out, PlacementCandidate{
				HostID:       c.HostID,
				Name:         c.Name,
				Eligible:     false,
				RejectReason: "unsupported workload class",
			})
		}
		slices.SortFunc(out, func(a, b PlacementCandidate) int {
			return cmp.Or(cmp.Compare(a.HostID, b.HostID), cmp.Compare(a.Name, b.Name))
		})
		return PlacementDecision{
			WorkloadClass: req.WorkloadClass,
			Reason:        "unsupported workload class",
			Candidates:    out,
		}
	}

	excluded := trimmedStringSet(req.ExcludeHostIDs)
	reqHarness := normalizeToken(req.RequiredHarness)
	reqTags := normalizeSortedUnique(req.RequiredTags)
	prefTags := normalizeSortedUnique(req.PreferredTags)
	allowFallback := req.WorkloadClass != WorkloadLinuxOnly
	if req.AllowLocalFallback != nil {
		allowFallback = *req.AllowLocalFallback
	}

	var eligible []evaluatedCandidate
	var ineligible []evaluatedCandidate

	for _, c := range candidates {
		hostPref := prefs.Hosts[c.HostID]
		ev := evaluateCandidate(c, hostPref, prefs, req, excluded, reqHarness, reqTags, prefTags)
		if ev.cand.Eligible {
			eligible = append(eligible, ev)
		} else {
			ineligible = append(ineligible, ev)
		}
	}

	slices.SortFunc(eligible, compareEligible)
	slices.SortFunc(ineligible, compareIneligible)

	ranked := make([]PlacementCandidate, 0, len(eligible)+len(ineligible))
	for _, ev := range eligible {
		ranked = append(ranked, ev.cand)
	}
	for _, ev := range ineligible {
		ranked = append(ranked, ev.cand)
	}

	if len(eligible) > 0 {
		best := eligible[0]
		resolvedClass := resolveSelectedWorkloadClass(req.WorkloadClass, prefs.PreferLinux, best.isLinux)
		label := candidateLabel(best.cand.HostID, best.cand.Name)
		reason := fmt.Sprintf("selected %s for %s (score %.2f, %d slots available)", label, resolvedClass, best.cand.Score, best.cand.AvailableSlots)
		if req.WorkloadClass == "" && prefs.PreferLinux && !best.isLinux {
			reason = fmt.Sprintf("selected %s for %s (no eligible linux host; score %.2f, %d slots available)", label, resolvedClass, best.cand.Score, best.cand.AvailableSlots)
		}
		return PlacementDecision{
			SelectedHostID:   best.cand.HostID,
			SelectedHostName: best.cand.Name,
			WorkloadClass:    resolvedClass,
			Score:            best.cand.Score,
			Reason:           reason,
			FallbackUsed:     false,
			Candidates:       ranked,
		}
	}

	if allowFallback {
		if fb, ok := findLocalFallback(ineligible, excluded, reqHarness, reqTags, req); ok {
			resolvedClass := resolveSelectedWorkloadClass(req.WorkloadClass, prefs.PreferLinux, fb.isLinux)
			reason := "local fallback used (no eligible host with open slots; ignoring local load limits)"
			if req.WorkloadClass == WorkloadLinuxDev && isWindowsHost(fb.raw.Hardware) {
				reason = "no eligible Linux host available; falling back to local Windows"
			} else if !fb.raw.Reachable || fb.raw.Hardware == nil || fb.raw.Watchdog == nil {
				reason = "local fallback used (no eligible host; local telemetry unavailable and no hard requirements unmet)"
			}
			return PlacementDecision{
				SelectedHostID:   fb.cand.HostID,
				SelectedHostName: fb.cand.Name,
				WorkloadClass:    resolvedClass,
				Score:            0,
				Reason:           reason,
				FallbackUsed:     true,
				Candidates:       ranked,
			}
		}
	}

	unresolvedClass := resolveUnselectedWorkloadClass(req.WorkloadClass, prefs.PreferLinux)
	reason := "no eligible host: no candidates provided"
	if len(ranked) > 0 {
		reason = "no eligible host: " + summarizeRejections(ranked)
	}
	return PlacementDecision{
		WorkloadClass: unresolvedClass,
		Reason:        reason,
		FallbackUsed:  false,
		Candidates:    ranked,
	}
}

func evaluateCandidate(
	c FleetHostCandidate,
	hostPref FleetHostPreferences,
	prefs FleetSchedulerPreferences,
	req PlacementRequest,
	excluded map[string]struct{},
	reqHarness string,
	reqTags []string,
	prefTags []string,
) evaluatedCandidate {
	ev := evaluatedCandidate{
		raw:  c,
		pref: hostPref,
		cand: PlacementCandidate{
			HostID: c.HostID,
			Name:   c.Name,
		},
	}
	if c.Hardware != nil {
		ev.isLinux = isLinuxHost(c.Hardware)
	}
	if c.Watchdog != nil {
		ev.cpuKnown, ev.cpuPercent = validCPUPercent(c.Watchdog)
	}

	reject := func(reason string) evaluatedCandidate {
		ev.cand.Eligible = false
		ev.cand.Score = 0
		ev.cand.AvailableSlots = 0
		ev.cand.RejectReason = reason
		return ev
	}

	if pre := strings.TrimSpace(c.PreRejectReason); pre != "" {
		return reject(pre)
	}
	if _, isExcluded := excluded[strings.TrimSpace(c.HostID)]; isExcluded {
		return reject("excluded by request")
	}
	if !c.Reachable {
		return reject("host unreachable")
	}
	if hostPref.AutoRouteDisabled {
		return reject("auto-routing disabled by host preference")
	}
	if c.Hardware == nil {
		return reject("missing host hardware telemetry")
	}
	if c.Watchdog == nil {
		return reject("missing host watchdog telemetry")
	}

	// Hard OS requirements for explicitly requested OS-pinned classes.
	if (req.WorkloadClass == WorkloadLinuxDev || req.WorkloadClass == WorkloadLinuxOnly) && !ev.isLinux {
		return reject("requires linux host")
	}
	if req.WorkloadClass == WorkloadWindowsOnly && !isWindowsHost(c.Hardware) {
		return reject("requires windows host")
	}

	// Required harness check (case-insensitive).
	if reqHarness != "" && !hasHarness(c.Hardware.ReadyHarnesses, reqHarness) {
		return reject(fmt.Sprintf("missing required harness: %s", strings.TrimSpace(req.RequiredHarness)))
	}

	// Required tags check (case-insensitive union of Hardware.Tags and hostPref.Tags).
	hostTags := candidateTagSet(c.Hardware, hostPref)
	if missing := missingTags(reqTags, hostTags); len(missing) > 0 {
		if len(missing) == 1 {
			return reject(fmt.Sprintf("missing required tag: %s", missing[0]))
		}
		return reject(fmt.Sprintf("missing required tags: %s", strings.Join(missing, ", ")))
	}

	// RAM checks (unknown RAM is never treated as 0).
	ramKnown, freeRAM, totalRAM := validRAM(c.Watchdog)
	if math.IsNaN(req.MinRAMFreeGB) || math.IsInf(req.MinRAMFreeGB, 1) {
		return reject("insufficient free RAM")
	}
	if req.MinRAMFreeGB > 0 {
		if !ramKnown {
			return reject("free RAM unknown")
		}
		if freeRAM < req.MinRAMFreeGB {
			return reject("insufficient free RAM")
		}
	}
	if req.WorkloadClass == WorkloadRAMHeavy && !ramKnown {
		return reject("free RAM unknown")
	}

	// GPU / VRAM checks (nil VRAMFreeMB is unknown, never 0).
	var bestGPUScore float64
	if req.WorkloadClass == WorkloadGPUCUDA {
		minVRAM := max(minCUDAVRAMMB, req.MinVRAMFreeMB)
		score, ok, gpuReason := bestCUDAGPUScore(c.Watchdog.GPUs, minVRAM)
		if !ok {
			return reject(gpuReason)
		}
		bestGPUScore = score
	} else if req.MinVRAMFreeMB > 0 {
		if ok, vramReason := hasQualifyingVRAMGPU(c.Watchdog.GPUs, req.MinVRAMFreeMB); !ok {
			return reject(vramReason)
		}
	}

	// Determine matching WorkloadSlotOffer class.
	slotClass := resolveSlotClass(req.WorkloadClass, prefs.PreferLinux, ev.isLinux)
	ev.slotClass = slotClass

	slots := c.Watchdog.Slots
	if len(slots) == 0 {
		slots = ComputeWorkloadSlots(*c.Hardware, *c.Watchdog, WorkloadOverrides{
			PreferLinux:       prefs.PreferLinux,
			Tags:              hostPref.Tags,
			CPUWeight:         hostPref.CPUWeight,
			MaxCPUHeavySlots:  hostPref.MaxCPUHeavySlots,
			MaxAgentSlots:     hostPref.MaxAgentSlots,
			AutoRouteDisabled: hostPref.AutoRouteDisabled,
		})
	}

	offer, found := findSlotOffer(slots, slotClass)
	if !found {
		return reject(fmt.Sprintf("no %s slot offer", slotClass))
	}
	pressure := strings.ToLower(strings.TrimSpace(offer.Pressure))
	switch pressure {
	case "throttled":
		return reject(slotRejectReason("workload slot throttled", offer.Reason))
	case "unavailable":
		return reject(slotRejectReason("workload slot unavailable", offer.Reason))
	case "busy":
		return reject(slotRejectReason("workload slot busy", offer.Reason))
	}
	avail := offer.Available
	if (slotClass == WorkloadGeneral || slotClass == WorkloadLinuxDev) && hostPref.MaxAgentSlots > 0 {
		avail = min(avail, hostPref.MaxAgentSlots)
	}
	if slotClass == WorkloadCPUHeavy && hostPref.MaxCPUHeavySlots > 0 {
		avail = min(avail, hostPref.MaxCPUHeavySlots)
	}
	if avail <= 0 {
		return reject(fmt.Sprintf("no available %s slots", slotClass))
	}
	if c.Watchdog.Throttled {
		return reject("host watchdog throttled")
	}

	// Compute deterministic placement score.
	idle := 0.0
	if ev.cpuKnown {
		idle = 1.0 - ev.cpuPercent/100.0
	}
	cores := c.Hardware.CPUCores
	if cores <= 0 && c.Watchdog.CPUCount > 0 {
		cores = c.Watchdog.CPUCount
	}
	spare := float64(max(cores, 0)) * idle
	tagBonus := preferredTagBonus(prefTags, hostTags)

	var score float64
	switch req.WorkloadClass {
	case WorkloadCPUHeavy:
		weight := hostPref.CPUWeight
		if !(weight > 0) || math.IsNaN(weight) || math.IsInf(weight, 0) {
			weight = 1.0
		}
		cpuScore := c.Hardware.CPUScore
		if !(cpuScore > 0) || math.IsNaN(cpuScore) || math.IsInf(cpuScore, 0) {
			cpuScore = 0
		}
		effCPU := cpuScore * weight
		score = 65*effCPU/(effCPU+60) + 20*idle + 15*min(1, freeRAM/32) + tagBonus

	case WorkloadRAMHeavy:
		score = 60*freeRAM/(freeRAM+32) + 30*totalRAM/(totalRAM+32) + 10*idle + tagBonus

	case WorkloadGPUCUDA:
		score = bestGPUScore + tagBonus

	case WorkloadLinuxDev, WorkloadLinuxOnly, WorkloadWindowsOnly:
		score = 50*idle + 25*min(1, freeRAM/32) + 15*min(1, spare/16) + tagBonus

	default:
		// WorkloadGeneral or unspecified ("")
		score = 50*idle + 25*min(1, freeRAM/32) + 15*min(1, spare/16) + tagBonus
		if prefs.PreferLinux && ev.isLinux {
			score += linuxPreferenceBonus
		}
	}

	ev.cand.Eligible = true
	ev.cand.AvailableSlots = avail
	ev.cand.Score = round2(max(0, score))
	return ev
}

func findLocalFallback(
	ineligible []evaluatedCandidate,
	excluded map[string]struct{},
	reqHarness string,
	reqTags []string,
	req PlacementRequest,
) (evaluatedCandidate, bool) {
	// Prefer explicit IsLocal == true, then HostID == "local".
	// ineligible is already sorted by HostID, so lookup is deterministic.
	idx := -1
	for i, ev := range ineligible {
		if ev.raw.IsLocal {
			idx = i
			break
		}
	}
	if idx < 0 {
		for i, ev := range ineligible {
			if normalizeToken(ev.raw.HostID) == "local" {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		return evaluatedCandidate{}, false
	}

	ev := ineligible[idx]
	c := ev.raw

	// Relax only the OS preference for cross-platform fallback. Require a
	// reachable local Windows host with open general slots and all constraints.
	if req.WorkloadClass == WorkloadLinuxDev && isWindowsHost(c.Hardware) {
		req.WorkloadClass = WorkloadWindowsOnly
		win := evaluateCandidate(c, ev.pref, FleetSchedulerPreferences{}, req, excluded, reqHarness, reqTags, nil)
		return win, win.cand.Eligible
	}

	// Never bypass explicit pre-rejection, exclusion, or auto-route disable.
	if strings.TrimSpace(c.PreRejectReason) != "" {
		return evaluatedCandidate{}, false
	}
	if _, isExcluded := excluded[strings.TrimSpace(c.HostID)]; isExcluded {
		return evaluatedCandidate{}, false
	}
	if ev.pref.AutoRouteDisabled {
		return evaluatedCandidate{}, false
	}

	// Never bypass hard OS requirements.
	if req.WorkloadClass == WorkloadWindowsOnly {
		if c.Hardware == nil || !isWindowsHost(c.Hardware) {
			return evaluatedCandidate{}, false
		}
	}
	if req.WorkloadClass == WorkloadLinuxDev || req.WorkloadClass == WorkloadLinuxOnly {
		if c.Hardware == nil || !isLinuxHost(c.Hardware) {
			return evaluatedCandidate{}, false
		}
	}

	// Never bypass CUDA GPU hard requirement.
	if req.WorkloadClass == WorkloadGPUCUDA {
		if c.Hardware == nil || c.Watchdog == nil {
			return evaluatedCandidate{}, false
		}
		minVRAM := max(minCUDAVRAMMB, req.MinVRAMFreeMB)
		if _, ok, _ := bestCUDAGPUScore(c.Watchdog.GPUs, minVRAM); !ok {
			return evaluatedCandidate{}, false
		}
	}

	// Never bypass required harness.
	if reqHarness != "" {
		if c.Hardware == nil || !hasHarness(c.Hardware.ReadyHarnesses, reqHarness) {
			return evaluatedCandidate{}, false
		}
	}

	// Never bypass required tags.
	if len(reqTags) > 0 {
		hostTags := candidateTagSet(c.Hardware, ev.pref)
		if len(missingTags(reqTags, hostTags)) > 0 {
			return evaluatedCandidate{}, false
		}
	}

	// Never bypass minimum free RAM requirement.
	if math.IsNaN(req.MinRAMFreeGB) || math.IsInf(req.MinRAMFreeGB, 1) {
		return evaluatedCandidate{}, false
	}
	if req.MinRAMFreeGB > 0 {
		if c.Watchdog == nil {
			return evaluatedCandidate{}, false
		}
		ramKnown, freeRAM, _ := validRAM(c.Watchdog)
		if !ramKnown || freeRAM < req.MinRAMFreeGB {
			return evaluatedCandidate{}, false
		}
	}

	// Never bypass minimum free VRAM requirement.
	if req.MinVRAMFreeMB > 0 && req.WorkloadClass != WorkloadGPUCUDA {
		if c.Watchdog == nil {
			return evaluatedCandidate{}, false
		}
		if ok, _ := hasQualifyingVRAMGPU(c.Watchdog.GPUs, req.MinVRAMFreeMB); !ok {
			return evaluatedCandidate{}, false
		}
	}

	return ev, true
}

func resolveSlotClass(reqClass WorkloadClass, preferLinux bool, isLinux bool) WorkloadClass {
	switch reqClass {
	case WorkloadLinuxOnly:
		return WorkloadLinuxDev
	case "":
		if preferLinux && isLinux {
			return WorkloadLinuxDev
		}
		return WorkloadGeneral
	case WorkloadWindowsOnly:
		// windows_only has no slot offer of its own; evaluate using general slots.
		return WorkloadGeneral
	default:
		return reqClass
	}
}

func resolveSelectedWorkloadClass(reqClass WorkloadClass, preferLinux bool, selectedIsLinux bool) WorkloadClass {
	if reqClass != "" {
		return reqClass
	}
	if preferLinux {
		if selectedIsLinux {
			return WorkloadLinuxDev
		}
		return WorkloadGeneral
	}
	return WorkloadGeneral
}

func resolveUnselectedWorkloadClass(reqClass WorkloadClass, preferLinux bool) WorkloadClass {
	if reqClass != "" {
		return reqClass
	}
	if preferLinux {
		return WorkloadLinuxDev
	}
	return WorkloadGeneral
}

func compareEligible(a, b evaluatedCandidate) int {
	return cmp.Or(
		cmp.Compare(b.cand.Score, a.cand.Score),
		cmp.Compare(b.cand.AvailableSlots, a.cand.AvailableSlots),
		compareCPU(a, b),
		cmp.Compare(a.cand.HostID, b.cand.HostID),
		cmp.Compare(a.cand.Name, b.cand.Name),
	)
}

func compareIneligible(a, b evaluatedCandidate) int {
	return cmp.Or(
		cmp.Compare(a.cand.HostID, b.cand.HostID),
		cmp.Compare(a.cand.Name, b.cand.Name),
	)
}

func compareCPU(a, b evaluatedCandidate) int {
	if a.cpuKnown != b.cpuKnown {
		if a.cpuKnown {
			return -1
		}
		return 1
	}
	if !a.cpuKnown {
		return 0
	}
	return cmp.Compare(a.cpuPercent, b.cpuPercent)
}

func validCPUPercent(s *HardwareSnapshot) (bool, float64) {
	if s == nil || s.CPUUnknown {
		return false, 0
	}
	if math.IsNaN(s.CPUPercent) || math.IsInf(s.CPUPercent, 0) || s.CPUPercent < 0 || s.CPUPercent > 100 {
		return false, 0
	}
	return true, s.CPUPercent
}

func validRAM(s *HardwareSnapshot) (known bool, freeGB, totalGB float64) {
	if s == nil {
		return false, 0, 0
	}
	if math.IsNaN(s.RAMTotalGB) || math.IsInf(s.RAMTotalGB, 0) || s.RAMTotalGB <= 0 {
		return false, 0, 0
	}
	if math.IsNaN(s.RAMFreeGB) || math.IsInf(s.RAMFreeGB, 0) || s.RAMFreeGB < 0 || s.RAMFreeGB > s.RAMTotalGB {
		return false, 0, 0
	}
	return true, s.RAMFreeGB, s.RAMTotalGB
}

func bestCUDAGPUScore(gpus []GPUInfo, minVRAMMB int) (float64, bool, string) {
	if len(gpus) == 0 {
		return 0, false, "no CUDA GPU available"
	}
	best := -1.0
	hasKnown := false
	hasHot := false
	hasBusy := false
	hasLowVRAM := false

	for _, g := range gpus {
		if g.VRAMTotalMB < minCUDAVRAMMB {
			hasLowVRAM = true
			continue
		}
		if g.VRAMFreeMB == nil || g.UtilPct == nil || g.TempC == nil {
			continue
		}
		mb, util, temp := *g.VRAMFreeMB, *g.UtilPct, *g.TempC
		if math.IsNaN(util) || math.IsInf(util, 0) || math.IsNaN(temp) || math.IsInf(temp, 0) {
			continue
		}
		if !(temp > 0 && temp <= 150 && util >= 0 && util <= 100 && mb >= 0 && mb <= g.VRAMTotalMB) {
			continue
		}
		hasKnown = true
		if temp >= maxHealthyGPU {
			hasHot = true
			continue
		}
		if util >= maxGPUUtilPct {
			hasBusy = true
			continue
		}
		if mb < minVRAMMB {
			hasLowVRAM = true
			continue
		}
		s := 60*float64(mb)/(float64(mb)+4096) + 25*(100-util)/100 + 15*(maxHealthyGPU-temp)/maxHealthyGPU
		if s > best {
			best = s
		}
	}

	if best >= 0 {
		return best, true, ""
	}
	switch {
	case hasHot:
		return 0, false, "GPU thermally throttled"
	case hasBusy:
		return 0, false, "GPU busy"
	case hasLowVRAM:
		return 0, false, "insufficient free VRAM"
	case !hasKnown:
		return 0, false, "GPU telemetry unknown"
	default:
		return 0, false, "no ready healthy CUDA GPU"
	}
}

func hasQualifyingVRAMGPU(gpus []GPUInfo, minVRAMMB int) (bool, string) {
	if len(gpus) == 0 {
		return false, "no GPU available"
	}
	hasKnownVRAM := false
	hasUnhealthy := false
	for _, g := range gpus {
		if g.VRAMFreeMB == nil {
			continue
		}
		mb := *g.VRAMFreeMB
		if mb < 0 || (g.VRAMTotalMB > 0 && mb > g.VRAMTotalMB) {
			continue
		}
		hasKnownVRAM = true
		if g.TempC != nil {
			temp := *g.TempC
			if math.IsNaN(temp) || math.IsInf(temp, 0) || temp <= 0 || temp >= maxHealthyGPU {
				hasUnhealthy = true
				continue
			}
		}
		if g.UtilPct != nil {
			util := *g.UtilPct
			if math.IsNaN(util) || math.IsInf(util, 0) || util < 0 || util >= maxGPUUtilPct {
				hasUnhealthy = true
				continue
			}
		}
		if mb >= minVRAMMB {
			return true, ""
		}
	}
	if !hasKnownVRAM {
		return false, "free VRAM unknown"
	}
	if hasUnhealthy {
		return false, "no healthy GPU with required free VRAM"
	}
	return false, "insufficient free VRAM"
}

func findSlotOffer(slots []WorkloadSlotOffer, class WorkloadClass) (WorkloadSlotOffer, bool) {
	for _, offer := range slots {
		if offer.Class == class {
			return offer, true
		}
	}
	return WorkloadSlotOffer{}, false
}

func slotRejectReason(prefix, detail string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return prefix
	}
	return prefix + ": " + detail
}

func isLinuxHost(p *HostHardwareProfile) bool {
	return p != nil && strings.EqualFold(strings.TrimSpace(p.OS), "linux")
}

func isWindowsHost(p *HostHardwareProfile) bool {
	return p != nil && strings.EqualFold(strings.TrimSpace(p.OS), "windows")
}

func hasHarness(ready []string, wantNormalized string) bool {
	for _, h := range ready {
		if normalizeToken(h) == wantNormalized {
			return true
		}
	}
	return false
}

func candidateTagSet(p *HostHardwareProfile, pref FleetHostPreferences) map[string]struct{} {
	set := make(map[string]struct{})
	if p != nil {
		for _, t := range p.Tags {
			if norm := normalizeToken(t); norm != "" {
				set[norm] = struct{}{}
			}
		}
	}
	for _, t := range pref.Tags {
		if norm := normalizeToken(t); norm != "" {
			set[norm] = struct{}{}
		}
	}
	return set
}

func missingTags(required []string, present map[string]struct{}) []string {
	var missing []string
	for _, t := range required {
		if _, ok := present[t]; !ok {
			missing = append(missing, t)
		}
	}
	return missing
}

func preferredTagBonus(preferred []string, present map[string]struct{}) float64 {
	if len(preferred) == 0 || len(present) == 0 {
		return 0
	}
	matched := 0
	for _, t := range preferred {
		if _, ok := present[t]; ok {
			matched++
		}
	}
	return min(preferredTagCap, float64(matched)*preferredTagStep)
}

func normalizeToken(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func trimmedStringSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		if s := strings.TrimSpace(item); s != "" {
			set[s] = struct{}{}
		}
	}
	return set
}

func normalizeSortedUnique(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		norm := normalizeToken(item)
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}

func candidateLabel(hostID, name string) string {
	if s := strings.TrimSpace(name); s != "" {
		return s
	}
	return hostID
}

func summarizeRejections(cands []PlacementCandidate) string {
	parts := make([]string, 0, len(cands))
	for _, c := range cands {
		parts = append(parts, fmt.Sprintf("%s (%s)", c.HostID, c.RejectReason))
	}
	return strings.Join(parts, "; ")
}
