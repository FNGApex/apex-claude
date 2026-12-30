package shell

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"apex/internal/swarm"
)

// ExportBranchBundle exports a single branch from a local git repository into a bounded bundle.
// Internal Go helper only (not exposed to MCP).
func (s *SwarmService) ExportBranchBundle(ctx context.Context, repoPath, branch, baseCommit string) (swarm.GitBundleExport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return swarm.ExportBranchBundle(ctx, repoPath, branch, swarm.GitBundleExportOptions{
		BaseCommit: baseCommit,
		MaxBytes:   swarm.DefaultMaxGitBundleBytes,
	})
}

// ImportBranchBundle verifies and imports a raw branch bundle into a unique quarantine ref in repoPath.
// Internal Go helper only (not exposed to MCP).
func (s *SwarmService) ImportBranchBundle(ctx context.Context, repoPath, branch string, bundle []byte) (swarm.GitBundleImport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return swarm.ImportBranchBundle(ctx, repoPath, branch, bundle, swarm.GitBundleImportOptions{
		MaxBytes: swarm.DefaultMaxGitBundleBytes,
	})
}

// GetLocalRepoInfo inspects a local git repository's canonical path, root commit SHAs, and HEAD metadata.
// Internal Go helper only (not exposed to MCP).
func (s *SwarmService) GetLocalRepoInfo(ctx context.Context, repoPath string) (swarm.GitRepoInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return swarm.InspectGitRepo(ctx, repoPath)
}

// GetHostRepoInfo queries repo.info on a paired host (or "local") and redacts any host credentials or URLs.
// Internal Go helper only (not exposed to MCP).
func (s *SwarmService) GetHostRepoInfo(ctx context.Context, hostID, remoteRepoPath string) (swarm.GitRepoInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	client, redact, err := s.fleetGitHostClient(hostID)
	if err != nil {
		return swarm.GitRepoInfo{}, err
	}
	params := map[string]any{}
	if p := strings.TrimSpace(remoteRepoPath); p != "" {
		params["repoPath"] = p
	}
	var info swarm.GitRepoInfo
	if err := client.Call(ctx, "repo.info", params, &info); err != nil {
		return swarm.GitRepoInfo{}, redactFleetGitError(hostCallError(err, client), redact)
	}
	info.RepoPath = redact(info.RepoPath)
	info.HeadCommit = redact(info.HeadCommit)
	info.HeadBranch = redact(info.HeadBranch)
	for i := range info.RootCommits {
		info.RootCommits[i] = redact(info.RootCommits[i])
	}
	return info, nil
}

// PushBranchToHost exports a single local branch bundle and pushes it to a paired host's
// repo.bundle.push RPC, landing it in a remote quarantine ref.
// Internal Go helper only (not exposed to MCP).
func (s *SwarmService) PushBranchToHost(ctx context.Context, hostID, localRepoPath, remoteRepoPath, branch, baseCommit string) (swarm.GitBundleImport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := swarm.ValidateGitBranchName(branch); err != nil {
		return swarm.GitBundleImport{}, err
	}
	if baseCommit != "" {
		if err := swarm.ValidateGitCommitSHA(baseCommit); err != nil {
			return swarm.GitBundleImport{}, err
		}
	}
	client, redact, err := s.fleetGitHostClient(hostID)
	if err != nil {
		return swarm.GitBundleImport{}, err
	}
	ctx, cancel, err := s.bindFleetTransfer(ctx, hostID, client)
	if err != nil {
		return swarm.GitBundleImport{}, err
	}
	defer cancel()
	exp, err := s.ExportBranchBundle(ctx, localRepoPath, branch, baseCommit)
	if err != nil {
		return swarm.GitBundleImport{}, err
	}
	return s.pushFleetBundle(ctx, hostID, client, redact, remoteRepoPath, exp, false)
}

// Internal callers can supply their own Git bindings, deadlines and cancellation.
func (s *SwarmService) bindFleetTransfer(ctx context.Context, hostID string, client *swarm.Client) (context.Context, context.CancelFunc, error) {
	pair, err := s.fleetPairContext(hostID, client)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(pair, cancel)
	return ctx, func() { stop(); cancel() }, nil
}

func (s *SwarmService) pushFleetBundle(ctx context.Context, hostID string, client *swarm.Client, redact hostInfoRedactor, remoteRepoPath string, exp swarm.GitBundleExport, tracked bool) (swarm.GitBundleImport, error) {
	params := map[string]any{
		"branch":       exp.Branch,
		"bundleBase64": base64.StdEncoding.EncodeToString(exp.Bundle),
	}
	if p := strings.TrimSpace(remoteRepoPath); p != "" {
		params["repoPath"] = p
	}
	if tracked {
		params["hostId"] = hostID
		params["expectedCommit"] = exp.Commit
	}
	var imported swarm.GitBundleImport
	if _, err := s.fleetPairContext(hostID, client); err != nil {
		return swarm.GitBundleImport{}, err
	}
	if err := client.Call(ctx, "repo.bundle.push", params, &imported); err != nil {
		return swarm.GitBundleImport{}, redactFleetGitError(hostCallError(err, client), redact)
	}
	validRef := strings.HasPrefix(imported.QuarantineRef, swarm.QuarantineRefPrefix)
	if tracked {
		ref, err := swarm.FleetQuarantineRef(hostID, exp.Branch)
		validRef = err == nil && imported.QuarantineRef == ref && imported.Bytes == exp.Bytes
	}
	if imported.Branch != exp.Branch || imported.Commit != exp.Commit || !validRef {
		return swarm.GitBundleImport{}, errors.New("host returned invalid bundle import metadata")
	}
	imported.Branch = redact(imported.Branch)
	imported.Commit = redact(imported.Commit)
	imported.QuarantineRef = redact(imported.QuarantineRef)
	return imported, nil
}

// FetchBranchFromHost requests a single branch bundle from a paired host's repo.bundle.fetch RPC,
// verifies the returned bundle, and imports it into a local quarantine ref.
// Internal Go helper only (not exposed to MCP).
func (s *SwarmService) FetchBranchFromHost(ctx context.Context, hostID, remoteRepoPath, localRepoPath, branch, baseCommit string) (swarm.GitBundleImport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := swarm.ValidateGitBranchName(branch); err != nil {
		return swarm.GitBundleImport{}, err
	}
	if baseCommit != "" {
		if err := swarm.ValidateGitCommitSHA(baseCommit); err != nil {
			return swarm.GitBundleImport{}, err
		}
	}
	resolvedLocal, err := swarm.ResolveGitRepoPath(localRepoPath, nil)
	if err != nil {
		return swarm.GitBundleImport{}, err
	}
	client, redact, err := s.fleetGitHostClient(hostID)
	if err != nil {
		return swarm.GitBundleImport{}, err
	}
	ctx, cancel, err := s.bindFleetTransfer(ctx, hostID, client)
	if err != nil {
		return swarm.GitBundleImport{}, err
	}
	defer cancel()
	return s.fetchFleetBundle(ctx, hostID, client, redact, remoteRepoPath, resolvedLocal, branch, baseCommit, swarm.GitBundleImportOptions{})
}

func (s *SwarmService) fetchFleetBundle(ctx context.Context, hostID string, client *swarm.Client, redact hostInfoRedactor, remoteRepoPath, resolvedLocal, branch, baseCommit string, opts swarm.GitBundleImportOptions) (swarm.GitBundleImport, error) {
	params := map[string]any{
		"branch": branch,
	}
	if opts.HostID != "" {
		params["preferIncremental"] = true
	}
	if p := strings.TrimSpace(remoteRepoPath); p != "" {
		params["repoPath"] = p
	}
	if baseCommit != "" {
		params["baseCommit"] = baseCommit
	}
	var fetched struct {
		Branch       string `json:"branch"`
		Commit       string `json:"commit"`
		BundleBase64 string `json:"bundleBase64"`
		Bytes        int64  `json:"bytes"`
	}
	if _, err := s.fleetPairContext(hostID, client); err != nil {
		return swarm.GitBundleImport{}, err
	}
	if err := client.Call(ctx, "repo.bundle.fetch", params, &fetched); err != nil {
		return swarm.GitBundleImport{}, redactFleetGitError(hostCallError(err, client), redact)
	}
	if fetched.Branch != branch {
		return swarm.GitBundleImport{}, errors.New("host returned bundle for unexpected branch")
	}
	if err := swarm.ValidateGitCommitSHA(fetched.Commit); err != nil {
		return swarm.GitBundleImport{}, fmt.Errorf("host returned invalid commit sha: %w", err)
	}
	if opts.ExpectedCommit != "" && fetched.Commit != opts.ExpectedCommit {
		return swarm.GitBundleImport{}, errors.New("paired branch tip changed during fetch")
	}
	if opts.HostID != "" {
		pad := len(fetched.BundleBase64) - len(strings.TrimRight(fetched.BundleBase64, "="))
		size := base64.StdEncoding.DecodedLen(len(fetched.BundleBase64)) - pad
		if pad > 2 || int64(size) != fetched.Bytes || size <= 0 || redact(fetched.Commit) != fetched.Commit {
			return swarm.GitBundleImport{}, errors.New("invalid bundle metadata")
		}
	}
	opts.ExpectedCommit = fetched.Commit
	if _, err := s.fleetPairContext(hostID, client); err != nil {
		return swarm.GitBundleImport{}, err
	}
	imported, err := swarm.ImportBranchBundleBase64(ctx, resolvedLocal, branch, fetched.BundleBase64, opts)
	if err != nil {
		return swarm.GitBundleImport{}, err
	}
	if imported.Commit != fetched.Commit {
		return swarm.GitBundleImport{}, errors.New("imported bundle commit does not match host metadata")
	}
	return imported, nil
}

func (s *SwarmService) fleetGitHostClient(hostID string) (*swarm.Client, hostInfoRedactor, error) {
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return nil, nil, err
	}
	doc, _ := readSwarmHosts(s.stateDir)
	local, _ := swarm.ReadDaemonInfo(s.stateDir)
	return client, s.hostInfoRedactor(doc, client, local), nil
}

func redactFleetGitError(err error, redact hostInfoRedactor) error {
	if err == nil || redact == nil {
		return err
	}
	if msg := redact(err.Error()); msg != err.Error() {
		return &redactedSwarmError{message: msg, cause: err}
	}
	return err
}
