package shell

import (
	"context"
	"errors"
	"fmt"
	"path"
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

// SyncFleetBranch transfers one branch to a create-only quarantine ref.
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
	doc, _ := readSwarmHosts(s.stateDir)
	redact := s.currentHostInfoRedactor(doc)
	remote, err := queryHostRepoInfo(ctx, client, redact, configured)
	if err != nil || !validFleetSyncRepo(remote, configured) || !hasCommonRootCommit(local.RootCommits, remote.RootCommits) {
		return none, none, errors.New("cannot verify matching paired repository and path")
	}
	return local, remote, nil
}

func validFleetSyncRepo(info swarm.GitRepoInfo, configured string) bool {
	// The peer may run a different OS. Accept clean absolute Unix and drive paths.
	p := strings.ReplaceAll(info.RepoPath, "\\", "/")
	if p == "" || strings.TrimSpace(p) != p || strings.ContainsAny(p, "\x00\r\n") || strings.Contains(p, "[redacted]") ||
		(configured != "" && p != strings.ReplaceAll(configured, "\\", "/")) {
		return false
	}
	if looksLikeWindowsPath(p) && len(p) >= 3 && p[1] == ':' {
		p = p[2:]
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
	doc, _ := readSwarmHosts(s.stateDir)
	redact := s.currentHostInfoRedactor(doc)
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
		if req.ExpectedCommit != "" {
			current, e := s.GetLocalRepoInfo(ctx, local.RepoPath)
			if e != nil || current.HeadBranch != req.Branch || current.HeadCommit != req.ExpectedCommit || exp.Commit != req.ExpectedCommit {
				return none, errors.New("local branch or commit has changed")
			}
		}
		imported, err = pushFleetBundle(ctx, client, redact, remote.RepoPath, exp, req.HostID)
	} else {
		imported, err = fetchFleetBundle(ctx, client, redact, remote.RepoPath, local.RepoPath, req.Branch, local.HeadCommit, req.HostID)
	}
	if err != nil || imported.QuarantineRef != ref || redact(imported.Commit) != imported.Commit {
		// Never reflect raw Git diagnostics, paths or peer errors into UI/MCP.
		return none, errors.New("fleet bundle transfer failed or quarantine ref already exists")
	}
	return FleetSyncBranchResult{
		OK: true, Direction: req.Direction, HostID: req.HostID, Branch: req.Branch,
		CommitSHA: imported.Commit, QuarantineRef: ref,
		Summary: fmt.Sprintf("Stored %s in %s quarantine at %s. HEAD and checkout are unchanged.", shortCommitSHA(imported.Commit), destination, ref),
	}, nil
}
