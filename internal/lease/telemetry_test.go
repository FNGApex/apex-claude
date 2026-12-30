package lease

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTelemetryMatchesStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APEX_MACHINE_CONFIG", filepath.Join(dir, "machine.json"))
	t.Setenv("APEX_LEASE_DIR", dir)
	m := New(dir, nil, nil)
	m.RAMProbe = func() (float64, float64) { return 16, 32 }
	m.GPUProbe = func() *GPUStats { return nil }
	future := float64(time.Now().Add(time.Hour).Unix())
	const deadPID = 2147483647
	st := State{
		Leases: []Lease{
			{PID: os.Getpid(), ExpiresAt: future},
			{ExpiresAt: 1},
			{Managed: true, HeartbeatAt: 1, ExpiresAt: future},
			{PID: deadPID, ExpiresAt: future},
		},
		Waiters: []Waiter{{PID: os.Getpid()}, {PID: deadPID}},
	}
	if err := m.saveState(&st); err != nil {
		t.Fatal(err)
	}
	active, waiting, _, err := Telemetry("")
	if err != nil {
		t.Fatal(err)
	}
	report, err := m.Status()
	if err != nil {
		t.Fatal(err)
	}
	if report.ReapedNow != 3 || active != 1 || waiting != 1 || active != len(report.Active) || waiting != len(report.Waiters) {
		t.Fatalf("telemetry got %d active, %d waiting, Status returned %+v", active, waiting, report)
	}
}
