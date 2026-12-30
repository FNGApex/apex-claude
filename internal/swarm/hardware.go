package swarm

import (
	"maps"
	"math"
	"runtime"
	"slices"
	"sync"
	"time"
)

type hardwareCache struct {
	mu         sync.Mutex
	profile    func() HostHardwareProfile
	live       func() ([]GPUInfo, []ProcessTelemetry)
	customLoad bool
	expires    time.Time
	p          HostHardwareProfile
	s          HardwareSnapshot
}

// WithHardwareProbes replaces both expensive probes. Use WithProbes for baseline readings.
func WithHardwareProbes(profile func() HostHardwareProfile, live func() ([]GPUInfo, []ProcessTelemetry)) WatchdogOption {
	return func(w *Watchdog) { w.hardware.profile = profile; w.hardware.live = live }
}

// HostTelemetry deliberately serializes refreshes independently of admission and persistence.
func (w *Watchdog) HostTelemetry() (HostHardwareProfile, HardwareSnapshot) {
	h := &w.hardware
	h.mu.Lock()
	defer h.mu.Unlock()
	if !w.now().Before(h.expires) {
		if h.expires.IsZero() {
			if h.profile != nil {
				h.p = h.profile()
			} else {
				h.p = localProfile()
			}
		}
		s := w.Snapshot("")
		if !h.customLoad {
			updateHostLoad(&s)
		}
		if h.live != nil {
			s.GPUs, s.TopProcesses = h.live()
		} else {
			s.GPUs, s.TopProcesses = liveHardware()
		}
		s.TopProcesses = topProcesses(slices.Clone(s.TopProcesses))
		h.p.CPUCores = s.CPUCount
		h.p.RAMTotalGB = s.RAMTotalGB
		h.p.DiskPath, h.p.DiskFreeGB, h.p.DiskTotalGB = s.DiskPath, s.DiskFreeGB, s.DiskTotalGB
		h.p.GPUs = s.GPUs
		s.Slots = ComputeWorkloadSlots(h.p, s, WorkloadOverrides{PreferLinux: true})
		h.s = s
		h.expires = w.now().Add(3 * time.Second)
	}
	p, s := h.p, h.s
	p.ReadyHarnesses = slices.Clone(p.ReadyHarnesses)
	p.Tags = slices.Clone(p.Tags)
	p.GPUs = copyGPUs(p.GPUs)
	s.GPUs = copyGPUs(s.GPUs)
	s.TopProcesses = slices.Clone(s.TopProcesses)
	for i, v := range s.TopProcesses {
		s.TopProcesses[i].CPUPct = copyReading(v.CPUPct)
	}
	s.Slots = slices.Clone(s.Slots)
	s.PausedPools = maps.Clone(s.PausedPools)
	s.Reasons = slices.Clone(s.Reasons)
	return p, s
}

func copyReading[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
func copyGPUs(in []GPUInfo) []GPUInfo {
	out := slices.Clone(in)
	for i, g := range out {
		out[i].TempC = copyReading(g.TempC)
		out[i].UtilPct = copyReading(g.UtilPct)
		out[i].VRAMFreeMB = copyReading(g.VRAMFreeMB)
	}
	return out
}

var localProfile = sync.OnceValue(func() HostHardwareProfile {
	model, shell := cpuAndShell()
	return HostHardwareProfile{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUModel: model, Shell: shell, CPUScore: measureCPU(runtime.NumCPU())}
})

// Relative throughput of a serial integer dependency chain, scaled by
// sqrt(logical cores) for diminishing returns on parallel work. Best of
// seven reduces scheduling noise. One million steps/ms on 16 CPUs = 100.
func measureCPU(cores int) float64 {
	start := time.Now()
	var best float64
	x := uint64(1)
	for trial := 0; trial < 7 && time.Since(start) < 25*time.Millisecond; trial++ {
		t := time.Now()
		for range 1000000 {
			x ^= x >> 17
			x *= 0x9e3779b97f4a7c15
		}
		if d := time.Since(t); d > 0 {
			best = max(best, float64(time.Millisecond)/float64(d))
		}
	}
	runtime.KeepAlive(x)
	return math.Round(best * 25 * math.Sqrt(float64(cores)))
}
