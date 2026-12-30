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
	Hosts      []FleetHostTelemetry  `json:"hosts"`
	Advisories []swarm.FleetAdvisory `json:"advisories,omitempty"`
}

type FleetHostTelemetry struct {
	HostID     string                     `json:"hostId"`
	Name       string                     `json:"name"`
	Reachable  bool                       `json:"reachable"`
	LastSeenAt string                     `json:"lastSeenAt,omitempty"`
	Hardware   *swarm.HostHardwareProfile `json:"hardware,omitempty"`
	Watchdog   *swarm.HardwareSnapshot    `json:"watchdog,omitempty"`
}

type hostInfoRedactor func(string) string

// Include live clients as well as discovery files: a pairing may be new,
// rotated, or absent from the current registry.
func (s *SwarmService) hostInfoRedactor(doc swarmHostsDocument, client *swarm.Client, discovery swarm.DaemonInfo) hostInfoRedactor {
	var secrets []string
	add := func(info swarm.DaemonInfo) {
		for _, v := range []string{
			strings.TrimSpace(info.Token),
			strings.TrimRight(strings.TrimSpace(info.URL), "/"),
			strings.TrimRight(strings.TrimSpace(info.AdvertiseURL), "/"),
		} {
			if v != "" {
				secrets = append(secrets, v)
			}
		}
	}
	add(discovery)
	if client != nil {
		add(client.Info())
	}
	if local := s.liveHostClient(localSwarmHostID); local != nil && local != client {
		add(local.Info())
	}
	s.hosts.mu.Lock()
	for _, h := range s.hosts.list {
		add(h.client.Info())
	}
	s.hosts.mu.Unlock()
	for _, h := range doc.Hosts {
		add(swarm.DaemonInfo{URL: h.URL, Token: h.Token})
		if base, err := swarm.ValidateHostURL(h.URL); err == nil && base != h.URL {
			add(swarm.DaemonInfo{URL: base})
		}
	}
	// Drop the entire field so overlapping credentials cannot leak fragments.
	return func(value string) string {
		for _, secret := range secrets {
			if strings.Contains(value, secret) {
				return "[redacted]"
			}
		}
		return value
	}
}

// All shell host.info calls, including legacy ping fallback, pass through
// this boundary before any result is cached, published or returned.
func (clean hostInfoRedactor) pingInfo(ctx context.Context, client *swarm.Client) (swarm.HostInfo, error) {
	h, err := client.PingInfo(ctx)
	if err != nil {
		err = swarmHostError(err)
		if msg := clean(err.Error()); msg != err.Error() {
			err = &redactedSwarmError{message: msg, cause: err}
		}
		return swarm.HostInfo{}, err
	}
	h.Version = clean(h.Version)
	h.HostName = clean(h.HostName)
	h.OS = clean(h.OS)
	h.Arch = clean(h.Arch)
	h.URL = clean(h.URL)
	h.AdvertiseURL = clean(h.AdvertiseURL)
	h.ListenAddr = clean(h.ListenAddr)
	h.NetworkMode = clean(h.NetworkMode)
	h.StartedAt = clean(h.StartedAt)
	h.DefaultRepoPath = clean(h.DefaultRepoPath)
	for i, v := range h.Capabilities {
		h.Capabilities[i] = clean(v)
	}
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
		if len(w.PausedPools) > 0 {
			pools := make(map[string]string, len(w.PausedPools))
			for k, v := range w.PausedPools {
				pools[clean(k)] = clean(v)
			}
			w.PausedPools = pools
		}
		for i, v := range w.Reasons {
			w.Reasons[i] = clean(v)
		}
		cleanGPUs(w.GPUs)
		w.TopProcesses = swarm.ProjectProcesses(w.TopProcesses)
		for i := range w.TopProcesses {
			p := &w.TopProcesses[i]
			if clean(p.Name) != p.Name {
				p.Name = "process"
			}
		}
		for i := range w.Slots {
			slot := &w.Slots[i]
			slot.Class = swarm.WorkloadClass(clean(string(slot.Class)))
			slot.Pressure = clean(slot.Pressure)
			slot.Reason = clean(slot.Reason)
		}
	}
	return h, nil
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
	discovery, err := swarm.ReadDaemonInfo(s.stateDir)
	redact := s.hostInfoRedactor(doc, local, discovery)
	if err == nil {
		local = swarm.NewClient(discovery)
	}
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
			info, err := redact.pingInfo(probe, client)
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
				tag = redact(tag)
				if !slices.Contains(row.Hardware.Tags, tag) {
					row.Hardware.Tags = append(row.Hardware.Tags, tag)
				}
			}
			if info.Watchdog != nil {
				row.Watchdog = info.Watchdog
				row.Watchdog.PausedPools = nil
				row.Watchdog.Reasons = nil
				row.Watchdog.Slots = swarm.ComputeWorkloadSlots(*row.Hardware, *row.Watchdog, swarm.WorkloadOverrides{
					PreferLinux: doc.Fleet.PreferLinux, Tags: p.Tags, CPUWeight: p.CPUWeight, MaxCPUHeavySlots: p.MaxCPUHeavySlots, MaxAgentSlots: p.MaxAgentSlots, AutoRouteDisabled: p.AutoRouteDisabled,
				})
			}
		})
	}
	wg.Wait()
	alertHosts := make([]swarm.FleetAlertHost, len(hosts))
	for i := range hosts {
		h := &hosts[i]
		autoRouteDisabled := doc.Fleet.Hosts[h.HostID].AutoRouteDisabled
		h.Name = redact(h.Name)
		h.HostID = redact(h.HostID)
		h.LastSeenAt = redact(h.LastSeenAt)
		alertHosts[i] = swarm.FleetAlertHost{
			HostID:            h.HostID,
			Name:              h.Name,
			Reachable:         h.Reachable,
			LastSeenAt:        h.LastSeenAt,
			AutoRouteDisabled: autoRouteDisabled,
			Hardware:          h.Hardware,
			Watchdog:          h.Watchdog,
		}
	}
	advisories := swarm.AnalyzeFleetAdvisories(alertHosts, time.Now().UTC())
	for i := range advisories {
		a := &advisories[i]
		a.Key = redact(a.Key)
		a.Condition = redact(a.Condition)
		a.Severity = redact(a.Severity)
		a.HostID = redact(a.HostID)
		a.HostName = redact(a.HostName)
		a.TargetHostID = redact(a.TargetHostID)
		a.TargetHostName = redact(a.TargetHostName)
		a.Summary = redact(a.Summary)
		a.Recommendation = redact(a.Recommendation)
		for j, ev := range a.Evidence {
			a.Evidence[j] = redact(ev)
		}
	}
	return FleetTelemetrySnapshot{Hosts: hosts, Advisories: advisories}
}
