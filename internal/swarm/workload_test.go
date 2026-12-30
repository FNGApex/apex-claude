package swarm

import (
	"reflect"
	"testing"
)

func TestWorkloadOffers(t *testing.T) {
	p := HostHardwareProfile{OS: "linux", Shell: "bash", CPUCores: 16, CPUScore: 100}
	s := HardwareSnapshot{RAMFreeGB: 56, RAMTotalGB: 64, DiskFreeGB: 20, DiskTotalGB: 100, GPUs: parseGPUs(sampleGPU)}
	o := WorkloadOverrides{PreferLinux: true}
	base := ComputeWorkloadSlots(p, s, o)
	if len(base) != 5 || !reflect.DeepEqual(base, ComputeWorkloadSlots(p, s, o)) {
		t.Fatal(base)
	}
	for _, v := range base {
		if v.Available <= 0 || v.Available > v.Max || v.Score <= 0 || v.Score > 100 {
			t.Fatal(v)
		}
	}
	capped := ComputeWorkloadSlots(p, s, WorkloadOverrides{CPUWeight: 0.5, MaxAgentSlots: 2, MaxCPUHeavySlots: 1})
	if capped[0].Max != 2 || capped[4].Max != 2 || capped[1].Max != 1 || capped[1].Score >= base[1].Score || capped[4].Score >= base[4].Score {
		t.Fatal(capped)
	}
	slow := p
	slow.CPUScore = 30
	slow.OS = "windows"
	other := ComputeWorkloadSlots(slow, s, o)
	if other[0].Available != 0 || other[1].Max != 1 || other[1].Score >= base[1].Score {
		t.Fatal(other)
	}
	small := s
	small.RAMTotalGB, small.RAMFreeGB = 32, 24
	if ComputeWorkloadSlots(p, small, o)[2].Score >= base[2].Score {
		t.Error("RAM score")
	}
	for _, change := range []func(*HardwareSnapshot){
		func(v *HardwareSnapshot) { v.RAMFreeGB = 5 },
		func(v *HardwareSnapshot) { v.DiskFreeGB = 4 },
		func(v *HardwareSnapshot) { v.DiskTotalGB = 0 },
		func(v *HardwareSnapshot) { v.CPUPercent = 99 },
		func(v *HardwareSnapshot) { v.CPUUnknown = true },
		func(v *HardwareSnapshot) { v.Throttled = true },
		func(v *HardwareSnapshot) { o.AutoRouteDisabled = true },
	} {
		v := s
		change(&v)
		for _, offer := range ComputeWorkloadSlots(p, v, o) {
			if offer.Available != 0 || offer.Score != 0 {
				t.Error(offer)
			}
		}
	}
}

func TestGPURequirements(t *testing.T) {
	p := HostHardwareProfile{CPUCores: 8}
	for _, row := range []string{"", "2047, 0, 40", "2048, 0, 85", "2048, 0, N/A", "N/A, 0, 20", "4096, N/A, 30", "4096, 100, 30"} {
		s := HardwareSnapshot{RAMFreeGB: 24, RAMTotalGB: 32, DiskFreeGB: 10, DiskTotalGB: 20, GPUs: parseGPUs("0, NVIDIA, 8192, " + row + ", 550")}
		gpu := ComputeWorkloadSlots(p, s, WorkloadOverrides{})[3]
		if gpu.Class != WorkloadGPUCUDA || gpu.Available != 0 || gpu.Score != 0 {
			t.Error(row, gpu)
		}
	}
}
