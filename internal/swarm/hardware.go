package swarm

import (
	"maps"
	"math"
	"runtime"
	"slices"
	"sync"
	"time"

	"apex/internal/lease"
)

type hardwareCache struct {
	mu       sync.Mutex
	profile  func() HostHardwareProfile
	live     func() ([]GPUInfo, []ProcessTelemetry)
	injected bool
	repoPath string
	expires  time.Time
	p        HostHardwareProfile
	s        HardwareSnapshot
}

// WithHardwareProbes replaces both expensive probes. Use WithProbes for baseline readings.
func WithHardwareProbes(profile func() HostHardwareProfile, live func() ([]GPUInfo, []ProcessTelemetry)) WatchdogOption {
	return func(w *Watchdog) { w.hardware.profile = profile; w.hardware.live = live }
}

// HostTelemetry deliberately serializes refreshes independently of admission and persistence.
func (w *Watchdog) HostTelemetry(repoPath string) (HostHardwareProfile, HardwareSnapshot) {
	h := &w.hardware
	h.mu.Lock()
	defer h.mu.Unlock()
	refresh := !w.now().Before(h.expires)
	if refresh || h.repoPath != repoPath {
		if h.expires.IsZero() {
			if h.profile != nil {
				h.p = h.profile()
			} else if !h.injected {
				h.p = localProfile()
			}
		}
		var leaseErr error
		s := w.snapshot(repoPath, func(root string) (active, waiting int, paused map[string]string) {
			active, waiting, paused, leaseErr = lease.Telemetry(root)
			return
		})
		s.LeasesUnknown = leaseErr != nil
		if refresh {
			if !h.injected {
				updateHostLoad(&s)
			}
			if h.live != nil {
				s.GPUs, s.TopProcesses = h.live()
				s.TopProcesses = topProcesses(slices.Clone(s.TopProcesses))
			} else if !h.injected {
				s.GPUs, s.TopProcesses = liveHardware()
			}

			h.expires = w.now().Add(3 * time.Second)
		} else {
			// A repository switch changes disk and lease data, not the GPU sample.
			s.GPUs, s.TopProcesses = h.s.GPUs, h.s.TopProcesses
			if !h.injected && runtime.GOOS == "windows" {
				s.CPUPercent, s.CPUUnknown = h.s.CPUPercent, h.s.CPUUnknown
			}
		}
		h.repoPath = repoPath
		h.p.CPUCores = s.CPUCount
		h.p.RAMTotalGB = s.RAMTotalGB
		h.p.DiskPath, h.p.DiskFreeGB, h.p.DiskTotalGB = s.DiskPath, s.DiskFreeGB, s.DiskTotalGB
		h.p.GPUs = s.GPUs
		s.Slots = ComputeWorkloadSlots(h.p, s, WorkloadOverrides{PreferLinux: true})
		h.s = s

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
	elapsed := cpuTimer()
	var best float64
	x := uint64(1)
	for trial := 0; trial < 7 && time.Since(start) < 25*time.Millisecond; trial++ {
		t := elapsed()
		for range 1000000 {
			x ^= x >> 17
			x *= 0x9e3779b97f4a7c15
		}
		if d := elapsed() - t; d > 0 {
			best = max(best, float64(time.Millisecond)/float64(d))
		}
	}
	runtime.KeepAlive(x)
	return math.Round(best * 25 * math.Sqrt(float64(cores)))
}
