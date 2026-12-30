package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"apex/internal/swarm"
)

func TestFleetHostInfoOptionalReadings(t *testing.T) {
	for _, tc := range []struct {
		name, cpu, ram, disk           string
		unknown, knownSpace, available bool
	}{
		{"idle", `"cpuPercent":0,`, `"ramFreeGb":24,`, `"diskFreeGb":50,`, false, true, true},
		{"absent", "", "", "", true, false, false},
		{"null", `"cpuPercent":null,`, `"ramFreeGb":null,`, `"diskFreeGb":null,`, true, false, false},
		{"no CPU", "", `"ramFreeGb":24,`, `"diskFreeGb":50,`, true, true, false},
		{"null CPU", `"cpuPercent":null,`, `"ramFreeGb":24,`, `"diskFreeGb":50,`, true, true, false},
		{"no free space data", `"cpuPercent":0,`, "", "", false, false, false},
		{"full", `"cpuPercent":5,`, `"ramFreeGb":0,`, `"diskFreeGb":0,`, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"result":{"hardware":{%s"cpuCores":8,"diskTotalGb":80},
					"watchdog":{%s%s%s"ramTotalGb":32,"diskTotalGb":80}}}`, tc.disk, tc.cpu, tc.ram, tc.disk)
			}))
			defer srv.Close()
			s := &SwarmService{stateDir: t.TempDir(), sseCtx: t.Context(), client: swarm.NewClient(swarm.DaemonInfo{URL: srv.URL})}
			snapshot := s.GetFleetTelemetry()
			h := snapshot.Hosts[0]
			w := h.Watchdog
			if !h.Reachable || h.Hardware == nil || w == nil || w.CPUUnknown != tc.unknown {
				t.Fatalf("unexpected host: %+v watchdog: %+v", h, w)
			}
			if slices.ContainsFunc(w.Slots, func(o swarm.WorkloadSlotOffer) bool { return o.Available > 0 }) != tc.available {
				t.Fatalf("unexpected capacity: %+v", w.Slots)
			}
			data, err := json.Marshal(fleetForMCP(snapshot))
			if err != nil {
				t.Fatal(err)
			}
			if (w.RAMTotalGB > 0) != tc.knownSpace || (w.DiskTotalGB > 0) != tc.knownSpace || (h.Hardware.DiskTotalGB > 0) != tc.knownSpace ||
				strings.Contains(string(data), "cpuPercent") == tc.unknown || strings.Contains(string(data), "ramFreeGb") != tc.knownSpace || strings.Contains(string(data), "diskFreeGb") != tc.knownSpace {
				t.Fatalf("unexpected readings: %s", data)
			}
		})
	}
}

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

func TestFleetTelemetryAdvisoriesProjectionRedactionAndAutoRouteDisabled(t *testing.T) {
	freshTS := time.Now().UTC().Format(time.RFC3339)
	const secretToken = "SECRET-FLEET-TOKEN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/linux"):
			fmt.Fprintf(w, `{"result":{"hardware":{"os":"linux","shell":"bash","cpuCores":16,"cpuScore":140,"ramTotalGb":64,"diskTotalGb":500,"diskFreeGb":300},
				"watchdog":{"timestamp":%q,"cpuPercent":12,"ramTotalGb":64,"ramFreeGb":48,"diskTotalGb":500,"diskFreeGb":300}}}`, freshTS)
		default:
			fmt.Fprintf(w, `{"result":{"hardware":{"os":"windows","shell":"pwsh","cpuCores":8,"cpuScore":90,"ramTotalGb":32,"diskTotalGb":500,"diskFreeGb":250},
				"watchdog":{"timestamp":%q,"cpuPercent":88,"ramTotalGb":32,"ramFreeGb":16,"diskTotalGb":500,"diskFreeGb":250}}}`, freshTS)
		}
	}))
	defer srv.Close()

	s := &SwarmService{stateDir: t.TempDir(), sseCtx: t.Context(), client: swarm.NewClient(swarm.DaemonInfo{URL: srv.URL, Token: secretToken})}
	if err := s.updateSwarmHosts(func(d *swarmHostsDocument) bool {
		d.Hosts = []storedSwarmHost{{ID: "host-linux", Name: "Linux " + secretToken, URL: srv.URL + "/linux", Token: secretToken}}
		return true
	}); err != nil {
		t.Fatal(err)
	}

	snap := s.GetFleetTelemetry()
	if len(snap.Advisories) == 0 {
		t.Fatalf("expected advisories for busy Windows + idle Linux, got none (hosts=%+v)", snap.Hosts)
	}
	var foundWinLinux bool
	for _, a := range snap.Advisories {
		if a.Condition == "windows_busy_linux_idle" && a.TargetHostID == "host-linux" {
			foundWinLinux = true
		}
	}
	if !foundWinLinux {
		t.Fatalf("missing windows_busy_linux_idle targeting host-linux: %+v", snap.Advisories)
	}

	projected := fleetForMCP(snap)
	advList, ok := projected["advisories"].([]map[string]any)
	if !ok || len(advList) != len(snap.Advisories) {
		t.Fatalf("unexpected projected advisories: %#v", projected["advisories"])
	}
	allowed := map[string]bool{
		"key": true, "condition": true, "severity": true,
		"hostId": true, "hostName": true,
		"targetHostId": true, "targetHostName": true,
		"summary": true, "recommendation": true, "evidence": true,
	}
	for _, adv := range advList {
		for k := range adv {
			if !allowed[k] {
				t.Fatalf("unexpected projected advisory key %q in %#v", k, adv)
			}
		}
	}
	raw, err := json.Marshal(projected)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{secretToken, srv.URL} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("leaked secret %q in projected MCP output: %s", bad, raw)
		}
	}

	// Disabling auto-routing on host-linux must suppress host-linux as an offload target.
	if _, err := s.UpdateSwarmHostHardwarePrefs("host-linux", HostHardwarePrefs{AutoRouteDisabled: true}); err != nil {
		t.Fatal(err)
	}
	disabledSnap := s.GetFleetTelemetry()
	for _, a := range disabledSnap.Advisories {
		if a.TargetHostID == "host-linux" {
			t.Fatalf("autoRouteDisabled host suggested as target: %+v", a)
		}
	}

	// Empty advisories still project cleanly as a non-nil empty JSON array.
	emptyProjected := fleetForMCP(FleetTelemetrySnapshot{})
	emptyRaw, err := json.Marshal(emptyProjected)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(emptyRaw), `"advisories":[]`) {
		t.Fatalf("expected empty advisories array, got %s", emptyRaw)
	}
}
