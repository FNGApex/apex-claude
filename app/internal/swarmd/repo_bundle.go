package swarmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"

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

// allowedRepoPaths returns the daemon's served repository allowlist: DefaultRepoPath
// plus RepoPaths of all live swarms. Always returns a non-nil slice so ResolveGitRepoPath
// fails closed when no repositories are served.
func (d *Daemon) allowedRepoPaths() []string {
	allowlist := make([]string, 0, 4)
	if p := strings.TrimSpace(d.cfg.DefaultRepoPath); p != "" {
		allowlist = append(allowlist, p)
	}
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
		resolved, rpcErr := d.resolveAllowedRepo(p.RepoPath)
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
		resolved, rpcErr := d.resolveAllowedRepo(p.RepoPath)
		if rpcErr != nil {
			return nil, rpcErr
		}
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
		resolved, rpcErr := d.resolveAllowedRepo(p.RepoPath)
		if rpcErr != nil {
			return nil, rpcErr
		}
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

func (d *Daemon) resolveAllowedRepo(requested string) (string, *daemonRPCError) {
	target := strings.TrimSpace(requested)
	if target == "" {
		target = strings.TrimSpace(d.cfg.DefaultRepoPath)
	}
	if target == "" {
		return "", &daemonRPCError{Code: -32000, Message: "repository is not allowed on this host"}
	}
	resolved, err := swarm.ResolveGitRepoPath(target, d.allowedRepoPaths())
	if err != nil {
		// Return one uniform message to avoid leaking whether unallowed local paths exist.
		return "", &daemonRPCError{Code: -32000, Message: "repository is not allowed on this host"}
	}
	return resolved, nil
}

// mapRepoRPCError maps internal git/bundle errors to static safe messages so raw git stderr,
// local filesystem paths, and tokens are never returned to callers.
func mapRepoRPCError(method string, err error) *daemonRPCError {
	switch {
	case errors.Is(err, swarm.ErrGitRepoNotAllowed), errors.Is(err, swarm.ErrGitRepoInvalid):
		return &daemonRPCError{Code: -32000, Message: "repository is not allowed on this host"}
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
