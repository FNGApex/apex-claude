package shell

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"apex/internal/swarm"
)

var errFleetSyncCreate = errors.New("could not confirm remote swarm creation after branch sync")

var errFleetRepoApproval = errors.New("Host refused repository access. Restart apex-swarmd on that host with --repo followed by the absolute path to this repository.")

// Only translate the daemon's fixed refusal. Never relay arbitrary peer text.
func fleetRepoRefused(err error) bool {
	var rpc *swarm.RPCError
	return errors.As(err, &rpc) && rpc.Code == -32000 && rpc.Message == "repository is not allowed on this host"
}

// Recheck the exact pairing at each side effect. Its context also cancels
// in-flight Git and RPC work without holding hosts.mu across either.
func (s *SwarmService) fleetPairContext(hostID string, client *swarm.Client) (context.Context, error) {
	if hostID == localSwarmHostID { // Supported by the internal Git helpers.
		return s.serviceCtx(), nil
	}
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	h := s.hosts.findLocked(hostID)
	if s.hosts.closed || h == nil || h.client != client || h.retired || !h.releaseBy.IsZero() || h.ctx.Err() != nil {
		return nil, errors.New("paired fleet host changed during sync")
	}
	return h.ctx, nil
}

// A matching ID and path confirm the launch, but cannot authenticate arbitrary
// peer metadata. Build a fresh result before caching, emitting or returning it.
func (s *SwarmService) projectFleetSyncLaunch(snap swarm.SwarmSnapshot, req CreateSwarmRequest, host SwarmHostProfile, client *swarm.Client) (swarm.SwarmSnapshot, error) {
	if req.SwarmID == "" || snap.SwarmID != req.SwarmID ||
		len(req.RepoPaths) != 1 || !slices.Equal(snap.RepoPaths, req.RepoPaths) {
		return swarm.SwarmSnapshot{}, errFleetSyncCreate
	}
	redact := s.currentRedactor()
	if _, err := s.fleetPairContext(host.ID, client); err != nil || redact(req.SwarmID) != req.SwarmID ||
		redact(host.ID) != host.ID || redact(req.RepoPaths[0]) != req.RepoPaths[0] {
		return swarm.SwarmSnapshot{}, errFleetSyncCreate
	}
	return swarm.SwarmSnapshot{
		SwarmID: req.SwarmID, Title: redact(strings.TrimSpace(req.Title)),
		RepoPaths: slices.Clone(req.RepoPaths), Backend: swarm.BackendApexSwarmd,
		HostID: host.ID, HostName: redact(host.Name), Live: snap.Live, Elastic: snap.Elastic,
	}, nil
}

// Keep placement details service-side. A replacement pairing receives a new
// client, even if it reuses the same host ID and repository path.
type fleetMismatch struct {
	swarmID, hostID string
	client          *swarm.Client
	local, remote   swarm.GitRepoInfo
}

func sameFleetRepo(a, b swarm.GitRepoInfo) bool {
	return a.RepoPath == b.RepoPath && a.HeadBranch == b.HeadBranch &&
		a.HeadCommit == b.HeadCommit && slices.Equal(a.RootCommits, b.RootCommits)
}

func (s *SwarmService) rememberFleetMismatch(id, hostID string, client *swarm.Client, local, remote swarm.GitRepoInfo) {
	const limit = 32
	if swarm.ValidateGitBranchName(local.HeadBranch) != nil || !validFleetSyncRepo(remote, remote.RepoPath) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fleetMismatches = slices.DeleteFunc(s.fleetMismatches, func(m fleetMismatch) bool { return m.swarmID == id })
	if len(s.fleetMismatches) == limit {
		s.fleetMismatches = slices.Delete(s.fleetMismatches, 0, 1)
	}
	s.fleetMismatches = append(s.fleetMismatches, fleetMismatch{id, hostID, client, local, remote})
}

func (s *SwarmService) matchesFleetPlacement(req FleetSyncBranchRequest, client *swarm.Client, local, remote swarm.GitRepoInfo) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id := req.ExpectedSwarmID
	if s.swarmHosts[id] != req.HostID || !slices.Equal(s.swarmRepos[id], []string{remote.RepoPath}) {
		return false
	}
	for _, m := range s.fleetMismatches {
		if m.swarmID == id {
			return m.hostID == req.HostID && m.client == client && m.local.HeadCommit == req.ExpectedCommit &&
				sameFleetRepo(m.local, local) && sameFleetRepo(m.remote, remote)
		}
	}
	return false
}

type FleetSyncBranchRequest struct {
	Direction       string `json:"direction"`
	HostID          string `json:"hostId"`
	RepoPath        string `json:"repoPath"`
	Branch          string `json:"branch"`
	ExpectedCommit  string `json:"expectedCommit,omitempty"`
	ExpectedSwarmID string `json:"expectedSwarmId,omitempty"`

	// Pinned by MCP authorization. Never populated from the wire.
	fleetGitDir    string
	fleetCommonDir string
}

type FleetSyncBranchResult struct {
	OK            bool   `json:"ok"`
	Direction     string `json:"direction"`
	HostID        string `json:"hostId"`
	Branch        string `json:"branch"`
	CommitSHA     string `json:"commitSha"`
	QuarantineRef string `json:"quarantineRef"`
	Summary       string `json:"summary"`
}

// Reserve before Git or RPC work, including failed attempts. Keep a bounded
// sliding window across all hosts so rotating host IDs cannot bypass the limit.
func (s *SwarmService) reserveFleetSync(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, at := range s.fleetSyncAttempts {
		if now.Sub(at) >= time.Minute {
			s.fleetSyncAttempts[i] = now
			return nil
		}
	}
	return errors.New("fleet sync rate limit reached, retry in a minute")
}

// SyncFleetBranch transfers one branch to a fast-forward-only quarantine ref.
// RepoPath is always local. Only the paired host's default is sent over RPC.
func (s *SwarmService) SyncFleetBranch(req FleetSyncBranchRequest) (FleetSyncBranchResult, error) {
	var none FleetSyncBranchResult
	if req.Direction != "push" && req.Direction != "fetch" {
		return none, errors.New("direction must be push or fetch")
	}
	if req.ExpectedCommit != "" || req.ExpectedSwarmID != "" {
		if req.Direction != "push" || req.Branch != "" || !swarm.IsSafeSwarmID(req.ExpectedSwarmID) ||
			swarm.ValidateGitCommitSHA(req.ExpectedCommit) != nil {
			return none, errors.New("placement push requires the original swarm and commit")
		}
	} else if swarm.ValidateGitBranchName(req.Branch) != nil {
		return none, swarm.ErrGitBranchInvalid
	}
	if err := swarm.ValidateFleetHostID(req.HostID); err != nil {
		return none, err
	}
	if !filepath.IsAbs(req.RepoPath) || strings.ContainsAny(req.RepoPath, "\x00\r\n") {
		return none, swarm.ErrGitRepoInvalid
	}
	if err := s.reserveFleetSync(time.Now()); err != nil {
		return none, err
	}
	client, host, err := s.hostClient(req.HostID)
	if err != nil {
		return none, errors.New("paired fleet host unavailable")
	}
	pairCtx, err := s.fleetPairContext(req.HostID, client)
	if err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(pairCtx, time.Minute)
	defer cancel()
	ctx = bindFleetGitDirs(ctx, req.fleetGitDir, req.fleetCommonDir)
	local, remote, err := s.fleetSyncRepos(ctx, client, host, req.RepoPath)
	if err != nil {
		return none, err
	}
	if req.Branch == "" {
		req.Branch = local.HeadBranch
		if req.Branch == "" || !s.matchesFleetPlacement(req, client, local, remote) {
			return none, errors.New("cannot confirm the original branch and paired repository")
		}
	}
	return s.transferFleetBranch(ctx, client, req, local, remote)
}

func (s *SwarmService) fleetSyncRepos(ctx context.Context, client *swarm.Client, host SwarmHostProfile, localPath string) (swarm.GitRepoInfo, swarm.GitRepoInfo, error) {
	var none swarm.GitRepoInfo
	local, err := s.GetLocalRepoInfo(ctx, localPath)
	if err != nil || len(local.RootCommits) == 0 {
		return none, none, errors.New("cannot verify local repository identity")
	}
	configured := host.DefaultRepoPath
	if configured == "" {
		configured = s.cachedHostDefaultRepoPath(host.ID)
	}
	redact := s.currentRedactor()
	remote, err := queryHostRepoInfo(ctx, client, redact, configured)
	if fleetRepoRefused(err) {
		return none, none, errFleetRepoApproval
	}
	if err != nil || !validFleetSyncRepo(remote, configured) || !hasCommonRootCommit(local.RootCommits, remote.RootCommits) {
		return none, none, errors.New("cannot verify matching paired repository and path")
	}
	return local, remote, nil
}

func validFleetSyncRepo(info swarm.GitRepoInfo, configured string) bool {
	// The peer may run a different OS. Accept clean absolute Unix and drive paths.
	p := strings.ReplaceAll(info.RepoPath, "\\", "/")
	if p == "" || strings.TrimSpace(p) != p || strings.ContainsAny(p, "\x00\r\n\t") || strings.Contains(p, "[redacted]") ||
		(configured != "" && p != strings.ReplaceAll(configured, "\\", "/")) {
		return false
	}
	if looksLikeWindowsPath(p) && len(p) >= 3 && p[1] == ':' {
		p = p[2:]
	} else if p != info.RepoPath {
		return false
	}
	if !path.IsAbs(p) || path.Clean(p) != p || swarm.ValidateGitCommitSHA(info.HeadCommit) != nil ||
		(info.HeadBranch != "" && swarm.ValidateGitBranchName(info.HeadBranch) != nil) {
		return false
	}
	for _, sha := range info.RootCommits {
		if swarm.ValidateGitCommitSHA(sha) != nil {
			return false
		}
	}
	return len(info.RootCommits) > 0
}

func (s *SwarmService) transferFleetBranch(ctx context.Context, client *swarm.Client, req FleetSyncBranchRequest, local, remote swarm.GitRepoInfo) (FleetSyncBranchResult, error) {
	var none FleetSyncBranchResult
	ref, err := swarm.FleetQuarantineRef(req.HostID, req.Branch)
	if err != nil {
		return none, err
	}
	redact := s.currentRedactor()
	if redact(ref) != ref {
		return none, errors.New("unsafe fleet reference")
	}
	var imported swarm.GitBundleImport
	destination := "local"
	if req.Direction == "push" {
		destination = "remote"
		exp, exportErr := swarm.ExportBranchBundle(ctx, local.RepoPath, req.Branch, swarm.GitBundleExportOptions{
			BaseCommit: remote.HeadCommit, PreferIncremental: true,
		})
		if exportErr != nil {
			if errors.Is(exportErr, swarm.ErrGitBundleTooLarge) {
				return none, swarm.ErrGitBundleTooLarge
			}
			return none, errors.New("cannot export local branch")
		}
		if redact(exp.Commit) != exp.Commit {
			return none, errors.New("unsafe branch metadata")
		}
		if req.ExpectedCommit != "" {
			// Export can take time. Confirm both ends again before sending bytes.
			active, host, e := s.hostClient(req.HostID)
			if e != nil || active != client {
				return none, errors.New("paired fleet host changed during sync")
			}
			current, paired, e := s.fleetSyncRepos(ctx, client, host, req.RepoPath)
			if errors.Is(e, errFleetRepoApproval) {
				return none, e
			}
			if e != nil || exp.Commit != req.ExpectedCommit || !sameFleetRepo(local, current) || !sameFleetRepo(remote, paired) ||
				(req.ExpectedSwarmID != "" && !s.matchesFleetPlacement(req, client, current, paired)) {
				return none, errors.New("cannot confirm the original branch and paired repository")
			}
		}
		imported, err = s.pushFleetBundle(ctx, req.HostID, client, redact, remote.RepoPath, exp, true)
	} else {
		opts := swarm.GitBundleImportOptions{HostID: req.HostID}
		if req.Branch == remote.HeadBranch {
			opts.ExpectedCommit = remote.HeadCommit
		}
		imported, err = s.fetchFleetBundle(ctx, req.HostID, client, redact, remote.RepoPath, local.RepoPath, req.Branch, local.HeadCommit, opts)
	}
	ok := err == nil && imported.QuarantineRef == ref && swarm.ValidateGitCommitSHA(imported.Commit) == nil && redact(imported.Commit) == imported.Commit
	// The transfer can succeed even when the subsequent launch fails.
	slog.Info("fleet bundle transfer audit", "destination", destination, "ok", ok)
	if fleetRepoRefused(err) {
		return none, errFleetRepoApproval
	}
	if !ok {
		// Never reflect raw Git diagnostics, paths or peer errors into UI/MCP.
		return none, errors.New("fleet bundle transfer failed or quarantine ref cannot be safely advanced")
	}
	return FleetSyncBranchResult{
		OK: true, Direction: req.Direction, HostID: req.HostID, Branch: req.Branch,
		CommitSHA: imported.Commit, QuarantineRef: ref,
		Summary: fmt.Sprintf("Stored %s in %s quarantine at %s. HEAD and checkout are unchanged.", shortCommitSHA(imported.Commit), destination, ref),
	}, nil
}

// pushBeforeCreate uses the same paired client for inspection, transfer and
// creation. Recheck the selected repository after auto placement's probes.
func (s *SwarmService) pushBeforeCreate(client *swarm.Client, host SwarmHostProfile, req CreateSwarmRequest, selectedLocal, selectedRemote swarm.GitRepoInfo) (*swarm.SwarmPlacementInfo, string, error) {
	if len(req.RepoPaths) != 1 {
		return nil, "", errors.New("syncBranch requires one local repository")
	}
	if err := swarm.ValidateFleetHostID(host.ID); err != nil {
		return nil, "", err
	}
	if err := s.reserveFleetSync(time.Now()); err != nil {
		return nil, "", err
	}
	pairCtx, err := s.fleetPairContext(host.ID, client)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(pairCtx, time.Minute)
	defer cancel()
	ctx = bindFleetGitDirs(ctx, req.fleetGitDir, req.fleetCommonDir)
	local, remote, err := s.fleetSyncRepos(ctx, client, host, req.RepoPaths[0])
	if err != nil {
		return nil, "", err
	}
	if local.HeadBranch == "" {
		return nil, "", errors.New("syncBranch requires an attached local branch")
	}
	if selectedLocal.RepoPath != "" && (!sameFleetRepo(selectedLocal, local) || !sameFleetRepo(selectedRemote, remote)) {
		return nil, "", errors.New("repository or local HEAD changed during placement")
	}
	res, err := s.transferFleetBranch(ctx, client, FleetSyncBranchRequest{
		Direction: "push", HostID: host.ID, RepoPath: req.RepoPaths[0], Branch: local.HeadBranch, ExpectedCommit: local.HeadCommit,
	}, local, remote)
	if err != nil {
		return nil, "", err
	}
	match := local.HeadCommit == remote.HeadCommit
	redact := s.currentRedactor()
	note := "Remote HEAD matches local HEAD. "
	if !match {
		note = "Remote HEAD differs from local HEAD. "
	}
	return &swarm.SwarmPlacementInfo{
		HostPolicy: "explicit", SelectedHostID: host.ID, SelectedHostName: redact(host.Name),
		RemoteHeadCommit: remote.HeadCommit, RemoteBranch: remote.HeadBranch,
		LocalHeadCommit: local.HeadCommit, CommitsMatch: &match,
		RepoSyncNote: redact(note + res.Summary),
	}, remote.RepoPath, nil
}
