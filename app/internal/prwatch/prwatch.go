// Package prwatch provides GitHub PR URL validation, persistent per-thread PR
// linking, reactive background PR polling, CI failed-log retrieval, and CI rerun
// via the gh CLI.
package prwatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	storeFileName       = "pr-links.json"
	storeVersion        = 1
	DefaultMaxLogBytes  = 64 * 1024
	DefaultPollInterval = 30 * time.Second
	maxStderrBytes      = 2048
	truncationMarker    = "\n... [truncated]"
	prJSONFields        = "number,title,url,state,isDraft,headRefName,baseRefName,headRefOid,mergeable,reviewDecision,statusCheckRollup"
)

var (
	// ErrInvalidURL indicates a malformed, non-HTTPS, non-GitHub, or unsafe PR URL.
	ErrInvalidURL = errors.New("prwatch: invalid GitHub PR URL")
	// ErrInvalidOwnerRepo indicates an invalid owner/repo identifier.
	ErrInvalidOwnerRepo = errors.New("prwatch: invalid owner/repo")
	// ErrInvalidRunID indicates an invalid GitHub Actions run ID.
	ErrInvalidRunID = errors.New("prwatch: invalid workflow run ID")
	// ErrInvalidThreadID indicates an empty thread ID.
	ErrInvalidThreadID = errors.New("prwatch: thread ID is required")
	// ErrNotFound indicates the requested PR link does not exist in the store.
	ErrNotFound = errors.New("prwatch: link not found")
)

var (
	ownerRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,38}$`)
	repoRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	prNumberRe    = regexp.MustCompile(`^[1-9][0-9]*$`)
	runIDRe       = regexp.MustCompile(`^[1-9][0-9]{0,29}$`)
	actionsRunRe  = regexp.MustCompile(`/actions/runs/([1-9][0-9]*)(?:/|$)`)
	unsafeCharSet = ";|`$()<>{}\\\"' \t\r\n"
)

// ParsedPR holds a validated, canonicalized GitHub pull request URL and its components.
type ParsedPR struct {
	URL       string
	Owner     string
	Repo      string
	OwnerRepo string
	Number    int
}

// ParsePRURL strictly validates and canonicalizes a GitHub PR URL of the form
// https://github.com/<owner>/<repo>/pull/<number>, stripping trailing slash,
// query string, and fragment.
func ParsePRURL(rawURL string) (ParsedPR, error) {
	if rawURL == "" {
		return ParsedPR{}, fmt.Errorf("%w: empty URL", ErrInvalidURL)
	}
	if strings.HasPrefix(rawURL, "-") {
		return ParsedPR{}, fmt.Errorf("%w: leading hyphen rejected", ErrInvalidURL)
	}
	if hasControlOrUnsafeChars(rawURL) {
		return ParsedPR{}, fmt.Errorf("%w: disallowed characters", ErrInvalidURL)
	}
	if len(rawURL) < len("https://") || !strings.EqualFold(rawURL[:8], "https://") {
		return ParsedPR{}, fmt.Errorf("%w: scheme must be https", ErrInvalidURL)
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return ParsedPR{}, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	if u.Scheme != "https" {
		return ParsedPR{}, fmt.Errorf("%w: scheme must be https", ErrInvalidURL)
	}
	if u.User != nil {
		return ParsedPR{}, fmt.Errorf("%w: userinfo not allowed", ErrInvalidURL)
	}
	if u.Opaque != "" {
		return ParsedPR{}, fmt.Errorf("%w: opaque URL not allowed", ErrInvalidURL)
	}
	if !strings.EqualFold(u.Host, "github.com") {
		return ParsedPR{}, fmt.Errorf("%w: host must be github.com", ErrInvalidURL)
	}
	if u.RawPath != "" || strings.Contains(u.Path, "%") {
		return ParsedPR{}, fmt.Errorf("%w: percent-encoded path not allowed", ErrInvalidURL)
	}

	trimmed := strings.TrimSuffix(u.Path, "/")
	if !strings.HasPrefix(trimmed, "/") {
		return ParsedPR{}, fmt.Errorf("%w: malformed path", ErrInvalidURL)
	}
	parts := strings.Split(trimmed[1:], "/")
	if len(parts) != 4 || parts[2] != "pull" {
		return ParsedPR{}, fmt.Errorf("%w: path must be /<owner>/<repo>/pull/<number>", ErrInvalidURL)
	}

	owner, repo, numStr := parts[0], parts[1], parts[3]
	if !isValidOwner(owner) || !isValidRepo(repo) {
		return ParsedPR{}, fmt.Errorf("%w: invalid owner or repo", ErrInvalidURL)
	}
	if !prNumberRe.MatchString(numStr) {
		return ParsedPR{}, fmt.Errorf("%w: invalid pull request number", ErrInvalidURL)
	}
	num, err := strconv.Atoi(numStr)
	if err != nil || num <= 0 {
		return ParsedPR{}, fmt.Errorf("%w: invalid pull request number", ErrInvalidURL)
	}

	ownerRepo := owner + "/" + repo
	canonical := fmt.Sprintf("https://github.com/%s/pull/%d", ownerRepo, num)
	return ParsedPR{
		URL:       canonical,
		Owner:     owner,
		Repo:      repo,
		OwnerRepo: ownerRepo,
		Number:    num,
	}, nil
}

// ValidateOwnerRepo strictly validates a GitHub "<owner>/<repo>" slug.
func ValidateOwnerRepo(ownerRepo string) (string, string, error) {
	if ownerRepo == "" || strings.HasPrefix(ownerRepo, "-") || hasControlOrUnsafeChars(ownerRepo) {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidOwnerRepo, ownerRepo)
	}
	parts := strings.Split(ownerRepo, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidOwnerRepo, ownerRepo)
	}
	owner, repo := parts[0], parts[1]
	if !isValidOwner(owner) || !isValidRepo(repo) {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidOwnerRepo, ownerRepo)
	}
	return owner, repo, nil
}

// ValidateRunID strictly validates a positive numeric GitHub Actions workflow run ID.
func ValidateRunID(runID string) (string, error) {
	if !runIDRe.MatchString(runID) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRunID, runID)
	}
	return runID, nil
}

func isValidOwner(owner string) bool {
	if !ownerRe.MatchString(owner) {
		return false
	}
	if strings.Contains(owner, "..") || strings.HasSuffix(owner, ".") {
		return false
	}
	return true
}

func isValidRepo(repo string) bool {
	if !repoRe.MatchString(repo) {
		return false
	}
	if strings.Contains(repo, "..") || strings.HasSuffix(repo, ".") {
		return false
	}
	return true
}

func hasControlOrUnsafeChars(s string) bool {
	if strings.ContainsAny(s, unsafeCharSet) {
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// ChecksStatus summarizes the overall CI check rollup state for a PR.
type ChecksStatus string

const (
	ChecksNone    ChecksStatus = "none"
	ChecksPending ChecksStatus = "pending"
	ChecksPassing ChecksStatus = "passing"
	ChecksFailing ChecksStatus = "failing"
)

// FailedCheck identifies a failing check run or status context.
type FailedCheck struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion,omitempty"`
	DetailsURL string `json:"detailsUrl,omitempty"`
	RunID      string `json:"runId,omitempty"`
}

// ChecksSummary summarizes statusCheckRollup counts and failing checks.
type ChecksSummary struct {
	Status  ChecksStatus  `json:"status"`
	Total   int           `json:"total"`
	Passing int           `json:"passing"`
	Failing int           `json:"failing"`
	Pending int           `json:"pending"`
	Skipped int           `json:"skipped"`
	Failed  []FailedCheck `json:"failed,omitempty"`
}

// PRState is a point-in-time snapshot of a GitHub pull request's state.
type PRState struct {
	Number         int           `json:"number"`
	Title          string        `json:"title"`
	URL            string        `json:"url"`
	State          string        `json:"state"`
	IsDraft        bool          `json:"isDraft"`
	HeadRefName    string        `json:"headRefName"`
	BaseRefName    string        `json:"baseRefName"`
	HeadSHA        string        `json:"headRefOid"`
	Mergeable      string        `json:"mergeable"`
	ReviewDecision string        `json:"reviewDecision"`
	Checks         ChecksSummary `json:"checks"`
}

// PRLink records a GitHub PR linked to a thread, its watch status, and its last observed state.
type PRLink struct {
	ThreadID    string    `json:"threadId"`
	URL         string    `json:"url"`
	OwnerRepo   string    `json:"ownerRepo"`
	Number      int       `json:"number"`
	Watched     bool      `json:"watched"`
	LinkedAt    time.Time `json:"linkedAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	LastState   *PRState  `json:"lastState,omitempty"`
	LastChecked time.Time `json:"lastChecked,omitempty"`
}

type linkKey struct {
	threadID string
	url      string
}

type storeFile struct {
	Version int      `json:"version"`
	Links   []PRLink `json:"links"`
}

// Store persists linked PRs per thread in <stateDir>/pr-links.json.
type Store struct {
	mu    sync.RWMutex
	path  string
	links map[linkKey]PRLink
	now   func() time.Time
}

// NewStore opens or initializes a Store backed by <stateDir>/pr-links.json.
func NewStore(stateDir string) (*Store, error) {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return nil, errors.New("prwatch: stateDir is required")
	}
	s := &Store{
		path:  filepath.Join(dir, storeFileName),
		links: make(map[linkKey]PRLink),
		now:   func() time.Time { return time.Now().UTC() },
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("prwatch: read store: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var sf storeFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return fmt.Errorf("prwatch: parse store: %w", err)
	}
	for _, l := range sf.Links {
		if l.ThreadID == "" || l.URL == "" {
			continue
		}
		parsed, err := ParsePRURL(l.URL)
		if err != nil {
			continue
		}
		l.URL = parsed.URL
		l.OwnerRepo = parsed.OwnerRepo
		l.Number = parsed.Number
		s.links[linkKey{threadID: l.ThreadID, url: l.URL}] = clonePRLink(l)
	}
	return nil
}

// saveLocked persists the current store state atomically. Caller must hold s.mu write lock.
func (s *Store) saveLocked() error {
	list := s.sortedLocked("")
	sf := storeFile{
		Version: storeVersion,
		Links:   list,
	}
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return fmt.Errorf("prwatch: marshal store: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic(s.path, data, 0o600); err != nil {
		return fmt.Errorf("prwatch: write store: %w", err)
	}
	return nil
}

// Link attaches rawURL to threadID. Linking an already-linked PR is idempotent and preserves
// watch state and last observed snapshot.
func (s *Store) Link(threadID, rawURL string) (PRLink, error) {
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return PRLink{}, ErrInvalidThreadID
	}
	parsed, err := ParsePRURL(rawURL)
	if err != nil {
		return PRLink{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := linkKey{threadID: tid, url: parsed.URL}
	if existing, ok := s.links[key]; ok {
		return clonePRLink(existing), nil
	}

	now := s.now().UTC()
	link := PRLink{
		ThreadID:  tid,
		URL:       parsed.URL,
		OwnerRepo: parsed.OwnerRepo,
		Number:    parsed.Number,
		Watched:   false,
		LinkedAt:  now,
		UpdatedAt: now,
	}
	s.links[key] = link
	if err := s.saveLocked(); err != nil {
		delete(s.links, key)
		return PRLink{}, err
	}
	return clonePRLink(link), nil
}

// LinkMany validates all URLs and links them to threadID atomically. Duplicates in urls
// are collapsed while preserving first-seen order.
func (s *Store) LinkMany(threadID string, urls []string) ([]PRLink, error) {
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return nil, ErrInvalidThreadID
	}

	parsed := make([]ParsedPR, 0, len(urls))
	seen := make(map[string]struct{}, len(urls))
	for _, raw := range urls {
		p, err := ParsePRURL(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[p.URL]; dup {
			continue
		}
		seen[p.URL] = struct{}{}
		parsed = append(parsed, p)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	added := make([]linkKey, 0)
	result := make([]PRLink, 0, len(parsed))
	for _, p := range parsed {
		key := linkKey{threadID: tid, url: p.URL}
		if existing, ok := s.links[key]; ok {
			result = append(result, clonePRLink(existing))
			continue
		}
		link := PRLink{
			ThreadID:  tid,
			URL:       p.URL,
			OwnerRepo: p.OwnerRepo,
			Number:    p.Number,
			Watched:   false,
			LinkedAt:  now,
			UpdatedAt: now,
		}
		s.links[key] = link
		added = append(added, key)
		result = append(result, clonePRLink(link))
	}

	if len(added) > 0 {
		if err := s.saveLocked(); err != nil {
			for _, key := range added {
				delete(s.links, key)
			}
			return nil, err
		}
	}
	return result, nil
}

// Unlink removes the link between threadID and rawURL.
func (s *Store) Unlink(threadID, rawURL string) error {
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return ErrInvalidThreadID
	}
	parsed, err := ParsePRURL(rawURL)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := linkKey{threadID: tid, url: parsed.URL}
	prev, ok := s.links[key]
	if !ok {
		return ErrNotFound
	}
	delete(s.links, key)
	if err := s.saveLocked(); err != nil {
		s.links[key] = prev
		return err
	}
	return nil
}

// SetWatched toggles background watch polling for the linked PR.
func (s *Store) SetWatched(threadID, rawURL string, watched bool) (PRLink, error) {
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return PRLink{}, ErrInvalidThreadID
	}
	parsed, err := ParsePRURL(rawURL)
	if err != nil {
		return PRLink{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := linkKey{threadID: tid, url: parsed.URL}
	prev, ok := s.links[key]
	if !ok {
		return PRLink{}, ErrNotFound
	}
	updated := clonePRLink(prev)
	updated.Watched = watched
	updated.UpdatedAt = s.now().UTC()
	s.links[key] = updated
	if err := s.saveLocked(); err != nil {
		s.links[key] = prev
		return PRLink{}, err
	}
	return clonePRLink(updated), nil
}

// List returns linked PRs for threadID, or all linked PRs when threadID == "".
func (s *Store) List(threadID string) []PRLink {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sortedLocked(strings.TrimSpace(threadID))
}

// Watched returns all linked PRs across all threads that have Watched == true.
func (s *Store) Watched() []PRLink {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PRLink, 0)
	for _, l := range s.links {
		if l.Watched {
			out = append(out, clonePRLink(l))
		}
	}
	sortLinks(out)
	return out
}

func (s *Store) recordSnapshot(threadID, canonicalURL string, state PRState, checkedAt time.Time, autoUnwatch bool) (prevState *PRState, updated PRLink, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := linkKey{threadID: threadID, url: canonicalURL}
	prev, exists := s.links[key]
	if !exists {
		return nil, PRLink{}, false, nil
	}
	prevState = clonePRState(prev.LastState)

	next := clonePRLink(prev)
	next.LastState = clonePRState(&state)
	next.LastChecked = checkedAt.UTC()
	next.UpdatedAt = checkedAt.UTC()
	if autoUnwatch {
		next.Watched = false
	}

	s.links[key] = next
	if err := s.saveLocked(); err != nil {
		s.links[key] = prev
		return nil, PRLink{}, false, err
	}
	return prevState, clonePRLink(next), true, nil
}

func (s *Store) sortedLocked(threadID string) []PRLink {
	out := make([]PRLink, 0, len(s.links))
	for _, l := range s.links {
		if threadID != "" && l.ThreadID != threadID {
			continue
		}
		out = append(out, clonePRLink(l))
	}
	sortLinks(out)
	return out
}

func sortLinks(links []PRLink) {
	sort.Slice(links, func(i, j int) bool {
		if links[i].ThreadID != links[j].ThreadID {
			return links[i].ThreadID < links[j].ThreadID
		}
		return links[i].URL < links[j].URL
	})
}

func clonePRLink(l PRLink) PRLink {
	l.LastState = clonePRState(l.LastState)
	return l
}

func clonePRState(s *PRState) *PRState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Checks.Failed != nil {
		cp.Checks.Failed = append([]FailedCheck(nil), s.Checks.Failed...)
	}
	return &cp
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pr-links-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameWithRetry(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func renameWithRetry(src, dst string) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 5
	}
	var err error
	for i := 0; i < attempts; i++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		if i+1 < attempts {
			time.Sleep(time.Duration(10*(1<<i)) * time.Millisecond)
		}
	}
	return err
}

// Fetcher retrieves PR metadata, CI failure logs, and triggers CI reruns.
type Fetcher interface {
	ViewPR(ctx context.Context, prURL string) (PRState, error)
	CILogs(ctx context.Context, ownerRepo, runID string, maxBytes int) (string, error)
	CIRerun(ctx context.Context, ownerRepo, runID string, failedOnly bool) error
}

// GHFetcher implements Fetcher using the GitHub CLI (gh) with explicit arg slices.
type GHFetcher struct {
	// Bin is the path or name of the gh executable. Defaults to "gh".
	Bin    string
	runner func(ctx context.Context, bin string, args []string, stdoutLimit int) ([]byte, error)
}

// NewGHFetcher returns a GHFetcher invoking the named gh binary (defaulting to "gh").
func NewGHFetcher(bin string) *GHFetcher {
	if strings.TrimSpace(bin) == "" {
		bin = "gh"
	}
	return &GHFetcher{Bin: bin}
}

func (g *GHFetcher) binPath() string {
	if strings.TrimSpace(g.Bin) == "" {
		return "gh"
	}
	return g.Bin
}

func (g *GHFetcher) execGH(ctx context.Context, args []string, stdoutLimit int) ([]byte, error) {
	if g.runner != nil {
		return g.runner(ctx, g.binPath(), args, stdoutLimit)
	}
	cmd := exec.CommandContext(ctx, g.binPath(), args...)
	hideWindow(cmd)
	var stderr cappedBuffer
	stderr.limit = maxStderrBytes
	if stdoutLimit > 0 {
		stdout := &cappedBuffer{limit: stdoutLimit + 1}
		cmd.Stdout = stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, formatGHError(args, err, stderr.String())
		}
		return stdout.Bytes(), nil
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, formatGHError(args, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

func formatGHError(args []string, err error, stderr string) error {
	sub := "gh"
	if len(args) > 0 {
		sub = "gh " + args[0]
	}
	msg := strings.TrimSpace(stderr)
	if msg != "" {
		return fmt.Errorf("prwatch: %s failed: %w: %s", sub, err, msg)
	}
	return fmt.Errorf("prwatch: %s failed: %w", sub, err)
}

type rawPRResponse struct {
	Number            int                `json:"number"`
	Title             string             `json:"title"`
	URL               string             `json:"url"`
	State             string             `json:"state"`
	IsDraft           bool               `json:"isDraft"`
	HeadRefName       string             `json:"headRefName"`
	BaseRefName       string             `json:"baseRefName"`
	HeadRefOid        string             `json:"headRefOid"`
	Mergeable         string             `json:"mergeable"`
	ReviewDecision    string             `json:"reviewDecision"`
	StatusCheckRollup []rawCheckRollupEl `json:"statusCheckRollup"`
}

type rawCheckRollupEl struct {
	TypeName   string `json:"__typename"`
	Name       string `json:"name"`
	Context    string `json:"context"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
	DetailsURL string `json:"detailsUrl"`
	TargetURL  string `json:"targetUrl"`
}

// ViewPR fetches the current state of a GitHub PR using `gh pr view`.
func (g *GHFetcher) ViewPR(ctx context.Context, prURL string) (PRState, error) {
	parsed, err := ParsePRURL(prURL)
	if err != nil {
		return PRState{}, err
	}
	args := []string{"pr", "view", parsed.URL, "--json", prJSONFields}
	out, err := g.execGH(ctx, args, 0)
	if err != nil {
		return PRState{}, err
	}
	var raw rawPRResponse
	if err := json.Unmarshal(out, &raw); err != nil {
		return PRState{}, fmt.Errorf("prwatch: parse gh pr view output: %w", err)
	}

	canonicalURL := parsed.URL
	if raw.URL != "" {
		if norm, err := ParsePRURL(raw.URL); err == nil {
			canonicalURL = norm.URL
		}
	}
	num := raw.Number
	if num == 0 {
		num = parsed.Number
	}

	return PRState{
		Number:         num,
		Title:          raw.Title,
		URL:            canonicalURL,
		State:          normalizeToken(raw.State),
		IsDraft:        raw.IsDraft,
		HeadRefName:    raw.HeadRefName,
		BaseRefName:    raw.BaseRefName,
		HeadSHA:        strings.TrimSpace(raw.HeadRefOid),
		Mergeable:      normalizeToken(raw.Mergeable),
		ReviewDecision: normalizeToken(raw.ReviewDecision),
		Checks:         summarizeChecks(raw.StatusCheckRollup),
	}, nil
}

// CILogs retrieves failed workflow run logs via `gh run view <runID> --repo <ownerRepo> --log-failed`,
// capped at maxBytes (defaulting to DefaultMaxLogBytes = 64 KiB).
func (g *GHFetcher) CILogs(ctx context.Context, ownerRepo, runID string, maxBytes int) (string, error) {
	owner, repo, err := ValidateOwnerRepo(ownerRepo)
	if err != nil {
		return "", err
	}
	validRunID, err := ValidateRunID(runID)
	if err != nil {
		return "", err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}
	args := []string{"run", "view", validRunID, "--repo", owner + "/" + repo, "--log-failed"}
	out, err := g.execGH(ctx, args, maxBytes)
	if err != nil {
		return "", err
	}
	return truncateBytes(out, maxBytes), nil
}

// CIRerun triggers a GitHub Actions workflow rerun via `gh run rerun <runID> --repo <ownerRepo> [--failed]`.
func (g *GHFetcher) CIRerun(ctx context.Context, ownerRepo, runID string, failedOnly bool) error {
	owner, repo, err := ValidateOwnerRepo(ownerRepo)
	if err != nil {
		return err
	}
	validRunID, err := ValidateRunID(runID)
	if err != nil {
		return err
	}
	args := []string{"run", "rerun", validRunID, "--repo", owner + "/" + repo}
	if failedOnly {
		args = append(args, "--failed")
	}
	_, err = g.execGH(ctx, args, 0)
	return err
}

func summarizeChecks(items []rawCheckRollupEl) ChecksSummary {
	summary := ChecksSummary{
		Status: ChecksNone,
		Total:  len(items),
	}
	if len(items) == 0 {
		return summary
	}
	for _, el := range items {
		name := el.Name
		if name == "" {
			name = el.Context
		}
		detailsURL := el.DetailsURL
		if detailsURL == "" {
			detailsURL = el.TargetURL
		}

		isStatusContext := el.TypeName == "StatusContext" || (el.Status == "" && el.Conclusion == "" && el.State != "")
		if isStatusContext {
			state := normalizeToken(el.State)
			switch state {
			case "SUCCESS":
				summary.Passing++
			case "FAILURE", "ERROR":
				summary.Failing++
				summary.Failed = append(summary.Failed, FailedCheck{
					Name:       name,
					Conclusion: state,
					DetailsURL: detailsURL,
					RunID:      extractRunID(detailsURL),
				})
			default:
				summary.Pending++
			}
			continue
		}

		status := normalizeToken(el.Status)
		conclusion := normalizeToken(el.Conclusion)
		if status != "" && status != "COMPLETED" && conclusion == "" {
			summary.Pending++
			continue
		}
		switch conclusion {
		case "SUCCESS":
			summary.Passing++
		case "SKIPPED", "NEUTRAL":
			summary.Skipped++
		case "FAILURE", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE", "STALE", "ERROR":
			summary.Failing++
			summary.Failed = append(summary.Failed, FailedCheck{
				Name:       name,
				Conclusion: conclusion,
				DetailsURL: detailsURL,
				RunID:      extractRunID(detailsURL),
			})
		default:
			summary.Pending++
		}
	}

	switch {
	case summary.Failing > 0:
		summary.Status = ChecksFailing
	case summary.Pending > 0:
		summary.Status = ChecksPending
	default:
		summary.Status = ChecksPassing
	}
	return summary
}

func extractRunID(detailsURL string) string {
	if detailsURL == "" {
		return ""
	}
	u, err := url.Parse(detailsURL)
	if err != nil {
		return ""
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "github.com") {
		return ""
	}
	m := actionsRunRe.FindStringSubmatch(u.Path)
	if len(m) != 2 {
		return ""
	}
	return m[1]
}

func normalizeToken(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

func isTerminalState(state string) bool {
	s := normalizeToken(state)
	return s == "MERGED" || s == "CLOSED"
}

func truncateBytes(data []byte, maxBytes int) string {
	if len(data) <= maxBytes {
		return string(data)
	}
	if maxBytes <= len(truncationMarker) {
		return string(data[:maxBytes])
	}
	cut := maxBytes - len(truncationMarker)
	for cut > 0 && !utf8.RuneStart(data[cut]) {
		cut--
	}
	return string(data[:cut]) + truncationMarker
}

// cappedBuffer implements io.Writer, storing at most limit bytes and discarding the rest
// so child processes do not block or hit SIGPIPE while bounding memory use.
type cappedBuffer struct {
	limit int
	buf   bytes.Buffer
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	total := len(p)
	if c.limit > 0 && c.buf.Len() < c.limit {
		rem := c.limit - c.buf.Len()
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = c.buf.Write(p)
	}
	return total, nil
}

func (c *cappedBuffer) Bytes() []byte {
	return c.buf.Bytes()
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}

var _ io.Writer = (*cappedBuffer)(nil)

// ChangeReason identifies which PR attribute changed between snapshots.
type ChangeReason string

const (
	ReasonState          ChangeReason = "state"
	ReasonHeadSHA        ChangeReason = "head_sha"
	ReasonReviewDecision ChangeReason = "review_decision"
	ReasonChecksState    ChangeReason = "checks_state"
	ReasonMergeable      ChangeReason = "mergeable"
)

// ChangeEvent describes a detected state transition for a watched PR link.
type ChangeEvent struct {
	ThreadID string         `json:"threadId"`
	Link     PRLink         `json:"link"`
	Previous *PRState       `json:"previous,omitempty"`
	Current  PRState        `json:"current"`
	Reasons  []ChangeReason `json:"reasons"`
}

// WatcherConfig configures a Watcher.
type WatcherConfig struct {
	Store    *Store
	Fetcher  Fetcher
	OnChange func(ChangeEvent)
	OnError  func(link PRLink, err error)
	Now      func() time.Time
}

// Watcher polls watched PRs in Store via Fetcher and emits ChangeEvents on transitions.
type Watcher struct {
	store    *Store
	fetcher  Fetcher
	onChange func(ChangeEvent)
	onError  func(link PRLink, err error)
	now      func() time.Time

	pollMu sync.Mutex

	runMu  sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewWatcher constructs a Watcher from cfg.
func NewWatcher(cfg WatcherConfig) (*Watcher, error) {
	if cfg.Store == nil {
		return nil, errors.New("prwatch: store is required")
	}
	if cfg.Fetcher == nil {
		return nil, errors.New("prwatch: fetcher is required")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Watcher{
		store:    cfg.Store,
		fetcher:  cfg.Fetcher,
		onChange: cfg.OnChange,
		onError:  cfg.OnError,
		now:      nowFn,
	}, nil
}

// PollOnce checks every watched PR once, persists updated snapshots, auto-unwatches
// merged/closed PRs, and invokes OnChange for each detected transition.
func (w *Watcher) PollOnce(ctx context.Context) ([]ChangeEvent, error) {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()

	watched := w.store.Watched()
	if len(watched) == 0 {
		return nil, nil
	}

	type fetchResult struct {
		state PRState
		err   error
	}
	cache := make(map[string]fetchResult, len(watched))

	var (
		events []ChangeEvent
		errs   []error
	)

	for _, link := range watched {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}

		res, ok := cache[link.URL]
		if !ok {
			st, err := w.fetcher.ViewPR(ctx, link.URL)
			res = fetchResult{state: st, err: err}
			cache[link.URL] = res
		}
		if res.err != nil {
			if ctx.Err() != nil {
				errs = append(errs, ctx.Err())
				break
			}
			errs = append(errs, fmt.Errorf("prwatch: poll %s: %w", link.URL, res.err))
			if w.onError != nil {
				w.onError(clonePRLink(link), res.err)
			}
			continue
		}

		cur := *clonePRState(&res.state)
		terminal := isTerminalState(cur.State)
		prev, updated, exists, err := w.store.recordSnapshot(link.ThreadID, link.URL, cur, w.now().UTC(), terminal)
		if err != nil {
			errs = append(errs, err)
			if w.onError != nil {
				w.onError(clonePRLink(link), err)
			}
			continue
		}
		if !exists {
			continue
		}

		var reasons []ChangeReason
		if prev == nil {
			if !terminal {
				// Record baseline snapshot without emitting a transition event.
				continue
			}
			reasons = []ChangeReason{ReasonState}
		} else {
			reasons = diffPRState(*prev, cur)
			if len(reasons) == 0 {
				continue
			}
		}

		ev := ChangeEvent{
			ThreadID: updated.ThreadID,
			Link:     updated,
			Previous: prev,
			Current:  *clonePRState(&cur),
			Reasons:  reasons,
		}
		events = append(events, ev)
		if w.onChange != nil {
			w.onChange(ev)
		}
	}

	return events, errors.Join(errs...)
}

// Start begins background polling on the given interval (defaulting to DefaultPollInterval).
// Calling Start while already running is a no-op.
func (w *Watcher) Start(interval time.Duration) {
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	w.runMu.Lock()
	if w.cancel != nil {
		w.runMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.wg.Add(1)
	w.runMu.Unlock()

	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = w.PollOnce(ctx)
			}
		}
	}()
}

// Stop halts background polling and waits for the polling goroutine to exit.
// Calling Stop multiple times or before Start is safe.
func (w *Watcher) Stop() {
	w.runMu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.runMu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
}

func diffPRState(prev, cur PRState) []ChangeReason {
	var reasons []ChangeReason
	if normalizeToken(prev.State) != normalizeToken(cur.State) {
		reasons = append(reasons, ReasonState)
	}
	if strings.TrimSpace(prev.HeadSHA) != strings.TrimSpace(cur.HeadSHA) {
		reasons = append(reasons, ReasonHeadSHA)
	}
	if normalizeToken(prev.ReviewDecision) != normalizeToken(cur.ReviewDecision) {
		reasons = append(reasons, ReasonReviewDecision)
	}
	if prev.Checks.Status != cur.Checks.Status {
		reasons = append(reasons, ReasonChecksState)
	}
	if normalizeToken(prev.Mergeable) != normalizeToken(cur.Mergeable) {
		reasons = append(reasons, ReasonMergeable)
	}
	return reasons
}
