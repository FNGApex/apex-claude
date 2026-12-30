package swarm

import (
	"encoding/json"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const sampleGPU = "0, NVIDIA Test, 8192, 2048, 0, 38, 550.0"

func TestHostTelemetryCache(t *testing.T) {
	now := time.Unix(100, 0)
	var profiles, live atomic.Int32
	started, finish := make(chan struct{}), make(chan struct{})
	w := NewWatchdog(WatchdogPolicy{}, WithClock(func() time.Time { return now }), WithCPUCount(8),
		WithProbes(func() (float64, float64, float64) { return 1, 1, 1 },
			func() (float64, float64) { return 24, 32 },
			func(string) (float64, float64) { return 10, 100 },
			func(string) (int, int, map[string]string) { return 0, 0, map[string]string{"x": "paused"} }),
		WithHardwareProbes(func() HostHardwareProfile {
			profiles.Add(1)
			return HostHardwareProfile{OS: "linux", Shell: "sh", CPUScore: 80, Tags: []string{"test"}}
		}, func() ([]GPUInfo, []ProcessTelemetry) {
			if live.Add(1) == 1 {
				close(started)
				<-finish
			}
			return parseGPUs(sampleGPU), []ProcessTelemetry{{Name: "go", Command: "--token abc", CPUPct: reading("10", 100)}}
		}))
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { w.HostTelemetry("") })
	}
	<-started
	admitted := make(chan HardwareSnapshot, 1)
	go func() { _, _, s := w.Admit("spawn", ""); admitted <- s }()
	select {
	case s := <-admitted:
		if len(s.GPUs)+len(s.Slots)+len(s.TopProcesses) != 0 {
			t.Error("admission included fleet telemetry")
		}
	case <-time.After(time.Second):
		t.Error("admission blocked")
	}
	close(finish)
	wg.Wait()
	p, s := w.HostTelemetry("")
	p.Tags[0] = "changed"
	*p.GPUs[0].TempC = 99
	*s.GPUs[0].VRAMFreeMB = 0
	*s.TopProcesses[0].CPUPct = 0
	s.PausedPools["x"] = "changed"
	s.Slots[0].Class = "changed"
	p, s = w.HostTelemetry("")
	if p.Tags[0] != "test" || *s.GPUs[0].TempC != 38 || *p.GPUs[0].VRAMFreeMB != 2048 || *s.TopProcesses[0].CPUPct != 10 || s.PausedPools["x"] != "paused" || s.Slots[0].Class != WorkloadLinuxDev || live.Load() != 1 {
		t.Fatalf("cache leaked or refreshed: %+v", s)
	}
	now = now.Add(3 * time.Second)
	w.HostTelemetry("")
	if profiles.Load() != 1 || live.Load() != 2 {
		t.Fatal("wrong refresh counts")
	}
}

func TestGPUParsing(t *testing.T) {
	gs := parseGPUs("bad\n" + sampleGPU + "\n1, Test, 4096, N/A, NaN, [N/A], 550")
	if len(gs) != 2 || *gs[0].UtilPct != 0 || gs[1].VRAMFreeMB != nil || gs[1].TempC != nil || gs[1].UtilPct != nil {
		t.Fatalf("%+v", gs)
	}
	data, err := json.Marshal(gs)
	if err != nil || strings.Count(string(data), "tempC") != 1 || !strings.Contains(string(data), "\"utilPct\":0") {
		t.Fatalf("%s %v", data, err)
	}
	ps := mergeGPUApps([]ProcessTelemetry{{PID: 2, Name: "test"}}, "2, 200\n2, 300\n3, 700\n4, N/A")
	if len(ps) != 2 || ps[0].GPUMemMB != 500 || ps[1].PID != 3 {
		t.Fatalf("%+v", ps)
	}
	var buf boundedWriter
	if _, err := buf.Write(make([]byte, 513<<10)); err == nil || buf.buf.Len() != 0 {
		t.Error("oversized output accepted")
	}
}

func TestProcessPrivacy(t *testing.T) {
	for _, arg := range []string{"--token x", "--token=x", "-p x", "KEY=x", "SECRET=x", "PASSWORD=x", "Authorization: Bearer x", "https://user:x@example.invalid", "plain-secret"} {
		cmd := "/usr/bin/go\x00test\x00" + strings.ReplaceAll(arg, " ", "\x00") + "\x00"
		if safeCommand("go", []byte(cmd)) != "go test" || safeCommand("go", []byte(cmd+strings.Repeat("x", 5000)+"\x00")) != "go" {
			t.Error("unsafe command", arg)
		}
		raw := "go " + strings.Repeat("a", 155) + arg
		ps := topProcesses([]ProcessTelemetry{{Name: "go", Command: raw}, {Name: raw, Command: raw}})
		if ps[0].Command != "go" || ps[1].Name != "process" || ps[1].Command != "process" {
			t.Fatalf("unsafe output for %q", arg)
		}
	}
	ps := topProcesses([]ProcessTelemetry{{PID: 6}, {PID: 5}, {PID: 4}, {PID: 3}, {PID: 2, GPUMemMB: 1024}, {PID: 1, CPUPct: reading("80", 100)}})
	if len(ps) != 5 || ps[0].PID != 1 || ps[1].PID != 2 || ps[4].PID != 5 {
		t.Fatal(ps)
	}
}

// Opt-in local measurements. Run with -run '^$' -bench 'Benchmark(HardwareCPU|HostTelemetry)$' -benchtime=1x -count=5.
func BenchmarkHardwareCPU(b *testing.B) {
	for b.Loop() {
		b.ReportMetric(measureCPU(runtime.NumCPU()), "score")
	}
}
func BenchmarkHostTelemetry(b *testing.B) {
	for b.Loop() {
		w := NewWatchdog(WatchdogPolicy{})
		w.probeLease = func(string) (int, int, map[string]string) { return 0, 0, nil }
		p, s := w.HostTelemetry("")
		gpuData, _ := json.Marshal(s.GPUs)
		b.Logf("GPU readings %s", gpuData)
		b.Logf("%s %s %d CPUs score %.0f load %.1f%% unknown=%t RAM %.1f/%.1f GB disk %.1f/%.1f GB GPUs=%d processes=%d slots=%+v", p.OS, p.CPUModel, p.CPUCores, p.CPUScore, s.CPUPercent, s.CPUUnknown, s.RAMFreeGB, p.RAMTotalGB, p.DiskFreeGB, p.DiskTotalGB, len(p.GPUs), len(s.TopProcesses), s.Slots)
	}
}

func TestHostTelemetryRepoPath(t *testing.T) {
	var disk, lease string
	w := NewWatchdog(WatchdogPolicy{}, WithCPUCount(4), WithProbes(
		func() (float64, float64, float64) { return 1, 1, 1 },
		func() (float64, float64) { return 16, 32 },
		func(path string) (float64, float64) { disk = path; return 50, 100 },
		func(path string) (int, int, map[string]string) { lease = path; return 1, 0, nil }))
	for _, path := range []string{t.TempDir(), t.TempDir()} {
		p, s := w.HostTelemetry(path)
		if disk != path || lease != path || p.DiskPath != path || s.DiskPath != path || s.ActiveLeases != 1 {
			t.Fatal("wrong repository", path, disk, lease, p, s)
		}
		if p.CPUModel != "" || p.CPUScore != 0 || s.CPUPercent != 25 || len(s.GPUs)+len(s.TopProcesses) != 0 {
			t.Fatal("real probes enabled", p, s)
		}
	}
}

func TestCommandAllowlist(t *testing.T) {
	for _, v := range []struct{ name, argv, want string }{
		{"npm", "npm\x00run\x00build\x00--token=abc\x00", "npm run build"},
		{"git", "git\x00status\x00", "git status"},
		{"go", "go\x00test", "go"},
		{"go", "git\x00status\x00", "go"},
		{"go", "go\x00--token\x00test\x00", "go"},
		{"node", "node\x00script\x00", "node"},
	} {
		if got := safeCommand(v.name, []byte(v.argv)); got != v.want {
			t.Error(got, v.want)
		}
	}
}

func TestVMStatUnknown(t *testing.T) {
	const header = "Mach Virtual Memory Statistics: (page size of 4096 bytes)\n"
	for _, data := range []string{"", header, header + "Pages free: abc.\nPages inactive: 12."} {
		if free, total := parseVMStat(gibBytes, data); free != 0 || total != 0 {
			t.Error(free, total)
		}
	}
	if free, total := parseVMStat(gibBytes, header+"Pages free: 65536.\nPages inactive: 65536."); free != 0.5 || total != 1 {
		t.Error(free, total)
	}
}
