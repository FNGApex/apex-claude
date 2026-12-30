package shell

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"apex/internal/swarm"
)

type FleetSyncBranchRequest struct {
	Direction      string `json:"direction"`
	HostID         string `json:"hostId"`
	RepoPath       string `json:"repoPath"`
	Branch         string `json:"branch"`
	ExpectedCommit string `json:"expectedCommit,omitempty"`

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
	if req.ExpectedCommit != "" && (req.Direction != "push" || swarm.ValidateGitCommitSHA(req.ExpectedCommit) != nil) {
		return none, errors.New("expectedCommit requires a valid push commit")
	}
	if req.Branch == "" && req.ExpectedCommit == "" {
		return none, errors.New("branch is required")
	}
	if req.Branch != "" && swarm.ValidateGitBranchName(req.Branch) != nil {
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
	ctx, cancel := context.WithTimeout(s.serviceCtx(), time.Minute)
	defer cancel()
	local, remote, err := s.fleetSyncRepos(ctx, client, host, req.RepoPath)
	if err != nil {
		return none, err
	}
	if req.Branch == "" {
		req.Branch = local.HeadBranch
		if req.Branch == "" || local.HeadCommit != req.ExpectedCommit {
			return none, errors.New("local HEAD is detached or has changed since placement")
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
			current, e := s.GetLocalRepoInfo(ctx, local.RepoPath)
			if e != nil || current.HeadBranch != req.Branch || current.HeadCommit != req.ExpectedCommit || exp.Commit != req.ExpectedCommit {
				return none, errors.New("local branch or commit has changed")
			}
		}
		imported, err = pushFleetBundle(ctx, client, redact, remote.RepoPath, exp, req.HostID)
	} else {
		opts := swarm.GitBundleImportOptions{HostID: req.HostID}
		if req.Branch == remote.HeadBranch {
			opts.ExpectedCommit = remote.HeadCommit
		}
		imported, err = fetchFleetBundle(ctx, client, redact, remote.RepoPath, local.RepoPath, req.Branch, local.HeadCommit, opts)
	}
	if err != nil || imported.QuarantineRef != ref || swarm.ValidateGitCommitSHA(imported.Commit) != nil || redact(imported.Commit) != imported.Commit {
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
func (s *SwarmService) pushBeforeCreate(ctx context.Context, client *swarm.Client, host SwarmHostProfile, req CreateSwarmRequest, selectedLocal, selectedRemote swarm.GitRepoInfo) (*swarm.SwarmPlacementInfo, string, error) {
	if len(req.RepoPaths) != 1 {
		return nil, "", errors.New("syncBranch requires one local repository")
	}
	if err := swarm.ValidateFleetHostID(host.ID); err != nil {
		return nil, "", err
	}
	if err := s.reserveFleetSync(time.Now()); err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	local, remote, err := s.fleetSyncRepos(ctx, client, host, req.RepoPaths[0])
	if err != nil {
		return nil, "", err
	}
	if local.HeadBranch == "" {
		return nil, "", errors.New("syncBranch requires an attached local branch")
	}
	if selectedLocal.RepoPath != "" && (selectedLocal.RepoPath != local.RepoPath ||
		selectedLocal.HeadCommit != local.HeadCommit || selectedLocal.HeadBranch != local.HeadBranch ||
		selectedRemote.RepoPath != remote.RepoPath) {
		return nil, "", errors.New("repository or local HEAD changed during placement")
	}
	res, err := s.transferFleetBranch(ctx, client, FleetSyncBranchRequest{
		Direction: "push", HostID: host.ID, Branch: local.HeadBranch, ExpectedCommit: local.HeadCommit,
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
