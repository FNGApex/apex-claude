package swarm

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"apex/internal/lease"
)

func leaseTestWatchdog(t *testing.T) *Watchdog {
	t.Setenv("APEX_MACHINE_CONFIG", filepath.Join(t.TempDir(), "machine.json"))
	t.Setenv("APEX_LEASE_DIR", "leases")
	return NewWatchdog(WatchdogPolicy{}, WithCPUCount(4), WithProbes(
		func() (float64, float64, float64) { return 1, 1, 1 },
		func() (float64, float64) { return 16, 32 },
		func(string) (float64, float64) { return 50, 100 }, nil))
}

func TestHostTelemetryReadsPersistedLeasesWithoutMaintenance(t *testing.T) {
	w := leaseTestWatchdog(t)
	repo := t.TempDir()
	dir := filepath.Join(repo, "leases")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"leases.json":          fmt.Sprintf(`{"leases":[{"expires_at":1},{"expires_at":%d}],"waiters":[{},{"pid":%d}]}`, time.Now().Add(time.Hour).Unix(), os.Getpid()),
		"lease-overrides.json": `{"paused":{"cpu":"maintenance"}}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, s := w.HostTelemetry(repo)
	if s.LeasesUnknown || s.ActiveLeases != 1 || s.QueuedWaiters != 1 || s.PausedPools["cpu"] != "maintenance" {
		t.Fatalf("unexpected persisted counts or pauses: %+v", s)
	}
	for name, body := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != body {
			t.Fatalf("%s changed: %q, %v", name, got, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(files) {
		t.Fatalf("unexpected lease files: %v, %v", entries, err)
	}

	other := t.TempDir()
	_, s = w.HostTelemetry(other)
	if s.LeasesUnknown || s.ActiveLeases != 0 || s.QueuedWaiters != 0 || len(s.PausedPools) != 0 {
		t.Fatalf("lease data carried across repositories: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(other, "leases")); !os.IsNotExist(err) {
		t.Fatalf("expected absent lease directory, got %v", err)
	}
}

func TestHostTelemetryDuringLeaseLock(t *testing.T) {
	w := leaseTestWatchdog(t)
	repo := t.TempDir()
	dir := filepath.Join(repo, "leases")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lease-overrides.json"), []byte(`{"paused":{"cpu":"held"}}`), 0600); err != nil {
		t.Fatal(err)
	}

	// Heartbeat calls Now under the real lease lock. A missing ID avoids a write.
	m := lease.New(dir, nil, nil)
	called := false
	m.Now = func() time.Time {
		called = true
		start := time.Now()
		_, s := w.HostTelemetry(repo)
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("HostTelemetry delayed by lease lock: %v", elapsed)
		}
		if s.LeasesUnknown || s.PausedPools["cpu"] != "held" {
			t.Errorf("failed to read leases while locked: %+v", s)
		}
		return time.Now()
	}
	if _, err := m.Heartbeat("missing", 0); err != nil || !called {
		t.Fatalf("heartbeat lock callback called=%v err=%v", called, err)
	}
}

func TestHostTelemetryUnknownLeases(t *testing.T) {
	w := leaseTestWatchdog(t)
	for _, name := range []string{"leases.json", "lease-overrides.json"} {
		repo := t.TempDir()
		dir := filepath.Join(repo, "leases")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		_, s := w.HostTelemetry(repo)
		if !s.LeasesUnknown {
			t.Errorf("corrupt %s reported known lease counts", name)
		}
	}
}
