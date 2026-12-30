package shell

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"apex/internal/swarm"
)

func fleetTestProbes() []swarm.WatchdogOption {
	return []swarm.WatchdogOption{
		swarm.WithCPUCount(8),
		swarm.WithProbes(
			func() (float64, float64, float64) { return 1, 1, 1 },
			func() (float64, float64) { return 24, 32 },
			func(string) (float64, float64) { return 50, 80 },
			func(string) (int, int, map[string]string) { return 0, 0, nil },
		),
		swarm.WithHardwareProbes(
			func() swarm.HostHardwareProfile { return swarm.HostHardwareProfile{OS: "linux", CPUScore: 100} },
			func() ([]swarm.GPUInfo, []swarm.ProcessTelemetry) { return nil, nil },
		),
	}
}

func TestFleetParallelAndLastSeen(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		fmt.Fprint(w, `{"result":{}}`)
	}))
	defer srv.Close()
	s := &SwarmService{stateDir: t.TempDir(), sseCtx: t.Context(), client: swarm.NewClient(swarm.DaemonInfo{URL: srv.URL, Token: "private"})}
	if err := s.updateSwarmHosts(func(d *swarmHostsDocument) bool {
		d.Hosts = []storedSwarmHost{{ID: "paired", Name: "remote", URL: srv.URL, Token: "private"}}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	result := make(chan FleetTelemetrySnapshot, 1)
	go func() { result <- s.GetFleetTelemetry() }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("hosts did not start in parallel")
		}
	}
	close(release)
	before := (<-result).Hosts
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	after := s.fleetTelemetry(ctx).Hosts
	for i, h := range before {
		if !h.Reachable || h.LastSeenAt == "" || after[i].Reachable || after[i].LastSeenAt != h.LastSeenAt {
			t.Fatalf("before %+v after %+v", h, after[i])
		}
	}
}

func TestFleetPreferences(t *testing.T) {
	s := &SwarmService{stateDir: t.TempDir()}
	path := filepath.Join(s.stateDir, swarmHostsFile)
	for _, raw := range []string{"", `{"version":1}`, `{"version":1,"fleet":{"hosts":null}}`} {
		if raw != "" {
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
		}
		prefs, err := s.GetFleetPreferences()
		if err != nil || !prefs.PreferLinux || prefs.Hosts == nil {
			t.Fatalf("defaults %+v %v", prefs, err)
		}
	}
	if _, err := s.SetFleetPreferences(FleetPreferences{Hosts: map[string]HostHardwarePrefs{"local": {MaxAgentSlots: 2}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSwarmHostHardwarePrefs("remote", HostHardwarePrefs{CPUWeight: 1.2, Tags: []string{" dev ", "dev", ""}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSwarmHostHardwarePrefs("remote", HostHardwarePrefs{MaxCPUHeavySlots: -1}); err == nil {
		t.Fatal("accepted negative cap")
	}
	p, err := s.GetFleetPreferences()
	if err != nil || p.PreferLinux || p.Hosts["local"].MaxAgentSlots != 2 || p.Hosts["remote"].CPUWeight != 1.2 || !slices.Equal(p.Hosts["remote"].Tags, []string{"dev"}) {
		t.Fatalf("round trip %+v %v", p, err)
	}
}
