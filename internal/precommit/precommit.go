// Package precommit validates staged Git index blobs directly (never trusting the working tree) for CR/CRLF
// regressions, --owned scope enforcement, protected-path guards, and optional path-scoped check routing.
package precommit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"apex/internal/config"
)

const emptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

var binaryExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".ico": true, ".bmp": true, ".tga": true, ".dds": true, ".webp": true,
	".wav": true, ".ogg": true, ".mp3": true, ".flac": true,
	".fbx": true, ".blend": true, ".blend1": true, ".unity3d": true, ".asset": true,
	".dll": true, ".exe": true, ".pdb": true, ".so": true, ".dylib": true,
	".zip": true, ".gz": true, ".tar": true, ".7z": true, ".rar": true, ".pdf": true,
	".ttf": true, ".otf": true, ".woff": true, ".woff2": true, ".pyc": true, ".pyo": true, ".bin": true, ".pack": true,
}

// Options configures `apex precommit`.
type Options struct {
	Owned          []string
	AllowProtected bool
	RunChecks      bool
	MergeGate      bool
}

// StagedEntry is one entry from `git diff --cached --raw --no-abbrev -z --no-renames`.
type StagedEntry struct {
	OldMode string `json:"old_mode"`
	NewMode string `json:"new_mode"`
	OldSHA  string `json:"old_sha"`
	NewSHA  string `json:"new_sha"`
	Status  string `json:"status"`
	Path    string `json:"path"`
}

// CheckRun records one path-scoped check command executed during precommit.
type CheckRun struct {
	Command  string `json:"command"`
	ExitCode int    `json:"exit_code"`
	OK       bool   `json:"ok"`
	Output   string `json:"output,omitempty"`
}

// Result is the structured output of `apex precommit`.
type Result struct {
	Repo          string     `json:"repo"`
	StagedCount   int        `json:"staged_count"`
	StagedPaths   []string   `json:"staged_paths"`
	OK            bool       `json:"ok"`
	Failures      []string   `json:"failures,omitempty"`
	MatchedRoutes []string   `json:"matched_routes,omitempty"`
	SkippedChecks bool       `json:"skipped_checks,omitempty"`
	CheckRuns     []CheckRun `json:"check_runs,omitempty"`
}

// Run validates staged Git index blobs in dir and optionally runs path-scoped check routes from .apex/config.json.
func Run(dir string, opts Options) (*Result, error) {
	top, err := gitOut(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("not inside a git repository: %w", err)
	}
	repoDir := filepath.Clean(top)

	cfg, _, err := config.Load(repoDir)
	if err != nil {
		return nil, err
	}

	entries, err := stagedEntries(repoDir)
	if err != nil {
		return nil, err
	}

	res := &Result{
		Repo:        repoDir,
		StagedCount: len(entries),
		StagedPaths: make([]string, 0, len(entries)),
		OK:          true,
	}

	var protected []string
	if cfg != nil && cfg.Checks != nil && !opts.AllowProtected {
		protected = cfg.Checks.ProtectedPaths
	}

	for _, e := range entries {
		res.StagedPaths = append(res.StagedPaths, e.Path)
		if len(opts.Owned) > 0 && !MatchPattern(e.Path, opts.Owned) {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: outside --owned prefixes (%s)", e.Path, strings.Join(opts.Owned, ", ")))
		}
		if len(protected) > 0 && MatchPattern(e.Path, protected) {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: matches protected path in .apex/config.json checks.protectedPaths", e.Path))
		}
		if e.Status == "D" || e.NewMode == "000000" || e.NewMode == "120000" || e.NewMode == "160000" || isZeroSHA(e.NewSHA) {
			continue
		}
		blob, err := readBlob(repoDir, e.NewSHA)
		if err != nil {
			return nil, err
		}
		if isBinary(e.Path, blob) {
			continue
		}
		firstCR := bytes.IndexByte(blob, '\r')
		if firstCR < 0 {
			continue
		}
		hadCRAtHEAD := false
		if e.Status != "A" && e.OldMode != "000000" && e.OldMode != "120000" && e.OldMode != "160000" && !isZeroSHA(e.OldSHA) {
			headBlob, err := readBlob(repoDir, e.OldSHA)
			if err != nil {
				return nil, err
			}
			hadCRAtHEAD = bytes.IndexByte(headBlob, '\r') >= 0
		}
		if !hadCRAtHEAD {
			crCount := bytes.Count(blob, []byte{'\r'})
			firstLine := bytes.Count(blob[:firstCR], []byte{'\n'}) + 1
			origin := "file was LF-only at HEAD"
			if e.Status == "A" || isZeroSHA(e.OldSHA) {
				origin = "new staged file"
			}
			res.Failures = append(res.Failures, fmt.Sprintf("%s: CR byte (0x0d) in staged content (line %d, %d total; %s)", e.Path, firstLine, crCount, origin))
		}
	}

	if len(res.Failures) > 0 {
		res.OK = false
		return res, nil
	}

	if opts.RunChecks && cfg != nil && cfg.Checks != nil && len(cfg.Checks.Routing) > 0 && len(res.StagedPaths) > 0 {
		cmds, routes, skipped := ResolveCheckCommands(res.StagedPaths, cfg.Checks.Routing, opts.MergeGate)
		res.MatchedRoutes = routes
		res.SkippedChecks = skipped
		for _, cmdStr := range cmds {
			runRes := execShellCheck(repoDir, cmdStr)
			res.CheckRuns = append(res.CheckRuns, runRes)
			if !runRes.OK {
				res.OK = false
				res.Failures = append(res.Failures, fmt.Sprintf("check failed (exit %d): %s", runRes.ExitCode, cmdStr))
			}
		}
	}
	return res, nil
}

// ResolveCheckCommands selects deduplicated check commands for stagedPaths based on routing rules.
// Unknown paths (matching no rule) fail safe and trigger every configured command.
func ResolveCheckCommands(stagedPaths []string, routes []config.CheckRoute, mergeGate bool) (commands []string, matchedNames []string, skipped bool) {
	if len(routes) == 0 || len(stagedPaths) == 0 {
		return nil, nil, false
	}
	allMatchedSkipOnly := true
	unknownSeen := false
	matchedRouteIdx := map[int]bool{}

	for _, p := range stagedPaths {
		pathMatched := false
		pathSkipOnly := true
		for i, r := range routes {
			if len(r.WhenChanged) == 0 || MatchPattern(p, r.WhenChanged) {
				pathMatched = true
				matchedRouteIdx[i] = true
				if !r.SkipChecks {
					pathSkipOnly = false
				}
			}
		}
		if !pathMatched {
			unknownSeen = true
			allMatchedSkipOnly = false
		} else if !pathSkipOnly {
			allMatchedSkipOnly = false
		}
	}

	if allMatchedSkipOnly && !unknownSeen {
		for i, r := range routes {
			if matchedRouteIdx[i] {
				matchedNames = append(matchedNames, r.Name)
			}
		}
		return nil, matchedNames, true
	}

	seenCmd := map[string]bool{}
	for i, r := range routes {
		if !unknownSeen && !matchedRouteIdx[i] {
			continue
		}
		if r.SkipChecks {
			continue
		}
		if r.MergeGateOnly && !mergeGate {
			continue
		}
		matchedNames = append(matchedNames, r.Name)
		for _, c := range r.Commands {
			if !seenCmd[c] {
				seenCmd[c] = true
				commands = append(commands, c)
			}
		}
	}
	return commands, matchedNames, false
}

// MatchPattern returns true if repo-relative filePath matches any prefix, directory, or glob pattern.
// Supports exact file, directory prefix ("mods/Foo" or "mods/Foo/"), recursive glob ("art/**/*.png", "mods/**"),
// and standard path.Match globs.
func MatchPattern(filePath string, patterns []string) bool {
	norm := strings.TrimPrefix(strings.ReplaceAll(filePath, `\`, "/"), "./")
	for _, raw := range patterns {
		p := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"), "./")
		if p == "" || p == "." || p == "*" || p == "**" {
			return true
		}
		if strings.HasSuffix(p, "/**") {
			base := strings.TrimSuffix(p, "/**")
			base = strings.TrimSuffix(base, "/")
			if norm == base || strings.HasPrefix(norm, base+"/") {
				return true
			}
			continue
		}
		if strings.Contains(p, "**") {
			if matchDoublestar(p, norm) {
				return true
			}
			continue
		}
		if strings.ContainsAny(p, "*?[") {
			if ok, _ := path.Match(p, norm); ok {
				return true
			}
			continue
		}
		if strings.HasSuffix(p, "/") {
			if strings.HasPrefix(norm, p) {
				return true
			}
		} else if norm == p || strings.HasPrefix(norm, p+"/") {
			return true
		}
	}
	return false
}

func matchDoublestar(pattern, target string) bool {
	pSegs := strings.Split(pattern, "/")
	tSegs := strings.Split(target, "/")
	var match func(pi, ti int) bool
	match = func(pi, ti int) bool {
		for pi < len(pSegs) && ti < len(tSegs) {
			if pSegs[pi] == "**" {
				for skip := ti; skip <= len(tSegs); skip++ {
					if match(pi+1, skip) {
						return true
					}
				}
				return false
			}
			ok, _ := path.Match(pSegs[pi], tSegs[ti])
			if !ok {
				return false
			}
			pi++
			ti++
		}
		for pi < len(pSegs) && pSegs[pi] == "**" {
			pi++
		}
		return pi == len(pSegs) && ti == len(tSegs)
	}
	return match(0, 0)
}

func stagedEntries(repoDir string) ([]StagedEntry, error) {
	args := []string{"diff", "--cached", "--raw", "--no-abbrev", "-z", "--no-renames"}
	if _, err := gitOut(repoDir, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		args = append(args, emptyTreeSHA)
	}
	raw, err := gitRaw(repoDir, args...)
	if err != nil {
		return nil, err
	}
	parts := bytes.Split(raw, []byte{0})
	var entries []StagedEntry
	for i := 0; i+1 < len(parts); i += 2 {
		meta := string(parts[i])
		p := strings.ReplaceAll(string(parts[i+1]), `\`, "/")
		if meta == "" {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(fields) < 5 {
			continue
		}
		entries = append(entries, StagedEntry{
			OldMode: fields[0],
			NewMode: fields[1],
			OldSHA:  fields[2],
			NewSHA:  fields[3],
			Status:  fields[4],
			Path:    p,
		})
	}
	return entries, nil
}

func readBlob(repoDir, sha string) ([]byte, error) {
	return gitRaw(repoDir, "cat-file", "blob", sha)
}

func isBinary(filePath string, data []byte) bool {
	ext := strings.ToLower(path.Ext(filePath))
	if binaryExts[ext] {
		return true
	}
	limit := min(len(data), 8192)
	return slices.Contains(data[:limit], 0)
}

func isZeroSHA(sha string) bool {
	return sha != "" && strings.Trim(sha, "0") == ""
}

func execShellCheck(dir, cmdStr string) CheckRun {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		shell := "pwsh"
		if _, err := exec.LookPath(shell); err != nil {
			shell = "powershell"
		}
		cmd = exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", cmdStr)
	} else {
		cmd = exec.Command("sh", "-c", cmdStr)
	}
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			rc = 1
		}
	}
	return CheckRun{
		Command:  cmdStr,
		ExitCode: rc,
		OK:       rc == 0,
		Output:   strings.TrimSpace(string(out)),
	}
}

func gitOut(dir string, args ...string) (string, error) {
	raw, err := gitRaw(dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func gitRaw(dir string, args ...string) ([]byte, error) {
	full := make([]string, 0, len(args)+3)
	full = append(full, "--no-optional-locks", "-C", dir)
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
