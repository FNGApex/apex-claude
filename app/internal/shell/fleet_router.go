package shell

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"apex/internal/swarm"
)

var (
	fleetRemoteCreateTimeout = swarmHostPowerTimeout
	fleetRemoteProbeTimeout  = swarmHostProbeTimeout
)

// SelectFleetHost deterministically chooses the best local or paired host for req
// using live fleet telemetry and saved fleet preferences.
func (s *SwarmService) SelectFleetHost(req swarm.PlacementRequest) (swarm.PlacementDecision, error) {
	return s.selectFleetHost(s.serviceCtx(), req)
}

func (s *SwarmService) selectFleetHost(ctx context.Context, req swarm.PlacementRequest) (swarm.PlacementDecision, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req.WorkloadClass = swarm.WorkloadClass(strings.TrimSpace(string(req.WorkloadClass)))
	if req.WorkloadClass != "" && !swarm.ValidWorkloadClass(req.WorkloadClass) {
		return swarm.PlacementDecision{}, errors.New("unsupported workload class")
	}
	if math.IsNaN(req.MinRAMFreeGB) || math.IsInf(req.MinRAMFreeGB, 0) || req.MinRAMFreeGB < 0 {
		return swarm.PlacementDecision{}, errors.New("minRamFreeGb must not be negative")
	}
	if req.MinVRAMFreeMB < 0 {
		return swarm.PlacementDecision{}, errors.New("minVramFreeMb must not be negative")
	}

	doc, docErr := readSwarmHosts(s.stateDir)
	if docErr != nil {
		doc = swarmHostsDocument{Fleet: defaultFleetPreferences()}
	}
	prefs, prefErr := s.GetFleetPreferences()
	if prefErr != nil {
		prefs = defaultFleetPreferences()
	}
	redact := s.currentHostInfoRedactor(doc)
	snap := s.fleetTelemetry(ctx)
	candidates := fleetCandidatesFromTelemetry(snap, nil)
	decision := swarm.SelectFleetHost(candidates, toSchedulerPrefs(prefs), req)
	return redactPlacementDecision(decision, redact), nil
}

func (s *SwarmService) currentRedactor() hostInfoRedactor {
	doc, err := readSwarmHosts(s.stateDir)
	if err != nil {
		doc = swarmHostsDocument{Fleet: defaultFleetPreferences()}
	}
	return s.currentHostInfoRedactor(doc)
}

func (s *SwarmService) currentHostInfoRedactor(doc swarmHostsDocument) hostInfoRedactor {
	local := s.liveHostClient(localSwarmHostID)
	discovery, _ := swarm.ReadDaemonInfo(s.stateDir)
	return s.hostInfoRedactor(doc, local, discovery)
}

func toSchedulerPrefs(prefs FleetPreferences) swarm.FleetSchedulerPreferences {
	hosts := make(map[string]swarm.FleetHostPreferences, len(prefs.Hosts))
	for id, p := range prefs.Hosts {
		hosts[id] = swarm.FleetHostPreferences{
			Tags:              slices.Clone(p.Tags),
			CPUWeight:         p.CPUWeight,
			MaxCPUHeavySlots:  p.MaxCPUHeavySlots,
			MaxAgentSlots:     p.MaxAgentSlots,
			AutoRouteDisabled: p.AutoRouteDisabled,
		}
	}
	return swarm.FleetSchedulerPreferences{
		PreferLinux: prefs.PreferLinux,
		Hosts:       hosts,
	}
}

func fleetCandidatesFromTelemetry(snap FleetTelemetrySnapshot, preRejects map[string]string) []swarm.FleetHostCandidate {
	out := make([]swarm.FleetHostCandidate, 0, len(snap.Hosts))
	for _, h := range snap.Hosts {
		out = append(out, swarm.FleetHostCandidate{
			HostID:          h.HostID,
			Name:            h.Name,
			IsLocal:         h.HostID == localSwarmHostID,
			Reachable:       h.Reachable,
			Hardware:        h.Hardware,
			Watchdog:        h.Watchdog,
			PreRejectReason: preRejects[h.HostID],
		})
	}
	return out
}

func redactPlacementDecision(decision swarm.PlacementDecision, redact hostInfoRedactor) swarm.PlacementDecision {
	if redact == nil {
		return decision
	}
	decision.SelectedHostID = redact(decision.SelectedHostID)
	decision.SelectedHostName = redact(decision.SelectedHostName)
	decision.Reason = redact(decision.Reason)
	if len(decision.Candidates) > 0 {
		cands := make([]swarm.PlacementCandidate, len(decision.Candidates))
		for i, c := range decision.Candidates {
			c.HostID = redact(c.HostID)
			c.Name = redact(c.Name)
			c.RejectReason = redact(c.RejectReason)
			cands[i] = c
		}
		decision.Candidates = cands
	}
	return decision
}

func (s *SwarmService) createSwarmAuto(ctx context.Context, req CreateSwarmRequest) (swarm.SwarmSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return swarm.SwarmSnapshot{}, errors.New("swarm title is required")
	}
	wl := swarm.WorkloadClass(strings.TrimSpace(req.WorkloadClass))
	if wl != "" && !swarm.ValidWorkloadClass(wl) {
		return swarm.SwarmSnapshot{}, errors.New("unsupported workload class")
	}
	if id := strings.TrimSpace(req.SwarmID); id != "" && !swarm.IsSafeSwarmID(id) {
		return swarm.SwarmSnapshot{}, errors.New("invalid swarmId")
	}

	doc, docErr := readSwarmHosts(s.stateDir)
	if docErr != nil {
		doc = swarmHostsDocument{Fleet: defaultFleetPreferences()}
	}
	prefs, prefErr := s.GetFleetPreferences()
	if prefErr != nil {
		prefs = defaultFleetPreferences()
	}
	redact := s.currentHostInfoRedactor(doc)
	snap := s.fleetTelemetry(ctx)

	storedByID := make(map[string]storedSwarmHost, len(doc.Hosts))
	for _, h := range doc.Hosts {
		storedByID[h.ID] = h
	}

	var (
		hasLocalRepo bool
		localRepo    string
		localInfo    swarm.GitRepoInfo
	)
	if len(req.RepoPaths) > 0 {
		if p := strings.TrimSpace(req.RepoPaths[0]); p != "" {
			hasLocalRepo = true
			localRepo = p
		}
	}

	preRejects := make(map[string]string)
	verifiedRemoteRepo := make(map[string]string)
	remoteRepoInfos := make(map[string]swarm.GitRepoInfo)

	if hasLocalRepo {
		info, err := s.GetLocalRepoInfo(ctx, localRepo)
		if err != nil || len(info.RootCommits) == 0 {
			for _, h := range snap.Hosts {
				if h.HostID != localSwarmHostID {
					preRejects[h.HostID] = "cannot verify local repository identity"
				}
			}
		} else {
			localInfo = info
			var (
				mu sync.Mutex
				wg sync.WaitGroup
			)
			for _, h := range snap.Hosts {
				if h.HostID == localSwarmHostID || !h.Reachable {
					continue
				}
				hostID := h.HostID
				stored, hasStored := storedByID[hostID]
				wg.Go(func() {
					probeCtx, cancel := context.WithTimeout(ctx, fleetRemoteProbeTimeout)
					defer cancel()

					client := s.remoteProbeClient(hostID, stored, hasStored)
					if client == nil {
						mu.Lock()
						preRejects[hostID] = "host cannot verify repository identity"
						mu.Unlock()
						return
					}

					remoteRepoPath := strings.TrimSpace(stored.DefaultRepoPath)
					if remoteRepoPath == "" {
						remoteRepoPath = s.cachedHostDefaultRepoPath(hostID)
					}
					if remoteRepoPath == "" {
						if hostInfo, hErr := redact.pingInfo(probeCtx, client); hErr == nil {
							if rp := strings.TrimSpace(hostInfo.DefaultRepoPath); rp != "" && rp != "[redacted]" {
								remoteRepoPath = rp
							}
						}
					}
					if remoteRepoPath == "" {
						mu.Lock()
						preRejects[hostID] = "no configured repository path on host"
						mu.Unlock()
						return
					}

					rInfo, rErr := queryHostRepoInfo(probeCtx, client, redact, remoteRepoPath)
					if rErr != nil {
						mu.Lock()
						preRejects[hostID] = "host cannot verify repository identity"
						mu.Unlock()
						return
					}
					if !hasCommonRootCommit(localInfo.RootCommits, rInfo.RootCommits) {
						mu.Lock()
						preRejects[hostID] = "host repository does not match local repository"
						mu.Unlock()
						return
					}
					resolvedRepo := strings.TrimSpace(rInfo.RepoPath)
					if resolvedRepo == "" || resolvedRepo == "[redacted]" {
						resolvedRepo = remoteRepoPath
					}
					mu.Lock()
					verifiedRemoteRepo[hostID] = resolvedRepo
					remoteRepoInfos[hostID] = rInfo
					mu.Unlock()
				})
			}
			wg.Wait()
		}
	}

	placementReq := swarm.PlacementRequest{
		WorkloadClass:   wl,
		RequiredHarness: strings.TrimSpace(req.PreferredHarness),
	}
	candidates := fleetCandidatesFromTelemetry(snap, preRejects)
	decision := redactPlacementDecision(
		swarm.SelectFleetHost(candidates, toSchedulerPrefs(prefs), placementReq),
		redact,
	)

	if decision.SelectedHostID == "" {
		return swarm.SwarmSnapshot{}, formatNoEligibleHostError(decision, redact)
	}

	if decision.SelectedHostID == localSwarmHostID {
		placement := &swarm.SwarmPlacementInfo{
			HostPolicy:       "auto",
			SelectedHostID:   localSwarmHostID,
			SelectedHostName: decision.SelectedHostName,
			WorkloadClass:    decision.WorkloadClass,
			Score:            decision.Score,
			Reason:           decision.Reason,
			FallbackUsed:     decision.FallbackUsed,
			LocalHeadCommit:  localInfo.HeadCommit,
		}
		return s.createLocalSwarm(req, placement)
	}

	hostID := decision.SelectedHostID
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return swarm.SwarmSnapshot{}, redactFleetGitError(err, redact)
	}

	remoteReq := CreateSwarmRequest{
		SwarmID:          strings.TrimSpace(req.SwarmID),
		Title:            title,
		RootThreadID:     "", // thread IDs are per machine
		PreferredHarness: strings.TrimSpace(req.PreferredHarness),
	}
	if hasLocalRepo {
		remoteReq.RepoPaths = []string{verifiedRemoteRepo[hostID]}
	}
	if remoteReq.SwarmID == "" {
		remoteReq.SwarmID = newAutoSwarmID()
	}

	createCtx, createCancel := context.WithTimeout(ctx, fleetRemoteCreateTimeout)
	var created swarm.SwarmSnapshot
	createErr := client.Call(createCtx, "swarm.create", createSwarmParams(remoteReq), &created)
	createCancel()
	if createErr != nil {
		if isAmbiguousRemoteCreateError(createErr) {
			probeCtx, probeCancel := context.WithTimeout(ctx, fleetRemoteProbeTimeout)
			var recovered swarm.SwarmSnapshot
			probeErr := client.Call(probeCtx, "swarm.get", map[string]any{"swarmId": remoteReq.SwarmID}, &recovered)
			probeCancel()
			if probeErr == nil && recovered.SwarmID != "" {
				created = recovered
			} else {
				return swarm.SwarmSnapshot{}, errors.New("remote swarm creation timed out or failed ambiguously; refusing local fallback to avoid duplicate swarm")
			}
		} else {
			return swarm.SwarmSnapshot{}, redactFleetGitError(hostCallError(createErr, client), redact)
		}
	}

	if created.SwarmID != "" {
		s.recordSwarmHost(created.SwarmID, hostID)
		if rt := strings.TrimSpace(req.RootThreadID); rt != "" {
			s.mu.Lock()
			if s.roots == nil {
				s.roots = make(map[string]string)
			}
			s.roots[created.SwarmID] = rt
			s.mu.Unlock()
		}
	}

	remoteInfo := remoteRepoInfos[hostID]
	remoteHead := strings.TrimSpace(remoteInfo.HeadCommit)
	if remoteHead == "" {
		remoteHead = "unknown"
	}
	localHead := strings.TrimSpace(localInfo.HeadCommit)
	var commitsMatch *bool
	var syncNote string
	if localHead != "" && remoteHead != "" && remoteHead != "unknown" {
		match := strings.EqualFold(localHead, remoteHead)
		commitsMatch = &match
		if match {
			syncNote = "Remote repository HEAD matches local HEAD. Local commits are not pushed or bundled automatically during placement."
		} else {
			syncNote = fmt.Sprintf("Remote repository HEAD (%s) differs from local HEAD (%s). Local commits are not pushed or bundled automatically during placement.",
				shortCommitSHA(remoteHead), shortCommitSHA(localHead))
		}
	} else {
		syncNote = "Remote repository HEAD is unknown or not compared with local HEAD. Local commits are not pushed or bundled automatically during placement."
	}

	created.Placement = &swarm.SwarmPlacementInfo{
		HostPolicy:       "auto",
		SelectedHostID:   hostID,
		SelectedHostName: decision.SelectedHostName,
		WorkloadClass:    decision.WorkloadClass,
		Score:            decision.Score,
		Reason:           decision.Reason,
		FallbackUsed:     decision.FallbackUsed,
		RemoteHeadCommit: redact(remoteHead),
		RemoteBranch:     redact(strings.TrimSpace(remoteInfo.HeadBranch)),
		LocalHeadCommit:  redact(localHead),
		CommitsMatch:     commitsMatch,
		RepoSyncNote:     redact(syncNote),
	}

	s.tagSnapshot(&created, hostID)
	if created.SwarmID != "" {
		s.emit(EventSwarmChanged, created)
	}
	return created, nil
}

func (s *SwarmService) remoteProbeClient(hostID string, stored storedSwarmHost, hasStored bool) *swarm.Client {
	if client := s.liveHostClient(hostID); client != nil {
		return client
	}
	if !hasStored {
		return nil
	}
	info, err := swarm.ResolveRemoteInfo(stored.URL, stored.Token)
	if err != nil {
		return nil
	}
	return swarm.NewClient(info)
}

func (s *SwarmService) cachedHostDefaultRepoPath(hostID string) string {
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	if h := s.hosts.findLocked(hostID); h != nil {
		if rp := strings.TrimSpace(h.stored.DefaultRepoPath); rp != "" {
			return rp
		}
		if h.info != nil {
			if rp := strings.TrimSpace(h.info.DefaultRepoPath); rp != "" && rp != "[redacted]" {
				return rp
			}
		}
	}
	return ""
}

func queryHostRepoInfo(ctx context.Context, client *swarm.Client, redact hostInfoRedactor, remoteRepoPath string) (swarm.GitRepoInfo, error) {
	params := map[string]any{}
	if p := strings.TrimSpace(remoteRepoPath); p != "" {
		params["repoPath"] = p
	}
	var info swarm.GitRepoInfo
	if err := client.Call(ctx, "repo.info", params, &info); err != nil {
		return swarm.GitRepoInfo{}, redactFleetGitError(hostCallError(err, client), redact)
	}
	if redact != nil {
		info.RepoPath = redact(info.RepoPath)
		info.HeadCommit = redact(info.HeadCommit)
		info.HeadBranch = redact(info.HeadBranch)
		for i := range info.RootCommits {
			info.RootCommits[i] = redact(info.RootCommits[i])
		}
	}
	return info, nil
}

func hasCommonRootCommit(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, sha := range a {
		if norm := strings.ToLower(strings.TrimSpace(sha)); norm != "" {
			seen[norm] = struct{}{}
		}
	}
	for _, sha := range b {
		if norm := strings.ToLower(strings.TrimSpace(sha)); norm != "" {
			if _, ok := seen[norm]; ok {
				return true
			}
		}
	}
	return false
}

func newAutoSwarmID() string {
	return fmt.Sprintf("swarm-%s-%s", time.Now().UTC().Format("20060102-150405"), randomSwarmID("", 4))
}

func isAmbiguousRemoteCreateError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var rpcErr *swarm.RPCError
	return !errors.As(err, &rpcErr)
}

func shortCommitSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func formatNoEligibleHostError(decision swarm.PlacementDecision, redact hostInfoRedactor) error {
	reason := strings.TrimSpace(decision.Reason)
	if redact != nil {
		reason = redact(reason)
	}
	if strings.HasPrefix(reason, "no eligible host: ") {
		return errors.New(reason)
	}
	parts := make([]string, 0, len(decision.Candidates))
	for _, c := range decision.Candidates {
		id := c.HostID
		rr := strings.TrimSpace(c.RejectReason)
		if redact != nil {
			id = redact(id)
			rr = redact(rr)
		}
		if rr == "" {
			rr = "ineligible"
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", id, rr))
	}
	if len(parts) == 0 {
		return errors.New("no eligible host: no candidates available")
	}
	return errors.New("no eligible host: " + strings.Join(parts, "; "))
}

// --- Remote swarm ownership tracking & cross-host discovery ---

func (s *SwarmService) recordSwarmHost(swarmID, hostID string) {
	swarmID = strings.TrimSpace(swarmID)
	hostID = strings.TrimSpace(hostID)
	if swarmID == "" || hostID == "" || hostID == localSwarmHostID {
		return
	}
	s.mu.Lock()
	if s.swarmHosts == nil {
		s.swarmHosts = make(map[string]string)
	}
	s.swarmHosts[swarmID] = hostID
	s.mu.Unlock()
}

func (s *SwarmService) forgetSwarmHost(swarmID string) {
	swarmID = strings.TrimSpace(swarmID)
	if swarmID == "" {
		return
	}
	s.mu.Lock()
	delete(s.swarmHosts, swarmID)
	s.mu.Unlock()
}

// SwarmHostID returns the cached paired host ID owning swarmID, or "" if unknown/local.
func (s *SwarmService) SwarmHostID(swarmID string) string {
	swarmID = strings.TrimSpace(swarmID)
	if swarmID == "" {
		return ""
	}
	s.mu.RLock()
	hostID := s.swarmHosts[swarmID]
	s.mu.RUnlock()
	return hostID
}

func (s *SwarmService) cachedRemoteHost(swarmID string) (string, *swarm.Client, bool) {
	hostID := s.SwarmHostID(swarmID)
	if hostID == "" || hostID == localSwarmHostID {
		return "", nil, false
	}
	client, _, err := s.hostClient(hostID)
	if err != nil || client == nil {
		return "", nil, false
	}
	return hostID, client, true
}

func (s *SwarmService) hasLocalSwarm(swarmID string) bool {
	swarmID = strings.TrimSpace(swarmID)
	if swarmID == "" {
		return false
	}
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmHostProbeTimeout)
		var snap swarm.SwarmSnapshot
		err := c.Call(ctx, "swarm.get", map[string]any{"swarmId": swarmID}, &snap)
		cancel()
		if err == nil && snap.SwarmID != "" {
			return true
		}
	}
	if _, err := swarm.NewStore(s.stateDir).LoadSwarm(swarmID); err == nil {
		return true
	}
	return false
}

// remoteHostForSwarm returns the paired host ID and client owning swarmID if cached or
// discoverable on a connected paired host (only probing paired hosts when local does not own it).
func (s *SwarmService) remoteHostForSwarm(ctx context.Context, swarmID string) (string, *swarm.Client, bool) {
	if hostID, client, ok := s.cachedRemoteHost(swarmID); ok {
		return hostID, client, true
	}
	if !s.hasConnectedRemoteHosts() {
		return "", nil, false
	}
	if s.hasLocalSwarm(swarmID) {
		return "", nil, false
	}
	hostID, client, _, ok := s.discoverRemoteSwarmHost(ctx, swarmID)
	return hostID, client, ok
}

func (s *SwarmService) hasConnectedRemoteHosts() bool {
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	for _, h := range s.hosts.list {
		if h.connected && !h.retired && h.releaseBy.IsZero() {
			return true
		}
	}
	return false
}

func (s *SwarmService) discoverRemoteSwarmHost(ctx context.Context, swarmID string) (string, *swarm.Client, swarm.SwarmSnapshot, bool) {
	swarmID = strings.TrimSpace(swarmID)
	if swarmID == "" {
		return "", nil, swarm.SwarmSnapshot{}, false
	}
	if ctx == nil {
		ctx = s.serviceCtx()
	}
	s.hosts.mu.Lock()
	var targets []*remoteSwarmHost
	for _, h := range s.hosts.list {
		if h.connected && !h.retired && h.releaseBy.IsZero() && h.client != nil {
			targets = append(targets, h)
		}
	}
	s.hosts.mu.Unlock()
	if len(targets) == 0 {
		return "", nil, swarm.SwarmSnapshot{}, false
	}

	type foundHost struct {
		hostID string
		client *swarm.Client
		snap   swarm.SwarmSnapshot
	}
	results := make([]*foundHost, len(targets))
	var wg sync.WaitGroup
	for i, h := range targets {
		wg.Go(func() {
			pctx, cancel := context.WithTimeout(ctx, fleetRemoteProbeTimeout)
			defer cancel()
			var snap swarm.SwarmSnapshot
			if err := h.client.Call(pctx, "swarm.get", map[string]any{"swarmId": swarmID}, &snap); err == nil && snap.SwarmID != "" {
				results[i] = &foundHost{hostID: h.id, client: h.client, snap: snap}
			}
		})
	}
	wg.Wait()
	for _, res := range results {
		if res != nil {
			s.recordSwarmHost(res.snap.SwarmID, res.hostID)
			return res.hostID, res.client, res.snap, true
		}
	}
	return "", nil, swarm.SwarmSnapshot{}, false
}

// ListAllSwarms returns local swarms merged with swarms from connected paired hosts
// (and any paired host currently tracked in swarmHosts).
func (s *SwarmService) ListAllSwarms() ([]swarm.SwarmSnapshot, error) {
	localSwarms, localErr := s.ListSwarms()

	hostIDSet := make(map[string]struct{})
	var remoteHostIDs []string
	addHost := func(id string) {
		if id == "" || id == localSwarmHostID {
			return
		}
		if _, ok := hostIDSet[id]; ok {
			return
		}
		hostIDSet[id] = struct{}{}
		remoteHostIDs = append(remoteHostIDs, id)
	}

	s.hosts.mu.Lock()
	for _, h := range s.hosts.list {
		if h.connected && !h.retired && h.releaseBy.IsZero() {
			addHost(h.id)
		}
	}
	s.hosts.mu.Unlock()

	s.mu.RLock()
	for _, hostID := range s.swarmHosts {
		addHost(hostID)
	}
	s.mu.RUnlock()

	if len(remoteHostIDs) == 0 {
		return localSwarms, localErr
	}

	type swarmKey struct{ hostID, swarmID string }
	seen := make(map[swarmKey]struct{}, len(localSwarms))
	merged := make([]swarm.SwarmSnapshot, 0, len(localSwarms))
	for _, sw := range localSwarms {
		hid := sw.HostID
		if hid == "" {
			hid = localSwarmHostID
		}
		k := swarmKey{hid, sw.SwarmID}
		seen[k] = struct{}{}
		merged = append(merged, sw)
	}

	remoteLists := make([][]swarm.SwarmSnapshot, len(remoteHostIDs))
	var wg sync.WaitGroup
	for i, hid := range remoteHostIDs {
		wg.Go(func() {
			if list, err := s.ListHostSwarms(hid); err == nil {
				remoteLists[i] = list
			}
		})
	}
	wg.Wait()

	for _, list := range remoteLists {
		for _, sw := range list {
			k := swarmKey{sw.HostID, sw.SwarmID}
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			merged = append(merged, sw)
		}
	}
	if localErr != nil && len(merged) == 0 {
		return nil, localErr
	}
	return merged, nil
}

// --- MCP error & snapshot sanitization helpers ---

func scrubSwarmMCPError(err error, redact hostInfoRedactor, localPaths ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if redact != nil {
		if cleaned := redact(msg); cleaned != msg {
			return errors.New("swarm operation failed: [redacted]")
		}
	}
	scrubbed := msg
	for _, rawPath := range localPaths {
		p := strings.TrimSpace(rawPath)
		if p == "" {
			continue
		}
		variants := []string{
			p,
			filepath.Clean(p),
			filepath.ToSlash(p),
			filepath.ToSlash(filepath.Clean(p)),
			filepath.FromSlash(p),
			filepath.FromSlash(filepath.Clean(p)),
		}
		for _, v := range variants {
			if v != "" && len(v) > 1 {
				scrubbed = strings.ReplaceAll(scrubbed, v, "[path]")
			}
		}
	}
	if scrubbed != msg {
		return errors.New(scrubbed)
	}
	return err
}
