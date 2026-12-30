package lease

import (
	"path/filepath"
	"testing"
	"time"
)

func TestTelemetryDuringLeaseLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APEX_MACHINE_CONFIG", filepath.Join(dir, "machine.json"))
	t.Setenv("APEX_LEASE_DIR", dir)
	m := New(dir, nil, nil)
	if err := m.saveState(&State{Leases: []Lease{{ExpiresAt: 1}}, Waiters: []Waiter{{}}}); err != nil {
		t.Fatal(err)
	}
	if err := m.saveOverrides(Overrides{Paused: map[string]string{"cpu": "maintenance"}}); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireFileLock(m.lockPath(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	start := time.Now()
	active, waiting, paused := Telemetry("")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("telemetry delayed by lease lock: %v", elapsed)
	}
	if active != 1 || waiting != 1 || paused["cpu"] != "maintenance" {
		t.Fatalf("unexpected telemetry while locked: %d %d %v", active, waiting, paused)
	}
}
