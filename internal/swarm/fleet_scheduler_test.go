package swarm

import (
	"encoding/json"
	"strings"
	"testing"
)

func boolPtr(v bool) *bool          { return &v }
func intPtr(v int) *int             { return &v }
func float64Ptr(v float64) *float64 { return &v }

func schedMakeGPU(index int, name string, totalMB, freeMB int, utilPct, tempC float64) GPUInfo {
	return GPUInfo{
		Index:       index,
		Name:        name,
		VRAMTotalMB: totalMB,
		VRAMFreeMB:  intPtr(freeMB),
		UtilPct:     float64Ptr(utilPct),
		TempC:       float64Ptr(tempC),
	}
}

func makeHost(
	id, name, osName string,
	isLocal bool,
	cores int,
	cpuScore, cpuPct, ramFreeGB, ramTotalGB float64,
	harnesses, tags []string,
	gpus []GPUInfo,
) FleetHostCandidate {
	shell := "pwsh"
	if osName == "linux" {
		shell = "bash"
	}
	return FleetHostCandidate{
		HostID:    id,
		Name:      name,
		IsLocal:   isLocal,
		Reachable: true,
		Hardware: &HostHardwareProfile{
			OS:             osName,
			Arch:           "amd64",
			Shell:          shell,
			CPUCores:       cores,
			CPUScore:       cpuScore,
			RAMTotalGB:     ramTotalGB,
			DiskFreeGB:     100,
			DiskTotalGB:    500,
			ReadyHarnesses: harnesses,
			Tags:           tags,
			GPUs:           gpus,
		},
		Watchdog: &HardwareSnapshot{
			CPUCount:       cores,
			CPUPercent:     cpuPct,
			RAMFreeGB:      ramFreeGB,
			RAMTotalGB:     ramTotalGB,
			RAMUsedPercent: round2(100 * (1 - ramFreeGB/ramTotalGB)),
			DiskFreeGB:     100,
			DiskTotalGB:    500,
			GPUs:           gpus,
		},
	}
}

func TestValidWorkloadClass(t *testing.T) {
	valid := []WorkloadClass{
		WorkloadLinuxDev,
		WorkloadLinuxOnly,
		WorkloadCPUHeavy,
		WorkloadRAMHeavy,
		WorkloadGPUCUDA,
		WorkloadGeneral,
		WorkloadWindowsOnly,
	}
	for _, c := range valid {
		if !ValidWorkloadClass(c) {
			t.Errorf("expected %q to be valid", c)
		}
	}
	for _, bad := range []WorkloadClass{"", "macos_only", "gpu", "LINUX_DEV", "unknown"} {
		if ValidWorkloadClass(bad) {
			t.Errorf("expected %q to be invalid", bad)
		}
	}
}

func TestSelectFleetHost_InvalidWorkloadClass(t *testing.T) {
	hosts := []FleetHostCandidate{
		makeHost("host-z", "Zeta", "linux", false, 8, 80, 10, 24, 32, nil, nil, nil),
		makeHost("host-a", "Alpha", "windows", true, 16, 150, 10, 24, 32, nil, nil, nil),
	}
	dec := SelectFleetHost(hosts, FleetSchedulerPreferences{PreferLinux: true}, PlacementRequest{
		WorkloadClass: WorkloadClass("bogus_class"),
	})
	if dec.SelectedHostID != "" || dec.SelectedHostName != "" || dec.FallbackUsed {
		t.Fatalf("expected empty selection, got %+v", dec)
	}
	if dec.Reason != "unsupported workload class" {
		t.Fatalf("unexpected reason: %q", dec.Reason)
	}
	if len(dec.Candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(dec.Candidates))
	}
	if dec.Candidates[0].HostID != "host-a" || dec.Candidates[1].HostID != "host-z" {
		t.Fatalf("expected candidates sorted by hostId, got %+v", dec.Candidates)
	}
	for _, c := range dec.Candidates {
		if c.Eligible || c.RejectReason != "unsupported workload class" {
			t.Fatalf("unexpected candidate state: %+v", c)
		}
	}
}

func TestSelectFleetHost_TieBreakers(t *testing.T) {
	t.Run("level1_highest_score", func(t *testing.T) {
		a := makeHost("host-a", "A", "linux", false, 8, 100, 50, 24, 32, nil, nil, nil)
		b := makeHost("host-b", "B", "linux", false, 8, 100, 10, 24, 32, nil, nil, nil)
		dec := SelectFleetHost([]FleetHostCandidate{a, b}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass: WorkloadGeneral,
		})
		if dec.SelectedHostID != "host-b" {
			t.Fatalf("expected higher-scoring host-b, got %+v", dec)
		}
	})

	t.Run("level2_most_available_slots", func(t *testing.T) {
		// Same GPU readings -> identical gpu_cuda score; differ only in AvailableSlots.
		gpu := []GPUInfo{schedMakeGPU(0, "RTX 4090", 24576, 16384, 10, 45)}
		a := makeHost("host-a", "A", "linux", false, 8, 100, 20, 24, 32, nil, nil, gpu)
		b := makeHost("host-b", "B", "linux", false, 8, 100, 20, 24, 32, nil, nil, gpu)
		a.Watchdog.Slots = []WorkloadSlotOffer{{Class: WorkloadGPUCUDA, Available: 1, Max: 1, Pressure: "available"}}
		b.Watchdog.Slots = []WorkloadSlotOffer{{Class: WorkloadGPUCUDA, Available: 2, Max: 2, Pressure: "available"}}

		dec := SelectFleetHost([]FleetHostCandidate{a, b}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass: WorkloadGPUCUDA,
		})
		if dec.SelectedHostID != "host-b" {
			t.Fatalf("expected host-b (more slots), got %+v", dec)
		}
		if dec.Candidates[0].Score != dec.Candidates[1].Score {
			t.Fatalf("expected identical scores for tie-break test, got %+v", dec.Candidates)
		}
	})

	t.Run("level3_lowest_cpu_and_cpu_unknown_worst", func(t *testing.T) {
		// Same GPU score & same AvailableSlots; tie breaks by lowest known CPU%, with CPUUnknown worst.
		gpu := []GPUInfo{schedMakeGPU(0, "RTX 4090", 24576, 16384, 10, 45)}
		highCPU := makeHost("host-a", "HighCPU", "linux", false, 8, 100, 85, 24, 32, nil, nil, gpu)
		lowCPU := makeHost("host-b", "LowCPU", "linux", false, 8, 100, 15, 24, 32, nil, nil, gpu)
		unknownCPU := makeHost("host-0", "UnknownCPU", "linux", false, 8, 100, 0, 24, 32, nil, nil, gpu)
		unknownCPU.Watchdog.CPUUnknown = true // CPUPercent=0 must NOT be treated as 0% idle!

		slot := []WorkloadSlotOffer{{Class: WorkloadGPUCUDA, Available: 1, Max: 1, Pressure: "available"}}
		highCPU.Watchdog.Slots = slot
		lowCPU.Watchdog.Slots = slot
		unknownCPU.Watchdog.Slots = slot

		dec := SelectFleetHost([]FleetHostCandidate{unknownCPU, highCPU, lowCPU}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass: WorkloadGPUCUDA,
		})
		if dec.SelectedHostID != "host-b" {
			t.Fatalf("expected host-b (15%% CPU), got %+v", dec)
		}
		gotOrder := []string{dec.Candidates[0].HostID, dec.Candidates[1].HostID, dec.Candidates[2].HostID}
		wantOrder := []string{"host-b", "host-a", "host-0"}
		for i := range wantOrder {
			if gotOrder[i] != wantOrder[i] {
				t.Fatalf("expected order %v (known CPU before unknown), got %v", wantOrder, gotOrder)
			}
		}
	})

	t.Run("level4_lexicographical_host_id", func(t *testing.T) {
		a := makeHost("host-alpha", "Alpha", "linux", false, 8, 100, 20, 24, 32, nil, nil, nil)
		b := makeHost("host-beta", "Beta", "linux", false, 8, 100, 20, 24, 32, nil, nil, nil)
		dec := SelectFleetHost([]FleetHostCandidate{b, a}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass: WorkloadGeneral,
		})
		if dec.SelectedHostID != "host-alpha" {
			t.Fatalf("expected lexicographical winner host-alpha, got %+v", dec)
		}
	})

	t.Run("level4_both_cpu_unknown_falls_through_to_host_id", func(t *testing.T) {
		gpu := []GPUInfo{schedMakeGPU(0, "RTX 4090", 24576, 16384, 10, 45)}
		slot := []WorkloadSlotOffer{{Class: WorkloadGPUCUDA, Available: 1, Max: 1, Pressure: "available"}}
		a := makeHost("host-a", "A", "linux", false, 8, 100, 0, 24, 32, nil, nil, gpu)
		b := makeHost("host-b", "B", "linux", false, 8, 100, 0, 24, 32, nil, nil, gpu)
		a.Watchdog.CPUUnknown = true
		b.Watchdog.CPUUnknown = true
		a.Watchdog.Slots = slot
		b.Watchdog.Slots = slot

		dec := SelectFleetHost([]FleetHostCandidate{b, a}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass: WorkloadGPUCUDA,
		})
		if dec.SelectedHostID != "host-a" {
			t.Fatalf("expected host-a, got %+v", dec)
		}
	})
}

func TestSelectFleetHost_OrderIndependence(t *testing.T) {
	h1 := makeHost("linux-1", "Linux Dev", "linux", false, 16, 90, 25, 48, 64, []string{"claude", "codex"}, []string{"ssd", "lan"}, nil)
	h2 := makeHost("win-local", "Windows Workstation", "windows", true, 32, 220, 15, 24, 32, []string{"claude", "codex"}, []string{"gpu"}, nil)
	h3 := makeHost("offline-box", "Offline Box", "linux", false, 8, 60, 10, 16, 32, []string{"claude"}, nil, nil)
	h3.Reachable = false

	prefs := FleetSchedulerPreferences{PreferLinux: true}
	req := PlacementRequest{
		WorkloadClass:   WorkloadGeneral,
		RequiredHarness: "claude",
		PreferredTags:   []string{"lan", "SSD"},
	}

	perms := [][]FleetHostCandidate{
		{h1, h2, h3},
		{h1, h3, h2},
		{h2, h1, h3},
		{h2, h3, h1},
		{h3, h1, h2},
		{h3, h2, h1},
	}

	var baseline []byte
	for i, perm := range perms {
		dec := SelectFleetHost(perm, prefs, req)
		data, err := json.Marshal(dec)
		if err != nil {
			t.Fatalf("marshal error: %v", err)
		}
		if i == 0 {
			baseline = data
		} else if string(data) != string(baseline) {
			t.Fatalf("permutation %d produced different JSON:\nwant: %s\ngot:  %s", i, baseline, data)
		}
	}

	// Reversed PreferredTags / RequiredTags must also yield byte-identical output.
	reqReordered := req
	reqReordered.PreferredTags = []string{"ssd", "LAN", "ssd"}
	decReordered := SelectFleetHost(perms[5], prefs, reqReordered)
	dataReordered, _ := json.Marshal(decReordered)
	if string(dataReordered) != string(baseline) {
		t.Fatalf("reordered tags produced different JSON:\nwant: %s\ngot:  %s", baseline, dataReordered)
	}
}

func TestSelectFleetHost_SpecExamples(t *testing.T) {
	t.Run("cpu_heavy_9950x3d_beats_weak_linux_i7", func(t *testing.T) {
		linuxI7 := makeHost("linux-i7", "Linux i7", "linux", false, 8, 45, 5, 56, 64, []string{"claude"}, nil, nil)
		win9950 := makeHost("win-9950x3d", "Windows 9950X3D", "windows", true, 32, 220, 10, 24, 32, []string{"claude"}, nil, nil)

		dec := SelectFleetHost(
			[]FleetHostCandidate{linuxI7, win9950},
			FleetSchedulerPreferences{PreferLinux: true}, // No Linux bias on cpu_heavy!
			PlacementRequest{WorkloadClass: WorkloadCPUHeavy},
		)
		if dec.SelectedHostID != "win-9950x3d" || dec.WorkloadClass != WorkloadCPUHeavy || dec.FallbackUsed {
			t.Fatalf("expected 9950X3D to win cpu_heavy, got %+v", dec)
		}
		if dec.Candidates[0].Score <= dec.Candidates[1].Score {
			t.Fatalf("expected decisive score margin for 9950X3D, got %+v", dec.Candidates)
		}
	})

	t.Run("ram_heavy_64gb_beats_32gb_without_linux_bias", func(t *testing.T) {
		linux64 := makeHost("linux-64g", "Linux 64GB", "linux", false, 16, 90, 15, 54, 64, nil, nil, nil)
		win32 := makeHost("win-32g", "Win 32GB", "windows", true, 32, 220, 5, 26, 32, nil, nil, nil)

		dec := SelectFleetHost(
			[]FleetHostCandidate{win32, linux64},
			FleetSchedulerPreferences{PreferLinux: false},
			PlacementRequest{WorkloadClass: WorkloadRAMHeavy},
		)
		if dec.SelectedHostID != "linux-64g" || dec.WorkloadClass != WorkloadRAMHeavy {
			t.Fatalf("expected 64GB Linux host to win ram_heavy, got %+v", dec)
		}

		// Flip OSes with PreferLinux: true -> 64GB Windows still beats 32GB Linux (no Linux bias on ram_heavy).
		win64 := makeHost("win-64g", "Win 64GB", "windows", true, 16, 90, 15, 54, 64, nil, nil, nil)
		linux32 := makeHost("linux-32g", "Linux 32GB", "linux", false, 16, 90, 5, 26, 32, nil, nil, nil)
		dec2 := SelectFleetHost(
			[]FleetHostCandidate{linux32, win64},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{WorkloadClass: WorkloadRAMHeavy},
		)
		if dec2.SelectedHostID != "win-64g" {
			t.Fatalf("expected 64GB Windows to beat 32GB Linux on ram_heavy, got %+v", dec2)
		}
	})

	t.Run("gpu_cuda_5080_idle_then_spills_to_2080ti_when_busy_or_hot", func(t *testing.T) {
		// Both idle -> RTX 5080 (16GB) beats RTX 2080 Ti (11GB).
		win5080 := makeHost("win-5080", "Win RTX 5080", "windows", true, 16, 200, 10, 24, 32, nil, nil,
			[]GPUInfo{schedMakeGPU(0, "NVIDIA GeForce RTX 5080", 16384, 15500, 5, 38)})
		linux2080 := makeHost("linux-2080ti", "Linux RTX 2080 Ti", "linux", false, 12, 85, 10, 48, 64, nil, nil,
			[]GPUInfo{schedMakeGPU(0, "NVIDIA GeForce RTX 2080 Ti", 11264, 10500, 5, 42)})

		decIdle := SelectFleetHost(
			[]FleetHostCandidate{linux2080, win5080},
			FleetSchedulerPreferences{PreferLinux: true}, // No Linux bias on gpu_cuda!
			PlacementRequest{WorkloadClass: WorkloadGPUCUDA},
		)
		if decIdle.SelectedHostID != "win-5080" || decIdle.WorkloadClass != WorkloadGPUCUDA {
			t.Fatalf("expected idle RTX 5080 to win, got %+v", decIdle)
		}

		// RTX 5080 under load (high util, low free VRAM, warm) -> naturally spills to idle RTX 2080 Ti!
		win5080Busy := makeHost("win-5080", "Win RTX 5080", "windows", true, 16, 200, 10, 24, 32, nil, nil,
			[]GPUInfo{schedMakeGPU(0, "NVIDIA GeForce RTX 5080", 16384, 2500, 88, 79)})
		decBusy := SelectFleetHost(
			[]FleetHostCandidate{win5080Busy, linux2080},
			FleetSchedulerPreferences{PreferLinux: false},
			PlacementRequest{WorkloadClass: WorkloadGPUCUDA},
		)
		if decBusy.SelectedHostID != "linux-2080ti" {
			t.Fatalf("expected busy RTX 5080 to spill to RTX 2080 Ti, got %+v", decBusy)
		}

		// RTX 5080 thermally throttled (>= 85°C) -> ineligible, RTX 2080 Ti wins.
		win5080Hot := makeHost("win-5080", "Win RTX 5080", "windows", true, 16, 200, 10, 24, 32, nil, nil,
			[]GPUInfo{schedMakeGPU(0, "NVIDIA GeForce RTX 5080", 16384, 14000, 20, 86)})
		decHot := SelectFleetHost(
			[]FleetHostCandidate{win5080Hot, linux2080},
			FleetSchedulerPreferences{},
			PlacementRequest{WorkloadClass: WorkloadGPUCUDA},
		)
		if decHot.SelectedHostID != "linux-2080ti" {
			t.Fatalf("expected hot RTX 5080 to be rejected in favor of RTX 2080 Ti, got %+v", decHot)
		}
		if decHot.Candidates[1].Eligible || !strings.Contains(decHot.Candidates[1].RejectReason, "thermal") {
			t.Fatalf("expected thermal reject reason for win-5080, got %+v", decHot.Candidates[1])
		}
	})
}

func TestSelectFleetHost_PreferLinuxAndUnspecified(t *testing.T) {
	// Even a heavily loaded Linux host (with open slots) beats an idle Windows host when PreferLinux=true.
	busyLinux := makeHost("linux-1", "Linux Box", "linux", false, 8, 60, 75, 8, 32, []string{"claude"}, nil, nil)
	idleWin := makeHost("local", "Windows Local", "windows", true, 32, 220, 5, 56, 64, []string{"claude", "codex"}, nil, nil)

	t.Run("unspecified_prefer_linux_true_picks_linux_reports_linux_dev", func(t *testing.T) {
		dec := SelectFleetHost(
			[]FleetHostCandidate{idleWin, busyLinux},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{},
		)
		if dec.SelectedHostID != "linux-1" || dec.WorkloadClass != WorkloadLinuxDev || dec.FallbackUsed {
			t.Fatalf("expected linux-1 with WorkloadLinuxDev, got %+v", dec)
		}
	})

	t.Run("general_prefer_linux_true_picks_linux", func(t *testing.T) {
		dec := SelectFleetHost(
			[]FleetHostCandidate{idleWin, busyLinux},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{WorkloadClass: WorkloadGeneral},
		)
		if dec.SelectedHostID != "linux-1" || dec.WorkloadClass != WorkloadGeneral || dec.FallbackUsed {
			t.Fatalf("expected linux-1 for general with PreferLinux=true, got %+v", dec)
		}
	})

	t.Run("unspecified_prefer_linux_true_falls_back_to_windows_when_linux_offline", func(t *testing.T) {
		offlineLinux := busyLinux
		offlineLinux.Reachable = false
		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux, idleWin},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{},
		)
		if dec.SelectedHostID != "local" || dec.WorkloadClass != WorkloadGeneral || dec.FallbackUsed {
			t.Fatalf("expected eligible Windows local with WorkloadGeneral and FallbackUsed=false, got %+v", dec)
		}
	})

	t.Run("unspecified_prefer_linux_true_falls_back_to_windows_when_linux_lacks_harness", func(t *testing.T) {
		dec := SelectFleetHost(
			[]FleetHostCandidate{busyLinux, idleWin},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{RequiredHarness: "CODEX"},
		)
		if dec.SelectedHostID != "local" || dec.WorkloadClass != WorkloadGeneral || dec.FallbackUsed {
			t.Fatalf("expected Windows local with codex harness, got %+v", dec)
		}
	})

	t.Run("unspecified_prefer_linux_true_no_host_selected_reports_linux_dev", func(t *testing.T) {
		offlineLinux := busyLinux
		offlineLinux.Reachable = false
		offlineWin := idleWin
		offlineWin.Reachable = false
		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux, offlineWin},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{AllowLocalFallback: boolPtr(false)},
		)
		if dec.SelectedHostID != "" || dec.WorkloadClass != WorkloadLinuxDev || dec.FallbackUsed {
			t.Fatalf("expected empty selection with WorkloadLinuxDev, got %+v", dec)
		}
	})

	t.Run("prefer_linux_false_no_linux_bias", func(t *testing.T) {
		decEmpty := SelectFleetHost(
			[]FleetHostCandidate{busyLinux, idleWin},
			FleetSchedulerPreferences{PreferLinux: false},
			PlacementRequest{},
		)
		if decEmpty.SelectedHostID != "local" || decEmpty.WorkloadClass != WorkloadGeneral {
			t.Fatalf("expected idle Windows to beat busy Linux when PreferLinux=false, got %+v", decEmpty)
		}

		decGen := SelectFleetHost(
			[]FleetHostCandidate{busyLinux, idleWin},
			FleetSchedulerPreferences{PreferLinux: false},
			PlacementRequest{WorkloadClass: WorkloadGeneral},
		)
		if decGen.SelectedHostID != "local" || decGen.WorkloadClass != WorkloadGeneral {
			t.Fatalf("expected idle Windows to beat busy Linux for general when PreferLinux=false, got %+v", decGen)
		}
	})
}

func TestSelectFleetHost_WindowsOnlyAndExplicitLinuxDev(t *testing.T) {
	linuxHost := makeHost("linux-1", "Linux Dev", "linux", false, 16, 120, 5, 56, 64, []string{"claude"}, nil, nil)
	winHost := makeHost("local", "Windows Dev", "windows", true, 16, 120, 20, 24, 32, []string{"claude"}, nil, nil)

	t.Run("windows_only_selects_windows_using_general_slots", func(t *testing.T) {
		dec := SelectFleetHost(
			[]FleetHostCandidate{linuxHost, winHost},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{WorkloadClass: WorkloadWindowsOnly},
		)
		if dec.SelectedHostID != "local" || dec.WorkloadClass != WorkloadWindowsOnly || dec.FallbackUsed {
			t.Fatalf("expected Windows host for windows_only, got %+v", dec)
		}
		if dec.Candidates[1].HostID != "linux-1" || dec.Candidates[1].Eligible || dec.Candidates[1].RejectReason != "requires windows host" {
			t.Fatalf("expected linux-1 rejected for requiring windows, got %+v", dec.Candidates[1])
		}
	})

	t.Run("linux_only_uses_linux_dev_slots", func(t *testing.T) {
		for _, class := range []WorkloadClass{WorkloadLinuxDev, WorkloadLinuxOnly} {
			dec := SelectFleetHost([]FleetHostCandidate{winHost, linuxHost}, FleetSchedulerPreferences{}, PlacementRequest{WorkloadClass: class})
			if dec.SelectedHostID != linuxHost.HostID || dec.FallbackUsed || dec.WorkloadClass != class {
				t.Fatalf("expected Linux for %s, got %+v", class, dec)
			}
		}
	})

	t.Run("linux_dev_local_windows_fallback", func(t *testing.T) {
		offlineLinux := linuxHost
		offlineLinux.Reachable = false
		hosts := []FleetHostCandidate{offlineLinux, winHost}
		for _, allow := range []*bool{nil, boolPtr(true)} {
			dec := SelectFleetHost(hosts, FleetSchedulerPreferences{}, PlacementRequest{WorkloadClass: WorkloadLinuxDev, AllowLocalFallback: allow})
			if dec.SelectedHostID != "local" || !dec.FallbackUsed || dec.WorkloadClass != WorkloadLinuxDev ||
				dec.Reason != "no eligible Linux host available; falling back to local Windows" {
				t.Fatalf("unexpected Windows fallback: %+v", dec)
			}
		}
		for _, req := range []PlacementRequest{
			{WorkloadClass: WorkloadLinuxOnly, AllowLocalFallback: boolPtr(true)},
			{WorkloadClass: WorkloadLinuxDev, AllowLocalFallback: boolPtr(false)},
			{WorkloadClass: WorkloadLinuxDev, RequiredHarness: "codex"},
			{WorkloadClass: WorkloadLinuxDev, RequiredTags: []string{"fast"}},
			{WorkloadClass: WorkloadLinuxDev, MinRAMFreeGB: 48},
			{WorkloadClass: WorkloadLinuxDev, MinVRAMFreeMB: 4096},
			{WorkloadClass: WorkloadLinuxDev, ExcludeHostIDs: []string{"local"}},
		} {
			dec := SelectFleetHost(hosts, FleetSchedulerPreferences{}, req)
			if dec.SelectedHostID != "" || dec.FallbackUsed {
				t.Fatalf("unexpected fallback for %+v: %+v", req, dec)
			}
		}
		for _, change := range []func(*FleetHostCandidate){
			func(c *FleetHostCandidate) { c.HostID, c.IsLocal = "remote", false },
			func(c *FleetHostCandidate) { c.Reachable = false },
			func(c *FleetHostCandidate) { c.PreRejectReason = "repo mismatch" },
			func(c *FleetHostCandidate) { c.Watchdog = nil },
			func(c *FleetHostCandidate) { c.Hardware = &HostHardwareProfile{OS: "darwin"} },
		} {
			c := winHost
			change(&c)
			dec := SelectFleetHost([]FleetHostCandidate{c}, FleetSchedulerPreferences{}, PlacementRequest{WorkloadClass: WorkloadLinuxDev})
			if dec.SelectedHostID != "" || dec.FallbackUsed {
				t.Fatalf("unexpected fallback for %+v: %+v", c, dec)
			}
		}
	})
}

func TestSelectFleetHost_LocalFallback(t *testing.T) {
	throttledLocalWin := func() FleetHostCandidate {
		h := makeHost("local", "Local Win", "windows", true, 16, 150, 96, 16, 32, []string{"claude"}, []string{"workstation"}, nil)
		h.Watchdog.Throttled = true
		return h
	}
	offlineLinux := func() FleetHostCandidate {
		h := makeHost("linux-1", "Linux Remote", "linux", false, 16, 100, 10, 48, 64, []string{"claude"}, nil, nil)
		h.Reachable = false
		return h
	}

	t.Run("nil_allow_local_fallback_defaults_true_on_soft_load", func(t *testing.T) {
		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux(), throttledLocalWin()},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{},
		)
		if dec.SelectedHostID != "local" || !dec.FallbackUsed || dec.WorkloadClass != WorkloadGeneral {
			t.Fatalf("expected local fallback on soft throttling, got %+v", dec)
		}
	})

	t.Run("linux_only_requires_explicit_local_fallback", func(t *testing.T) {
		local := makeHost("local", "Local Linux", "linux", true, 16, 150, 96, 16, 32, nil, nil, nil)
		local.Watchdog.Throttled = true
		for _, tc := range []struct {
			allow    *bool
			wantHost string
		}{{nil, ""}, {boolPtr(false), ""}, {boolPtr(true), "local"}} {
			req := PlacementRequest{WorkloadClass: WorkloadLinuxOnly, AllowLocalFallback: tc.allow}
			dec := SelectFleetHost([]FleetHostCandidate{local}, FleetSchedulerPreferences{}, req)
			if dec.SelectedHostID != tc.wantHost || dec.FallbackUsed != (tc.wantHost != "") {
				t.Fatalf("expected host %q, got %+v", tc.wantHost, dec)
			}
		}
	})

	t.Run("explicit_false_disables_local_fallback", func(t *testing.T) {
		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux(), throttledLocalWin()},
			FleetSchedulerPreferences{PreferLinux: true},
			PlacementRequest{WorkloadClass: WorkloadGeneral, AllowLocalFallback: boolPtr(false)},
		)
		if dec.SelectedHostID != "" || dec.FallbackUsed {
			t.Fatalf("expected no fallback when AllowLocalFallback=false, got %+v", dec)
		}
	})

	t.Run("fallback_matches_host_id_local_when_is_local_false", func(t *testing.T) {
		local := throttledLocalWin()
		local.IsLocal = false
		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux(), local},
			FleetSchedulerPreferences{},
			PlacementRequest{WorkloadClass: WorkloadGeneral, AllowLocalFallback: boolPtr(true)},
		)
		if dec.SelectedHostID != "local" || !dec.FallbackUsed {
			t.Fatalf("expected fallback to match HostID=='local', got %+v", dec)
		}
	})

	t.Run("fallback_never_breaks_hard_requirements", func(t *testing.T) {
		cases := []struct {
			name  string
			local FleetHostCandidate
			prefs FleetSchedulerPreferences
			req   PlacementRequest
		}{
			{
				name:  "windows_only_on_linux_local",
				local: makeHost("local", "Local Linux", "linux", true, 8, 80, 96, 16, 32, []string{"claude"}, nil, nil),
				req:   PlacementRequest{WorkloadClass: WorkloadWindowsOnly, AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "linux_dev_on_windows_local",
				local: throttledLocalWin(),
				req:   PlacementRequest{WorkloadClass: WorkloadLinuxDev, AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "gpu_cuda_without_gpu",
				local: throttledLocalWin(),
				req:   PlacementRequest{WorkloadClass: WorkloadGPUCUDA, AllowLocalFallback: boolPtr(true)},
			},
			{
				name: "gpu_cuda_with_overheated_gpu",
				local: makeHost("local", "Local Win", "windows", true, 16, 150, 96, 16, 32, []string{"claude"}, nil,
					[]GPUInfo{schedMakeGPU(0, "RTX 5080", 16384, 12000, 10, 88)}),
				req: PlacementRequest{WorkloadClass: WorkloadGPUCUDA, AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "missing_required_harness",
				local: throttledLocalWin(),
				req:   PlacementRequest{WorkloadClass: WorkloadGeneral, RequiredHarness: "codex", AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "missing_required_tag",
				local: throttledLocalWin(),
				req:   PlacementRequest{WorkloadClass: WorkloadGeneral, RequiredTags: []string{"nvme"}, AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "insufficient_min_ram",
				local: throttledLocalWin(),
				req:   PlacementRequest{WorkloadClass: WorkloadGeneral, MinRAMFreeGB: 24, AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "insufficient_min_vram",
				local: throttledLocalWin(),
				req:   PlacementRequest{WorkloadClass: WorkloadGeneral, MinVRAMFreeMB: 4096, AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "excluded_local",
				local: throttledLocalWin(),
				req:   PlacementRequest{WorkloadClass: WorkloadGeneral, ExcludeHostIDs: []string{"local"}, AllowLocalFallback: boolPtr(true)},
			},
			{
				name:  "auto_route_disabled_on_local",
				local: throttledLocalWin(),
				prefs: FleetSchedulerPreferences{Hosts: map[string]FleetHostPreferences{"local": {AutoRouteDisabled: true}}},
				req:   PlacementRequest{WorkloadClass: WorkloadGeneral, AllowLocalFallback: boolPtr(true)},
			},
			{
				name: "pre_reject_reason_on_local",
				local: func() FleetHostCandidate {
					h := throttledLocalWin()
					h.PreRejectReason = "repo missing on host"
					return h
				}(),
				req: PlacementRequest{WorkloadClass: WorkloadGeneral, AllowLocalFallback: boolPtr(true)},
			},
			{
				name: "nil_telemetry_with_hard_harness_requirement",
				local: FleetHostCandidate{
					HostID:    "local",
					Name:      "Local",
					IsLocal:   true,
					Reachable: false,
				},
				req: PlacementRequest{WorkloadClass: WorkloadGeneral, RequiredHarness: "claude", AllowLocalFallback: boolPtr(true)},
			},
			{
				name: "nil_telemetry_with_hard_ram_requirement",
				local: FleetHostCandidate{
					HostID:    "local",
					Name:      "Local",
					IsLocal:   true,
					Reachable: false,
				},
				req: PlacementRequest{WorkloadClass: WorkloadGeneral, MinRAMFreeGB: 8, AllowLocalFallback: boolPtr(true)},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dec := SelectFleetHost([]FleetHostCandidate{offlineLinux(), tc.local}, tc.prefs, tc.req)
				if dec.SelectedHostID != "" || dec.FallbackUsed {
					t.Fatalf("expected fallback refused for %s, got %+v", tc.name, dec)
				}
			})
		}
	})

	t.Run("fallback_allows_gpu_cuda_when_local_has_healthy_gpu_but_watchdog_throttled", func(t *testing.T) {
		localGPU := makeHost("local", "Local GPU", "windows", true, 16, 150, 96, 16, 32, []string{"claude"}, nil,
			[]GPUInfo{schedMakeGPU(0, "RTX 5080", 16384, 12000, 10, 45)})
		localGPU.Watchdog.Throttled = true

		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux(), localGPU},
			FleetSchedulerPreferences{},
			PlacementRequest{WorkloadClass: WorkloadGPUCUDA, MinVRAMFreeMB: 8192, AllowLocalFallback: boolPtr(true)},
		)
		if dec.SelectedHostID != "local" || !dec.FallbackUsed || dec.WorkloadClass != WorkloadGPUCUDA {
			t.Fatalf("expected local fallback to succeed with healthy CUDA GPU on throttled host, got %+v", dec)
		}
	})

	t.Run("fallback_allows_unreachable_local_when_zero_hard_telemetry_requirements", func(t *testing.T) {
		unreachLocal := FleetHostCandidate{
			HostID:    "local",
			Name:      "Local",
			IsLocal:   true,
			Reachable: false,
		}
		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux(), unreachLocal},
			FleetSchedulerPreferences{},
			PlacementRequest{WorkloadClass: WorkloadGeneral, AllowLocalFallback: boolPtr(true)},
		)
		if dec.SelectedHostID != "local" || !dec.FallbackUsed {
			t.Fatalf("expected local fallback when no hard telemetry requirements exist, got %+v", dec)
		}
	})

	t.Run("fallback_allows_required_tags_satisfied_by_host_prefs", func(t *testing.T) {
		unreachLocal := FleetHostCandidate{
			HostID:    "local",
			Name:      "Local",
			IsLocal:   true,
			Reachable: false,
		}
		dec := SelectFleetHost(
			[]FleetHostCandidate{offlineLinux(), unreachLocal},
			FleetSchedulerPreferences{Hosts: map[string]FleetHostPreferences{"local": {Tags: []string{"Primary"}}}},
			PlacementRequest{WorkloadClass: WorkloadGeneral, RequiredTags: []string{"primary"}, AllowLocalFallback: boolPtr(true)},
		)
		if dec.SelectedHostID != "local" || !dec.FallbackUsed {
			t.Fatalf("expected local fallback when required tags are verified via host prefs, got %+v", dec)
		}
	})
}

func TestSelectFleetHost_MissingTelemetryNeverZeroOrIdle(t *testing.T) {
	t.Run("older_daemon_missing_hardware_and_watchdog", func(t *testing.T) {
		noHW := FleetHostCandidate{HostID: "old-1", Name: "Old1", Reachable: true, Watchdog: &HardwareSnapshot{}}
		noWD := FleetHostCandidate{HostID: "old-2", Name: "Old2", Reachable: true, Hardware: &HostHardwareProfile{OS: "linux"}}

		dec := SelectFleetHost([]FleetHostCandidate{noHW, noWD}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass:      WorkloadGeneral,
			AllowLocalFallback: boolPtr(false),
		})
		if dec.SelectedHostID != "" {
			t.Fatalf("expected no selection, got %+v", dec)
		}
		if dec.Candidates[0].RejectReason != "missing host hardware telemetry" {
			t.Fatalf("unexpected reject reason for old-1: %+v", dec.Candidates[0])
		}
		if dec.Candidates[1].RejectReason != "missing host watchdog telemetry" {
			t.Fatalf("unexpected reject reason for old-2: %+v", dec.Candidates[1])
		}
	})

	t.Run("cpu_unknown_not_treated_as_idle", func(t *testing.T) {
		// Without pre-populated slots, ComputeWorkloadSlots marks CPUUnknown unavailable.
		unknown := makeHost("host-u", "UnknownCPU", "linux", false, 16, 100, 0, 48, 64, nil, nil, nil)
		unknown.Watchdog.CPUUnknown = true
		dec := SelectFleetHost([]FleetHostCandidate{unknown}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass:      WorkloadGeneral,
			AllowLocalFallback: boolPtr(false),
		})
		if dec.SelectedHostID != "" || dec.Candidates[0].Eligible {
			t.Fatalf("expected CPUUnknown host ineligible when slots computed, got %+v", dec)
		}

		// With pre-populated slots, CPUUnknown must get idle=0 (NOT idle=1.0 from CPUPercent=0!).
		knownBusy := makeHost("host-k", "KnownBusy", "linux", false, 16, 100, 60, 48, 64, nil, nil, nil)
		unknownWithSlots := makeHost("host-u", "UnknownCPU", "linux", false, 16, 100, 0, 48, 64, nil, nil, nil)
		unknownWithSlots.Watchdog.CPUUnknown = true
		slot := []WorkloadSlotOffer{{Class: WorkloadGeneral, Available: 4, Max: 4, Pressure: "available"}}
		knownBusy.Watchdog.Slots = slot
		unknownWithSlots.Watchdog.Slots = slot

		dec2 := SelectFleetHost([]FleetHostCandidate{unknownWithSlots, knownBusy}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass: WorkloadGeneral,
		})
		if dec2.SelectedHostID != "host-k" {
			t.Fatalf("expected known 60%% CPU host to beat CPUUnknown (CPUPercent=0), got %+v", dec2)
		}
	})

	t.Run("ram_total_zero_is_unknown_not_zero", func(t *testing.T) {
		h := makeHost("host-r", "UnknownRAM", "linux", false, 8, 80, 10, 0, 1, nil, nil, nil)
		h.Watchdog.RAMTotalGB = 0
		h.Watchdog.RAMFreeGB = 0
		h.Watchdog.Slots = []WorkloadSlotOffer{{Class: WorkloadGeneral, Available: 4, Max: 4, Pressure: "available"}}

		dec := SelectFleetHost([]FleetHostCandidate{h}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass:      WorkloadGeneral,
			MinRAMFreeGB:       4,
			AllowLocalFallback: boolPtr(false),
		})
		if dec.SelectedHostID != "" || dec.Candidates[0].RejectReason != "free RAM unknown" {
			t.Fatalf("expected 'free RAM unknown', got %+v", dec)
		}
	})

	t.Run("gpu_nil_vram_free_is_unknown_not_zero", func(t *testing.T) {
		gpuNilVRAM := GPUInfo{
			Index:       0,
			Name:        "RTX 4090",
			VRAMTotalMB: 24576,
			VRAMFreeMB:  nil,
			UtilPct:     float64Ptr(10),
			TempC:       float64Ptr(40),
		}
		h := makeHost("host-g", "UnknownVRAM", "linux", false, 8, 80, 10, 24, 32, nil, nil, []GPUInfo{gpuNilVRAM})
		h.Watchdog.Slots = []WorkloadSlotOffer{
			{Class: WorkloadGeneral, Available: 4, Max: 4, Pressure: "available"},
			{Class: WorkloadGPUCUDA, Available: 1, Max: 1, Pressure: "available"},
		}

		decGen := SelectFleetHost([]FleetHostCandidate{h}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass:      WorkloadGeneral,
			MinVRAMFreeMB:      2048,
			AllowLocalFallback: boolPtr(false),
		})
		if decGen.SelectedHostID != "" || decGen.Candidates[0].RejectReason != "free VRAM unknown" {
			t.Fatalf("expected 'free VRAM unknown' for general+MinVRAMFreeMB, got %+v", decGen)
		}

		decCUDA := SelectFleetHost([]FleetHostCandidate{h}, FleetSchedulerPreferences{}, PlacementRequest{
			WorkloadClass:      WorkloadGPUCUDA,
			AllowLocalFallback: boolPtr(false),
		})
		if decCUDA.SelectedHostID != "" || decCUDA.Candidates[0].RejectReason != "GPU telemetry unknown" {
			t.Fatalf("expected 'GPU telemetry unknown' for gpu_cuda, got %+v", decCUDA)
		}
	})
}

func TestSelectFleetHost_TagsWeightsPrefsAndPreReject(t *testing.T) {
	t.Run("required_and_preferred_tags_union_with_host_prefs", func(t *testing.T) {
		a := makeHost("host-a", "A", "linux", false, 8, 100, 20, 24, 32, nil, []string{"NVMe"}, nil)
		b := makeHost("host-b", "B", "linux", false, 8, 100, 20, 24, 32, nil, []string{"nvme"}, nil)
		prefs := FleetSchedulerPreferences{
			Hosts: map[string]FleetHostPreferences{
				"host-b": {Tags: []string{"Fast-LAN", "Rack1"}},
			},
		}

		// Preferred tags break the tie in favor of host-b (case-insensitive, deduplicated).
		decPref := SelectFleetHost([]FleetHostCandidate{a, b}, prefs, PlacementRequest{
			WorkloadClass: WorkloadGeneral,
			RequiredTags:  []string{"nvme"},
			PreferredTags: []string{"fast-lan", "FAST-LAN"},
		})
		if decPref.SelectedHostID != "host-b" {
			t.Fatalf("expected host-b to win via preferred tag, got %+v", decPref)
		}
		if diff := round2(decPref.Candidates[0].Score - decPref.Candidates[1].Score); diff != 5.0 {
			t.Fatalf("expected deduplicated preferred tag bonus of +5.0, got %.2f (%+v)", diff, decPref.Candidates)
		}

		// RequiredTags enforced across Hardware.Tags U hostPref.Tags.
		decReq := SelectFleetHost([]FleetHostCandidate{a, b}, prefs, PlacementRequest{
			WorkloadClass: WorkloadGeneral,
			RequiredTags:  []string{"nvme", "rack1"},
		})
		if decReq.SelectedHostID != "host-b" {
			t.Fatalf("expected host-b matching required tags, got %+v", decReq)
		}
		if decReq.Candidates[1].HostID != "host-a" || decReq.Candidates[1].RejectReason != "missing required tag: rack1" {
			t.Fatalf("expected host-a rejected for missing tag rack1, got %+v", decReq.Candidates[1])
		}
	})

	t.Run("cpu_weight_scales_cpu_heavy_score", func(t *testing.T) {
		a := makeHost("host-a", "A", "linux", false, 16, 100, 10, 24, 32, nil, nil, nil)
		b := makeHost("host-b", "B", "linux", false, 16, 100, 10, 24, 32, nil, nil, nil)

		prefs := FleetSchedulerPreferences{
			Hosts: map[string]FleetHostPreferences{
				"host-a": {CPUWeight: 0.5},
				"host-b": {CPUWeight: 1.5},
			},
		}
		dec := SelectFleetHost([]FleetHostCandidate{a, b}, prefs, PlacementRequest{
			WorkloadClass: WorkloadCPUHeavy,
		})
		if dec.SelectedHostID != "host-b" {
			t.Fatalf("expected host-b with higher CPUWeight to win, got %+v", dec)
		}
		if dec.Candidates[0].Score <= dec.Candidates[1].Score {
			t.Fatalf("expected host-b score > host-a score, got %+v", dec.Candidates)
		}
	})

	t.Run("auto_route_disabled_and_pre_reject_reason", func(t *testing.T) {
		a := makeHost("host-a", "A", "linux", false, 16, 150, 5, 48, 64, nil, nil, nil)
		a.PreRejectReason = "repo path unavailable on remote host"
		b := makeHost("host-b", "B", "linux", false, 16, 150, 5, 48, 64, nil, nil, nil)
		c := makeHost("host-c", "C", "windows", true, 8, 90, 30, 16, 32, nil, nil, nil)

		prefs := FleetSchedulerPreferences{
			PreferLinux: true,
			Hosts: map[string]FleetHostPreferences{
				"host-b": {AutoRouteDisabled: true},
			},
		}
		dec := SelectFleetHost([]FleetHostCandidate{a, b, c}, prefs, PlacementRequest{
			WorkloadClass: WorkloadGeneral,
		})
		if dec.SelectedHostID != "host-c" || dec.FallbackUsed {
			t.Fatalf("expected host-c selected, got %+v", dec)
		}
		byID := map[string]PlacementCandidate{}
		for _, cand := range dec.Candidates {
			byID[cand.HostID] = cand
		}
		if byID["host-a"].RejectReason != "repo path unavailable on remote host" {
			t.Fatalf("unexpected reject reason for host-a: %+v", byID["host-a"])
		}
		if byID["host-b"].RejectReason != "auto-routing disabled by host preference" {
			t.Fatalf("unexpected reject reason for host-b: %+v", byID["host-b"])
		}
	})
}

func TestSwarmPlacementInfoJSONRoundTrip(t *testing.T) {
	match := true
	snap := SwarmSnapshot{
		SwarmID: "swarm-1",
		Title:   "Fleet Test",
		Backend: BackendApexSwarmd,
		Placement: &SwarmPlacementInfo{
			HostPolicy:       "auto",
			SelectedHostID:   "linux-1",
			SelectedHostName: "Linux Dev",
			WorkloadClass:    WorkloadLinuxDev,
			Score:            182.5,
			Reason:           "selected Linux Dev for linux_dev",
			FallbackUsed:     false,
			RemoteHeadCommit: "abc123",
			RemoteBranch:     "main",
			LocalHeadCommit:  "abc123",
			CommitsMatch:     &match,
			RepoSyncNote:     "HEAD matches local",
		},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal SwarmSnapshot: %v", err)
	}
	var decoded SwarmSnapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal SwarmSnapshot: %v", err)
	}
	if decoded.Placement == nil || decoded.Placement.SelectedHostID != "linux-1" ||
		decoded.Placement.WorkloadClass != WorkloadLinuxDev || decoded.Placement.CommitsMatch == nil || !*decoded.Placement.CommitsMatch {
		t.Fatalf("unexpected decoded placement: %+v", decoded.Placement)
	}
}
