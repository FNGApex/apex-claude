package swarm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHostTelemetryReadsPersistedLeasesWithoutMaintenance(t *testing.T) {
	t.Setenv("APEX_MACHINE_CONFIG", filepath.Join(t.TempDir(), "machine.json"))
	t.Setenv("APEX_LEASE_DIR", "leases")
	w := NewWatchdog(WatchdogPolicy{}, WithCPUCount(4), WithProbes(
		func() (float64, float64, float64) { return 1, 1, 1 },
		func() (float64, float64) { return 16, 32 },
		func(string) (float64, float64) { return 50, 100 }, nil))

	repo := t.TempDir()
	dir := filepath.Join(repo, "leases")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"leases.json":          `{"leases":[{"expires_at":1}],"waiters":[{},{}]}`,
		"lease-overrides.json": `{"paused":{"cpu":"maintenance"}}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, s := w.HostTelemetry(repo)
	if s.ActiveLeases != 1 || s.QueuedWaiters != 2 || s.PausedPools["cpu"] != "maintenance" {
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
	if s.ActiveLeases != 0 || s.QueuedWaiters != 0 || len(s.PausedPools) != 0 {
		t.Fatalf("lease data carried across repositories: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(other, "leases")); !os.IsNotExist(err) {
		t.Fatalf("expected absent lease directory, got %v", err)
	}
}
