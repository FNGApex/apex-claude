package swarmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"apex/internal/swarm"
)

// repoBundleMaxBytes bounds raw git bundle payloads accepted/produced by daemon RPCs.
// Tests may temporarily lower this value; production always uses swarm.DefaultMaxGitBundleBytes (4 MiB).
var repoBundleMaxBytes = swarm.DefaultMaxGitBundleBytes

type repoBundleFetchResult struct {
	Branch       string `json:"branch"`
	Commit       string `json:"commit"`
	BundleBase64 string `json:"bundleBase64"`
	Bytes        int64  `json:"bytes"`
}

type repoApproval struct {
	root, gitDir, commonDir string
}

type repoTransfers struct {
	approved map[string]repoApproval // immutable after startup
	mu       sync.Mutex
	active   int
	attempts [16]time.Time
}

// Take a snapshot before accepting RPCs. A missing mount must not silently
// become approved later, or promote another repository to be the default.
func newRepoTransfers(cfg *Config) *repoTransfers {
	r := &repoTransfers{approved: make(map[string]repoApproval)}
	paths, defaultPath := cfg.ApprovedRepoPaths, cfg.DefaultRepoPath
	if paths != nil {
		cfg.DefaultRepoPath = ""
	} else if defaultPath != "" {
		// Embedded daemons also use DefaultRepoPath for non-Git sessions.
		paths = []string{defaultPath}
	}
	cfg.ApprovedRepoPaths = make([]string, 0, len(paths))
	for _, path := range paths {
		repo, ok := approveRepo(path)
		if !ok {
			log.Printf("swarmd: warning: ignoring invalid or unavailable --repo %q until restart", path)
			continue
		}
		cfg.ApprovedRepoPaths = append(cfg.ApprovedRepoPaths, repo.root)
		r.approved[filepath.Clean(path)] = repo
		r.approved[repo.root] = repo
		if path == defaultPath {
			cfg.DefaultRepoPath = repo.root
		}
	}
	return r
}

func approveRepo(path string) (repoApproval, bool) {
	root, err := swarm.ResolveGitRepoPath(path, nil)
	if err != nil {
		return repoApproval{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	gitDir, commonDir, err := swarm.ResolveFleetGitDirs(ctx, root)
	if err != nil {
		return repoApproval{}, false
	}
	for _, dir := range []string{gitDir, commonDir} {
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == "." || !filepath.IsLocal(rel) || filepath.Join(root, rel) != dir {
			return repoApproval{}, false
		}
	}
	if err := swarm.CheckFleetGitApproval(ctx, gitDir, commonDir); err != nil {
		return repoApproval{}, false
	}
	return repoApproval{root, gitDir, commonDir}, true
}

// Both directions share one sliding window and two execution slots. Charge
// failed attempts too, and never queue expensive work behind a busy daemon.
func (r *repoTransfers) acquire(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active >= 2 {
		return false
	}
	for i, at := range r.attempts {
		if now.Sub(at) >= time.Minute {
			r.attempts[i] = now
			r.active++
			return true
		}
	}
	return false
}

func (r *repoTransfers) release() {
	r.mu.Lock()
	r.active--
	r.mu.Unlock()
}

// Look up the caller's path without probing the filesystem. The Git helpers
// recheck the pinned directories before using them for the transfer.
func (d *Daemon) admitTransfer(ctx context.Context, requested string) (context.Context, string, *daemonRPCError) {
	if requested == "" {
		requested = d.cfg.DefaultRepoPath
	}
	repo, ok := d.transfers.approved[filepath.Clean(requested)]
	if !ok {
		return ctx, "", repoRefusal()
	}
	if !d.transfers.acquire(time.Now()) {
		return ctx, "", &daemonRPCError{Code: -32000, Message: "repository transfer limit reached; try again later"}
	}
	return swarm.WithFleetGitDirs(ctx, repo.gitDir, repo.commonDir), repo.root, nil
}

func repoRefusal() *daemonRPCError {
	return &daemonRPCError{Code: -32000, Message: "repository is not allowed on this host"}
}

// Only repo.info may also inspect live swarm paths. A non-nil empty slice
// makes ResolveGitRepoPath fail closed when no repositories are served.
func (d *Daemon) infoRepoPaths() []string {
	allowlist := append([]string{}, d.cfg.ApprovedRepoPaths...)
	if swarms, err := d.store.ListSwarms(); err == nil {
		for _, sw := range swarms {
			if !sw.Live {
				continue
			}
			for _, rp := range sw.RepoPaths {
				if p := strings.TrimSpace(rp); p != "" {
					allowlist = append(allowlist, p)
				}
			}
		}
	}
	return allowlist
}

func decodeRepoRPCParams(raw json.RawMessage, dst any) *daemonRPCError {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		// Never echo raw JSON decode errors that could reflect untrusted input.
		return &daemonRPCError{Code: -32602, Message: "invalid params"}
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return &daemonRPCError{Code: -32602, Message: "invalid params"}
	}
	return nil
}

// repoRPC serves repo.info, repo.bundle.push, and repo.bundle.fetch strictly on authenticated /rpc.
// Never call this from dispatchHITL or /mcp.
func (d *Daemon) repoRPC(ctx context.Context, method string, raw json.RawMessage) (any, *daemonRPCError) {
	switch method {
	case "repo.info":
		var p struct {
			RepoPath string `json:"repoPath,omitempty"`
		}
		if rpcErr := decodeRepoRPCParams(raw, &p); rpcErr != nil {
			return nil, rpcErr
		}
		resolved, rpcErr := d.resolveInfoRepo(p.RepoPath)
		if rpcErr != nil {
			return nil, rpcErr
		}
		info, err := swarm.InspectGitRepo(ctx, resolved)
		if err != nil {
			return nil, mapRepoRPCError(method, err)
		}
		return info, nil

	case "repo.bundle.push":
		var p struct {
			RepoPath       string `json:"repoPath,omitempty"`
			Branch         string `json:"branch"`
			BundleBase64   string `json:"bundleBase64"`
			HostID         string `json:"hostId,omitempty"`
			ExpectedCommit string `json:"expectedCommit,omitempty"`
		}
		if rpcErr := decodeRepoRPCParams(raw, &p); rpcErr != nil {
			return nil, rpcErr
		}
		if err := swarm.ValidateGitBranchName(p.Branch); err != nil {
			return nil, mapRepoRPCError(method, err)
		}
		ctx, resolved, rpcErr := d.admitTransfer(ctx, p.RepoPath)
		if rpcErr != nil {
			return nil, rpcErr
		}
		defer d.transfers.release()
		if p.HostID != "" || p.ExpectedCommit != "" {
			if _, err := swarm.FleetQuarantineRef(p.HostID, p.Branch); err != nil || swarm.ValidateGitCommitSHA(p.ExpectedCommit) != nil {
				return nil, &daemonRPCError{Code: -32602, Message: "invalid sync metadata"}
			}
		}
		maxBytes := repoBundleMaxBytes
		if maxBytes <= 0 {
			maxBytes = swarm.DefaultMaxGitBundleBytes
		}
		if p.BundleBase64 == "" {
			return nil, &daemonRPCError{Code: -32602, Message: "bundleBase64 is required"}
		}
		pad := 0
		if strings.HasSuffix(p.BundleBase64, "==") {
			pad = 2
		} else if strings.HasSuffix(p.BundleBase64, "=") {
			pad = 1
		}
		if int64(base64.StdEncoding.DecodedLen(len(p.BundleBase64)))-int64(pad) > maxBytes {
			return nil, &daemonRPCError{Code: -32000, Message: "bundle exceeds size limit"}
		}
		res, err := swarm.ImportBranchBundleBase64(ctx, resolved, p.Branch, p.BundleBase64, swarm.GitBundleImportOptions{
			MaxBytes:       maxBytes,
			HostID:         p.HostID,
			ExpectedCommit: p.ExpectedCommit,
		})
		if err != nil {
			return nil, mapRepoRPCError(method, err)
		}
		return res, nil

	case "repo.bundle.fetch":
		var p struct {
			RepoPath          string `json:"repoPath,omitempty"`
			Branch            string `json:"branch"`
			BaseCommit        string `json:"baseCommit,omitempty"`
			PreferIncremental bool   `json:"preferIncremental,omitempty"`
		}
		if rpcErr := decodeRepoRPCParams(raw, &p); rpcErr != nil {
			return nil, rpcErr
		}
		if err := swarm.ValidateGitBranchName(p.Branch); err != nil {
			return nil, mapRepoRPCError(method, err)
		}
		if p.BaseCommit != "" {
			if err := swarm.ValidateGitCommitSHA(p.BaseCommit); err != nil {
				return nil, mapRepoRPCError(method, err)
			}
		}
		ctx, resolved, rpcErr := d.admitTransfer(ctx, p.RepoPath)
		if rpcErr != nil {
			return nil, rpcErr
		}
		defer d.transfers.release()
		maxBytes := repoBundleMaxBytes
		if maxBytes <= 0 {
			maxBytes = swarm.DefaultMaxGitBundleBytes
		}
		exp, err := swarm.ExportBranchBundle(ctx, resolved, p.Branch, swarm.GitBundleExportOptions{
			BaseCommit:        p.BaseCommit,
			PreferIncremental: p.PreferIncremental,
			MaxBytes:          maxBytes,
		})
		if err != nil {
			return nil, mapRepoRPCError(method, err)
		}
		return repoBundleFetchResult{
			Branch:       exp.Branch,
			Commit:       exp.Commit,
			BundleBase64: base64.StdEncoding.EncodeToString(exp.Bundle),
			Bytes:        exp.Bytes,
		}, nil

	default:
		return nil, &daemonRPCError{Code: -32601, Message: "method not found: " + method}
	}
}

func (d *Daemon) resolveInfoRepo(requested string) (string, *daemonRPCError) {
	target := strings.TrimSpace(requested)
	if target == "" {
		target = strings.TrimSpace(d.cfg.DefaultRepoPath)
	}
	if target == "" {
		return "", repoRefusal()
	}
	resolved, err := swarm.ResolveGitRepoPath(target, d.infoRepoPaths())
	if err != nil {
		// Return one uniform message to avoid leaking whether unallowed local paths exist.
		return "", repoRefusal()
	}
	return resolved, nil
}

// mapRepoRPCError maps internal git/bundle errors to static safe messages so raw git stderr,
// local filesystem paths, and tokens are never returned to callers.
func mapRepoRPCError(method string, err error) *daemonRPCError {
	switch {
	case errors.Is(err, swarm.ErrGitRepoNotAllowed), errors.Is(err, swarm.ErrGitRepoInvalid):
		return repoRefusal()
	case errors.Is(err, swarm.ErrGitBranchInvalid):
		return &daemonRPCError{Code: -32602, Message: "invalid branch name"}
	case errors.Is(err, swarm.ErrGitCommitInvalid):
		return &daemonRPCError{Code: -32602, Message: "invalid commit sha"}
	case errors.Is(err, swarm.ErrGitRefNotFound):
		return &daemonRPCError{Code: -32000, Message: "branch or commit not found"}
	case errors.Is(err, swarm.ErrGitBundleTooLarge):
		return &daemonRPCError{Code: -32000, Message: "bundle exceeds size limit"}
	case errors.Is(err, swarm.ErrGitBundleInvalid):
		return &daemonRPCError{Code: -32000, Message: "bundle verification failed"}
	case errors.Is(err, swarm.ErrGitQuarantineCollision):
		return &daemonRPCError{Code: -32000, Message: "quarantine ref collision or non-fast-forward update"}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return &daemonRPCError{Code: -32000, Message: "repository operation timed out or canceled"}
	default:
		switch method {
		case "repo.info":
			return &daemonRPCError{Code: -32000, Message: "repository info unavailable"}
		case "repo.bundle.push":
			return &daemonRPCError{Code: -32000, Message: "bundle import failed"}
		case "repo.bundle.fetch":
			return &daemonRPCError{Code: -32000, Message: "bundle export failed"}
		default:
			return &daemonRPCError{Code: -32000, Message: "repository operation failed"}
		}
	}
}
