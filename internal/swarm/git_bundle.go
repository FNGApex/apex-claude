package swarm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultMaxGitBundleBytes caps raw git bundle size at 4 MiB (~5.33 MiB base64),
	// staying comfortably inside swarmd's 8 MiB request and 16 MiB response RPC caps.
	DefaultMaxGitBundleBytes int64 = 4 << 20

	// QuarantineRefPrefix isolates all imported fleet bundles from local branches and HEAD.
	QuarantineRefPrefix = "refs/apex-fleet/incoming/"

	defaultGitCommandTimeout = 60 * time.Second
	maxGitMetadataOutput     = 1 << 20 // 1 MiB for rev-list / list-heads / rev-parse
	maxGitStderrBytes        = 8 << 10 // 8 KiB bounded stderr capture
	maxGitBundleHeaderBytes  = 64 << 10
	gitStreamChunkBytes      = 32 << 10
)

var (
	gitBundleV2Header  = []byte("# v2 git bundle\n")
	gitBundleV3Header  = []byte("# v3 git bundle\n")
	gitBundleHeaderEnd = []byte("\n\n")
	gitPackMagic       = []byte("PACK")
)

var (
	ErrGitRepoNotAllowed      = errors.New("git repository is not allowed")
	ErrGitRepoInvalid         = errors.New("invalid git repository path")
	ErrGitBranchInvalid       = errors.New("invalid git branch name")
	ErrGitCommitInvalid       = errors.New("invalid git commit sha")
	ErrGitRefNotFound         = errors.New("git ref or commit not found")
	ErrGitBundleTooLarge      = errors.New("git bundle exceeds maximum size")
	ErrGitBundleInvalid       = errors.New("invalid git bundle")
	ErrGitBundlePathInvalid   = errors.New("invalid git bundle file path")
	ErrGitQuarantineCollision = errors.New("quarantine ref already exists")
	ErrGitUnavailable         = errors.New("git executable unavailable")
)

var (
	gitBranchAllowRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	gitCommitSHARe   = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// GitRepoInfo identifies a git repository's lineage across hosts using root commit SHAs
// without exposing remote URLs or credentials.
type GitRepoInfo struct {
	RepoPath    string   `json:"repoPath"`
	RootCommits []string `json:"rootCommits"`
	HeadCommit  string   `json:"headCommit,omitempty"`
	HeadBranch  string   `json:"headBranch,omitempty"`
}

// GitBundleExportOptions configures branch bundle export.
// Exporting without BaseCommit includes the branch's entire reachable history, which can
// exceed MaxBytes on large repositories; pass BaseCommit for incremental bundles.
type GitBundleExportOptions struct {
	BaseCommit string
	// PreferIncremental permits a full bounded export if the peer tip is unavailable.
	PreferIncremental bool
	MaxBytes          int64
}

// GitBundleExport holds a verified single-branch git bundle exported from a repository.
type GitBundleExport struct {
	Branch string `json:"branch"`
	Commit string `json:"commit"`
	Bundle []byte `json:"-"`
	Bytes  int64  `json:"bytes"`
}

// GitBundleImportOptions configures branch bundle verification and quarantine import.
type GitBundleImportOptions struct {
	MaxBytes       int64
	ExpectedCommit string
	// HostID selects a stable create-only ref. Empty preserves unique legacy imports.
	HostID string
}

// GitBundleImport reports the quarantine ref populated from an imported bundle.
// Imported commits are untrusted and are never merged, checked out, or applied to existing refs.
type GitBundleImport struct {
	Branch        string `json:"branch"`
	Commit        string `json:"commit"`
	QuarantineRef string `json:"quarantineRef"`
	Bytes         int64  `json:"bytes"`
}

// ValidateGitBranchName enforces a strict short branch name allowlist (e.g. "feat/foo",
// "swarm/feat-009") to prevent git option injection, path traversal, and invalid ref formats.
func ValidateGitBranchName(branch string) error {
	if branch == "" || len(branch) > 200 {
		return fmt.Errorf("%w: length out of range", ErrGitBranchInvalid)
	}
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("%w: leading dash not allowed", ErrGitBranchInvalid)
	}
	for i := 0; i < len(branch); i++ {
		b := branch[i]
		if b < 0x20 || b >= 0x7f {
			return fmt.Errorf("%w: control or non-ascii character", ErrGitBranchInvalid)
		}
	}
	if !gitBranchAllowRe.MatchString(branch) {
		return fmt.Errorf("%w: disallowed characters", ErrGitBranchInvalid)
	}
	if strings.Contains(branch, "..") ||
		strings.Contains(branch, "//") ||
		strings.Contains(branch, "/.") ||
		strings.HasPrefix(branch, "/") ||
		strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") ||
		strings.HasSuffix(branch, ".lock") ||
		strings.Contains(branch, ".lock/") {
		return fmt.Errorf("%w: disallowed ref sequence", ErrGitBranchInvalid)
	}
	if branch == "HEAD" || strings.HasPrefix(branch, "HEAD/") ||
		branch == "refs" || strings.HasPrefix(branch, "refs/") {
		return fmt.Errorf("%w: reserved ref name", ErrGitBranchInvalid)
	}
	for _, seg := range strings.Split(branch, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("%w: invalid path segment", ErrGitBranchInvalid)
		}
	}
	return nil
}

// ValidateFleetHostID allows one ref segment outside the legacy incoming namespace.
func ValidateFleetHostID(hostID string) error {
	if ValidateGitBranchName(hostID) != nil || strings.Contains(hostID, "/") ||
		strings.EqualFold(hostID, "incoming") || strings.EqualFold(hostID, "local") || strings.EqualFold(hostID, "auto") {
		return errors.New("invalid fleet host ID")
	}
	return nil
}

// FleetQuarantineRef builds the exact create-only destination for a paired host.
func FleetQuarantineRef(hostID, branch string) (string, error) {
	if err := ValidateFleetHostID(hostID); err != nil {
		return "", err
	}
	if err := ValidateGitBranchName(branch); err != nil {
		return "", err
	}
	return "refs/apex-fleet/" + hostID + "/" + branch, nil
}

// ValidateGitCommitSHA validates a full lowercase hexadecimal SHA-1 (40 chars) or SHA-256 (64 chars).
func ValidateGitCommitSHA(sha string) error {
	if !gitCommitSHARe.MatchString(sha) {
		return fmt.Errorf("%w: expected 40 or 64 lowercase hex chars", ErrGitCommitInvalid)
	}
	return nil
}

// ResolveGitRepoPath canonicalizes repoPath, resolves symlinks, checks the optional allowlist
// (failing closed if allowlist is non-nil and empty), and verifies the path is a git repository top-level.
func ResolveGitRepoPath(repoPath string, allowlist []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return resolveGitRepoPath(ctx, repoPath, allowlist)
}

func resolveGitRepoPath(ctx context.Context, repoPath string, allowlist []string) (string, error) {
	if strings.TrimSpace(repoPath) == "" || strings.ContainsRune(repoPath, 0) {
		return "", fmt.Errorf("%w: empty or invalid path", ErrGitRepoInvalid)
	}
	if !filepath.IsAbs(repoPath) {
		return "", fmt.Errorf("%w: path must be absolute", ErrGitRepoInvalid)
	}
	abs, err := filepath.Abs(filepath.Clean(repoPath))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitRepoInvalid, err)
	}
	lfi, err := os.Lstat(abs)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitRepoInvalid, err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: symlink repo path rejected", ErrGitRepoNotAllowed)
	}
	if !lfi.IsDir() {
		return "", fmt.Errorf("%w: not a directory", ErrGitRepoInvalid)
	}

	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitRepoInvalid, err)
	}
	resolved, err = filepath.Abs(filepath.Clean(resolved))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitRepoInvalid, err)
	}
	fiReq, err := os.Stat(resolved)
	if err != nil || !fiReq.IsDir() {
		return "", fmt.Errorf("%w: resolved path is not a directory", ErrGitRepoInvalid)
	}

	if allowlist != nil {
		matched := false
		for _, entry := range allowlist {
			entry = strings.TrimSpace(entry)
			if entry == "" || strings.ContainsRune(entry, 0) || !filepath.IsAbs(entry) {
				continue
			}
			entryAbs, err := filepath.Abs(filepath.Clean(entry))
			if err != nil {
				continue
			}
			entryResolved, err := filepath.EvalSymlinks(entryAbs)
			if err != nil {
				continue
			}
			entryResolved, err = filepath.Abs(filepath.Clean(entryResolved))
			if err != nil {
				continue
			}
			fiAllowed, err := os.Stat(entryResolved)
			if err != nil || !fiAllowed.IsDir() {
				continue
			}
			if os.SameFile(fiReq, fiAllowed) && sameResolvedPath(resolved, entryResolved) {
				matched = true
				break
			}
		}
		if !matched {
			return "", fmt.Errorf("%w: path is outside allowlist", ErrGitRepoNotAllowed)
		}
	}

	gitPath, err := resolveGitBinary()
	if err != nil {
		return "", err
	}
	hooksDir, err := os.MkdirTemp("", "apex-git-nohooks-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(hooksDir)

	topOut, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: not a git working tree", ErrGitRepoInvalid)
	}
	topPath := filepath.Clean(filepath.FromSlash(strings.TrimSpace(topOut)))
	if topPath == "" {
		return "", fmt.Errorf("%w: empty git toplevel", ErrGitRepoInvalid)
	}
	topResolved, err := filepath.EvalSymlinks(topPath)
	if err != nil {
		return "", fmt.Errorf("%w: resolve git toplevel", ErrGitRepoInvalid)
	}
	topResolved, err = filepath.Abs(filepath.Clean(topResolved))
	if err != nil {
		return "", fmt.Errorf("%w: canonicalize git toplevel", ErrGitRepoInvalid)
	}
	fiTop, err := os.Stat(topResolved)
	if err != nil || !os.SameFile(fiReq, fiTop) {
		return "", fmt.Errorf("%w: path is not repository top-level", ErrGitRepoInvalid)
	}
	return resolved, nil
}

// InspectGitRepo returns canonical repository identity metadata (root commit SHAs, HEAD commit,
// and HEAD branch) without reading remote configs or leaking remote URLs/tokens.
func InspectGitRepo(ctx context.Context, repoPath string) (GitRepoInfo, error) {
	ctx, cancel := ensureGitContext(ctx)
	defer cancel()

	resolved, err := resolveGitRepoPath(ctx, repoPath, nil)
	if err != nil {
		return GitRepoInfo{}, err
	}
	gitPath, err := resolveGitBinary()
	if err != nil {
		return GitRepoInfo{}, err
	}
	hooksDir, err := os.MkdirTemp("", "apex-git-nohooks-*")
	if err != nil {
		return GitRepoInfo{}, err
	}
	defer os.RemoveAll(hooksDir)

	info := GitRepoInfo{
		RepoPath:    resolved,
		RootCommits: []string{},
	}

	if branchOut, _, bErr := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "symbolic-ref", "--no-recurse", "-q", "HEAD"); bErr == nil {
		if branch, ok := strings.CutPrefix(strings.TrimRight(branchOut, "\r\n"), "refs/heads/"); ok {
			info.HeadBranch = branch
		}
	}

	headOut, _, hErr := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "rev-parse", "--verify", "--quiet", "--end-of-options", "HEAD^{commit}")
	if hErr != nil {
		// Unborn HEAD (empty repo with no commits yet).
		return info, nil
	}
	headSHA := strings.TrimSpace(headOut)
	if err := ValidateGitCommitSHA(headSHA); err != nil {
		return GitRepoInfo{}, err
	}
	info.HeadCommit = headSHA

	rootsOut, _, rErr := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "rev-list", "--max-parents=0", "HEAD")
	if rErr != nil {
		return GitRepoInfo{}, fmt.Errorf("%w: inspect root commits", ErrGitRepoInvalid)
	}
	var roots []string
	for _, line := range strings.Split(strings.TrimSpace(rootsOut), "\n") {
		sha := strings.TrimSpace(line)
		if sha == "" {
			continue
		}
		if err := ValidateGitCommitSHA(sha); err != nil {
			return GitRepoInfo{}, err
		}
		if !slices.Contains(roots, sha) {
			roots = append(roots, sha)
		}
	}
	slices.Sort(roots)
	info.RootCommits = roots
	return info, nil
}

// ExportBranchBundle exports ONLY refs/heads/<branch> (never --all, tags, or other refs)
// into a bounded byte slice, terminating git immediately if the stream exceeds MaxBytes.
//
// Note: exporting without opts.BaseCommit can include the branch's entire commit history.
// Provide opts.BaseCommit when the destination already has that commit to produce a smaller
// incremental bundle.
func ExportBranchBundle(ctx context.Context, repoPath, branch string, opts GitBundleExportOptions) (GitBundleExport, error) {
	ctx, cancel := ensureGitContext(ctx)
	defer cancel()

	resolved, err := resolveGitRepoPath(ctx, repoPath, nil)
	if err != nil {
		return GitBundleExport{}, err
	}
	if err := ValidateGitBranchName(branch); err != nil {
		return GitBundleExport{}, err
	}
	if opts.BaseCommit != "" {
		if err := ValidateGitCommitSHA(opts.BaseCommit); err != nil {
			return GitBundleExport{}, err
		}
	}
	maxBytes := normalizeMaxBundleBytes(opts.MaxBytes)

	gitPath, err := resolveGitBinary()
	if err != nil {
		return GitBundleExport{}, err
	}
	hooksDir, err := os.MkdirTemp("", "apex-git-nohooks-*")
	if err != nil {
		return GitBundleExport{}, err
	}
	defer os.RemoveAll(hooksDir)

	fullRef := "refs/heads/" + branch
	if _, code, _ := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "symbolic-ref", "--no-recurse", "-q", fullRef); code != 1 {
		return GitBundleExport{}, fmt.Errorf("%w: expected direct branch", ErrGitBranchInvalid)
	}
	headOut, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir,
		"show-ref", "--verify", "--hash", "--", fullRef)
	if err != nil {
		return GitBundleExport{}, fmt.Errorf("%w: branch %q", ErrGitRefNotFound, branch)
	}
	commitSHA := strings.TrimSpace(headOut)
	if err := ValidateGitCommitSHA(commitSHA); err != nil {
		return GitBundleExport{}, err
	}

	bundleArgs := []string{"bundle", "create", "-", fullRef}
	if opts.BaseCommit != "" {
		baseOut, _, bErr := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir,
			"rev-parse", "--verify", "--quiet", "--end-of-options", opts.BaseCommit+"^{commit}")
		if bErr != nil || strings.TrimSpace(baseOut) != opts.BaseCommit {
			if !opts.PreferIncremental {
				return GitBundleExport{}, fmt.Errorf("%w: base commit not found", ErrGitRefNotFound)
			}
		} else if opts.PreferIncremental {
			// Excluding the tip itself (or a descendant) produces an empty bundle.
			_, code, _ := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "merge-base", "--is-ancestor", commitSHA, opts.BaseCommit)
			switch code {
			case 0:
				// The peer already has this history. Send only the tip.
				bundleArgs = append(bundleArgs, "--max-count=1")
			case 1:
				bundleArgs = append(bundleArgs, "^"+opts.BaseCommit)
			default:
				return GitBundleExport{}, fmt.Errorf("%w: cannot check bundle base", ErrGitBundleInvalid)
			}
		} else {
			bundleArgs = append(bundleArgs, "^"+opts.BaseCommit)
		}
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	cmd := newHardenedGitCommand(runCtx, gitPath, resolved, hooksDir, bundleArgs...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return GitBundleExport{}, err
	}
	stderr := &limitedBuffer{limit: maxGitStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return GitBundleExport{}, fmt.Errorf("%w: start git bundle create", ErrGitUnavailable)
	}

	var out bytes.Buffer
	chunk := make([]byte, gitStreamChunkBytes)
	var total int64
	exceeded := false
	for {
		n, rerr := stdout.Read(chunk)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				exceeded = true
				_ = stdout.Close()
				runCancel()
				break
			}
			out.Write(chunk[:n])
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			runCancel()
			_ = cmd.Wait()
			if ctx.Err() != nil {
				return GitBundleExport{}, ctx.Err()
			}
			return GitBundleExport{}, fmt.Errorf("%w: read bundle stream", ErrGitBundleInvalid)
		}
	}

	waitErr := cmd.Wait()
	if exceeded {
		return GitBundleExport{}, fmt.Errorf("%w: exceeds %d bytes", ErrGitBundleTooLarge, maxBytes)
	}
	if ctx.Err() != nil {
		return GitBundleExport{}, ctx.Err()
	}
	if waitErr != nil {
		return GitBundleExport{}, fmt.Errorf("%w: git bundle create failed", ErrGitBundleInvalid)
	}
	if out.Len() == 0 {
		return GitBundleExport{}, fmt.Errorf("%w: empty bundle output", ErrGitBundleInvalid)
	}

	// Ref resolution and bundle creation are separate git commands. Never send
	// a different branch or tip if the ref moved in between.
	header, _, ok := bytes.Cut(out.Bytes(), gitBundleHeaderEnd)
	if !ok || !bytes.HasSuffix(header, []byte("\n"+commitSHA+" "+fullRef)) {
		return GitBundleExport{}, fmt.Errorf("%w: branch changed during export", ErrGitBundleInvalid)
	}
	return GitBundleExport{
		Branch: branch,
		Commit: commitSHA,
		Bundle: out.Bytes(),
		Bytes:  int64(out.Len()),
	}, nil
}

// ExportBranchBundleToFile exports a single branch bundle and atomically writes it to bundlePath.
// It rejects symlinks on bundlePath (or its parent directory) and any ".." path traversal segments.
func ExportBranchBundleToFile(ctx context.Context, repoPath, branch, bundlePath string, opts GitBundleExportOptions) (GitBundleExport, error) {
	absTarget, err := validateBundleFilePath(bundlePath, false)
	if err != nil {
		return GitBundleExport{}, err
	}
	exp, err := ExportBranchBundle(ctx, repoPath, branch, opts)
	if err != nil {
		return GitBundleExport{}, err
	}

	dir := filepath.Dir(absTarget)
	tmp, err := os.CreateTemp(dir, ".apex-bundle-*.tmp")
	if err != nil {
		return GitBundleExport{}, fmt.Errorf("%w: create temp file", ErrGitBundlePathInvalid)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return GitBundleExport{}, err
	}
	if _, err := tmp.Write(exp.Bundle); err != nil {
		_ = tmp.Close()
		return GitBundleExport{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return GitBundleExport{}, err
	}
	if err := tmp.Close(); err != nil {
		return GitBundleExport{}, err
	}

	// Re-check target path immediately before atomic rename to prevent symlink replacement.
	if fi, lErr := os.Lstat(absTarget); lErr == nil {
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || fi.IsDir() {
			return GitBundleExport{}, fmt.Errorf("%w: target path is symlink or directory", ErrGitBundlePathInvalid)
		}
	} else if !errors.Is(lErr, os.ErrNotExist) {
		return GitBundleExport{}, fmt.Errorf("%w: stat target path", ErrGitBundlePathInvalid)
	}
	if err := os.Rename(tmpPath, absTarget); err != nil {
		return GitBundleExport{}, err
	}
	return exp, nil
}

// ImportBranchBundle verifies a single-branch bundle and creates a new quarantine
// ref (host-scoped or unique legacy) without modifying HEAD or any existing ref.
func ImportBranchBundle(ctx context.Context, repoPath, branch string, bundle []byte, opts GitBundleImportOptions) (GitBundleImport, error) {
	maxBytes := normalizeMaxBundleBytes(opts.MaxBytes)
	if len(bundle) == 0 {
		return GitBundleImport{}, fmt.Errorf("%w: empty bundle", ErrGitBundleInvalid)
	}
	if int64(len(bundle)) > maxBytes {
		return GitBundleImport{}, fmt.Errorf("%w: exceeds %d bytes", ErrGitBundleTooLarge, maxBytes)
	}
	return ImportBranchBundleFromReader(ctx, repoPath, branch, bytes.NewReader(bundle), opts)
}

// ImportBranchBundleBase64 validates the encoded size BEFORE decoding base64 and streams the
// decoded bundle directly into ImportBranchBundleFromReader.
func ImportBranchBundleBase64(ctx context.Context, repoPath, branch, bundleBase64 string, opts GitBundleImportOptions) (GitBundleImport, error) {
	maxBytes := normalizeMaxBundleBytes(opts.MaxBytes)
	if len(bundleBase64) == 0 {
		return GitBundleImport{}, fmt.Errorf("%w: empty bundle", ErrGitBundleInvalid)
	}
	pad := 0
	if strings.HasSuffix(bundleBase64, "==") {
		pad = 2
	} else if strings.HasSuffix(bundleBase64, "=") {
		pad = 1
	}
	decodedLen := int64(base64.StdEncoding.DecodedLen(len(bundleBase64))) - int64(pad)
	if decodedLen > maxBytes {
		return GitBundleImport{}, fmt.Errorf("%w: exceeds %d bytes", ErrGitBundleTooLarge, maxBytes)
	}
	if len(bundleBase64)%4 != 0 {
		return GitBundleImport{}, fmt.Errorf("%w: invalid base64 length", ErrGitBundleInvalid)
	}
	if strings.ContainsAny(bundleBase64, "\r\n \t") {
		return GitBundleImport{}, fmt.Errorf("%w: whitespace in base64 payload", ErrGitBundleInvalid)
	}
	if decodedLen <= 0 {
		return GitBundleImport{}, fmt.Errorf("%w: empty bundle", ErrGitBundleInvalid)
	}
	dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(bundleBase64))
	return ImportBranchBundleFromReader(ctx, repoPath, branch, dec, opts)
}

// ImportBranchBundleFromFile validates bundlePath (rejecting symlinks and ".." traversal),
// checks file size, and streams the file into ImportBranchBundleFromReader.
func ImportBranchBundleFromFile(ctx context.Context, repoPath, branch, bundlePath string, opts GitBundleImportOptions) (GitBundleImport, error) {
	absPath, err := validateBundleFilePath(bundlePath, true)
	if err != nil {
		return GitBundleImport{}, err
	}
	maxBytes := normalizeMaxBundleBytes(opts.MaxBytes)

	f, err := os.Open(absPath)
	if err != nil {
		return GitBundleImport{}, fmt.Errorf("%w: open bundle file", ErrGitBundlePathInvalid)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return GitBundleImport{}, fmt.Errorf("%w: bundle path is not a regular file", ErrGitBundlePathInvalid)
	}
	if fi.Size() <= 0 {
		return GitBundleImport{}, fmt.Errorf("%w: empty bundle file", ErrGitBundleInvalid)
	}
	if fi.Size() > maxBytes {
		return GitBundleImport{}, fmt.Errorf("%w: exceeds %d bytes", ErrGitBundleTooLarge, maxBytes)
	}
	return ImportBranchBundleFromReader(ctx, repoPath, branch, f, opts)
}

// ImportBranchBundleFromReader streams r into a private 0600 temp file (aborting immediately if
// it exceeds MaxBytes), verifies the bundle contains ONLY refs/heads/<branch>, runs git bundle
// verify, unpacks the embedded packfile via git index-pack --strict --fix-thin --stdin, verifies
// the target object is strictly a commit, and atomically creates a unique quarantine ref without
// modifying HEAD or any existing ref.
func ImportBranchBundleFromReader(ctx context.Context, repoPath, branch string, r io.Reader, opts GitBundleImportOptions) (GitBundleImport, error) {
	ctx, cancel := ensureGitContext(ctx)
	defer cancel()

	if r == nil {
		return GitBundleImport{}, fmt.Errorf("%w: nil reader", ErrGitBundleInvalid)
	}
	resolved, err := resolveGitRepoPath(ctx, repoPath, nil)
	if err != nil {
		return GitBundleImport{}, err
	}
	if err := ValidateGitBranchName(branch); err != nil {
		return GitBundleImport{}, err
	}
	var quarantineRef string
	if opts.HostID != "" {
		quarantineRef, err = FleetQuarantineRef(opts.HostID, branch)
		if err != nil {
			return GitBundleImport{}, err
		}
	}
	if opts.ExpectedCommit != "" {
		if err := ValidateGitCommitSHA(opts.ExpectedCommit); err != nil {
			return GitBundleImport{}, err
		}
	}
	maxBytes := normalizeMaxBundleBytes(opts.MaxBytes)

	gitPath, err := resolveGitBinary()
	if err != nil {
		return GitBundleImport{}, err
	}
	hooksDir, err := os.MkdirTemp("", "apex-git-nohooks-*")
	if err != nil {
		return GitBundleImport{}, err
	}
	defer os.RemoveAll(hooksDir)

	tmpFile, err := os.CreateTemp("", "apex-git-bundle-*.bundle")
	if err != nil {
		return GitBundleImport{}, err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return GitBundleImport{}, err
	}

	chunk := make([]byte, gitStreamChunkBytes)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			_ = tmpFile.Close()
			return GitBundleImport{}, err
		}
		n, rerr := r.Read(chunk)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				_ = tmpFile.Close()
				_ = os.Remove(tmpPath)
				return GitBundleImport{}, fmt.Errorf("%w: exceeds %d bytes", ErrGitBundleTooLarge, maxBytes)
			}
			if _, werr := tmpFile.Write(chunk[:n]); werr != nil {
				_ = tmpFile.Close()
				return GitBundleImport{}, werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			_ = tmpFile.Close()
			return GitBundleImport{}, fmt.Errorf("%w: read bundle", ErrGitBundleInvalid)
		}
	}
	if err := tmpFile.Close(); err != nil {
		return GitBundleImport{}, err
	}
	if total == 0 {
		return GitBundleImport{}, fmt.Errorf("%w: empty bundle", ErrGitBundleInvalid)
	}

	// 1. Inspect bundle heads strictly: require EXACTLY ONE head matching refs/heads/<branch>.
	headsOut, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "bundle", "list-heads", "--", tmpPath)
	if err != nil {
		return GitBundleImport{}, fmt.Errorf("%w: list-heads failed", ErrGitBundleInvalid)
	}
	expectedRef := "refs/heads/" + branch
	advertisedSHA, err := parseSingleBundleHead(headsOut, expectedRef)
	if err != nil {
		return GitBundleImport{}, err
	}
	if opts.ExpectedCommit != "" && advertisedSHA != opts.ExpectedCommit {
		return GitBundleImport{}, fmt.Errorf("%w: advertised commit does not match expected commit", ErrGitBundleInvalid)
	}

	// 2. Verify bundle integrity and prerequisites inside target repo.
	if _, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "bundle", "verify", "--", tmpPath); err != nil {
		return GitBundleImport{}, fmt.Errorf("%w: bundle verify failed", ErrGitBundleInvalid)
	}

	// 3. Unpack the embedded packfile directly with git index-pack --strict --fix-thin --stdin.
	// Unlike git bundle unbundle (which invokes index-pack without --strict and silently bypasses
	// transfer.fsckObjects), this enforces strict fsck on every object before installing any
	// packfile while still completely bypassing git fetch, URL transport, url.*.insteadOf, and
	// core.sshCommand.
	if err := indexBundlePackfile(ctx, gitPath, resolved, hooksDir, tmpPath, maxBytes); err != nil {
		return GitBundleImport{}, err
	}

	// 4. Verify the unpacked object is strictly a commit BEFORE creating any ref.
	objType, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "cat-file", "-t", "--", advertisedSHA)
	if err != nil || strings.TrimSpace(objType) != "commit" {
		return GitBundleImport{}, fmt.Errorf("%w: imported object is not a commit", ErrGitBundleInvalid)
	}
	commitOut, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir,
		"rev-parse", "--verify", "--quiet", "--end-of-options", advertisedSHA+"^{commit}")
	if err != nil || strings.TrimSpace(commitOut) != advertisedSHA {
		return GitBundleImport{}, fmt.Errorf("%w: imported object failed commit verification", ErrGitBundleInvalid)
	}

	// 5. Create only. Even a dangling symbolic ref counts as a collision.
	if quarantineRef == "" {
		quarantineRef, err = newQuarantineRef(branch)
		if err != nil {
			return GitBundleImport{}, err
		}
	}
	if opts.HostID != "" {
		head, code, _ := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "symbolic-ref", "-q", "HEAD")
		if code != 1 && (code != 0 || strings.EqualFold(strings.TrimSpace(head), quarantineRef)) {
			return GitBundleImport{}, ErrGitQuarantineCollision
		}
	}
	if _, code, _ := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir, "symbolic-ref", "--no-recurse", "-q", quarantineRef); code != 1 {
		return GitBundleImport{}, ErrGitQuarantineCollision
	}
	exists, err := gitRefExists(ctx, gitPath, resolved, hooksDir, quarantineRef)
	if err != nil {
		return GitBundleImport{}, err
	}
	if exists {
		return GitBundleImport{}, fmt.Errorf("%w: %s", ErrGitQuarantineCollision, quarantineRef)
	}
	if _, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir,
		"update-ref", "--no-deref", "--", quarantineRef, advertisedSHA, ""); err != nil {
		if existsAfter, eErr := gitRefExists(ctx, gitPath, resolved, hooksDir, quarantineRef); eErr == nil && existsAfter {
			return GitBundleImport{}, fmt.Errorf("%w: %s", ErrGitQuarantineCollision, quarantineRef)
		}
		return GitBundleImport{}, fmt.Errorf("%w: create quarantine ref failed", ErrGitBundleInvalid)
	}

	// 6. Confirm the imported quarantine ref resolves to the exact advertised commit SHA.
	gotOut, _, err := runHardenedGitOutput(ctx, gitPath, resolved, hooksDir,
		"show-ref", "--verify", "--hash", "--", quarantineRef)
	if err != nil || strings.TrimSpace(gotOut) != advertisedSHA {
		_, _, _ = runHardenedGitOutput(ctx, gitPath, resolved, hooksDir,
			"update-ref", "-d", "--no-deref", "--", quarantineRef, advertisedSHA)
		if err != nil {
			return GitBundleImport{}, fmt.Errorf("%w: verify imported quarantine ref", ErrGitBundleInvalid)
		}
		return GitBundleImport{}, fmt.Errorf("%w: imported commit mismatch", ErrGitBundleInvalid)
	}

	return GitBundleImport{
		Branch:        branch,
		Commit:        advertisedSHA,
		QuarantineRef: quarantineRef,
		Bytes:         total,
	}, nil
}

func indexBundlePackfile(ctx context.Context, gitPath, repoPath, hooksDir, bundlePath string, maxBytes int64) error {
	f, err := os.Open(bundlePath)
	if err != nil {
		return fmt.Errorf("%w: open bundle file", ErrGitBundleInvalid)
	}
	defer f.Close()

	packOffset, err := locateBundlePackOffset(f)
	if err != nil {
		return err
	}
	if _, err := f.Seek(packOffset, io.SeekStart); err != nil {
		return fmt.Errorf("%w: seek bundle packfile", ErrGitBundleInvalid)
	}

	indexOut, _, err := runHardenedGitOutputWithStdin(
		ctx, gitPath, repoPath, hooksDir,
		io.LimitReader(f, maxBytes),
		"index-pack", "--strict", "--fix-thin", "--stdin",
	)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: index-pack strict verification failed", ErrGitBundleInvalid)
	}
	return validateIndexPackOutput(indexOut)
}

func locateBundlePackOffset(r io.Reader) (int64, error) {
	headerBuf, err := io.ReadAll(io.LimitReader(r, maxGitBundleHeaderBytes+int64(len(gitPackMagic))))
	if err != nil {
		return 0, fmt.Errorf("%w: read bundle header", ErrGitBundleInvalid)
	}
	var prefixLen int
	switch {
	case bytes.HasPrefix(headerBuf, gitBundleV2Header):
		prefixLen = len(gitBundleV2Header)
	case bytes.HasPrefix(headerBuf, gitBundleV3Header):
		prefixLen = len(gitBundleV3Header)
	default:
		return 0, fmt.Errorf("%w: unsupported or malformed bundle header", ErrGitBundleInvalid)
	}

	sepIdx := bytes.Index(headerBuf, gitBundleHeaderEnd)
	if sepIdx < prefixLen {
		return 0, fmt.Errorf("%w: missing bundle header terminator", ErrGitBundleInvalid)
	}
	packOffset := sepIdx + len(gitBundleHeaderEnd)
	if packOffset > maxGitBundleHeaderBytes {
		return 0, fmt.Errorf("%w: bundle header exceeds maximum size", ErrGitBundleInvalid)
	}
	if len(headerBuf) < packOffset+len(gitPackMagic) || !bytes.Equal(headerBuf[packOffset:packOffset+len(gitPackMagic)], gitPackMagic) {
		return 0, fmt.Errorf("%w: missing PACK magic after bundle header", ErrGitBundleInvalid)
	}
	return int64(packOffset), nil
}

func validateIndexPackOutput(out string) error {
	line := strings.TrimRight(out, "\r\n")
	if strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("%w: unexpected multi-line index-pack output", ErrGitBundleInvalid)
	}
	kind, sha, ok := strings.Cut(line, "\t")
	if !ok || (kind != "pack" && kind != "keep") {
		return fmt.Errorf("%w: unexpected index-pack output", ErrGitBundleInvalid)
	}
	if err := ValidateGitCommitSHA(sha); err != nil {
		return fmt.Errorf("%w: invalid index-pack checksum", ErrGitBundleInvalid)
	}
	return nil
}

func parseSingleBundleHead(out, expectedRef string) (string, error) {
	var lines []string
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimRight(raw, "\r")
		if line == "" {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) != 1 {
		return "", fmt.Errorf("%w: expected 1 bundle head, got %d", ErrGitBundleInvalid, len(lines))
	}
	sha, ref, ok := strings.Cut(lines[0], " ")
	if !ok || sha == "" || ref == "" || strings.ContainsAny(ref, " \t") {
		return "", fmt.Errorf("%w: malformed bundle head entry", ErrGitBundleInvalid)
	}
	if err := ValidateGitCommitSHA(sha); err != nil {
		return "", fmt.Errorf("%w: invalid head sha", ErrGitBundleInvalid)
	}
	if ref != expectedRef {
		return "", fmt.Errorf("%w: unexpected bundle ref %q", ErrGitBundleInvalid, ref)
	}
	return sha, nil
}

func newQuarantineRef(branch string) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	ts := time.Now().UTC().Format("20060102T150405Z")
	return QuarantineRefPrefix + branch + "/" + ts + "-" + hex.EncodeToString(buf), nil
}

func gitRefExists(ctx context.Context, gitPath, repoPath, hooksDir, fullRef string) (bool, error) {
	_, exitCode, err := runHardenedGitOutput(ctx, gitPath, repoPath, hooksDir,
		"show-ref", "--verify", "--quiet", "--", fullRef)
	if err == nil {
		return true, nil
	}
	if exitCode == 1 && ctx.Err() == nil {
		return false, nil
	}
	return false, err
}

func validateBundleFilePath(bundlePath string, mustExist bool) (string, error) {
	if strings.TrimSpace(bundlePath) == "" || strings.ContainsRune(bundlePath, 0) {
		return "", fmt.Errorf("%w: empty or invalid path", ErrGitBundlePathInvalid)
	}
	for _, seg := range strings.FieldsFunc(bundlePath, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("%w: parent directory traversal not allowed", ErrGitBundlePathInvalid)
		}
	}
	abs, err := filepath.Abs(filepath.Clean(bundlePath))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitBundlePathInvalid, err)
	}
	// Walk abs and every ancestor directory up to the filesystem root, rejecting any symlink or
	// Windows junction/reparse point component.
	for cur := abs; ; {
		if lfi, lErr := os.Lstat(cur); lErr == nil {
			if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return "", fmt.Errorf("%w: symlink component in bundle path rejected", ErrGitBundlePathInvalid)
			}
		} else if !errors.Is(lErr, os.ErrNotExist) {
			return "", fmt.Errorf("%w: stat bundle path component", ErrGitBundlePathInvalid)
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	parent := filepath.Dir(abs)
	pfi, err := os.Lstat(parent)
	if err != nil {
		return "", fmt.Errorf("%w: parent directory inaccessible", ErrGitBundlePathInvalid)
	}
	if pfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !pfi.IsDir() {
		return "", fmt.Errorf("%w: parent directory is symlink or not a directory", ErrGitBundlePathInvalid)
	}

	fi, err := os.Lstat(abs)
	if mustExist {
		if err != nil {
			return "", fmt.Errorf("%w: bundle file inaccessible", ErrGitBundlePathInvalid)
		}
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", fmt.Errorf("%w: symlink bundle path rejected", ErrGitBundlePathInvalid)
		}
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("%w: bundle path is not a regular file", ErrGitBundlePathInvalid)
		}
		return abs, nil
	}
	if err == nil {
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", fmt.Errorf("%w: symlink bundle path rejected", ErrGitBundlePathInvalid)
		}
		if fi.IsDir() {
			return "", fmt.Errorf("%w: bundle path is a directory", ErrGitBundlePathInvalid)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: stat bundle path", ErrGitBundlePathInvalid)
	}
	return abs, nil
}

func resolveGitBinary() (string, error) {
	found, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitUnavailable, err)
	}
	abs, err := filepath.Abs(filepath.Clean(found))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitUnavailable, err)
	}
	fi, err := os.Stat(abs)
	if err != nil || fi.IsDir() || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%w: git path is not a regular file", ErrGitUnavailable)
	}
	return abs, nil
}

func newHardenedGitCommand(ctx context.Context, gitPath, repoPath, hooksDir string, args ...string) *exec.Cmd {
	fullArgs := make([]string, 0, len(args)+30)
	fullArgs = append(fullArgs,
		"--no-optional-locks",
		"-C", repoPath,
		"-c", "core.hooksPath="+hooksDir,
		"-c", "core.fsmonitor=false",
		"-c", "core.symlinks=false",
		"-c", "core.sshCommand=false",
		"-c", "core.askPass=",
		"-c", "credential.helper=",
		"-c", "core.pager=cat",
		"-c", "protocol.allow=never",
		"-c", "protocol.file.allow=always",
		"-c", "protocol.ext.allow=never",
		"-c", "transfer.fsckObjects=true",
		"-c", "fetch.fsckObjects=true",
		"-c", "submodule.recurse=false",
		"-c", "gc.auto=0",
	)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, gitPath, fullArgs...)
	cmd.Env = hardenedGitEnv()
	// Bound pipe drain wait if a canceled git subprocess leaves a grandchild holding stderr/stdout open (e.g. git pack-objects on Windows).
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func hardenedGitEnv() []string {
	inherited := os.Environ()
	env := make([]string, 0, len(inherited)+5)
	for _, kv := range inherited {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "GIT_") || upper == "SSH_ASKPASS" || upper == "LC_ALL" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"LC_ALL=C",
	)
	return env
}

func runHardenedGitOutput(ctx context.Context, gitPath, repoPath, hooksDir string, args ...string) (string, int, error) {
	return runHardenedGitOutputWithStdin(ctx, gitPath, repoPath, hooksDir, nil, args...)
}

func runHardenedGitOutputWithStdin(ctx context.Context, gitPath, repoPath, hooksDir string, stdin io.Reader, args ...string) (string, int, error) {
	cmd := newHardenedGitCommand(ctx, gitPath, repoPath, hooksDir, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdout := &limitedBuffer{limit: maxGitMetadataOutput}
	stderr := &limitedBuffer{limit: maxGitStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.String(), exitErr.ExitCode(), err
		}
		return stdout.String(), -1, err
	}
	if stdout.truncated {
		return "", -1, fmt.Errorf("%w: git output exceeded limit", ErrGitBundleInvalid)
	}
	return stdout.String(), 0, nil
}

func ensureGitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultGitCommandTimeout)
}

func normalizeMaxBundleBytes(v int64) int64 {
	if v <= 0 {
		return DefaultMaxGitBundleBytes
	}
	return v
}

func sameResolvedPath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		if len(p) > 0 {
			l.truncated = true
		}
		return len(p), nil
	}
	rem := l.limit - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
			l.truncated = true
		} else {
			l.buf.Write(p)
		}
	} else if len(p) > 0 {
		l.truncated = true
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}
