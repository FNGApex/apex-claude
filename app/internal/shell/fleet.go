package shell

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"apex/internal/swarm"
)

type FleetPreferences struct {
	PreferLinux bool                         `json:"preferLinux"`
	Hosts       map[string]HostHardwarePrefs `json:"hosts"`
}

type HostHardwarePrefs struct {
	Tags              []string `json:"tags,omitempty"`
	CPUWeight         float64  `json:"cpuWeight,omitempty"`
	MaxCPUHeavySlots  int      `json:"maxCpuHeavySlots,omitempty"`
	MaxAgentSlots     int      `json:"maxAgentSlots,omitempty"`
	AutoRouteDisabled bool     `json:"autoRouteDisabled,omitempty"`
}

func defaultFleetPreferences() FleetPreferences {
	return FleetPreferences{PreferLinux: true, Hosts: map[string]HostHardwarePrefs{}}
}

func (s *SwarmService) GetFleetPreferences() (FleetPreferences, error) {
	doc, err := readSwarmHosts(s.stateDir)
	if err != nil {
		return defaultFleetPreferences(), err
	}
	if doc.Fleet.Hosts == nil {
		doc.Fleet.Hosts = map[string]HostHardwarePrefs{}
	}
	return doc.Fleet, nil
}

func (s *SwarmService) SetFleetPreferences(prefs FleetPreferences) (FleetPreferences, error) {
	return s.editFleet(func(p *FleetPreferences) { *p = prefs })
}

func (s *SwarmService) UpdateSwarmHostHardwarePrefs(hostID string, prefs HostHardwarePrefs) (FleetPreferences, error) {
	return s.editFleet(func(p *FleetPreferences) {
		if p.Hosts == nil {
			p.Hosts = map[string]HostHardwarePrefs{}
		}
		p.Hosts[hostID] = prefs
	})
}

func (s *SwarmService) editFleet(change func(*FleetPreferences)) (FleetPreferences, error) {
	var result FleetPreferences
	var invalid error
	err := s.updateSwarmHosts(func(doc *swarmHostsDocument) bool {
		change(&doc.Fleet)
		result = defaultFleetPreferences()
		result.PreferLinux = doc.Fleet.PreferLinux
		for id, p := range doc.Fleet.Hosts {
			if strings.TrimSpace(id) == "" || p.CPUWeight < 0 || math.IsNaN(p.CPUWeight) || math.IsInf(p.CPUWeight, 0) || p.MaxCPUHeavySlots < 0 || p.MaxAgentSlots < 0 {
				invalid = errors.New("invalid host ID, CPU weight or slot limit")
				return false
			}
			var tags []string
			for _, tag := range p.Tags {
				if tag = strings.TrimSpace(tag); tag != "" && !slices.Contains(tags, tag) {
					tags = append(tags, tag)
				}
			}
			p.Tags = tags
			result.Hosts[id] = p
		}
		doc.Fleet = result
		return true
	})
	if err != nil {
		return FleetPreferences{}, err
	}
	if invalid != nil {
		return FleetPreferences{}, invalid
	}
	return result, nil
}

type FleetTelemetrySnapshot struct {
	Hosts []FleetHostTelemetry `json:"hosts"`
}

type FleetHostTelemetry struct {
	HostID     string                     `json:"hostId"`
	Name       string                     `json:"name"`
	Reachable  bool                       `json:"reachable"`
	LastSeenAt string                     `json:"lastSeenAt,omitempty"`
	Hardware   *swarm.HostHardwareProfile `json:"hardware,omitempty"`
	Watchdog   *swarm.HardwareSnapshot    `json:"watchdog,omitempty"`
}

// Even permitted fields may echo credentials from a remote RPC response.
func (h *FleetHostTelemetry) redact(clean func(string) string) {
	h.Name = clean(h.Name)
	h.HostID = clean(h.HostID)
	h.LastSeenAt = clean(h.LastSeenAt)
	cleanGPUs := func(gpus []swarm.GPUInfo) {
		for i := range gpus {
			g := &gpus[i]
			g.Name = clean(g.Name)
			g.DriverVersion = clean(g.DriverVersion)
			g.CUDAVersion = clean(g.CUDAVersion)
		}
	}
	if p := h.Hardware; p != nil {
		p.OS = clean(p.OS)
		p.Arch = clean(p.Arch)
		p.Shell = clean(p.Shell)
		p.CPUModel = clean(p.CPUModel)
		p.DiskPath = clean(p.DiskPath)
		for i, v := range p.Tags {
			p.Tags[i] = clean(v)
		}
		for i, v := range p.ReadyHarnesses {
			p.ReadyHarnesses[i] = clean(v)
		}
		cleanGPUs(p.GPUs)
	}
	if w := h.Watchdog; w != nil {
		w.Timestamp = clean(w.Timestamp)
		w.DiskPath = clean(w.DiskPath)
		w.PausedPools = nil
		w.Reasons = nil
		cleanGPUs(w.GPUs)
		for i := range w.TopProcesses {
			p := &w.TopProcesses[i]
			p.Name = clean(p.Name)
			p.Command = clean(p.Command)
		}
		for i := range w.Slots {
			w.Slots[i].Reason = clean(w.Slots[i].Reason)
		}
	}
}

func (s *SwarmService) GetFleetTelemetry() FleetTelemetrySnapshot {
	return s.fleetTelemetry(s.sseCtx)
}

// Read the registry directly. A telemetry query must never start a daemon,
// subscribe to events or update the pairing file.
func (s *SwarmService) fleetTelemetry(ctx context.Context) FleetTelemetrySnapshot {
	doc, err := readSwarmHosts(s.stateDir)
	if err != nil {
		doc = swarmHostsDocument{Fleet: defaultFleetPreferences()}
	}
	hosts := make([]FleetHostTelemetry, 1+len(doc.Hosts))
	hosts[0] = FleetHostTelemetry{HostID: localSwarmHostID, Name: localSwarmHostName}
	local := s.liveHostClient(localSwarmHostID)
	if info, err := swarm.ReadDaemonInfo(s.stateDir); err == nil {
		local = swarm.NewClient(info)
	}
	var secrets []string
	if local != nil && local.Info().Token != "" {
		secrets = append(secrets, local.Info().Token, "[redacted]")
	}
	for _, host := range doc.Hosts {
		secrets = append(secrets, strings.TrimSpace(host.Token), "[redacted]")
	}
	redact := strings.NewReplacer(secrets...).Replace
	var wg sync.WaitGroup
	for i := range hosts {
		client := local
		if i > 0 {
			h := doc.Hosts[i-1]
			hosts[i] = FleetHostTelemetry{HostID: h.ID, Name: h.Name, LastSeenAt: h.LastSeenAt}
			info, err := swarm.ResolveRemoteInfo(h.URL, h.Token)
			if err != nil {
				continue
			}
			client = swarm.NewClient(info)
		}
		row := &hosts[i]
		if seen, ok := s.hosts.fleetSeen.Load(row.HostID); ok && seen.(string) > row.LastSeenAt {
			row.LastSeenAt = seen.(string)
		}
		if client == nil {
			continue
		}
		wg.Go(func() {
			probe, cancel := context.WithTimeout(ctx, swarmHostProbeTimeout)
			defer cancel()
			info, err := client.PingInfo(probe)
			if err != nil {
				return
			}
			row.Reachable = true
			row.LastSeenAt = time.Now().UTC().Format(time.RFC3339)
			s.hosts.fleetSeen.Store(row.HostID, row.LastSeenAt)
			if info.Hardware == nil {
				return
			}
			p := doc.Fleet.Hosts[row.HostID]
			row.Hardware = info.Hardware
			for _, tag := range p.Tags {
				if !slices.Contains(row.Hardware.Tags, tag) {
					row.Hardware.Tags = append(row.Hardware.Tags, tag)
				}
			}
			if info.Watchdog != nil {
				row.Watchdog = info.Watchdog
				row.Watchdog.Slots = swarm.ComputeWorkloadSlots(*row.Hardware, *row.Watchdog, swarm.WorkloadOverrides{
					PreferLinux: doc.Fleet.PreferLinux, Tags: p.Tags, CPUWeight: p.CPUWeight, MaxCPUHeavySlots: p.MaxCPUHeavySlots, MaxAgentSlots: p.MaxAgentSlots, AutoRouteDisabled: p.AutoRouteDisabled,
				})
			}
		})
	}
	wg.Wait()
	for i := range hosts {
		hosts[i].redact(redact)
	}
	return FleetTelemetrySnapshot{Hosts: hosts}
}
