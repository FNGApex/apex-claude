package swarm

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func f64p(v float64) *float64 { return &v }
func intp(v int) *int         { return &v }

func makeHealthySlots(classes ...WorkloadClass) []WorkloadSlotOffer {
	offers := make([]WorkloadSlotOffer, 0, len(classes))
	for _, c := range classes {
		offers = append(offers, WorkloadSlotOffer{
			Class:     c,
			Available: 2,
			Max:       4,
			Score:     75,
			Pressure:  "available",
			Reason:    "capacity available",
		})
	}
	return offers
}

func makeGPU(index int, vramTotal, vramFree int, util, temp float64) GPUInfo {
	return GPUInfo{
		Index:       index,
		Name:        "Test GPU",
		VRAMTotalMB: vramTotal,
		VRAMFreeMB:  intp(vramFree),
		UtilPct:     f64p(util),
		TempC:       f64p(temp),
	}
}

func findAdvisory(advisories []FleetAdvisory, hostID, condition string) (FleetAdvisory, bool) {
	for _, a := range advisories {
		if a.HostID == hostID && a.Condition == condition {
			return a, true
		}
	}
	return FleetAdvisory{}, false
}

func TestAnalyzeFleetAdvisoriesWindowsBusyLinuxIdleBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freshTS := now.Add(-1 * time.Minute).Format(time.RFC3339)

	makePair := func(winCPU, linuxCPU float64) []FleetAlertHost {
		return []FleetAlertHost{
			{
				HostID:    "host-win",
				Name:      "Workstation",
				Reachable: true,
				Hardware:  &HostHardwareProfile{OS: "windows", CPUCores: 16, CPUScore: 120},
				Watchdog: &HardwareSnapshot{
					Timestamp:  freshTS,
					CPUPercent: winCPU,
					RAMTotalGB: 32, RAMFreeGB: 16,
					DiskTotalGB: 500, DiskFreeGB: 200,
				},
			},
			{
				HostID:    "host-linux",
				Name:      "Linux Box",
				Reachable: true,
				Hardware:  &HostHardwareProfile{OS: "linux", Shell: "bash", CPUCores: 16, CPUScore: 120},
				Watchdog: &HardwareSnapshot{
					Timestamp:  freshTS,
					CPUPercent: linuxCPU,
					RAMTotalGB: 64, RAMFreeGB: 40,
					DiskTotalGB: 500, DiskFreeGB: 200,
					Slots: makeHealthySlots(WorkloadLinuxDev),
				},
			},
		}
	}

	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makePair(69.9, 10.0), now), "host-win", "windows_busy_linux_idle"); ok {
		t.Fatal("expected no advisory at 69.9% Windows CPU")
	}
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makePair(70.0, 40.0), now), "host-win", "windows_busy_linux_idle"); ok {
		t.Fatal("expected no advisory when Linux CPU is exactly 40.0%")
	}
	adv, ok := findAdvisory(AnalyzeFleetAdvisories(makePair(70.0, 39.9), now), "host-win", "windows_busy_linux_idle")
	if !ok {
		t.Fatal("expected windows_busy_linux_idle at 70.0% / 39.9%")
	}
	if adv.Severity != "warn" || adv.Key != "host-win:windows_busy_linux_idle" || adv.TargetHostID != "host-linux" {
		t.Fatalf("unexpected advisory: %+v", adv)
	}

	// Target tie-breaking: highest linux_dev score, then lowest CPU, then HostID.
	hosts := []FleetAlertHost{
		{
			HostID: "host-win", Name: "Win", Reachable: true,
			Hardware: &HostHardwareProfile{OS: "windows"},
			Watchdog: &HardwareSnapshot{Timestamp: freshTS, CPUPercent: 80, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100},
		},
		{
			HostID: "host-linux-b", Name: "Linux B", Reachable: true,
			Hardware: &HostHardwareProfile{OS: "linux"},
			Watchdog: &HardwareSnapshot{Timestamp: freshTS, CPUPercent: 20, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100,
				Slots: []WorkloadSlotOffer{{Class: WorkloadLinuxDev, Available: 2, Max: 4, Score: 80}}},
		},
		{
			HostID: "host-linux-a", Name: "Linux A", Reachable: true,
			Hardware: &HostHardwareProfile{OS: "linux"},
			Watchdog: &HardwareSnapshot{Timestamp: freshTS, CPUPercent: 20, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100,
				Slots: []WorkloadSlotOffer{{Class: WorkloadLinuxDev, Available: 2, Max: 4, Score: 80}}},
		},
		{
			HostID: "host-linux-c", Name: "Linux C", Reachable: true,
			Hardware: &HostHardwareProfile{OS: "linux"},
			Watchdog: &HardwareSnapshot{Timestamp: freshTS, CPUPercent: 15, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100,
				Slots: []WorkloadSlotOffer{{Class: WorkloadLinuxDev, Available: 2, Max: 4, Score: 85}}},
		},
	}
	adv, ok = findAdvisory(AnalyzeFleetAdvisories(hosts, now), "host-win", "windows_busy_linux_idle")
	if !ok || adv.TargetHostID != "host-linux-c" {
		t.Fatalf("expected highest score target host-linux-c, got %+v", adv)
	}
	// Tie on score: lowest CPU wins; tie on CPU: lowest HostID wins.
	hosts[3].Watchdog.Slots[0].Score = 80
	hosts[3].Watchdog.CPUPercent = 20
	adv, ok = findAdvisory(AnalyzeFleetAdvisories(hosts, now), "host-win", "windows_busy_linux_idle")
	if !ok || adv.TargetHostID != "host-linux-a" {
		t.Fatalf("expected tie-break target host-linux-a, got %+v", adv)
	}
}

func TestAnalyzeFleetAdvisoriesGPUWorkOnCPU(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freshTS := now.Add(-30 * time.Second).Format(time.RFC3339)

	baseHost := func(procs []ProcessTelemetry, gpus []GPUInfo) FleetAlertHost {
		return FleetAlertHost{
			HostID:    "host-work",
			Name:      "Work Host",
			Reachable: true,
			Hardware:  &HostHardwareProfile{OS: "windows"},
			Watchdog: &HardwareSnapshot{
				Timestamp:    freshTS,
				CPUPercent:   50,
				RAMTotalGB:   32,
				RAMFreeGB:    16,
				DiskTotalGB:  500,
				DiskFreeGB:   200,
				TopProcesses: procs,
				GPUs:         gpus,
			},
		}
	}

	// Below threshold (79.9%) -> no advisory.
	h := baseHost([]ProcessTelemetry{{PID: 10, Name: "blender.exe", CPUPct: f64p(79.9), GPUMemMB: 0}}, []GPUInfo{makeGPU(0, 8192, 7000, 5, 50)})
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{h}, now), "host-work", "gpu_work_on_cpu"); ok {
		t.Fatal("expected no gpu_work_on_cpu at 79.9%")
	}

	// NaN or Inf process CPUPct must never bypass < 80.0 guard.
	h = baseHost([]ProcessTelemetry{
		{PID: 10, Name: "blender.exe", CPUPct: f64p(math.NaN()), GPUMemMB: 0},
		{PID: 11, Name: "ffmpeg.exe", CPUPct: f64p(math.Inf(1)), GPUMemMB: 0},
		{PID: 12, Name: "python3", CPUPct: f64p(math.Inf(-1)), GPUMemMB: 0},
	}, []GPUInfo{makeGPU(0, 8192, 7000, 5, 50)})
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{h}, now), "host-work", "gpu_work_on_cpu"); ok {
		t.Fatal("expected no gpu_work_on_cpu for NaN or Inf CPUPct")
	}

	// Already using GPU memory -> no advisory.
	h = baseHost([]ProcessTelemetry{{PID: 10, Name: "blender.exe", CPUPct: f64p(120.0), GPUMemMB: 256}}, []GPUInfo{makeGPU(0, 8192, 7000, 5, 50)})
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{h}, now), "host-work", "gpu_work_on_cpu"); ok {
		t.Fatal("expected no gpu_work_on_cpu when GPUMemMB > 0")
	}

	// Non-candidate process -> no advisory.
	h = baseHost([]ProcessTelemetry{{PID: 10, Name: "rustc.exe", CPUPct: f64p(200.0), GPUMemMB: 0}}, []GPUInfo{makeGPU(0, 8192, 7000, 5, 50)})
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{h}, now), "host-work", "gpu_work_on_cpu"); ok {
		t.Fatal("expected no gpu_work_on_cpu for non-candidate process")
	}

	// GPU not idle at exactly 15.0% util -> no advisory.
	h = baseHost([]ProcessTelemetry{{PID: 10, Name: "python3", CPUPct: f64p(80.0), GPUMemMB: 0}}, []GPUInfo{makeGPU(0, 8192, 7000, 15.0, 50)})
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{h}, now), "host-work", "gpu_work_on_cpu"); ok {
		t.Fatal("expected no gpu_work_on_cpu when GPU util is 15.0%")
	}

	// GPU temp at 80.0C -> not healthy idle target.
	h = baseHost([]ProcessTelemetry{{PID: 10, Name: "python3", CPUPct: f64p(80.0), GPUMemMB: 0}}, []GPUInfo{makeGPU(0, 8192, 7000, 14.9, 80.0)})
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{h}, now), "host-work", "gpu_work_on_cpu"); ok {
		t.Fatal("expected no gpu_work_on_cpu when GPU temp is 80.0C")
	}

	// GPU VRAM free 2047 MB -> not enough VRAM.
	h = baseHost([]ProcessTelemetry{{PID: 10, Name: "python3", CPUPct: f64p(80.0), GPUMemMB: 0}}, []GPUInfo{makeGPU(0, 8192, 2047, 14.9, 79.9)})
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{h}, now), "host-work", "gpu_work_on_cpu"); ok {
		t.Fatal("expected no gpu_work_on_cpu when GPU free VRAM is 2047 MB")
	}

	// Exact boundary: 80.0% per-core CPU, 14.9% GPU util, 2048 MB free, 79.9C, same-host preferred over remote.
	localHost := baseHost([]ProcessTelemetry{
		{PID: 11, Name: "C:\\Tools\\FFMPEG.EXE", CPUPct: f64p(80.0), GPUMemMB: 0},
		{PID: 12, Name: "whisper-cli", CPUPct: f64p(240.0), GPUMemMB: 0},
	}, []GPUInfo{makeGPU(0, 8192, 2048, 14.9, 79.9)})
	remoteHost := FleetAlertHost{
		HostID: "host-gpu-b", Name: "Remote GPU", Reachable: true,
		Hardware: &HostHardwareProfile{OS: "linux"},
		Watchdog: &HardwareSnapshot{
			Timestamp: freshTS, CPUPercent: 5, RAMTotalGB: 64, RAMFreeGB: 48, DiskTotalGB: 500, DiskFreeGB: 300,
			GPUs:  []GPUInfo{makeGPU(0, 24576, 22000, 1.0, 40.0)},
			Slots: makeHealthySlots(WorkloadGPUCUDA),
		},
	}
	advs := AnalyzeFleetAdvisories([]FleetAlertHost{localHost, remoteHost}, now)
	count := 0
	for _, a := range advs {
		if a.Condition == "gpu_work_on_cpu" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected at most one gpu_work_on_cpu per source host, got %d (%+v)", count, advs)
	}
	adv, ok := findAdvisory(advs, "host-work", "gpu_work_on_cpu")
	if !ok || adv.TargetHostID != "host-work" {
		t.Fatalf("expected same-host preference, got %+v", adv)
	}
	if !strings.Contains(adv.Recommendation, "may be CPU-bound work suited for a GPU; verify command before migrating because process command lines are not exposed") {
		t.Fatalf("missing required hint wording: %q", adv.Recommendation)
	}

	// Remote fallback when local host has no idle GPU.
	localHost.Watchdog.GPUs = nil
	adv, ok = findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{localHost, remoteHost}, now), "host-work", "gpu_work_on_cpu")
	if !ok || adv.TargetHostID != "host-gpu-b" {
		t.Fatalf("expected remote GPU fallback host-gpu-b, got %+v", adv)
	}

	// Same-host with AutoRouteDisabled must never populate TargetHostID.
	localHost.Watchdog.GPUs = []GPUInfo{makeGPU(0, 8192, 6000, 5.0, 50.0)}
	localHost.AutoRouteDisabled = true
	adv, ok = findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{localHost}, now), "host-work", "gpu_work_on_cpu")
	if !ok || adv.TargetHostID != "" {
		t.Fatalf("disabled host must never appear as TargetHostID, got %+v", adv)
	}
}

func TestAnalyzeFleetAdvisoriesGPUSaturatedSecondaryIdle(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freshTS := now.Add(-30 * time.Second).Format(time.RFC3339)

	makeHosts := func(srcGPU, dstGPU GPUInfo) []FleetAlertHost {
		return []FleetAlertHost{
			{
				HostID: "host-gpu-a", Name: "Primary GPU", Reachable: true,
				Hardware: &HostHardwareProfile{OS: "linux"},
				Watchdog: &HardwareSnapshot{
					Timestamp: freshTS, CPUPercent: 20, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100,
					GPUs: []GPUInfo{srcGPU},
				},
			},
			{
				HostID: "host-gpu-b", Name: "Secondary GPU", Reachable: true,
				Hardware: &HostHardwareProfile{OS: "linux"},
				Watchdog: &HardwareSnapshot{
					Timestamp: freshTS, CPUPercent: 10, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100,
					GPUs:  []GPUInfo{dstGPU},
					Slots: makeHealthySlots(WorkloadGPUCUDA),
				},
			},
		}
	}

	idleDst := makeGPU(0, 16384, 15000, 10.0, 45.0)
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 8192, 4096, 84.9, 70.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); ok {
		t.Fatal("expected no gpu_saturated_secondary_idle at 84.9% util")
	}
	if adv, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 8192, 4096, 85.0, 70.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); !ok || adv.TargetHostID != "host-gpu-b" {
		t.Fatalf("expected gpu_saturated_secondary_idle at 85.0%% util, got %+v", adv)
	} else if strings.Contains(adv.Recommendation, "queued") {
		t.Fatalf("recommendation must not mention queued workloads: %q", adv.Recommendation)
	}
	// Sub-1 GB GPU with 100% free VRAM must not trigger the <1024 MB saturation threshold.
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 512, 512, 10.0, 50.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); ok {
		t.Fatal("expected no saturation for sub-2048 MB GPU with 100% free VRAM")
	}
	// Sub-1 GB GPU below 10% free VRAM still triggers saturation.
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 512, 50, 10.0, 50.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); !ok {
		t.Fatal("expected saturation for sub-2048 MB GPU below 10% free VRAM")
	}
	// Low VRAM by absolute threshold (< 1024 MB): 1024 no, 1023 yes (on 8192 MB GPU where 1024/8192 = 12.5%).
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 8192, 1024, 50.0, 60.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); ok {
		t.Fatal("expected no saturation at 1024/8192 MB free")
	}
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 8192, 1023, 50.0, 60.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); !ok {
		t.Fatal("expected saturation at 1023/8192 MB free")
	}
	// Low VRAM by percentage (< 10%): 2458/24576 >= 10% no, 2457/24576 < 10% yes.
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 24576, 2458, 50.0, 60.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); ok {
		t.Fatal("expected no saturation at 2458/24576 MB free")
	}
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makeHosts(makeGPU(0, 24576, 2457, 50.0, 60.0), idleDst), now), "host-gpu-a", "gpu_saturated_secondary_idle"); !ok {
		t.Fatal("expected saturation at 2457/24576 MB free")
	}
}

func TestAnalyzeFleetAdvisoriesWeakCPUOverloaded(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freshTS := now.Add(-10 * time.Second).Format(time.RFC3339)

	makePair := func(srcCPU, dstCPU, srcScore, dstScore float64) []FleetAlertHost {
		return []FleetAlertHost{
			{
				HostID: "host-slow", Name: "Slow Host", Reachable: true,
				Hardware: &HostHardwareProfile{OS: "linux", CPUScore: srcScore},
				Watchdog: &HardwareSnapshot{Timestamp: freshTS, CPUPercent: srcCPU, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100},
			},
			{
				HostID: "host-fast", Name: "Fast Host", Reachable: true,
				Hardware: &HostHardwareProfile{OS: "linux", CPUScore: dstScore},
				Watchdog: &HardwareSnapshot{
					Timestamp: freshTS, CPUPercent: dstCPU, RAMTotalGB: 64, RAMFreeGB: 40, DiskTotalGB: 200, DiskFreeGB: 100,
					Slots: makeHealthySlots(WorkloadCPUHeavy),
				},
			},
		}
	}

	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makePair(84.9, 20, 60, 120), now), "host-slow", "weak_cpu_overloaded"); ok {
		t.Fatal("expected no weak_cpu_overloaded at 84.9%")
	}
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makePair(85.0, 60.0, 60, 120), now), "host-slow", "weak_cpu_overloaded"); ok {
		t.Fatal("expected no weak_cpu_overloaded when target CPU is 60.0%")
	}
	if _, ok := findAdvisory(AnalyzeFleetAdvisories(makePair(85.0, 20.0, 120, 120), now), "host-slow", "weak_cpu_overloaded"); ok {
		t.Fatal("expected no weak_cpu_overloaded when target CPUScore == source CPUScore")
	}
	adv, ok := findAdvisory(AnalyzeFleetAdvisories(makePair(85.0, 59.9, 60, 120), now), "host-slow", "weak_cpu_overloaded")
	if !ok || adv.TargetHostID != "host-fast" || adv.Severity != "warn" {
		t.Fatalf("expected weak_cpu_overloaded targeting host-fast, got %+v", adv)
	}
}

func TestAnalyzeFleetAdvisoriesPressureAndReachabilityBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freshTS := now.Add(-10 * time.Second).Format(time.RFC3339)

	hostWith := func(w HardwareSnapshot) FleetAlertHost {
		w.Timestamp = freshTS
		return FleetAlertHost{HostID: "host-a", Name: "Host A", Reachable: true, Watchdog: &w}
	}

	// RAM boundaries: 6.0 none, 5.99 warn, 3.0 warn, 2.99 critical.
	for _, tc := range []struct {
		free float64
		want string
	}{
		{6.0, ""},
		{5.99, "warn"},
		{3.0, "warn"},
		{2.99, "critical"},
	} {
		adv, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{hostWith(HardwareSnapshot{RAMTotalGB: 32, RAMFreeGB: tc.free, DiskTotalGB: 100, DiskFreeGB: 50})}, now), "host-a", "ram_pressure")
		if (tc.want != "") != ok || (ok && adv.Severity != tc.want) {
			t.Fatalf("ram free=%.2f: got (%v, %q), want %q", tc.free, ok, adv.Severity, tc.want)
		}
	}

	// GPU thermal boundaries: 83.0 none, 83.1 warn, 84.9 warn, 85.0 critical; hottest GPU wins, max 1 per host.
	for _, tc := range []struct {
		temp float64
		want string
	}{
		{83.0, ""},
		{83.1, "warn"},
		{84.9, "warn"},
		{85.0, "critical"},
	} {
		advs := AnalyzeFleetAdvisories([]FleetAlertHost{hostWith(HardwareSnapshot{
			RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 100, DiskFreeGB: 50,
			GPUs: []GPUInfo{
				{Index: 0, TempC: f64p(75.0)},
				{Index: 1, TempC: f64p(tc.temp)},
			},
		})}, now)
		adv, ok := findAdvisory(advs, "host-a", "gpu_thermal")
		if (tc.want != "") != ok || (ok && adv.Severity != tc.want) {
			t.Fatalf("gpu temp=%.1f: got (%v, %q), want %q", tc.temp, ok, adv.Severity, tc.want)
		}
	}
	multiHot := AnalyzeFleetAdvisories([]FleetAlertHost{hostWith(HardwareSnapshot{
		GPUs: []GPUInfo{
			{Index: 0, TempC: f64p(84.0)},
			{Index: 1, TempC: f64p(88.0)},
		},
	})}, now)
	if len(multiHot) != 1 || multiHot[0].Severity != "critical" || !strings.Contains(multiHot[0].Summary, "GPU 1") {
		t.Fatalf("expected single critical gpu_thermal for hottest GPU 1, got %+v", multiHot)
	}

	// Disk boundaries: 25.0 none, 24.99 warn, 10.0 warn, 9.99 critical.
	for _, tc := range []struct {
		free float64
		want string
	}{
		{25.0, ""},
		{24.99, "warn"},
		{10.0, "warn"},
		{9.99, "critical"},
	} {
		adv, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{hostWith(HardwareSnapshot{RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: tc.free})}, now), "host-a", "disk_pressure")
		if (tc.want != "") != ok || (ok && adv.Severity != tc.want) {
			t.Fatalf("disk free=%.2f: got (%v, %q), want %q", tc.free, ok, adv.Severity, tc.want)
		}
	}

	// Throttled host emits host_throttled.
	if adv, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{hostWith(HardwareSnapshot{Throttled: true})}, now), "host-a", "host_throttled"); !ok || adv.Severity != "warn" {
		t.Fatalf("expected host_throttled warn, got %+v", adv)
	}

	// Unreachable: non-local emits info with unknown workload disclaimer; local does not.
	unreach := AnalyzeFleetAdvisories([]FleetAlertHost{
		{HostID: "local", Name: "Local", Reachable: false},
		{HostID: "host-remote", Name: "Remote", Reachable: false, LastSeenAt: freshTS},
	}, now)
	if len(unreach) != 1 || unreach[0].HostID != "host-remote" || unreach[0].Condition != "host_unreachable" || unreach[0].Severity != "info" {
		t.Fatalf("unexpected unreachable advisories: %+v", unreach)
	}
	if !strings.Contains(strings.ToLower(unreach[0].Recommendation), "unknown from telemetry alone") {
		t.Fatalf("missing unknown-workload wording: %q", unreach[0].Recommendation)
	}
}

func TestAnalyzeFleetAdvisoriesUnknownStaleDisabledAndSlotIsolation(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freshTS := now.Add(-1 * time.Minute).Format(time.RFC3339)
	staleTS := now.Add(-5*time.Minute - time.Second).Format(time.RFC3339)
	boundaryFreshTS := now.Add(-5 * time.Minute).Format(time.RFC3339)

	// Unknown / missing readings must never trigger alerts or act as idle targets.
	unknownHosts := []FleetAlertHost{
		{
			HostID: "host-unknown", Name: "Unknown", Reachable: true,
			Hardware: &HostHardwareProfile{OS: "linux", CPUScore: 200},
			Watchdog: &HardwareSnapshot{
				Timestamp:   freshTS,
				CPUUnknown:  true,
				CPUPercent:  0,
				RAMTotalGB:  0,
				RAMFreeGB:   0,
				DiskTotalGB: 0,
				DiskFreeGB:  0,
				GPUs:        []GPUInfo{{Index: 0, VRAMTotalMB: 0, VRAMFreeMB: intp(0), UtilPct: nil, TempC: nil}},
				Slots:       makeHealthySlots(WorkloadLinuxDev, WorkloadCPUHeavy, WorkloadGPUCUDA),
			},
		},
		{
			HostID: "host-nan", Name: "NaN Host", Reachable: true,
			Hardware: &HostHardwareProfile{OS: "windows", CPUScore: math.NaN()},
			Watchdog: &HardwareSnapshot{
				Timestamp:   freshTS,
				CPUPercent:  math.NaN(),
				RAMTotalGB:  32,
				RAMFreeGB:   -1,
				DiskTotalGB: 100,
				DiskFreeGB:  150,
				GPUs:        []GPUInfo{{Index: 0, VRAMTotalMB: 8192, VRAMFreeMB: intp(9000), UtilPct: f64p(101), TempC: f64p(200)}},
			},
		},
	}
	if advs := AnalyzeFleetAdvisories(unknownHosts, now); len(advs) != 0 {
		t.Fatalf("unknown/invalid readings must not emit advisories, got %+v", advs)
	}

	// Stale Watchdog.Timestamp (>5m or unparseable) must not emit live alerts and never be a target.
	busyWin := FleetAlertHost{
		HostID: "host-win", Name: "Win", Reachable: true,
		Hardware: &HostHardwareProfile{OS: "windows", CPUScore: 60},
		Watchdog: &HardwareSnapshot{
			Timestamp: freshTS, CPUPercent: 90, RAMTotalGB: 32, RAMFreeGB: 16, DiskTotalGB: 200, DiskFreeGB: 100,
			GPUs: []GPUInfo{makeGPU(0, 8192, 512, 95, 70)},
		},
	}
	staleTarget := FleetAlertHost{
		HostID: "host-stale", Name: "Stale", Reachable: true,
		Hardware: &HostHardwareProfile{OS: "linux", CPUScore: 150},
		Watchdog: &HardwareSnapshot{
			Timestamp: staleTS, CPUPercent: 5, RAMTotalGB: 32, RAMFreeGB: 1, DiskTotalGB: 200, DiskFreeGB: 5, Throttled: false,
			GPUs:  []GPUInfo{makeGPU(0, 16384, 15000, 1, 90)},
			Slots: makeHealthySlots(WorkloadLinuxDev, WorkloadCPUHeavy, WorkloadGPUCUDA),
		},
	}
	badTSTarget := staleTarget
	badTSTarget.HostID = "host-bad-ts"
	badTSTarget.Watchdog = &HardwareSnapshot{
		Timestamp: "not-a-timestamp", CPUPercent: 5, RAMTotalGB: 32, RAMFreeGB: 1, DiskTotalGB: 200, DiskFreeGB: 5,
		GPUs:  []GPUInfo{makeGPU(0, 16384, 15000, 1, 90)},
		Slots: makeHealthySlots(WorkloadLinuxDev, WorkloadCPUHeavy, WorkloadGPUCUDA),
	}
	staleLastSeenTarget := FleetAlertHost{
		HostID: "host-stale-seen", Name: "Stale Seen", Reachable: true, LastSeenAt: staleTS,
		Hardware: &HostHardwareProfile{OS: "linux", CPUScore: 150},
		Watchdog: &HardwareSnapshot{
			Timestamp: freshTS, CPUPercent: 5, RAMTotalGB: 32, RAMFreeGB: 24, DiskTotalGB: 200, DiskFreeGB: 100,
			GPUs:  []GPUInfo{makeGPU(0, 16384, 15000, 1, 40)},
			Slots: makeHealthySlots(WorkloadLinuxDev, WorkloadCPUHeavy, WorkloadGPUCUDA),
		},
	}
	if advs := AnalyzeFleetAdvisories([]FleetAlertHost{busyWin, staleTarget, badTSTarget, staleLastSeenTarget}, now); len(advs) != 0 {
		t.Fatalf("stale/bad-timestamp/stale-lastSeen hosts must not alert or act as targets, got %+v", advs)
	}

	// Source host with empty Watchdog.Timestamp and stale LastSeenAt must not emit live-metric alerts.
	staleSourceNoWDTS := FleetAlertHost{
		HostID: "host-stale-src", Name: "Stale Source", Reachable: true, LastSeenAt: staleTS,
		Hardware: &HostHardwareProfile{OS: "linux", CPUScore: 60},
		Watchdog: &HardwareSnapshot{
			Timestamp: "", CPUPercent: 95, RAMTotalGB: 32, RAMFreeGB: 1, DiskTotalGB: 200, DiskFreeGB: 5, Throttled: true,
			GPUs: []GPUInfo{makeGPU(0, 8192, 512, 95, 90)},
		},
	}
	if advs := AnalyzeFleetAdvisories([]FleetAlertHost{staleSourceNoWDTS}, now); len(advs) != 0 {
		t.Fatalf("stale LastSeenAt with empty Watchdog.Timestamp must be skipped, got %+v", advs)
	}

	// Non-finite slot Score (NaN / Inf) must never be selected as a placement target.
	nanScoreTarget := FleetAlertHost{
		HostID: "host-nan-score", Name: "NaN Score", Reachable: true,
		Hardware: &HostHardwareProfile{OS: "linux", CPUScore: 150},
		Watchdog: &HardwareSnapshot{
			Timestamp: freshTS, CPUPercent: 5, RAMTotalGB: 64, RAMFreeGB: 48, DiskTotalGB: 500, DiskFreeGB: 300,
			GPUs: []GPUInfo{makeGPU(0, 16384, 15000, 1, 40)},
			Slots: []WorkloadSlotOffer{
				{Class: WorkloadLinuxDev, Available: 2, Max: 4, Score: math.NaN()},
				{Class: WorkloadCPUHeavy, Available: 2, Max: 4, Score: math.Inf(1)},
				{Class: WorkloadGPUCUDA, Available: 2, Max: 4, Score: math.Inf(-1)},
			},
		},
	}
	if advs := AnalyzeFleetAdvisories([]FleetAlertHost{busyWin, nanScoreTarget}, now); len(advs) != 0 {
		t.Fatalf("non-finite slot scores must not produce placement advisories, got %+v", advs)
	}

	// Exactly 5m0s old is still fresh.
	exactFreshTarget := staleLastSeenTarget
	exactFreshTarget.HostID = "host-exact-fresh"
	exactFreshTarget.LastSeenAt = boundaryFreshTS
	exactFreshTarget.Watchdog.Timestamp = boundaryFreshTS
	if _, ok := findAdvisory(AnalyzeFleetAdvisories([]FleetAlertHost{busyWin, exactFreshTarget}, now), "host-win", "windows_busy_linux_idle"); !ok {
		t.Fatal("expected 5m0s timestamp to be treated as fresh")
	}

	// AutoRouteDisabled, Throttled, and Unreachable hosts must NEVER be suggested as TargetHostID.
	disabledTarget := exactFreshTarget
	disabledTarget.HostID = "host-disabled"
	disabledTarget.AutoRouteDisabled = true

	throttledTarget := exactFreshTarget
	throttledTarget.HostID = "host-throttled"
	throttledWD := *exactFreshTarget.Watchdog
	throttledWD.Throttled = true
	throttledTarget.Watchdog = &throttledWD

	unreachableTarget := exactFreshTarget
	unreachableTarget.HostID = "host-down"
	unreachableTarget.Reachable = false

	for _, a := range AnalyzeFleetAdvisories([]FleetAlertHost{busyWin, disabledTarget, throttledTarget, unreachableTarget}, now) {
		if a.TargetHostID != "" {
			t.Fatalf("disabled/throttled/unreachable host suggested as target: %+v", a)
		}
	}

	// Slot class isolation: never sum across classes.
	wrongSlotsTarget := exactFreshTarget
	wrongSlotsTarget.HostID = "host-wrong-slots"
	wrongSlotsWD := *exactFreshTarget.Watchdog
	wrongSlotsWD.Slots = makeHealthySlots(WorkloadGeneral, WorkloadRAMHeavy)
	wrongSlotsTarget.Watchdog = &wrongSlotsWD
	if advs := AnalyzeFleetAdvisories([]FleetAlertHost{busyWin, wrongSlotsTarget}, now); len(advs) != 0 {
		t.Fatalf("expected no placement advisories when required slot classes are unavailable, got %+v", advs)
	}
}

func TestAnalyzeFleetAdvisoriesDeterministicOrder(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freshTS := now.Add(-15 * time.Second).Format(time.RFC3339)

	hosts := []FleetAlertHost{
		{HostID: "host-z", Name: "Z", Reachable: false},
		{HostID: "host-b", Name: "B", Reachable: true, Watchdog: &HardwareSnapshot{Timestamp: freshTS, RAMTotalGB: 32, RAMFreeGB: 5, DiskTotalGB: 100, DiskFreeGB: 5, Throttled: true}},
		{HostID: "host-a", Name: "A", Reachable: true, Watchdog: &HardwareSnapshot{Timestamp: freshTS, RAMTotalGB: 32, RAMFreeGB: 2, DiskTotalGB: 100, DiskFreeGB: 20}},
		{HostID: "host-m", Name: "M", Reachable: false},
	}

	first := AnalyzeFleetAdvisories(hosts, now)
	reversed := slices.Clone(hosts)
	slices.Reverse(reversed)
	second := AnalyzeFleetAdvisories(reversed, now)

	wantKeys := []string{
		"host-a:ram_pressure",    // critical
		"host-b:disk_pressure",   // critical
		"host-a:disk_pressure",   // warn
		"host-b:host_throttled",  // warn
		"host-b:ram_pressure",    // warn
		"host-m:host_unreachable", // info
		"host-z:host_unreachable", // info
	}
	gotKeys := func(in []FleetAdvisory) []string {
		out := make([]string, len(in))
		for i, a := range in {
			out[i] = a.Key
		}
		return out
	}
	if !slices.Equal(gotKeys(first), wantKeys) {
		t.Fatalf("unexpected order:\ngot:  %v\nwant: %v", gotKeys(first), wantKeys)
	}
	if !slices.Equal(gotKeys(second), wantKeys) {
		t.Fatalf("order not deterministic across input permutations:\ngot:  %v\nwant: %v", gotKeys(second), wantKeys)
	}
}
