package swarm

type WorkloadOverrides struct {
	PreferLinux      bool
	Tags             []string
	CPUWeight        float64
	MaxCPUHeavySlots int
	// MaxAgentSlots caps general and linux_dev independently. They share capacity.
	MaxAgentSlots     int
	AutoRouteDisabled bool
}

// ComputeWorkloadSlots advertises alternatives sharing the same resources.
// Positive overrides are ceilings. Tags are descriptive only.
func ComputeWorkloadSlots(p HostHardwareProfile, s HardwareSnapshot, o WorkloadOverrides) []WorkloadSlotOffer {
	cores := max(p.CPUCores, 0)
	idle := 1 - s.CPUPercent/100
	free := s.RAMFreeGB
	policy := DefaultWatchdogPolicy()
	unknown := s.CPUUnknown || cores == 0 || !(s.CPUPercent >= 0 && s.CPUPercent <= 100 &&
		free >= 0 && free <= s.RAMTotalGB && s.RAMTotalGB > 0 && s.DiskFreeGB >= 0 && s.DiskFreeGB <= s.DiskTotalGB && s.DiskTotalGB > 0)
	throttle := s.Throttled || s.DiskFreeGB < policy.MinFreeDiskGB || free < 2 || free/s.RAMTotalGB < 0.1 || s.RAMUsedPercent > policy.MaxRAMPercent
	var offers []WorkloadSlotOffer
	add := func(class WorkloadClass, limit, n int, score float64, hot bool) {
		v := WorkloadSlotOffer{Class: class, Max: max(0, limit)}
		switch {
		case o.AutoRouteDisabled:
			v.Pressure, v.Reason = "unavailable", "disabled by host preference"
		case unknown:
			v.Pressure, v.Reason = "unavailable", "missing host readings"
		case throttle || hot:
			v.Pressure, v.Reason = "throttled", "watchdog or resource limit"
		case limit <= 0:
			v.Pressure, v.Reason = "unavailable", "class requirements unmet"
		case n <= 0 || idle < 0.1:
			v.Pressure, v.Reason = "busy", "insufficient headroom"
		default:
			v.Available = min(n, limit)
			v.Score = round2(max(0, min(100, score)))
			v.Pressure, v.Reason = "available", "capacity available"
			if idle >= 0.8 && v.Available == limit {
				v.Pressure, v.Reason = "idle", "full capacity available"
			}
		}
		offers = append(offers, v)
	}
	capSlots := func(n, cap int) int {
		if cap > 0 {
			return min(n, cap)
		}
		return n
	}
	agents := capSlots(min(cores, int(s.RAMTotalGB/2)), o.MaxAgentSlots)
	spare := int(float64(cores) * idle)
	available := min(spare, int(free/2))
	linux := p.OS == "linux" && (p.Shell == "bash" || p.Shell == "sh" || p.Shell == "pwsh")
	bonus := 0.
	if linux && o.PreferLinux {
		bonus = 10
	}
	balanced := 50*idle + 25*min(1, free/32) + 15*min(1, float64(spare)/16) + bonus
	dev := 0
	if linux {
		dev = agents
	}
	add(WorkloadLinuxDev, dev, available, balanced, false)
	weight := o.CPUWeight
	if !(weight > 0) {
		weight = 1
	}
	heavy := 0
	if p.CPUScore > 0 {
		heavy = capSlots(min(max(1, cores/4), max(1, int(p.CPUScore/25)), int(s.RAMTotalGB/4)), o.MaxCPUHeavySlots)
	}
	add(WorkloadCPUHeavy, heavy, min(spare/2, int(free/4)), (65*p.CPUScore/(p.CPUScore+60)+25*idle+10*min(1, free/16))*weight, false)
	add(WorkloadRAMHeavy, int(s.RAMTotalGB/16), min(spare, int(free/16)), 60*free/(free+32)+30*s.RAMTotalGB/(s.RAMTotalGB+32)+10*idle, false)
	// The live GPU list comes exclusively from NVIDIA's CUDA driver tool.
	count, ready, best, hot := 0, 0, 0., false
	for _, g := range s.GPUs {
		if g.VRAMTotalMB < 2048 || g.TempC == nil || g.VRAMFreeMB == nil || g.UtilPct == nil {
			continue
		}
		temp, mb, util := *g.TempC, *g.VRAMFreeMB, *g.UtilPct
		if !(temp > 0 && temp <= 150 && util >= 0 && util <= 100 && mb >= 0 && mb <= g.VRAMTotalMB) {
			continue
		}
		count++
		if temp >= 85 {
			hot = true
			continue
		}
		if mb < 2048 || util >= 95 {
			continue
		}
		ready++
		best = max(best, 60*float64(mb)/(float64(mb)+4096)+0.25*(100-util)+15*(85-temp)/85)
	}
	add(WorkloadGPUCUDA, count, ready, best, hot && ready == 0)
	add(WorkloadGeneral, agents, available, balanced, false)
	return offers
}
