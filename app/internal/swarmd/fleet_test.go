package swarmd

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"apex/internal/swarm"
)

type fleetHarness struct {
	HarnessHost
	calls atomic.Int32
}

func (h *fleetHarness) List() swarm.HostHarnessList {
	h.calls.Add(1)
	return swarm.HostHarnessList{Harnesses: []swarm.HostHarness{
		{ID: "ready", Installed: true, Accounts: []swarm.HostHarnessAccount{{AuthStatus: "ready"}}},
		{ID: "key", Installed: true, Accounts: []swarm.HostHarnessAccount{{HasAPIKey: true}}},
		{ID: "missing", Installed: true, Accounts: []swarm.HostHarnessAccount{{AuthStatus: "auth-needed"}}},
	}}
}

func TestFleetHostInfo(t *testing.T) {
	h := &fleetHarness{}
	d, err := New(Config{StateDir: t.TempDir(), HarnessHost: h, WatchdogOptions: []swarm.WatchdogOption{
		swarm.WithCPUCount(8),
		swarm.WithProbes(func() (float64, float64, float64) { return 1, 1, 1 }, func() (float64, float64) { return 24, 32 }, func(string) (float64, float64) { return 50, 80 }, func(string) (int, int, map[string]string) { return 0, 0, nil }),
		swarm.WithHardwareProbes(func() swarm.HostHardwareProfile {
			return swarm.HostHardwareProfile{OS: "linux", CPUModel: "injected", CPUCores: 8, CPUScore: 90}
		}, func() ([]swarm.GPUInfo, []swarm.ProcessTelemetry) {
			return []swarm.GPUInfo{{Name: "gpu"}}, []swarm.ProcessTelemetry{{Name: "process"}}
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		result, e := d.dispatchRPC(t.Context(), "host.info", nil)
		if e != nil {
			t.Fatal(e)
		}
		info := result.(swarm.HostInfo)
		if info.Hardware == nil || info.Hardware.CPUModel != "injected" || info.Watchdog == nil || len(info.Watchdog.GPUs) != 1 || len(info.Watchdog.TopProcesses) != 1 || len(info.Watchdog.Slots) != 5 {
			t.Fatalf("missing hardware %+v", info)
		}
		if slices.Equal(info.Hardware.ReadyHarnesses, []string{"ready", "key"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ready list never refreshed")
		}
		time.Sleep(time.Millisecond)
	}
	_, _ = d.dispatchRPC(t.Context(), "host.info", nil)
	if h.calls.Load() != 1 {
		t.Fatal("repeated account checks")
	}
}
