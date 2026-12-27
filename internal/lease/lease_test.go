package lease

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/internal/config"
	"apex/internal/exit"
)

func testSleepCmd(seconds int) []string {
	if runtime.GOOS == "windows" {
		return []string{"pwsh", "-NoProfile", "-Command", fmt.Sprintf("Start-Sleep -Seconds %d", seconds)}
	}
	return []string{"sh", "-c", fmt.Sprintf("sleep %d", seconds)}
}

func newTestManager(t *testing.T, pools map[string]config.LeasePoolConfig) *Manager {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "leases")
	repoCfg := &config.Config{
		Version: config.CurrentVersion,
		Leases:  &config.LeasesConfig{Pools: pools},
	}
	m := New(dir, repoCfg, nil)
	m.RAMProbe = func() (float64, float64) { return 64.0, 64.0 }
	m.GPUProbe = func() *GPUStats { return &GPUStats{VRAMFreeMB: 12000, VRAMUsedMB: 4000, VRAMTotalMB: 16000, UtilPct: 10, TempC: 45} }
	return m
}

func TestHeartbeatExtendsTTLAndBlocksSecondHolder(t *testing.T) {
	m := newTestManager(t, map[string]config.LeasePoolConfig{
		"serial": {Max: 1, DefaultTTLSec: 2, MaxRuntimeSec: 30, MinFreeRAMGB: 0, MinFreeVRAMMB: 0},
	})
	firstDone := make(chan time.Time, 1)
	secondStart := make(chan time.Time, 1)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var stderr bytes.Buffer
		rc, err := m.Run(RunOpts{
			Pool:        "serial",
			Owner:       "job1",
			TTLSec:      2,
			WaitTimeout: 15 * time.Second,
			Cmd:         testSleepCmd(4),
			Stderr:      &stderr,
		})
		if err != nil || rc != 0 {
			t.Errorf("job1 failed: rc=%d err=%v stderr=%s", rc, err, stderr.String())
		}
		firstDone <- time.Now()
	}()

	// Wait until job1 holds the lease before starting job2.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := m.Status()
		if err == nil && len(st.Active) == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		l, err := m.Acquire(AcquireOpts{
			Pool:        "serial",
			Owner:       "job2",
			TTLSec:      5,
			PID:         os.Getpid(),
			WaitTimeout: 15 * time.Second,
		})
		if err != nil {
			t.Errorf("job2 acquire failed: %v", err)
			return
		}
		secondStart <- time.Now()
		_, _ = m.Release(l.ID)
	}()
	wg.Wait()

	t1 := <-firstDone
	t2 := <-secondStart
	if t2.Before(t1.Add(-500 * time.Millisecond)) {
		t.Fatalf("job2 started (%v) before job1 ended (%v); TTL heartbeat failed to hold slot", t2, t1)
	}
	st, err := m.Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range st.RecentHistory {
		if strings.Contains(ev.Event, "reaped:ttl_expired") {
			t.Fatalf("unexpected ttl_expired in history: %+v", st.RecentHistory)
		}
	}
}

func TestCapacityCheckedBeforeGPUProbeAndOverrides(t *testing.T) {
	var gpuCalls atomic.Int32
	m := newTestManager(t, map[string]config.LeasePoolConfig{
		"gpu": {Max: 1, DefaultTTLSec: 60, MaxRuntimeSec: 600, MinFreeRAMGB: 0, MinFreeVRAMMB: 2000},
	})
	m.GPUProbe = func() *GPUStats {
		gpuCalls.Add(1)
		return &GPUStats{VRAMFreeMB: 8000, VRAMUsedMB: 8000, VRAMTotalMB: 16000}
	}

	l1, err := m.Acquire(AcquireOpts{Pool: "gpu", Owner: "holder", PID: os.Getpid(), WaitTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("acquire l1: %v", err)
	}
	if gpuCalls.Load() != 1 {
		t.Fatalf("expected 1 GPU probe for l1, got %d", gpuCalls.Load())
	}

	// Pool is full -> second waiter must NOT invoke nvidia-smi before timing out.
	_, err = m.Acquire(AcquireOpts{Pool: "gpu", Owner: "waiter", PID: os.Getpid(), WaitTimeout: 400 * time.Millisecond})
	if err == nil {
		t.Fatalf("expected timeout when gpu pool is full")
	}
	if gpuCalls.Load() != 1 {
		t.Fatalf("GPU probe ran while pool was full: calls=%d, want 1", gpuCalls.Load())
	}
	_, _ = m.Release(l1.ID)

	// SetLimit can explicitly lower min_free_vram_mb to 0 (disabling GPU probe).
	zero := 0
	pc, err := m.SetLimit("gpu", 2, &zero, nil)
	if err != nil || pc.Max != 2 || pc.MinFreeVRAMMB != 0 {
		t.Fatalf("SetLimit = (%+v, %v)", pc, err)
	}
	l2, err := m.Acquire(AcquireOpts{Pool: "gpu", Owner: "no-vram", PID: os.Getpid(), WaitTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if gpuCalls.Load() != 1 {
		t.Fatalf("expected no GPU probe after min_free_vram=0, got %d", gpuCalls.Load())
	}
	_, _ = m.Release(l2.ID)
}

func TestMaxRuntimeKillsProcessTreeAndLogsEvent(t *testing.T) {
	m := newTestManager(t, map[string]config.LeasePoolConfig{
		"cpu_heavy": {Max: 2, DefaultTTLSec: 60, MaxRuntimeSec: 60, MinFreeRAMGB: 0},
	})
	var stderr bytes.Buffer
	start := time.Now()
	rc, err := m.Run(RunOpts{
		Pool:          "cpu_heavy",
		Owner:         "hang",
		MaxRuntimeSec: 1,
		Cmd:           testSleepCmd(20),
		Stderr:        &stderr,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if rc != 124 {
		t.Fatalf("rc = %d, want 124 (stderr: %s)", rc, stderr.String())
	}
	if elapsed > 12*time.Second {
		t.Fatalf("max-runtime took too long (%v)", elapsed)
	}
	st, err := m.Status()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Active) != 0 {
		t.Fatalf("lease was not released after overrun kill: %+v", st.Active)
	}
	found := false
	for _, ev := range st.RecentHistory {
		if strings.HasPrefix(ev.Event, "overrun_killed(") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing overrun_killed in history: %+v", st.RecentHistory)
	}
}

func TestFailClosedCorruptStateAndDeadPIDReap(t *testing.T) {
	m := newTestManager(t, map[string]config.LeasePoolConfig{
		"cpu_heavy": {Max: 1, DefaultTTLSec: 60},
	})
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Corrupt JSON must fail closed (exit.Corrupt) and NOT be overwritten with empty state.
	if err := os.WriteFile(m.statePath(), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Status(); !errors.Is(err, exit.Corrupt) {
		t.Fatalf("Status on corrupt state: err = %v, want exit.Corrupt", err)
	}
	if raw, _ := os.ReadFile(m.statePath()); string(raw) != "{corrupt" {
		t.Fatalf("corrupt state file was mutated: %q", string(raw))
	}
	_ = os.Remove(m.statePath())

	// Dead holder & PID-recycled waiter auto-reap cleanly.
	m.AliveCheck = func(pid int, expectedStart int64) bool {
		if pid == 424242 || expectedStart == 999 {
			return false
		}
		return true
	}
	now := m.nowSec()
	if err := m.saveState(&State{
		Leases:  []Lease{{ID: "dead-1", Pool: "cpu_heavy", Owner: "ghost", PID: 424242, AcquiredAt: now - 10, HeartbeatAt: now - 5, ExpiresAt: now + 300}},
		Waiters: []Waiter{{ID: "w-1", Pool: "cpu_heavy", Owner: "recycled", PID: os.Getpid(), PIDStartTime: 999, CreatedAt: now - 5}},
		History: []HistoryEvent{},
	}); err != nil {
		t.Fatal(err)
	}
	// Stale .tmp file >5m old is cleaned by Reap.
	staleTmp := filepath.Join(m.Dir, "leases.json.123.abcd.tmp")
	if err := os.WriteFile(staleTmp, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(staleTmp, old, old)

	reaped, tmpRemoved, err := m.Reap()
	if err != nil || reaped != 1 || tmpRemoved != 1 {
		t.Fatalf("Reap = (%d, %d, %v), want (1, 1, nil)", reaped, tmpRemoved, err)
	}
	l, err := m.Acquire(AcquireOpts{Pool: "cpu_heavy", Owner: "fresh", PID: os.Getpid(), WaitTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Acquire after reap failed: %v", err)
	}
	_, _ = m.Release(l.ID)

	// Confirm zero orphaned .tmp files remain.
	ents, _ := os.ReadDir(m.Dir)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("orphaned tmp file left behind: %s", e.Name())
		}
	}
}

func TestScratchEnvInjectionAndUVOptIn(t *testing.T) {
	scratch := t.TempDir()
	mc := &config.MachineConfig{
		Version:              config.CurrentVersion,
		ScratchDir:           scratch,
		ScratchEnv:           map[string]string{"OPTIX_CACHE_PATH": "optix-cache"},
		EnableUVCacheScratch: false,
	}
	m := New(filepath.Join(t.TempDir(), "leases"), nil, mc)
	t.Setenv("APEX_SCRATCH_DIR", "")

	env := m.buildChildEnv([]string{"PATH=/bin", "TMP=/old"})
	kv := map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		kv[k] = v
	}
	if kv["TMP"] != filepath.Join(scratch, "tmp") || kv["OPTIX_CACHE_PATH"] != filepath.Join(scratch, "optix-cache") {
		t.Fatalf("scratch env mismatch: %+v", kv)
	}
	if _, hasUV := kv["UV_CACHE_DIR"]; hasUV {
		t.Fatalf("UV_CACHE_DIR should be omitted unless EnableUVCacheScratch is true")
	}

	mc.EnableUVCacheScratch = true
	env2 := m.buildChildEnv([]string{"PATH=/bin"})
	foundUV := false
	for _, e := range env2 {
		if e == "UV_CACHE_DIR="+filepath.Join(scratch, "uv-cache") {
			foundUV = true
		}
	}
	if !foundUV {
		t.Fatalf("expected UV_CACHE_DIR when EnableUVCacheScratch=true: %v", env2)
	}
}
