// Package board aggregates multi-coordinator state across every ledger in a repository: coordinator cards, active
// claims, path-ownership declarations and overlap warnings, serialized merge-queue entries, and operator attention
// items ("Needs you").
package board

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"apex/internal/exit"
	"apex/internal/layout"
	"apex/internal/ledger"
	"apex/internal/store"
	"apex/internal/worker"
)

const (
	DefaultOwnershipTTL = 4 * time.Hour
	lockTimeout         = 10 * time.Second

	MergeQueued    = "queued"
	MergeRunning   = "running"
	MergeMerged    = "merged"
	MergeFailed    = "failed"
	MergeCancelled = "cancelled"
)

// PathClaim records paths owned by a coordinator so overlapping edits are detected early.
type PathClaim struct {
	Coordinator string   `json:"coordinator"`
	Item        string   `json:"item,omitempty"`
	Paths       []string `json:"paths"`
	UpdatedAt   string   `json:"updatedAt"`
	ExpiresAt   string   `json:"expiresAt"`
}

// PathOverlap flags two coordinators claiming intersecting path prefixes or globs.
type PathOverlap struct {
	CoordinatorA string `json:"coordinatorA"`
	PathA        string `json:"pathA"`
	ItemA        string `json:"itemA,omitempty"`
	CoordinatorB string `json:"coordinatorB"`
	PathB        string `json:"pathB"`
	ItemB        string `json:"itemB,omitempty"`
}

// MergeEntry represents one branch queued for serialized integration testing and merge.
type MergeEntry struct {
	ID          string `json:"id"`
	Coordinator string `json:"coordinator"`
	Branch      string `json:"branch"`
	Base        string `json:"base"`
	Item        string `json:"item,omitempty"`
	CheckCmd    string `json:"checkCmd,omitempty"`
	Status      string `json:"status"`
	Note        string `json:"note,omitempty"`
	CreatedAt   string `json:"createdAt"`
	UpdatedAt   string `json:"updatedAt"`
}

// AttentionItem is an approval, blocker, question, or overlap that requires operator input.
type AttentionItem struct {
	ID          string `json:"id"`
	Coordinator string `json:"coordinator"`
	Kind        string `json:"kind"` // approval | blocker | question | overlap | thread
	Summary     string `json:"summary"`
	Item        string `json:"item,omitempty"`
	Source      string `json:"source"` // board | handoff | overlap
	CreatedAt   string `json:"createdAt,omitempty"`
	Resolved    bool   `json:"resolved,omitempty"`
	Resolution  string `json:"resolution,omitempty"`
}

// BoardItem is a ledger item annotated with its owning coordinator.
type BoardItem struct {
	Coordinator  string `json:"coordinator"`
	ID           int    `json:"id"`
	IDFormatted  string `json:"idFormatted"`
	Title        string `json:"title"`
	Kind         string `json:"kind"`
	Status       string `json:"status"`
	Created      string `json:"created"`
	Closed       string `json:"closed,omitempty"`
	Reason       string `json:"reason,omitempty"`
	ClaimedBy    string `json:"claimedBy,omitempty"`
	ClaimedUntil string `json:"claimedUntil,omitempty"`
	ClaimActive  bool   `json:"claimActive,omitempty"`
	Path         string `json:"path"`
}

// WorkerSummary is a lightweight view of a live worker associated with a coordinator.
type WorkerSummary struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Branch   string `json:"branch"`
	Item     string `json:"item,omitempty"`
	State    string `json:"state"`
	Worktree string `json:"worktree,omitempty"`
}

// CoordinatorCard summarizes one coordinator's ledger, handoff, live workers, and claimed paths.
type CoordinatorCard struct {
	Name            string          `json:"name"`
	Branch          string          `json:"branch,omitempty"`
	Checkout        string          `json:"checkout,omitempty"`
	LastActivity    string          `json:"lastActivity,omitempty"`
	OpenCount       int             `json:"openCount"`
	InProgressCount int             `json:"inProgressCount"`
	ClosedCount     int             `json:"closedCount"`
	ActiveItems     []BoardItem     `json:"activeItems"`
	LiveWorkers     []WorkerSummary `json:"liveWorkers"`
	OwnedPaths      []string        `json:"ownedPaths"`
	OpenThreads     []string        `json:"openThreads,omitempty"`
	Error           string          `json:"error,omitempty"`
}

// Snapshot is the read-only multi-coordinator view produced by `apex board --json` and consumed by ApexCode and MCP.
type Snapshot struct {
	RepoRoot     string            `json:"repoRoot"`
	StateDir     string            `json:"stateDir"`
	GeneratedAt  string            `json:"generatedAt"`
	Coordinators []CoordinatorCard `json:"coordinators"`
	Items        []BoardItem       `json:"items"`
	NeedsYou     []AttentionItem   `json:"needsYou"`
	Ownership    []PathClaim       `json:"ownership"`
	Overlaps     []PathOverlap     `json:"overlaps"`
	MergeQueue   []MergeEntry      `json:"mergeQueue"`
}

// Store manages durable board state under <state>/board/.
type Store struct {
	root     string
	stateDir string
	boardDir string
	now      func() time.Time
}

// Open resolves the board store for a repo checkout root.
func Open(root string) (*Store, error) {
	lay, _, _, err := layout.ForRepoChecked(root)
	if err != nil {
		return nil, err
	}
	stateDir := lay.StateDir(root)
	return &Store{
		root:     root,
		stateDir: stateDir,
		boardDir: filepath.Join(stateDir, "board"),
		now:      time.Now,
	}, nil
}

func (s *Store) lock(name string) (*store.FileLock, error) {
	return store.Lock(store.LockPath(s.boardDir, name), lockTimeout)
}

func (s *Store) ensureDir() error {
	return os.MkdirAll(s.boardDir, 0o755)
}

func readJSONFile[T any](p string, dst *T) error {
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("%w: %s: %v", exit.Corrupt, p, err)
	}
	return nil
}

func writeJSONFile(dir, name string, v any) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return store.Write(dir, name, data, os.Rename)
}

// NormalizePath standardizes a repo-relative path prefix or glob for ownership comparison.
func NormalizePath(raw string) (string, error) {
	p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "", fmt.Errorf("%w: path is empty", exit.Usage)
	}
	if strings.Contains(p, "..") {
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." {
				return "", fmt.Errorf("%w: path %q may not escape repo root", exit.Usage, raw)
			}
		}
	}
	return p, nil
}

// PathsOverlap reports whether two normalized repo-relative paths/prefixes/globs can touch the same file.
func PathsOverlap(a, b string) bool {
	pa := basePrefix(a)
	pb := basePrefix(b)
	if pa == "" || pb == "" {
		return true
	}
	if pa == pb {
		return true
	}
	if strings.HasPrefix(pa, pb+"/") || strings.HasPrefix(pb, pa+"/") {
		return true
	}
	if ok, _ := path.Match(a, pb); ok {
		return true
	}
	if ok, _ := path.Match(b, pa); ok {
		return true
	}
	return false
}

func basePrefix(p string) string {
	p = strings.TrimSuffix(p, "/**")
	p = strings.TrimSuffix(p, "/*")
	if idx := strings.IndexAny(p, "*?["); idx >= 0 {
		p = p[:idx]
	}
	return strings.Trim(p, "/")
}

// FindOverlaps returns every pairwise path overlap between distinct active coordinators.
func FindOverlaps(claims []PathClaim) []PathOverlap {
	var overlaps []PathOverlap
	for i := 0; i < len(claims); i++ {
		for j := i + 1; j < len(claims); j++ {
			a, b := claims[i], claims[j]
			if a.Coordinator == b.Coordinator {
				continue
			}
			for _, pa := range a.Paths {
				for _, pb := range b.Paths {
					if PathsOverlap(pa, pb) {
						overlaps = append(overlaps, PathOverlap{
							CoordinatorA: a.Coordinator,
							PathA:        pa,
							ItemA:        a.Item,
							CoordinatorB: b.Coordinator,
							PathB:        pb,
							ItemB:        b.Item,
						})
					}
				}
			}
		}
	}
	return overlaps
}

func (s *Store) activeClaimsLocked(now time.Time) ([]PathClaim, error) {
	var all []PathClaim
	if err := readJSONFile(filepath.Join(s.boardDir, "ownership.json"), &all); err != nil {
		return nil, err
	}
	active := make([]PathClaim, 0, len(all))
	for _, c := range all {
		if c.ExpiresAt != "" {
			if exp, err := time.Parse(time.RFC3339, c.ExpiresAt); err == nil && !exp.After(now) {
				continue
			}
		}
		if len(c.Paths) > 0 {
			active = append(active, c)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Coordinator < active[j].Coordinator })
	return active, nil
}

// ClaimPaths declares path ownership for coordinator and returns the updated claim plus any overlaps detected.
func (s *Store) ClaimPaths(coordinator, item string, paths []string, ttl time.Duration) (PathClaim, []PathOverlap, error) {
	if err := ledger.CheckAgent(coordinator); err != nil {
		return PathClaim{}, nil, err
	}
	if len(paths) == 0 {
		return PathClaim{}, nil, fmt.Errorf("%w: at least one path is required", exit.Usage)
	}
	if ttl <= 0 {
		ttl = DefaultOwnershipTTL
	}
	norm := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, raw := range paths {
		p, err := NormalizePath(raw)
		if err != nil {
			return PathClaim{}, nil, err
		}
		if !seen[p] {
			seen[p] = true
			norm = append(norm, p)
		}
	}
	sort.Strings(norm)

	lk, err := s.lock("ownership")
	if err != nil {
		return PathClaim{}, nil, err
	}
	defer lk.Release()

	now := s.now().UTC()
	active, err := s.activeClaimsLocked(now)
	if err != nil {
		return PathClaim{}, nil, err
	}

	claim := PathClaim{
		Coordinator: coordinator,
		Item:        strings.TrimSpace(item),
		Paths:       norm,
		UpdatedAt:   now.Format(time.RFC3339),
		ExpiresAt:   now.Add(ttl).Format(time.RFC3339),
	}
	replaced := false
	for i := range active {
		if active[i].Coordinator == coordinator {
			merged := map[string]bool{}
			for _, p := range active[i].Paths {
				merged[p] = true
			}
			for _, p := range norm {
				merged[p] = true
			}
			allPaths := make([]string, 0, len(merged))
			for p := range merged {
				allPaths = append(allPaths, p)
			}
			sort.Strings(allPaths)
			claim.Paths = allPaths
			if claim.Item == "" {
				claim.Item = active[i].Item
			}
			active[i] = claim
			replaced = true
			break
		}
	}
	if !replaced {
		active = append(active, claim)
		sort.Slice(active, func(i, j int) bool { return active[i].Coordinator < active[j].Coordinator })
	}
	if err := writeJSONFile(s.boardDir, "ownership.json", active); err != nil {
		return PathClaim{}, nil, err
	}
	allOverlaps := FindOverlaps(active)
	var mine []PathOverlap
	for _, ov := range allOverlaps {
		if ov.CoordinatorA == coordinator || ov.CoordinatorB == coordinator {
			mine = append(mine, ov)
		}
	}
	return claim, mine, nil
}

// ReleasePaths drops specific paths (or all paths when paths is empty) for coordinator.
func (s *Store) ReleasePaths(coordinator string, paths []string) error {
	if err := ledger.CheckAgent(coordinator); err != nil {
		return err
	}
	drop := map[string]bool{}
	for _, raw := range paths {
		p, err := NormalizePath(raw)
		if err != nil {
			return err
		}
		drop[p] = true
	}
	lk, err := s.lock("ownership")
	if err != nil {
		return err
	}
	defer lk.Release()

	now := s.now().UTC()
	active, err := s.activeClaimsLocked(now)
	if err != nil {
		return err
	}
	out := make([]PathClaim, 0, len(active))
	for _, c := range active {
		if c.Coordinator != coordinator {
			out = append(out, c)
			continue
		}
		if len(drop) == 0 {
			continue
		}
		var remain []string
		for _, p := range c.Paths {
			if !drop[p] {
				remain = append(remain, p)
			}
		}
		if len(remain) > 0 {
			c.Paths = remain
			c.UpdatedAt = now.Format(time.RFC3339)
			out = append(out, c)
		}
	}
	return writeJSONFile(s.boardDir, "ownership.json", out)
}

// PostNeed records an explicit operator-attention item (approval, blocker, or question).
func (s *Store) PostNeed(coordinator, kind, summary, item string) (AttentionItem, error) {
	if err := ledger.CheckAgent(coordinator); err != nil {
		return AttentionItem{}, err
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	switch kind {
	case "approval", "blocker", "question":
	default:
		return AttentionItem{}, fmt.Errorf("%w: kind must be approval, blocker, or question, got %q", exit.Usage, kind)
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return AttentionItem{}, fmt.Errorf("%w: summary is required", exit.Usage)
	}
	lk, err := s.lock("attention")
	if err != nil {
		return AttentionItem{}, err
	}
	defer lk.Release()

	var all []AttentionItem
	if err := readJSONFile(filepath.Join(s.boardDir, "attention.json"), &all); err != nil {
		return AttentionItem{}, err
	}
	nextID := fmt.Sprintf("need-%03d", len(all)+1)
	entry := AttentionItem{
		ID:          nextID,
		Coordinator: coordinator,
		Kind:        kind,
		Summary:     summary,
		Item:        strings.TrimSpace(item),
		Source:      "board",
		CreatedAt:   s.now().UTC().Format(time.RFC3339),
	}
	all = append(all, entry)
	if err := writeJSONFile(s.boardDir, "attention.json", all); err != nil {
		return AttentionItem{}, err
	}
	return entry, nil
}

// ResolveNeed marks an explicit attention item resolved.
func (s *Store) ResolveNeed(id, note string) (AttentionItem, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return AttentionItem{}, fmt.Errorf("%w: id is required", exit.Usage)
	}
	lk, err := s.lock("attention")
	if err != nil {
		return AttentionItem{}, err
	}
	defer lk.Release()

	var all []AttentionItem
	if err := readJSONFile(filepath.Join(s.boardDir, "attention.json"), &all); err != nil {
		return AttentionItem{}, err
	}
	for i := range all {
		if all[i].ID == id {
			if all[i].Resolved {
				return AttentionItem{}, fmt.Errorf("%w: %s is already resolved", exit.Transition, id)
			}
			all[i].Resolved = true
			all[i].Resolution = strings.TrimSpace(note)
			if err := writeJSONFile(s.boardDir, "attention.json", all); err != nil {
				return AttentionItem{}, err
			}
			return all[i], nil
		}
	}
	return AttentionItem{}, fmt.Errorf("%w: attention item %s", exit.NotFound, id)
}

// EnqueueMerge appends a branch to the serialized merge queue.
func (s *Store) EnqueueMerge(coordinator, branch, base, item, checkCmd string) (MergeEntry, error) {
	if err := ledger.CheckAgent(coordinator); err != nil {
		return MergeEntry{}, err
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return MergeEntry{}, fmt.Errorf("%w: --branch is required", exit.Usage)
	}
	base = strings.TrimSpace(base)
	if base == "" {
		base = "master"
	}
	lk, err := s.lock("merge-queue")
	if err != nil {
		return MergeEntry{}, err
	}
	defer lk.Release()

	var all []MergeEntry
	if err := readJSONFile(filepath.Join(s.boardDir, "merge-queue.json"), &all); err != nil {
		return MergeEntry{}, err
	}
	for _, existing := range all {
		if existing.Branch == branch && (existing.Status == MergeQueued || existing.Status == MergeRunning) {
			return MergeEntry{}, fmt.Errorf("%w: branch %s is already %s as %s", exit.Transition, branch, existing.Status, existing.ID)
		}
	}
	now := s.now().UTC().Format(time.RFC3339)
	entry := MergeEntry{
		ID:          fmt.Sprintf("mq-%03d", len(all)+1),
		Coordinator: coordinator,
		Branch:      branch,
		Base:        base,
		Item:        strings.TrimSpace(item),
		CheckCmd:    strings.TrimSpace(checkCmd),
		Status:      MergeQueued,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	all = append(all, entry)
	if err := writeJSONFile(s.boardDir, "merge-queue.json", all); err != nil {
		return MergeEntry{}, err
	}
	return entry, nil
}

// ListMergeQueue returns queued/running entries (or all entries when includeAll is true).
func (s *Store) ListMergeQueue(includeAll bool) ([]MergeEntry, error) {
	var all []MergeEntry
	if err := readJSONFile(filepath.Join(s.boardDir, "merge-queue.json"), &all); err != nil {
		return nil, err
	}
	if includeAll {
		if all == nil {
			return []MergeEntry{}, nil
		}
		return all, nil
	}
	out := make([]MergeEntry, 0, len(all))
	for _, e := range all {
		if e.Status == MergeQueued || e.Status == MergeRunning {
			out = append(out, e)
		}
	}
	return out, nil
}

// NextMerge atomically promotes the oldest queued entry to running, refusing if another entry is already running.
func (s *Store) NextMerge() (MergeEntry, error) {
	lk, err := s.lock("merge-queue")
	if err != nil {
		return MergeEntry{}, err
	}
	defer lk.Release()

	var all []MergeEntry
	if err := readJSONFile(filepath.Join(s.boardDir, "merge-queue.json"), &all); err != nil {
		return MergeEntry{}, err
	}
	for _, e := range all {
		if e.Status == MergeRunning {
			return MergeEntry{}, fmt.Errorf("%w: %s (%s) is already running", exit.Transition, e.ID, e.Branch)
		}
	}
	for i := range all {
		if all[i].Status == MergeQueued {
			all[i].Status = MergeRunning
			all[i].UpdatedAt = s.now().UTC().Format(time.RFC3339)
			if err := writeJSONFile(s.boardDir, "merge-queue.json", all); err != nil {
				return MergeEntry{}, err
			}
			return all[i], nil
		}
	}
	return MergeEntry{}, fmt.Errorf("%w: merge queue is empty", exit.NotFound)
}

// UpdateMerge transitions a merge queue entry to merged, failed, or cancelled.
func (s *Store) UpdateMerge(id, status, note string) (MergeEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return MergeEntry{}, fmt.Errorf("%w: merge queue id is required", exit.Usage)
	}
	lk, err := s.lock("merge-queue")
	if err != nil {
		return MergeEntry{}, err
	}
	defer lk.Release()

	var all []MergeEntry
	if err := readJSONFile(filepath.Join(s.boardDir, "merge-queue.json"), &all); err != nil {
		return MergeEntry{}, err
	}
	for i := range all {
		if all[i].ID != id {
			continue
		}
		cur := all[i].Status
		switch status {
		case MergeMerged, MergeFailed:
			if cur != MergeRunning {
				return MergeEntry{}, fmt.Errorf("%w: %s is %s, %s requires running", exit.Transition, id, cur, status)
			}
		case MergeCancelled:
			if cur != MergeQueued && cur != MergeRunning {
				return MergeEntry{}, fmt.Errorf("%w: %s is %s, cancel requires queued or running", exit.Transition, id, cur)
			}
		default:
			return MergeEntry{}, fmt.Errorf("%w: invalid merge status %q", exit.Usage, status)
		}
		all[i].Status = status
		all[i].Note = strings.TrimSpace(note)
		all[i].UpdatedAt = s.now().UTC().Format(time.RFC3339)
		if err := writeJSONFile(s.boardDir, "merge-queue.json", all); err != nil {
			return MergeEntry{}, err
		}
		return all[i], nil
	}
	return MergeEntry{}, fmt.Errorf("%w: merge queue entry %s", exit.NotFound, id)
}

// Snapshot builds the complete multi-coordinator board view from all ledgers, handoffs, workers, path claims,
// attention items, and merge queue entries.
func (s *Store) Snapshot(filterCoordinator string) (*Snapshot, error) {
	now := s.now().UTC()
	snap := &Snapshot{
		RepoRoot:     s.root,
		StateDir:     s.stateDir,
		GeneratedAt:  now.Format(time.RFC3339),
		Coordinators: []CoordinatorCard{},
		Items:        []BoardItem{},
		NeedsYou:     []AttentionItem{},
		Ownership:    []PathClaim{},
		Overlaps:     []PathOverlap{},
		MergeQueue:   []MergeEntry{},
	}

	// Ownership + overlaps
	claims, err := s.activeClaimsLocked(now)
	if err != nil {
		return nil, err
	}
	snap.Ownership = claims
	snap.Overlaps = FindOverlaps(claims)
	ownedBy := map[string][]string{}
	for _, c := range claims {
		ownedBy[c.Coordinator] = c.Paths
	}

	// Workers (optional)
	workersByCoord := map[string][]WorkerSummary{}
	if layout.WorkersEnabled(s.root) {
		wm := worker.New(s.root)
		if list, err := wm.List(); err == nil {
			for _, w := range list {
				if w.State != worker.StateActive {
					continue
				}
				coord := coordinatorFromItemRef(w.Item)
				wsView := WorkerSummary{
					ID:       w.ID,
					Slug:     w.Slug,
					Branch:   w.Branch,
					Item:     w.Item,
					State:    w.State,
					Worktree: wm.WorktreePath(w),
				}
				workersByCoord[coord] = append(workersByCoord[coord], wsView)
			}
		}
	}

	// Discover every coordinator ledger under <state>/ledger/
	ledgerRoot := filepath.Join(s.stateDir, "ledger")
	coordNames := map[string]bool{}
	if entries, err := os.ReadDir(ledgerRoot); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				coordNames[e.Name()] = true
			}
		}
	}
	for _, c := range claims {
		coordNames[c.Coordinator] = true
	}
	sortedCoords := make([]string, 0, len(coordNames))
	for name := range coordNames {
		if filterCoordinator != "" && name != filterCoordinator {
			continue
		}
		sortedCoords = append(sortedCoords, name)
	}
	sort.Strings(sortedCoords)

	for _, name := range sortedCoords {
		dir := filepath.Join(ledgerRoot, name)
		card := CoordinatorCard{
			Name:        name,
			ActiveItems: []BoardItem{},
			LiveWorkers: []WorkerSummary{},
			OwnedPaths:  []string{},
		}
		if paths := ownedBy[name]; len(paths) > 0 {
			card.OwnedPaths = append(card.OwnedPaths, paths...)
		}
		if ws := workersByCoord[name]; len(ws) > 0 {
			card.LiveWorkers = append(card.LiveWorkers, ws...)
		}
		var latest time.Time
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
					continue
				}
				if info, iErr := e.Info(); iErr == nil && info.ModTime().After(latest) {
					latest = info.ModTime()
				}
			}
		}
		if !latest.IsZero() {
			card.LastActivity = latest.UTC().Format(time.RFC3339)
		}
		branch, checkout, threads := readHandoffSummary(filepath.Join(dir, "handoff.md"))
		card.Branch = branch
		card.Checkout = checkout
		card.OpenThreads = threads
		for idx, th := range threads {
			snap.NeedsYou = append(snap.NeedsYou, AttentionItem{
				ID:          fmt.Sprintf("handoff-%s-%d", name, idx+1),
				Coordinator: name,
				Kind:        "thread",
				Summary:     th,
				Source:      "handoff",
			})
		}

		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			l := ledger.OpenDir(dir)
			items, lErr := l.List()
			if lErr != nil {
				card.Error = lErr.Error()
			} else {
				for _, it := range items {
					bi := BoardItem{
						Coordinator:  name,
						ID:           it.ID,
						IDFormatted:  fmt.Sprintf("%03d", it.ID),
						Title:        it.Title,
						Kind:         it.Kind,
						Status:       it.Status,
						Created:      it.Created,
						Closed:       it.Closed,
						Reason:       it.Reason,
						ClaimedBy:    it.ClaimedBy,
						ClaimedUntil: it.ClaimedUntil,
						ClaimActive:  it.IsClaimActive(now),
						Path:         l.Path(it.ID),
					}
					snap.Items = append(snap.Items, bi)
					switch it.Status {
					case ledger.StatusOpen:
						card.OpenCount++
					case ledger.StatusInProgress:
						card.InProgressCount++
						card.ActiveItems = append(card.ActiveItems, bi)
					case ledger.StatusClosed:
						card.ClosedCount++
					}
				}
			}
		}
		snap.Coordinators = append(snap.Coordinators, card)
	}

	// Explicit attention items
	var explicit []AttentionItem
	if err := readJSONFile(filepath.Join(s.boardDir, "attention.json"), &explicit); err != nil {
		return nil, err
	}
	for _, a := range explicit {
		if a.Resolved {
			continue
		}
		if filterCoordinator != "" && a.Coordinator != filterCoordinator {
			continue
		}
		snap.NeedsYou = append(snap.NeedsYou, a)
	}

	// Overlap alerts into NeedsYou
	for idx, ov := range snap.Overlaps {
		if filterCoordinator != "" && ov.CoordinatorA != filterCoordinator && ov.CoordinatorB != filterCoordinator {
			continue
		}
		snap.NeedsYou = append(snap.NeedsYou, AttentionItem{
			ID:          fmt.Sprintf("overlap-%d", idx+1),
			Coordinator: ov.CoordinatorA + "/" + ov.CoordinatorB,
			Kind:        "overlap",
			Summary:     fmt.Sprintf("path overlap: %s (%s) <-> %s (%s)", ov.CoordinatorA, ov.PathA, ov.CoordinatorB, ov.PathB),
			Source:      "overlap",
		})
	}

	// Merge queue (active + recent 10 completed)
	var allMQ []MergeEntry
	if err := readJSONFile(filepath.Join(s.boardDir, "merge-queue.json"), &allMQ); err != nil {
		return nil, err
	}
	for _, e := range allMQ {
		if filterCoordinator != "" && e.Coordinator != filterCoordinator {
			continue
		}
		snap.MergeQueue = append(snap.MergeQueue, e)
	}
	if len(snap.MergeQueue) > 20 {
		snap.MergeQueue = snap.MergeQueue[len(snap.MergeQueue)-20:]
	}
	return snap, nil
}

func coordinatorFromItemRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if idx := strings.IndexByte(ref, '/'); idx > 0 {
		left := ref[:idx]
		if colon := strings.LastIndexByte(left, ':'); colon >= 0 {
			left = left[colon+1:]
		}
		return left
	}
	return ""
}

func readHandoffSummary(handoffPath string) (branch, checkout string, openThreads []string) {
	data, err := os.ReadFile(handoffPath)
	if err != nil {
		return "", "", nil
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if strings.HasPrefix(s, "---\n") {
		rest := s[4:]
		if head, body, ok := strings.Cut(rest, "\n---\n"); ok {
			for _, ln := range strings.Split(head, "\n") {
				k, v, ok := strings.Cut(ln, ": ")
				if !ok {
					continue
				}
				switch strings.TrimSpace(k) {
				case "branch":
					branch = strings.TrimSpace(v)
				case "checkout":
					checkout = strings.TrimSpace(v)
				}
			}
			s = body
		}
	}
	inThreads := false
	for _, ln := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "## ") {
			inThreads = strings.EqualFold(trimmed, "## Open threads")
			continue
		}
		if !inThreads || trimmed == "" {
			continue
		}
		line := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
		low := strings.ToLower(line)
		if line == "" || low == "none" || low == "none." || strings.HasPrefix(low, "(none") {
			continue
		}
		openThreads = append(openThreads, line)
	}
	return branch, checkout, openThreads
}

// RenderText writes a compact terminal dashboard view of Snapshot.
func RenderText(w io.Writer, snap *Snapshot) {
	fmt.Fprintf(w, "APEX BOARD  %s  (%s)\n", filepath.Base(snap.RepoRoot), snap.GeneratedAt)
	fmt.Fprintf(w, "========================================================================\n")

	fmt.Fprintf(w, "\nNEEDS YOU (%d)\n", len(snap.NeedsYou))
	if len(snap.NeedsYou) == 0 {
		fmt.Fprintln(w, "  (none)")
	} else {
		for _, a := range snap.NeedsYou {
			fmt.Fprintf(w, "  [%-8s] %-14s %s  (%s)\n", a.Kind, a.Coordinator, a.Summary, a.ID)
		}
	}

	fmt.Fprintf(w, "\nCOORDINATORS (%d)\n", len(snap.Coordinators))
	if len(snap.Coordinators) == 0 {
		fmt.Fprintln(w, "  (none)")
	} else {
		for _, c := range snap.Coordinators {
			branch := c.Branch
			if branch == "" {
				branch = "-"
			}
			activeSummary := "-"
			if len(c.ActiveItems) > 0 {
				var parts []string
				for _, it := range c.ActiveItems {
					label := fmt.Sprintf("%s %s", it.IDFormatted, it.Title)
					if it.ClaimActive {
						label += fmt.Sprintf(" [claimed:%s]", it.ClaimedBy)
					}
					parts = append(parts, label)
				}
				activeSummary = strings.Join(parts, "; ")
			}
			fmt.Fprintf(w, "  %-14s branch=%-16s open=%d active=%d closed=%d workers=%d\n",
				c.Name, branch, c.OpenCount, c.InProgressCount, c.ClosedCount, len(c.LiveWorkers))
			fmt.Fprintf(w, "    active: %s\n", activeSummary)
			if len(c.OwnedPaths) > 0 {
				fmt.Fprintf(w, "    owns:   %s\n", strings.Join(c.OwnedPaths, ", "))
			}
			if c.Error != "" {
				fmt.Fprintf(w, "    ERROR:  %s\n", c.Error)
			}
		}
	}

	if len(snap.Overlaps) > 0 {
		fmt.Fprintf(w, "\nPATH OVERLAPS (%d)\n", len(snap.Overlaps))
		for _, ov := range snap.Overlaps {
			fmt.Fprintf(w, "  ! %s (%s) <-> %s (%s)\n", ov.CoordinatorA, ov.PathA, ov.CoordinatorB, ov.PathB)
		}
	}

	fmt.Fprintf(w, "\nMERGE QUEUE (%d)\n", len(snap.MergeQueue))
	if len(snap.MergeQueue) == 0 {
		fmt.Fprintln(w, "  (empty)")
	} else {
		for _, m := range snap.MergeQueue {
			fmt.Fprintf(w, "  %-6s [%-9s] %-14s %s -> %s", m.ID, m.Status, m.Coordinator, m.Branch, m.Base)
			if m.Note != "" {
				fmt.Fprintf(w, " (%s)", m.Note)
			}
			fmt.Fprintln(w)
		}
	}
}
