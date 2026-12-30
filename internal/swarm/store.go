package swarm

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"apex/internal/exit"
	"apex/internal/store"
)

const (
	swarmSchemaVersion = 1

	fileSwarmJSON    = "swarm.json"
	fileMembersJSON  = "members.json"
	filePlanJSON     = "plan.json"
	fileBoardJSONL   = "board.jsonl"
	fileFeaturesJSON = "features.json"
	fileMergeQueue   = "merge_queue.json"
	fileWatchdogJSON = "watchdog.json"
	fileHITLInbox    = "hitl_inbox.jsonl"

	maxBoardSnippetRunes = 140
	maxScreenshots       = 20
	maxScreenshotBytes   = 2 << 20 // 2 MiB
)

var (
	// ErrThreadHasLiveSwarm is returned when attempting to start a second live swarm on a TUI thread
	// that already owns an active swarm (enforcing the 1-swarm-per-TUI invariant).
	ErrThreadHasLiveSwarm = errors.New("thread already has a live swarm")

	screenshotLineRe = regexp.MustCompile(`^Screenshot:\s*(.+?)\s*\|\s*(.+)$`)
	mentionTokenRe   = regexp.MustCompile(`@([A-Za-z0-9][A-Za-z0-9_-]*)`)
	slugCleanupRe    = regexp.MustCompile(`[^a-z0-9_-]+`)
)

type membersFile struct {
	Title   string            `json:"title"`
	Members map[string]Member `json:"members"`
}

// Store persists cross-ACP swarms under <stateDir>/swarms/<swarmId>/ using atomic
// JSON/JSONL writes modeled after Antigravity's swarm layout.
type Store struct {
	mu       sync.RWMutex
	stateDir string
	now      func() time.Time
}

// NewStore creates a Store rooted at stateDir.
func NewStore(stateDir string) *Store {
	return &Store{
		stateDir: filepath.Clean(stateDir),
		now:      time.Now,
	}
}

// StateDir returns the configured state directory.
func (s *Store) StateDir() string {
	return s.stateDir
}

// SwarmsRoot returns <stateDir>/swarms.
func (s *Store) SwarmsRoot() string {
	return filepath.Join(s.stateDir, "swarms")
}

// SwarmDir returns <stateDir>/swarms/<swarmId>.
func (s *Store) SwarmDir(swarmID string) string {
	return filepath.Join(s.SwarmsRoot(), swarmID)
}

// ArchiveRoot returns <stateDir>/swarms-archive.
func (s *Store) ArchiveRoot() string {
	return filepath.Join(s.stateDir, "swarms-archive")
}

// ArchiveDir returns <stateDir>/swarms-archive/<swarmId>.
func (s *Store) ArchiveDir(swarmID string) string {
	return filepath.Join(s.ArchiveRoot(), swarmID)
}

func (s *Store) stamp() string {
	return s.now().UTC().Format(time.RFC3339Nano)
}

// IsSafeID reports whether id is a safe single path segment (no traversal, separators, or whitespace).
func IsSafeID(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, "/\\") {
		return false
	}
	return !strings.ContainsFunc(id, func(r rune) bool {
		return r <= ' ' || r == 0x7f
	})
}

// IsSafeSwarmID is IsSafeID plus the rules a swarm's directory needs on Windows: no drive or stream colon, and no
// trailing dot, which would alias another swarm.
func IsSafeSwarmID(id string) bool {
	return IsSafeID(id) && filepath.IsLocal(id) && !strings.Contains(id, ":") && !strings.HasSuffix(id, ".")
}

func validateSwarmID(id string) error {
	if !IsSafeSwarmID(id) {
		return fmt.Errorf("%w: invalid swarm id %q", exit.Usage, id)
	}
	return nil
}

func validateMemberName(name string) error {
	if !IsSafeID(name) || strings.ContainsRune(name, '@') {
		return fmt.Errorf("%w: invalid member name %q", exit.Usage, name)
	}
	return nil
}

func normalizeRepoPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugCleanupRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 24 {
		s = strings.Trim(s[:24], "-_")
	}
	return s
}

func (s *Store) requireSwarmDir(swarmID string) (string, error) {
	if err := validateSwarmID(swarmID); err != nil {
		return "", err
	}
	dir := s.SwarmDir(swarmID)
	if _, err := os.Stat(filepath.Join(dir, fileSwarmJSON)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: swarm %q", exit.NotFound, swarmID)
		}
		return "", err
	}
	return dir, nil
}

// requireAnySwarmDir locates swarmID in active swarms first, falling back to swarms-archive
// for read-only historical inspection (board/HITL/snapshot).
func (s *Store) requireAnySwarmDir(swarmID string) (string, bool, error) {
	if err := validateSwarmID(swarmID); err != nil {
		return "", false, err
	}
	activeDir := s.SwarmDir(swarmID)
	if _, err := os.Stat(filepath.Join(activeDir, fileSwarmJSON)); err == nil {
		return activeDir, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	archDir := s.ArchiveDir(swarmID)
	if _, err := os.Stat(filepath.Join(archDir, fileSwarmJSON)); err == nil {
		return archDir, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	return "", false, fmt.Errorf("%w: swarm %q", exit.NotFound, swarmID)
}

// LiveSwarmForThread returns the active live swarm owned by rootThreadID, if any.
func (s *Store) LiveSwarmForThread(rootThreadID string) (SwarmSnapshot, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.liveSwarmForThreadLocked(strings.TrimSpace(rootThreadID))
}

func (s *Store) liveSwarmForThreadLocked(rootThreadID string) (SwarmSnapshot, bool, error) {
	if rootThreadID == "" {
		return SwarmSnapshot{}, false, nil
	}
	root := s.SwarmsRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SwarmSnapshot{}, false, nil
		}
		return SwarmSnapshot{}, false, err
	}
	for _, e := range entries {
		if !e.IsDir() || !IsSafeID(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		meta, mErr := readSwarmMeta(dir)
		if mErr != nil || !meta.Live {
			continue
		}
		if strings.TrimSpace(meta.RootThreadID) == rootThreadID {
			snap, lErr := s.loadSwarmFromDirLocked(dir)
			if lErr != nil {
				return SwarmSnapshot{}, false, lErr
			}
			return snap, true, nil
		}
	}
	return SwarmSnapshot{}, false, nil
}

// CreateSwarm initializes a new persistent elastic swarm directory and files.
// Enforces the 1-live-swarm-per-TUI invariant whenever RootThreadID is set.
func (s *Store) CreateSwarm(opts CreateSwarmOpts) (SwarmMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rootThreadID := strings.TrimSpace(opts.RootThreadID)
	if rootThreadID != "" {
		existing, found, err := s.liveSwarmForThreadLocked(rootThreadID)
		if err != nil {
			return SwarmMeta{}, err
		}
		if found {
			return SwarmMeta{}, fmt.Errorf("%w: %w: thread %q already has active swarm %q; reuse it or conclude it first",
				exit.Transition, ErrThreadHasLiveSwarm, rootThreadID, existing.SwarmID)
		}
	}

	id := strings.TrimSpace(opts.SwarmID)
	if id == "" {
		slug := sanitizeSlug(opts.Title)
		ts := s.now().UTC().Format("20060102-150405")
		if slug != "" {
			id = fmt.Sprintf("swarm-%s-%s-%s", ts, slug, randHex(2))
		} else {
			id = fmt.Sprintf("swarm-%s-%s", ts, randHex(3))
		}
	}
	if err := validateSwarmID(id); err != nil {
		return SwarmMeta{}, err
	}

	dir := s.SwarmDir(id)
	if _, err := os.Stat(filepath.Join(dir, fileSwarmJSON)); err == nil {
		return SwarmMeta{}, fmt.Errorf("%w: swarm %q already exists", exit.Transition, id)
	}
	if _, err := os.Stat(filepath.Join(s.ArchiveDir(id), fileSwarmJSON)); err == nil {
		return SwarmMeta{}, fmt.Errorf("%w: swarm %q already exists in archive", exit.Transition, id)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return SwarmMeta{}, err
	}

	repos := normalizeRepoSlice(opts.RepoPaths)
	createdAt := s.stamp()
	meta := SwarmMeta{
		Version:      swarmSchemaVersion,
		SwarmID:      id,
		Title:        strings.TrimSpace(opts.Title),
		Backend:      BackendApexSwarmd,
		RootThreadID: rootThreadID,
		RepoPaths:    repos,
		CreatedAt:    createdAt,
		Live:         true,
		Elastic:      true,

		PowerState:     PowerStateAwake,
		LastActivityAt: createdAt,
	}

	if err := writeJSONAtomic(dir, fileSwarmJSON, meta); err != nil {
		return SwarmMeta{}, err
	}
	if err := writeJSONAtomic(dir, fileMembersJSON, membersFile{
		Title:   meta.Title,
		Members: map[string]Member{},
	}); err != nil {
		return SwarmMeta{}, err
	}
	if err := writeJSONAtomic(dir, fileFeaturesJSON, []FeatureTask{}); err != nil {
		return SwarmMeta{}, err
	}
	if err := writeJSONAtomic(dir, fileMergeQueue, []MergeRequest{}); err != nil {
		return SwarmMeta{}, err
	}
	if err := writeJSONAtomic(dir, fileWatchdogJSON, WatchdogState{
		Policy:       DefaultWatchdogPolicy(),
		ToolRequests: []HardwareToolRequest{},
	}); err != nil {
		return SwarmMeta{}, err
	}
	if err := ensureFile(filepath.Join(dir, fileBoardJSONL)); err != nil {
		return SwarmMeta{}, err
	}
	if err := ensureFile(filepath.Join(dir, fileHITLInbox)); err != nil {
		return SwarmMeta{}, err
	}
	return meta, nil
}

// LoadSwarm reads and assembles a full SwarmSnapshot from disk.
func (s *Store) LoadSwarm(swarmID string) (SwarmSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadSwarmLocked(swarmID)
}

// LoadSwarmMeta returns only swarm.json, so it works while other files of the swarm, such as lock.json, are corrupt.
func (s *Store) LoadSwarmMeta(swarmID string) (SwarmMeta, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir, _, err := s.requireAnySwarmDir(swarmID)
	if err != nil {
		return SwarmMeta{}, err
	}
	return readSwarmMeta(dir)
}

func (s *Store) loadSwarmLocked(swarmID string) (SwarmSnapshot, error) {
	dir, _, err := s.requireAnySwarmDir(swarmID)
	if err != nil {
		return SwarmSnapshot{}, err
	}
	return s.loadSwarmFromDirLocked(dir)
}

func (s *Store) loadSwarmFromDirLocked(dir string) (SwarmSnapshot, error) {
	meta, err := readSwarmMeta(dir)
	if err != nil {
		return SwarmSnapshot{}, err
	}
	mf, err := readMembersFile(dir)
	if err != nil {
		return SwarmSnapshot{}, err
	}
	plan := readPlanFile(dir)
	features, err := readFeaturesFile(dir)
	if err != nil {
		return SwarmSnapshot{}, err
	}
	mergeQueue, err := readMergeQueueFile(dir)
	if err != nil {
		return SwarmSnapshot{}, err
	}
	wdState, err := readWatchdogFile(dir)
	if err != nil {
		return SwarmSnapshot{}, err
	}
	hitlMsgs, err := readHITLFile(dir)
	if err != nil {
		return SwarmSnapshot{}, err
	}

	knownNames := make(map[string]string, len(mf.Members))
	groupPrefixes := make(map[string]struct{})
	members := make([]Member, 0, len(mf.Members))

	snap := SwarmSnapshot{
		SwarmID:        meta.SwarmID,
		Title:          meta.Title,
		Backend:        meta.Backend,
		RootThreadID:   meta.RootThreadID,
		RepoPaths:      nonNilStrings(meta.RepoPaths),
		CreatedAt:      meta.CreatedAt,
		ConcludedAt:    meta.ConcludedAt,
		ArchivedAt:     meta.ArchivedAt,
		ArchivePath:    meta.ArchivePath,
		ArchiveCount:   meta.ArchiveCount,
		LastArchivedAt: meta.LastArchivedAt,
		Live:           meta.Live,
		Elastic:        true,
		Plan:           plan,
		Features:       nonNilFeatures(features),
		MergeQueue:     nonNilMergeRequests(mergeQueue),
		Watchdog:       wdState.Latest,
		ToolRequests:   hardwareToolStatuses(wdState.ToolRequests),

		PowerState:        meta.PowerState,
		SleepingAt:        meta.SleepingAt,
		SleepReason:       meta.SleepReason,
		LastActivityAt:    meta.LastActivityAt,
		AutoSleepAfterSec: meta.AutoSleepAfterSec,
		HostSessionID:     meta.HostSessionID,
	}
	if meta.Live {
		// A damaged lock must not hide the swarm. Mutations read the lock themselves and keep failing closed.
		if snap.Lock, err = s.activeLock(dir); err != nil {
			snap.LockError = err.Error()
		}
	}
	if snap.Backend == "" {
		snap.Backend = BackendApexSwarmd
	}
	if snap.Title == "" {
		snap.Title = strings.TrimSpace(mf.Title)
	}

	reflections := map[string]struct{}{}
	if r := strings.TrimSpace(meta.ReflectionID); r != "" {
		reflections[r] = struct{}{}
	}

	for name, m := range mf.Members {
		m.Name = name
		if m.Killed {
			m.State = MemberStateKilled
		} else if !ValidMemberState(m.State) {
			m.State = MemberStateWaiting
		}
		switch m.State {
		case MemberStateWorking:
			snap.WorkingCount++
		case MemberStateWaiting:
			snap.WaitingCount++
		case MemberStateStopped:
			snap.StoppedCount++
		case MemberStateKilled:
			snap.KilledCount++
		}
		if r := strings.TrimSpace(m.ReflectionID); r != "" {
			reflections[r] = struct{}{}
		}
		if m.Task == "" && plan != nil && plan.Tasks != nil {
			m.Task = plan.Tasks[name]
		}
		members = append(members, m)
		knownNames[strings.ToLower(name)] = name
		if base, ok := numberedGroupPrefix(name); ok {
			groupPrefixes[strings.ToLower(base)] = struct{}{}
		}
	}

	for _, f := range features {
		if r := strings.TrimSpace(f.ReflectionID); r != "" {
			reflections[r] = struct{}{}
		}
	}
	snap.ReflectionCount = len(reflections)

	for _, hm := range hitlMsgs {
		if !hm.Delivered {
			snap.PendingHITLCount++
		}
	}

	sortMembers(members)
	memberIdx := make(map[string]int, len(members))
	for i := range members {
		memberIdx[members[i].Name] = i
	}

	posts, err := readBoardFile(dir, knownNames, groupPrefixes)
	if err != nil {
		return SwarmSnapshot{}, err
	}
	snap.PostCount = len(posts)

	var screenshots []Screenshot
	for _, p := range posts {
		if idx, ok := memberIdx[p.Agent]; ok {
			if p.Seq >= members[idx].LastPostSeq {
				members[idx].LastPostSeq = p.Seq
				members[idx].LastPostTime = p.Time
				members[idx].LastPostSnippet = truncateSnippet(p.Text, maxBoardSnippetRunes)
			}
		}
		shots := extractScreenshots(p, s.stateDir)
		screenshots = append(screenshots, shots...)
	}

	if len(screenshots) > maxScreenshots {
		screenshots = screenshots[len(screenshots)-maxScreenshots:]
	}
	snap.Members = members
	snap.Posts = nonNilPosts(posts)
	if len(screenshots) > 0 {
		snap.Screenshots = screenshots
	}
	return snap, nil
}

// ListSwarms returns snapshots for active live swarms under <stateDir>/swarms/, sorted newest CreatedAt first.
// Concluded/archived swarms live under <stateDir>/swarms-archive/ and are returned by ListArchivedSwarms.
// A swarm whose files cannot be loaded is left out, so that it does not take the others with it.
func (s *Store) ListSwarms() ([]SwarmSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	root := s.SwarmsRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		// Windows also answers "not found" for a root that is a file, which is not an empty one.
		info, statErr := os.Stat(root)
		if errors.Is(err, os.ErrNotExist) && (statErr != nil || info.IsDir()) {
			return []SwarmSnapshot{}, nil
		}
		return nil, err
	}
	out := make([]SwarmSnapshot, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || !IsSafeID(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if _, err := os.Stat(filepath.Join(dir, fileSwarmJSON)); err != nil {
			continue
		}
		snap, err := s.loadSwarmFromDirLocked(dir)
		if err != nil || !snap.Live {
			continue
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].SwarmID < out[j].SwarmID
	})
	return out, nil
}

// SetTitle updates the swarm's title in swarm.json and members.json.
func (s *Store) SetTitle(swarmID, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	title = strings.TrimSpace(title)
	return s.withSwarmFileLock(swarmID, func(dir string) error {
		meta, err := readSwarmMeta(dir)
		if err != nil {
			return err
		}
		meta.Title = title
		if err := writeSwarmMetaHeld(dir, meta); err != nil {
			return err
		}
		mf, err := readMembersFile(dir)
		if err != nil {
			return err
		}
		mf.Title = title
		return writeJSONAtomic(dir, fileMembersJSON, mf)
	})
}

// mutateLiveMeta applies fn to a live swarm's metadata and persists it as one read-modify-write under the swarm file
// lock, so concurrent Store instances never overwrite each other's change. Callers hold s.mu.
func (s *Store) mutateLiveMeta(swarmID string, fn func(dir string, meta *SwarmMeta) error) (SwarmMeta, error) {
	var out SwarmMeta
	err := s.withSwarmFileLock(swarmID, func(dir string) error {
		meta, err := readSwarmMeta(dir)
		if err != nil {
			return err
		}
		if !meta.Live {
			return fmt.Errorf("%w: swarm %q is not live", exit.Transition, swarmID)
		}
		if err := fn(dir, &meta); err != nil {
			return err
		}
		if err := writeSwarmMetaHeld(dir, meta); err != nil {
			return err
		}
		out = meta
		return nil
	})
	return out, err
}

// trackRepoPath adds repoPath to swarm.json when it is new. Best effort: the member or feature is already saved.
func (s *Store) trackRepoPath(swarmID, repoPath string) {
	_ = s.withSwarmFileLock(swarmID, func(dir string) error {
		meta, err := readSwarmMeta(dir)
		if err != nil || slices.Contains(meta.RepoPaths, repoPath) {
			return err
		}
		meta.RepoPaths = append(meta.RepoPaths, repoPath)
		return writeSwarmMetaHeld(dir, meta)
	})
}

// moveMemberStates sets every non-killed member accepted by match to state, leaving all other member fields alone.
func moveMemberStates(dir, state string, match func(current string) bool) error {
	mf, err := readMembersFile(dir)
	if err != nil {
		return err
	}
	changed := false
	for name, m := range mf.Members {
		if m.Killed || m.State == MemberStateKilled || m.State == state || !match(m.State) {
			continue
		}
		m.State = state
		mf.Members[name] = m
		changed = true
	}
	if !changed {
		return nil
	}
	return writeJSONAtomic(dir, fileMembersJSON, mf)
}

// mutatePower checks the attachment under the same file lock as the transition.
// Only the original host operations pass nil, which skips the holder check but still fails on a damaged lock.json, so
// that a swarm with an unknown holder is not auto-slept. An empty ID still requires an unlocked swarm.
func (s *Store) mutatePower(swarmID string, lockID *string, fn func(string, *SwarmMeta) error) (SwarmMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.mutateLiveMeta(swarmID, func(dir string, meta *SwarmMeta) error {
		cur, err := s.activeLock(dir)
		if err != nil {
			return err
		}
		if lockID != nil {
			if err := cur.validate(*lockID); err != nil {
				return err
			}
		}
		return fn(dir, meta)
	})
}

// SleepSwarm puts a live swarm to sleep: non-killed members become stopped, and all other state is kept so WakeSwarm
// can resume it. Sleeping an already sleeping swarm keeps the original SleepingAt and SleepReason.
func (s *Store) SleepSwarm(swarmID, reason string) (SwarmMeta, error) {
	return s.sleepSwarm(swarmID, reason, nil)
}

// SleepSwarmWithLock sleeps the swarm only if any active lock matches lockID.
func (s *Store) SleepSwarmWithLock(swarmID, reason, lockID string) (SwarmMeta, error) {
	return s.sleepSwarm(swarmID, reason, &lockID)
}

func (s *Store) sleepSwarm(swarmID, reason string, lockID *string) (SwarmMeta, error) {
	return s.mutatePower(swarmID, lockID, func(dir string, meta *SwarmMeta) error {
		// Members go first: if this is interrupted, a retry still sees the swarm awake and finishes the job.
		if err := moveMemberStates(dir, MemberStateStopped, func(string) bool { return true }); err != nil {
			return err
		}
		if meta.PowerState != PowerStateSleeping {
			meta.PowerState = PowerStateSleeping
			meta.SleepingAt = s.stamp()
			meta.SleepReason = strings.TrimSpace(reason)
		}
		return nil
	})
}

// MarkSwarmWaking moves a sleeping swarm to waking while its host session restarts. An awake swarm stays awake.
func (s *Store) MarkSwarmWaking(swarmID string) (SwarmMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.mutateLiveMeta(swarmID, func(_ string, meta *SwarmMeta) error {
		if meta.PowerState == PowerStateSleeping {
			meta.PowerState = PowerStateWaking
		}
		return nil
	})
}

// WakeSwarm marks a live swarm awake and returns its stopped members to waiting.
func (s *Store) WakeSwarm(swarmID string) (SwarmMeta, error) {
	return s.mutatePower(swarmID, nil, s.wakeSwarm)
}

// WakeSwarmWithLock wakes the swarm only if any active lock matches lockID.
func (s *Store) WakeSwarmWithLock(swarmID, lockID string) (SwarmMeta, error) {
	return s.mutatePower(swarmID, &lockID, s.wakeSwarm)
}

func (s *Store) wakeSwarm(dir string, meta *SwarmMeta) error {
	isStopped := func(state string) bool { return state == MemberStateStopped }
	if err := moveMemberStates(dir, MemberStateWaiting, isStopped); err != nil {
		return err
	}
	meta.PowerState = PowerStateAwake
	meta.SleepingAt = ""
	meta.SleepReason = ""
	meta.LastActivityAt = s.stamp()
	return nil
}

// NormalizeAfterRestart repairs the state a stopped host process left behind: working members return to waiting with
// their wait filter and read position, and a swarm caught waking finishes waking. A sleeping, concluded or already
// consistent swarm is not written. Only the daemon that owns the state dir may call it, before it starts any member.
func (s *Store) NormalizeAfterRestart(swarmID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.withSwarmFileLock(swarmID, func(dir string) error {
		meta, err := readSwarmMeta(dir)
		if err != nil || !meta.Live || meta.PowerState == PowerStateSleeping {
			return err
		}
		isWorking := func(state string) bool { return state == MemberStateWorking }
		if err := moveMemberStates(dir, MemberStateWaiting, isWorking); err != nil {
			return err
		}
		if meta.PowerState != PowerStateWaking {
			return nil
		}
		if err := s.wakeSwarm(dir, &meta); err != nil {
			return err
		}
		return writeSwarmMetaHeld(dir, meta)
	})
}

// TouchSwarmActivity records activity on a live swarm, which postpones auto-sleep.
func (s *Store) TouchSwarmActivity(swarmID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.mutateLiveMeta(swarmID, func(_ string, meta *SwarmMeta) error {
		meta.LastActivityAt = s.stamp()
		return nil
	})
	return err
}

// SetAutoSleep sets the idle time in seconds after which the host may put the swarm to sleep. Zero disables it.
func (s *Store) SetAutoSleep(swarmID string, afterSec int) (SwarmMeta, error) {
	if afterSec < 0 {
		return SwarmMeta{}, fmt.Errorf("%w: auto-sleep seconds must not be negative, got %d", exit.Usage, afterSec)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.mutateLiveMeta(swarmID, func(_ string, meta *SwarmMeta) error {
		meta.AutoSleepAfterSec = afterSec
		return nil
	})
}

// SetHostSessionID records the host-owned ACP session attached to the swarm. An empty id clears it.
func (s *Store) SetHostSessionID(swarmID, hostSessionID string) (SwarmMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.mutateLiveMeta(swarmID, func(_ string, meta *SwarmMeta) error {
		meta.HostSessionID = strings.TrimSpace(hostSessionID)
		return nil
	})
}

// SetPlan writes plan.json (or removes it when plan is nil).
func (s *Store) SetPlan(swarmID string, plan *Plan) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return err
	}
	if plan == nil {
		if err := os.Remove(filepath.Join(dir, filePlanJSON)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeJSONAtomic(dir, filePlanJSON, plan)
}

// AddMember registers a new member in members.json.
func (s *Store) AddMember(swarmID string, m Member) (Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return Member{}, err
	}
	m.Name = strings.TrimSpace(m.Name)
	m.FeatureID = strings.TrimSpace(m.FeatureID)
	m.SpawnedBy = strings.TrimSpace(m.SpawnedBy)
	if err := validateMemberName(m.Name); err != nil {
		return Member{}, err
	}
	if !ValidRole(m.Role) {
		return Member{}, fmt.Errorf("%w: invalid role %q", exit.Usage, m.Role)
	}
	if m.Availability == "" {
		m.Availability = RoleAvailability(m.Role)
	}
	if m.RepoPath != "" {
		m.RepoPath = normalizeRepoPath(m.RepoPath)
	}
	if m.State == "" {
		if m.Killed {
			m.State = MemberStateKilled
		} else {
			m.State = MemberStateWaiting
		}
	}
	if !ValidMemberState(m.State) {
		return Member{}, fmt.Errorf("%w: invalid member state %q", exit.Usage, m.State)
	}
	if m.State == MemberStateKilled {
		m.Killed = true
		m.WaitSince = 0
		m.MentionsOnly = false
	} else if m.Killed {
		m.State = MemberStateKilled
		m.WaitSince = 0
		m.MentionsOnly = false
	}

	mf, err := readMembersFile(dir)
	if err != nil {
		return Member{}, err
	}
	if _, exists := mf.Members[m.Name]; exists {
		return Member{}, fmt.Errorf("%w: member %q already exists", exit.Transition, m.Name)
	}
	mf.Members[m.Name] = m
	if err := writeJSONAtomic(dir, fileMembersJSON, mf); err != nil {
		return Member{}, err
	}

	if m.Role == RoleSwarmWorker && (m.FeatureID != "" || m.SpawnedBy != "") {
		features, err := readFeaturesFile(dir)
		if err != nil {
			return Member{}, err
		}
		matchIdx := -1
		if m.FeatureID != "" {
			for i := range features {
				if features[i].ID == m.FeatureID {
					matchIdx = i
					break
				}
			}
		} else {
			for i := range features {
				if features[i].OrchestratorName == m.SpawnedBy {
					matchIdx = i
					break
				}
			}
		}
		if matchIdx >= 0 && m.Name != features[matchIdx].OrchestratorName && !slices.Contains(features[matchIdx].WorkerNames, m.Name) {
			features[matchIdx].WorkerNames = append(nonNilStrings(features[matchIdx].WorkerNames), m.Name)
			features[matchIdx].UpdatedAt = s.stamp()
			if err := writeJSONAtomic(dir, fileFeaturesJSON, features); err != nil {
				return Member{}, err
			}
		}
	}

	// Track any new repo path in swarm.json.
	if m.RepoPath != "" {
		s.trackRepoPath(swarmID, m.RepoPath)
	}
	return m, nil
}

// UpdateMember applies fn to an existing member and persists members.json atomically.
func (s *Store) UpdateMember(swarmID, name string, fn func(*Member) error) (Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return Member{}, err
	}
	mf, err := readMembersFile(dir)
	if err != nil {
		return Member{}, err
	}
	m, ok := mf.Members[name]
	if !ok {
		return Member{}, fmt.Errorf("%w: member %q", exit.NotFound, name)
	}
	if err := fn(&m); err != nil {
		return Member{}, err
	}
	m.Name = name
	mf.Members[name] = m
	if err := writeJSONAtomic(dir, fileMembersJSON, mf); err != nil {
		return Member{}, err
	}
	return m, nil
}

// UpdateMemberState transitions a member's lifecycle state. Only killing a member clears its recorded wait filter.
func (s *Store) UpdateMemberState(swarmID, name, state string) (Member, error) {
	if !ValidMemberState(state) {
		return Member{}, fmt.Errorf("%w: invalid member state %q", exit.Usage, state)
	}
	return s.UpdateMember(swarmID, name, func(m *Member) error {
		if m.Killed && state != MemberStateKilled {
			return fmt.Errorf("%w: cannot revive killed member %q", exit.Transition, name)
		}
		m.State = state
		if state == MemberStateKilled {
			m.Killed = true
			m.WaitSince = 0
			m.MentionsOnly = false
		}
		return nil
	})
}

// SetMemberWait parks a live member in the waiting state with wake filtering criteria.
func (s *Store) SetMemberWait(swarmID, name string, since int, mentionsOnly bool) (Member, error) {
	if since < 0 {
		since = 0
	}
	return s.UpdateMember(swarmID, name, func(m *Member) error {
		if m.Killed || m.State == MemberStateKilled {
			return fmt.Errorf("%w: cannot wait killed member %q", exit.Transition, name)
		}
		m.State = MemberStateWaiting
		m.WaitSince = since
		m.MentionsOnly = mentionsOnly
		if since > m.LastReadSeq {
			m.LastReadSeq = since
		}
		return nil
	})
}

// RetireMember marks a member killed and records its sign-off reflectionID without concluding the swarm.
func (s *Store) RetireMember(swarmID, name, reflectionID string) (Member, error) {
	return s.UpdateMember(swarmID, name, func(m *Member) error {
		m.State = MemberStateKilled
		m.Killed = true
		m.WaitSince = 0
		m.MentionsOnly = false
		if r := strings.TrimSpace(reflectionID); r != "" {
			m.ReflectionID = r
		}
		return nil
	})
}

// PostMessage appends a board post with monotonic seq, extracts @mentions and Screenshot lines,
// and returns waiting members that should be woken.
func (s *Store) PostMessage(swarmID, agent, text, channel string) (PostResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.postMessageLocked(swarmID, agent, text, channel, "")
}

func (s *Store) postMessageLocked(swarmID, agent, text, channel, kind string) (PostResult, error) {
	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return PostResult{}, err
	}
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return PostResult{}, fmt.Errorf("%w: post agent is required", exit.Usage)
	}
	meta, err := readSwarmMeta(dir)
	if err != nil {
		return PostResult{}, err
	}
	mf, err := readMembersFile(dir)
	if err != nil {
		return PostResult{}, err
	}
	knownNames, groupPrefixes := memberMatchSets(mf.Members)
	existing, err := readBoardFile(dir, knownNames, groupPrefixes)
	if err != nil {
		return PostResult{}, err
	}
	lastSeq := meta.LastArchivedSeq
	if len(existing) > 0 && existing[len(existing)-1].Seq > lastSeq {
		lastSeq = existing[len(existing)-1].Seq
	}
	nextSeq := lastSeq + 1

	post := BoardPost{
		Seq:      nextSeq,
		Agent:    agent,
		Text:     text,
		Time:     s.stamp(),
		Kind:     strings.TrimSpace(kind),
		Channel:  strings.TrimSpace(channel),
		Mentions: extractMentions(text, knownNames, groupPrefixes),
	}
	if err := appendJSONLLine(filepath.Join(dir, fileBoardJSONL), post); err != nil {
		return PostResult{}, err
	}

	wakeTargets := computeWakeTargets(mf.Members, post)
	if m, ok := mf.Members[agent]; ok {
		m.LastPostSeq = post.Seq
		m.LastPostTime = post.Time
		m.LastPostSnippet = truncateSnippet(post.Text, maxBoardSnippetRunes)
		if post.Seq > m.LastReadSeq {
			m.LastReadSeq = post.Seq
		}
		mf.Members[agent] = m
		if err := writeJSONAtomic(dir, fileMembersJSON, mf); err != nil {
			return PostResult{}, err
		}
	}

	shots := extractScreenshots(post, s.stateDir)
	return PostResult{
		Post:        post,
		WakeTargets: wakeTargets,
		Screenshots: shots,
	}, nil
}

// ReadBoard returns board posts matching the Antigravity read_board semantics:
// if seqs is non-empty, returns exactly those posts ignoring since and limit;
// else filters seq > since, returning the oldest limit when since > 0 or most recent limit when since <= 0.
func (s *Store) ReadBoard(swarmID string, since, limit int, seqs []int) ([]BoardPost, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir, _, err := s.requireAnySwarmDir(swarmID)
	if err != nil {
		return nil, err
	}
	mf, err := readMembersFile(dir)
	if err != nil {
		return nil, err
	}
	knownNames, groupPrefixes := memberMatchSets(mf.Members)
	all, err := readBoardFile(dir, knownNames, groupPrefixes)
	if err != nil {
		return nil, err
	}

	if len(seqs) > 0 {
		wanted := make(map[int]struct{}, len(seqs))
		for _, sq := range seqs {
			wanted[sq] = struct{}{}
		}
		out := make([]BoardPost, 0, len(seqs))
		for _, p := range all {
			if _, ok := wanted[p.Seq]; ok {
				out = append(out, p)
			}
		}
		return out, nil
	}

	filtered := make([]BoardPost, 0, len(all))
	for _, p := range all {
		if p.Seq > since {
			filtered = append(filtered, p)
		}
	}
	if limit > 0 && len(filtered) > limit {
		if since > 0 {
			filtered = filtered[:limit]
		} else {
			filtered = filtered[len(filtered)-limit:]
		}
	}
	return filtered, nil
}

// CreateFeature creates a new FeatureTask with an assigned Feature Orchestrator and branch swarm/<featureId>.
func (s *Store) CreateFeature(swarmID string, opts CreateFeatureOpts) (FeatureTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return FeatureTask{}, err
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		return FeatureTask{}, fmt.Errorf("%w: feature title is required", exit.Usage)
	}
	meta, err := readSwarmMeta(dir)
	if err != nil {
		return FeatureTask{}, err
	}
	features, err := readFeaturesFile(dir)
	if err != nil {
		return FeatureTask{}, err
	}
	id := strings.TrimSpace(opts.ID)
	if id == "" {
		maxNum := max(nextNumericID(featuresIDs(features)), meta.LastFeatureNum)
		id = fmt.Sprintf("feat-%03d", maxNum+1)
	}
	if err := validateSwarmID(id); err != nil {
		return FeatureTask{}, fmt.Errorf("%w: invalid feature id %q", exit.Usage, id)
	}
	for _, f := range features {
		if f.ID == id {
			return FeatureTask{}, fmt.Errorf("%w: feature %q already exists", exit.Transition, id)
		}
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = "swarm/" + id
	}
	orch := strings.TrimSpace(opts.OrchestratorName)
	if orch == "" {
		orch = "fo-" + id
	}
	now := s.stamp()
	ft := FeatureTask{
		ID:               id,
		Title:            title,
		Prompt:           opts.Prompt,
		RepoPath:         normalizeRepoPath(opts.RepoPath),
		Branch:           branch,
		WorktreePath:     strings.TrimSpace(opts.WorktreePath),
		OrchestratorName: orch,
		WorkerNames:      nonNilStrings(opts.WorkerNames),
		Status:           FeatureStatusQueued,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	features = append(features, ft)
	if err := writeJSONAtomic(dir, fileFeaturesJSON, features); err != nil {
		return FeatureTask{}, err
	}
	if ft.RepoPath != "" {
		s.trackRepoPath(swarmID, ft.RepoPath)
	}
	return ft, nil
}

// UpdateFeatureStatus updates a feature's status (e.g. queued -> implementing / failed).
func (s *Store) UpdateFeatureStatus(swarmID, featureID, status string) (FeatureTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch status {
	case FeatureStatusQueued, FeatureStatusImplementing, FeatureStatusInMergeReview,
		FeatureStatusRejected, FeatureStatusMerged, FeatureStatusCompleted, FeatureStatusFailed:
	default:
		return FeatureTask{}, fmt.Errorf("%w: invalid feature status %q", exit.Usage, status)
	}
	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return FeatureTask{}, err
	}
	features, err := readFeaturesFile(dir)
	if err != nil {
		return FeatureTask{}, err
	}
	for i := range features {
		if features[i].ID == featureID {
			features[i].Status = status
			features[i].UpdatedAt = s.stamp()
			if err := writeJSONAtomic(dir, fileFeaturesJSON, features); err != nil {
				return FeatureTask{}, err
			}
			return features[i], nil
		}
	}
	return FeatureTask{}, fmt.Errorf("%w: feature %q", exit.NotFound, featureID)
}

// SubmitMergeRequest enqueues a feature branch for sequential per-repo review by the repo's Merge Resolver.
// At most one MergeRequest per repo may be in reviewing state at a time; additional submissions are queued FIFO.
func (s *Store) SubmitMergeRequest(swarmID string, opts SubmitMergeRequestOpts) (MergeRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return MergeRequest{}, err
	}
	features, err := readFeaturesFile(dir)
	if err != nil {
		return MergeRequest{}, err
	}
	fIdx := -1
	for i := range features {
		if features[i].ID == opts.FeatureID {
			fIdx = i
			break
		}
	}
	if fIdx < 0 {
		return MergeRequest{}, fmt.Errorf("%w: feature %q", exit.NotFound, opts.FeatureID)
	}
	ft := &features[fIdx]
	switch ft.Status {
	case FeatureStatusInMergeReview:
		return MergeRequest{}, fmt.Errorf("%w: feature %q is already in merge review", exit.Transition, ft.ID)
	case FeatureStatusMerged, FeatureStatusCompleted:
		return MergeRequest{}, fmt.Errorf("%w: feature %q is already %s", exit.Transition, ft.ID, ft.Status)
	}

	mf, err := readMembersFile(dir)
	if err != nil {
		return MergeRequest{}, err
	}
	submittedBy := strings.TrimSpace(opts.SubmittedBy)
	if submittedBy == "" {
		submittedBy = ft.OrchestratorName
	}
	if m, ok := mf.Members[submittedBy]; ok {
		if !RoleCapabilities(m.Role).CanDispatchWorkers {
			return MergeRequest{}, fmt.Errorf("%w: member %q (role %s) cannot submit merge requests", exit.Transition, submittedBy, m.Role)
		}
	}

	repoPath := normalizeRepoPath(opts.RepoPath)
	if repoPath == "" {
		repoPath = ft.RepoPath
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = ft.Branch
	}
	baseBranch := strings.TrimSpace(opts.BaseBranch)
	if baseBranch == "" {
		baseBranch = "main"
	}

	queue, err := readMergeQueueFile(dir)
	if err != nil {
		return MergeRequest{}, err
	}

	status := MergeStatusReviewing
	for _, existing := range queue {
		if normalizeRepoPath(existing.RepoPath) == repoPath && existing.Status == MergeStatusReviewing && !existing.Hold {
			status = MergeStatusQueued
			break
		}
	}

	resolver := strings.TrimSpace(opts.ResolverName)
	if resolver == "" {
		resolver = findMergeResolver(mf.Members, repoPath)
	}

	meta, err := readSwarmMeta(dir)
	if err != nil {
		return MergeRequest{}, err
	}
	now := s.stamp()
	maxMergeNum := max(nextNumericID(mergeIDs(queue)), meta.LastMergeNum)
	mr := MergeRequest{
		ID:                fmt.Sprintf("mr-%03d", maxMergeNum+1),
		FeatureID:         ft.ID,
		RepoPath:          repoPath,
		Branch:            branch,
		BaseBranch:        baseBranch,
		SubmittedBy:       submittedBy,
		ResolverName:      resolver,
		ReviewedCommitSHA: strings.TrimSpace(opts.ReviewedCommitSHA),
		ReviewedTreeSHA:   strings.TrimSpace(opts.ReviewedTreeSHA),
		ReviewedBy:        strings.TrimSpace(opts.ReviewedBy),
		Status:            status,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	queue = append(queue, mr)

	ft.Status = FeatureStatusInMergeReview
	ft.MergeRequestID = mr.ID
	ft.UpdatedAt = now

	if err := writeJSONAtomic(dir, fileMergeQueue, queue); err != nil {
		return MergeRequest{}, err
	}
	if err := writeJSONAtomic(dir, fileFeaturesJSON, features); err != nil {
		return MergeRequest{}, err
	}
	return mr, nil
}

// advanceMergeQueue promotes the oldest eligible request without preempting an active review.
func advanceMergeQueue(queue []MergeRequest, repoKey, resolver, now string) *MergeRequest {
	var next *MergeRequest
	for i := range queue {
		mr := &queue[i]
		if mr.Hold || normalizeRepoPath(mr.RepoPath) != repoKey {
			continue
		}
		if mr.Status == MergeStatusReviewing {
			return nil
		}
		if next == nil && mr.Status == MergeStatusQueued {
			next = mr
		}
	}
	if next != nil {
		next.Status = MergeStatusReviewing
		next.UpdatedAt = now
		if next.ResolverName == "" {
			next.ResolverName = resolver
		}
	}
	return next
}

// SetMergeHold parks a request in its original FIFO position or releases it.
// The second result is the newly active request, if the resolver needs waking.
func (s *Store) SetMergeHold(swarmID, mrID, actor string, hold bool, reason string) (MergeRequest, *MergeRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return MergeRequest{}, nil, err
	}
	mf, err := readMembersFile(dir)
	if err != nil {
		return MergeRequest{}, nil, err
	}
	if m, ok := mf.Members[actor]; !ok || m.Killed || m.Role != RoleSwarmOrchestrator {
		return MergeRequest{}, nil, fmt.Errorf("%w: only a swarm orchestrator may change merge holds", exit.Transition)
	}
	queue, err := readMergeQueueFile(dir)
	if err != nil {
		return MergeRequest{}, nil, err
	}
	idx := slices.IndexFunc(queue, func(m MergeRequest) bool { return m.ID == mrID })
	if idx < 0 {
		return MergeRequest{}, nil, fmt.Errorf("%w: merge request %q", exit.NotFound, mrID)
	}
	mr := &queue[idx]
	if mr.Status != MergeStatusQueued && mr.Status != MergeStatusReviewing {
		return MergeRequest{}, nil, fmt.Errorf("%w: merge request %q is %s", exit.Transition, mrID, mr.Status)
	}
	mr.Hold = hold
	mr.HoldReason = ""
	if hold {
		mr.Status = MergeStatusQueued
		mr.HoldReason = strings.TrimSpace(reason)
	}
	mr.UpdatedAt = s.stamp()
	repo := normalizeRepoPath(mr.RepoPath)
	next := advanceMergeQueue(queue, repo, findMergeResolver(mf.Members, repo), mr.UpdatedAt)
	if err := writeJSONAtomic(dir, fileMergeQueue, queue); err != nil {
		return MergeRequest{}, nil, err
	}
	return *mr, next, nil
}

// ResolveMergeRequest records a merge-resolver verdict (approved or rejected) on the active reviewing
// MergeRequest, notifies the Feature Orchestrator on the board, and advances the next queued MR for that repo.
func (s *Store) ResolveMergeRequest(swarmID, mrID, resolverName, verdict, reason, mergeCommit string) (MergeRequest, *MergeRequest, error) {
	return s.ResolveMergeRequestWithReview(swarmID, mrID, resolverName, verdict, reason, mergeCommit, MergeReview{})
}

// ResolveMergeRequestWithReview preserves submitted review fields omitted from an approval.
func (s *Store) ResolveMergeRequestWithReview(swarmID, mrID, resolverName, verdict, reason, mergeCommit string, review MergeReview) (MergeRequest, *MergeRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return MergeRequest{}, nil, err
	}
	verdict = strings.ToLower(strings.TrimSpace(verdict))
	if verdict != MergeStatusApproved && verdict != MergeStatusRejected {
		return MergeRequest{}, nil, fmt.Errorf("%w: invalid merge verdict %q (want approved or rejected)", exit.Usage, verdict)
	}
	resolverName = strings.TrimSpace(resolverName)
	mf, err := readMembersFile(dir)
	if err != nil {
		return MergeRequest{}, nil, err
	}
	resolver, ok := mf.Members[resolverName]
	if !ok {
		return MergeRequest{}, nil, fmt.Errorf("%w: unknown resolver member %q", exit.Transition, resolverName)
	}
	if !RoleCapabilities(resolver.Role).CanRenderMergeVerdict {
		return MergeRequest{}, nil, fmt.Errorf("%w: member %q (role %s) is not permitted to render merge verdicts", exit.Transition, resolverName, resolver.Role)
	}

	queue, err := readMergeQueueFile(dir)
	if err != nil {
		return MergeRequest{}, nil, err
	}
	mrIdx := slices.IndexFunc(queue, func(m MergeRequest) bool { return m.ID == mrID })
	if mrIdx < 0 {
		return MergeRequest{}, nil, fmt.Errorf("%w: merge request %q", exit.NotFound, mrID)
	}
	if queue[mrIdx].Hold {
		return MergeRequest{}, nil, fmt.Errorf("%w: merge request %q is on hold", exit.Transition, mrID)
	}
	if queue[mrIdx].Status != MergeStatusReviewing {
		return MergeRequest{}, nil, fmt.Errorf("%w: merge request %q is %s (must be reviewing)", exit.Transition, mrID, queue[mrIdx].Status)
	}

	now := s.stamp()
	queue[mrIdx].Status = verdict
	queue[mrIdx].ResolverName = resolverName
	queue[mrIdx].VerdictReason = strings.TrimSpace(reason)
	if verdict == MergeStatusApproved {
		mr := &queue[mrIdx]
		mr.MergeCommit = strings.TrimSpace(mergeCommit)
		mr.ReviewedCommitSHA = firstNonEmptyStr(review.ReviewedCommitSHA, mr.ReviewedCommitSHA)
		mr.ReviewedTreeSHA = firstNonEmptyStr(review.ReviewedTreeSHA, mr.ReviewedTreeSHA)
		mr.ReviewedBy = firstNonEmptyStr(review.ReviewedBy, mr.ReviewedBy)
	}
	queue[mrIdx].UpdatedAt = now
	resolved := queue[mrIdx]

	// Advance oldest queued MR for the same repo.
	repoKey := normalizeRepoPath(resolved.RepoPath)
	nextReviewing := advanceMergeQueue(queue, repoKey, resolverName, now)

	features, err := readFeaturesFile(dir)
	if err != nil {
		return MergeRequest{}, nil, err
	}
	for i := range features {
		if features[i].ID == resolved.FeatureID {
			if verdict == MergeStatusApproved {
				features[i].Status = FeatureStatusMerged
			} else {
				features[i].Status = FeatureStatusRejected
			}
			features[i].UpdatedAt = now
			break
		}
	}

	if err := writeJSONAtomic(dir, fileMergeQueue, queue); err != nil {
		return MergeRequest{}, nil, err
	}
	if err := writeJSONAtomic(dir, fileFeaturesJSON, features); err != nil {
		return MergeRequest{}, nil, err
	}

	// Notify Feature Orchestrator (and next queued submitter if promoted) via board post.
	var msg strings.Builder
	if resolved.SubmittedBy != "" {
		fmt.Fprintf(&msg, "@%s ", resolved.SubmittedBy)
	}
	fmt.Fprintf(&msg, "Merge request %s (%s) %s", resolved.ID, resolved.Branch, verdict)
	if resolved.MergeCommit != "" {
		fmt.Fprintf(&msg, " (commit %s)", resolved.MergeCommit)
	}
	if resolved.VerdictReason != "" {
		fmt.Fprintf(&msg, ": %s", resolved.VerdictReason)
	}
	if nextReviewing != nil {
		fmt.Fprintf(&msg, "\nNext in review for %s: %s (%s)", repoKey, nextReviewing.ID, nextReviewing.Branch)
		if nextReviewing.SubmittedBy != "" {
			fmt.Fprintf(&msg, " @%s", nextReviewing.SubmittedBy)
		}
	}
	_, _ = s.postMessageLocked(swarmID, resolverName, msg.String(), "merge", "merge_verdict")

	return resolved, nextReviewing, nil
}

// CompleteFeature closes a feature after its merge request is approved, records summary & reflectionID,
// and posts a completion notice back to the Swarm Orchestrator.
func (s *Store) CompleteFeature(swarmID, featureID, summary, reflectionID string) (FeatureTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return FeatureTask{}, err
	}
	features, err := readFeaturesFile(dir)
	if err != nil {
		return FeatureTask{}, err
	}
	fIdx := -1
	for i := range features {
		if features[i].ID == featureID {
			fIdx = i
			break
		}
	}
	if fIdx < 0 {
		return FeatureTask{}, fmt.Errorf("%w: feature %q", exit.NotFound, featureID)
	}
	ft := &features[fIdx]
	if ft.MergeRequestID == "" {
		return FeatureTask{}, fmt.Errorf("%w: feature %q has no approved merge request", exit.Transition, ft.ID)
	}

	queue, err := readMergeQueueFile(dir)
	if err != nil {
		return FeatureTask{}, err
	}
	mrApproved := false
	for _, mr := range queue {
		if mr.ID == ft.MergeRequestID && mr.Status == MergeStatusApproved {
			mrApproved = true
			break
		}
	}
	if !mrApproved {
		return FeatureTask{}, fmt.Errorf("%w: feature %q merge request %q is not approved", exit.Transition, ft.ID, ft.MergeRequestID)
	}

	ft.Status = FeatureStatusCompleted
	ft.Summary = strings.TrimSpace(summary)
	if r := strings.TrimSpace(reflectionID); r != "" {
		ft.ReflectionID = r
	}
	ft.UpdatedAt = s.stamp()
	completed := *ft

	if err := writeJSONAtomic(dir, fileFeaturesJSON, features); err != nil {
		return FeatureTask{}, err
	}

	mf, err := readMembersFile(dir)
	if err == nil {
		if completed.OrchestratorName != "" && completed.ReflectionID != "" {
			if fo, ok := mf.Members[completed.OrchestratorName]; ok && fo.ReflectionID == "" {
				fo.ReflectionID = completed.ReflectionID
				mf.Members[completed.OrchestratorName] = fo
				_ = writeJSONAtomic(dir, fileMembersJSON, mf)
			}
		}
		author := completed.OrchestratorName
		if author == "" {
			author = "feature-orchestrator"
		}
		soName := findSwarmOrchestrator(mf.Members)
		var note strings.Builder
		if soName != "" {
			fmt.Fprintf(&note, "@%s ", soName)
		}
		fmt.Fprintf(&note, "Feature %s (%s) completed", completed.ID, completed.Title)
		if completed.Summary != "" {
			fmt.Fprintf(&note, ": %s", completed.Summary)
		}
		_, _ = s.postMessageLocked(swarmID, author, note.String(), "features", "feature_completed")
	}

	return completed, nil
}

// EnqueueHITL appends a persistent message to hitl_inbox.jsonl for the HITL parent thread.
func (s *Store) EnqueueHITL(swarmID string, msg HITLMessage) (HITLMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return HITLMessage{}, err
	}
	if msg.Kind == "" {
		msg.Kind = HITLKindUpdate
	}
	if !ValidHITLKind(msg.Kind) {
		return HITLMessage{}, fmt.Errorf("%w: invalid HITL message kind %q", exit.Usage, msg.Kind)
	}
	meta, err := readSwarmMeta(dir)
	if err != nil {
		return HITLMessage{}, err
	}
	existing, err := readHITLFile(dir)
	if err != nil {
		return HITLMessage{}, err
	}
	lastSeq := meta.LastHITLSeq
	if len(existing) > 0 && existing[len(existing)-1].Seq > lastSeq {
		lastSeq = existing[len(existing)-1].Seq
	}
	nextSeq := lastSeq + 1
	msg.Seq = nextSeq
	msg.SwarmID = swarmID
	msg.CreatedAt = s.stamp()
	msg.Delivered = false
	if err := appendJSONLLine(filepath.Join(dir, fileHITLInbox), msg); err != nil {
		return HITLMessage{}, err
	}
	return msg, nil
}

// DrainPendingHITL returns all undelivered HITL messages sorted by seq without acknowledging them.
// Call AckHITL after delivery succeeds so messages survive TUI disconnects or crashes.
func (s *Store) DrainPendingHITL(swarmID string) ([]HITLMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return nil, err
	}
	all, err := readHITLFile(dir)
	if err != nil {
		return nil, err
	}
	pending := make([]HITLMessage, 0)
	for _, m := range all {
		if !m.Delivered {
			pending = append(pending, m)
		}
	}
	return pending, nil
}

// ListHITL returns HITL messages, optionally filtering to undelivered messages only.
func (s *Store) ListHITL(swarmID string, includeDelivered bool) ([]HITLMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir, _, err := s.requireAnySwarmDir(swarmID)
	if err != nil {
		return nil, err
	}
	all, err := readHITLFile(dir)
	if err != nil {
		return nil, err
	}
	if includeDelivered {
		return all, nil
	}
	pending := make([]HITLMessage, 0)
	for _, m := range all {
		if !m.Delivered {
			pending = append(pending, m)
		}
	}
	return pending, nil
}

// AckHITL marks all undelivered HITL messages with Seq <= upToSeq as delivered.
func (s *Store) AckHITL(swarmID string, upToSeq int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return 0, err
	}
	all, err := readHITLFile(dir)
	if err != nil {
		return 0, err
	}
	acked := 0
	for i := range all {
		if !all[i].Delivered && all[i].Seq <= upToSeq {
			all[i].Delivered = true
			acked++
		}
	}
	if acked > 0 {
		if err := writeJSONLAtomic(dir, fileHITLInbox, all); err != nil {
			return 0, err
		}
	}
	return acked, nil
}

// ConcludeSwarm marks a swarm non-live, renders its full conversation transcript, and archives
// the swarm directory out of <stateDir>/swarms/ into <stateDir>/swarms-archive/<swarmId>/ so it
// disappears from active listings while preserving all board history, features, merges, and reflections.
func (s *Store) ConcludeSwarm(swarmID, reflectionID string) (SwarmMeta, error) {
	return s.ConcludeSwarmWithLogs(swarmID, reflectionID, nil)
}

// LoadWatchdogState reads watchdog.json for an active or archived swarm.
func (s *Store) LoadWatchdogState(swarmID string) (WatchdogState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir, _, err := s.requireAnySwarmDir(swarmID)
	if err != nil {
		return WatchdogState{}, err
	}
	return readWatchdogFile(dir)
}

// SaveWatchdogState atomically persists watchdog.json for a swarm.
func (s *Store) SaveWatchdogState(swarmID string, st WatchdogState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return err
	}
	if st.ToolRequests == nil {
		st.ToolRequests = []HardwareToolRequest{}
	}
	return writeJSONAtomic(dir, fileWatchdogJSON, st)
}

// --- file I/O helpers ---

func writeJSONAtomic(dir, name string, v any) error {
	if meta, ok := v.(SwarmMeta); ok && name == fileSwarmJSON {
		return writeSwarmMeta(dir, meta)
	}
	return writeJSONFile(dir, name, v)
}

// writeSwarmMeta persists metadata that was read without the swarm file lock. Another Store may have changed the
// lifecycle and fencing fields since that read, so their on-disk values win; only mutateLiveMeta and AcquireLock
// change them.
func writeSwarmMeta(dir string, meta SwarmMeta) error {
	fl, err := lockSwarmFiles(dir)
	if err != nil {
		return err
	}
	defer fl.Release()

	disk, err := readSwarmMeta(dir)
	switch {
	case err == nil:
		meta.PowerState = disk.PowerState
		meta.SleepingAt = disk.SleepingAt
		meta.SleepReason = disk.SleepReason
		meta.LastActivityAt = disk.LastActivityAt
		meta.AutoSleepAfterSec = disk.AutoSleepAfterSec
		meta.HostSessionID = disk.HostSessionID
		meta.LastFencingToken = max(meta.LastFencingToken, disk.LastFencingToken)
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	return writeSwarmMetaHeld(dir, meta)
}

// writeSwarmMetaHeld persists metadata read under the swarm file lock the caller still holds.
func writeSwarmMetaHeld(dir string, meta SwarmMeta) error {
	return writeJSONFile(dir, fileSwarmJSON, meta)
}

func writeJSONFile(dir, name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return store.Write(dir, name, append(data, '\n'), os.Rename)
}

func writeJSONLAtomic[T any](dir, name string, items []T) error {
	var buf bytes.Buffer
	for _, item := range items {
		line, err := json.Marshal(item)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return store.Write(dir, name, buf.Bytes(), os.Rename)
}

func appendJSONLLine(path string, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(line)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func ensureFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

func readSwarmMeta(dir string) (SwarmMeta, error) {
	data, err := readFileRetry(filepath.Join(dir, fileSwarmJSON))
	if err != nil {
		return SwarmMeta{}, err
	}
	var meta SwarmMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return SwarmMeta{}, fmt.Errorf("%w: %s: %v", exit.Corrupt, fileSwarmJSON, err)
	}
	meta.Elastic = true
	if meta.Backend == "" {
		meta.Backend = BackendApexSwarmd
	}
	if meta.Live && meta.PowerState == "" {
		meta.PowerState = PowerStateAwake
	}
	return meta, nil
}

func readMembersFile(dir string) (membersFile, error) {
	path := filepath.Join(dir, fileMembersJSON)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return membersFile{Members: map[string]Member{}}, nil
		}
		return membersFile{}, err
	}
	var mf membersFile
	if err := json.Unmarshal(data, &mf); err != nil {
		return membersFile{}, fmt.Errorf("%w: %s: %v", exit.Corrupt, fileMembersJSON, err)
	}
	if mf.Members == nil {
		mf.Members = map[string]Member{}
	}
	return mf, nil
}

func readPlanFile(dir string) *Plan {
	data, err := os.ReadFile(filepath.Join(dir, filePlanJSON))
	if err != nil {
		return nil
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil
	}
	if p.Goal == nil && len(p.Tasks) == 0 && len(p.Threads) == 0 {
		return nil
	}
	return &p
}

func readFeaturesFile(dir string) ([]FeatureTask, error) {
	data, err := os.ReadFile(filepath.Join(dir, fileFeaturesJSON))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []FeatureTask{}, nil
		}
		return nil, err
	}
	var out []FeatureTask
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", exit.Corrupt, fileFeaturesJSON, err)
	}
	return nonNilFeatures(out), nil
}

func readMergeQueueFile(dir string) ([]MergeRequest, error) {
	data, err := os.ReadFile(filepath.Join(dir, fileMergeQueue))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []MergeRequest{}, nil
		}
		return nil, err
	}
	var out []MergeRequest
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", exit.Corrupt, fileMergeQueue, err)
	}
	return nonNilMergeRequests(out), nil
}

func readWatchdogFile(dir string) (WatchdogState, error) {
	return readWatchdogFilePath(filepath.Join(dir, fileWatchdogJSON))
}

func readWatchdogFilePath(path string) (WatchdogState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return WatchdogState{
				Policy:       DefaultWatchdogPolicy(),
				ToolRequests: []HardwareToolRequest{},
			}, nil
		}
		return WatchdogState{}, err
	}
	var st WatchdogState
	if err := json.Unmarshal(data, &st); err != nil {
		return WatchdogState{}, fmt.Errorf("%w: %s: %v", exit.Corrupt, filepath.Base(path), err)
	}
	if st.Policy.MinFreeDiskGB == 0 && st.Policy.MaxRAMPercent == 0 && st.Policy.MaxLoadPerCPU == 0 && st.Policy.MaxConcurrentCheckouts == 0 {
		st.Policy = DefaultWatchdogPolicy()
	}
	if st.ToolRequests == nil {
		st.ToolRequests = []HardwareToolRequest{}
	}
	return st, nil
}

func readBoardFile(dir string, knownNames map[string]string, groupPrefixes map[string]struct{}) ([]BoardPost, error) {
	f, err := os.Open(filepath.Join(dir, fileBoardJSONL))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []BoardPost{}, nil
		}
		return nil, err
	}
	defer f.Close()

	posts := make([]BoardPost, 0)
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var p BoardPost
			if err := json.Unmarshal(trimmed, &p); err == nil {
				if len(p.Mentions) == 0 {
					p.Mentions = extractMentions(p.Text, knownNames, groupPrefixes)
				}
				posts = append(posts, p)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}
	sort.SliceStable(posts, func(i, j int) bool {
		return posts[i].Seq < posts[j].Seq
	})
	return posts, nil
}

func readHITLFile(dir string) ([]HITLMessage, error) {
	f, err := os.Open(filepath.Join(dir, fileHITLInbox))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []HITLMessage{}, nil
		}
		return nil, err
	}
	defer f.Close()

	msgs := make([]HITLMessage, 0)
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var m HITLMessage
			if err := json.Unmarshal(trimmed, &m); err == nil {
				msgs = append(msgs, m)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool {
		return msgs[i].Seq < msgs[j].Seq
	})
	return msgs, nil
}

// --- matching, sorting, and extraction helpers ---

func memberMatchSets(members map[string]Member) (knownNames map[string]string, groupPrefixes map[string]struct{}) {
	knownNames = make(map[string]string, len(members))
	groupPrefixes = make(map[string]struct{})
	for name := range members {
		knownNames[strings.ToLower(name)] = name
		if base, ok := numberedGroupPrefix(name); ok {
			groupPrefixes[strings.ToLower(base)] = struct{}{}
		}
	}
	return knownNames, groupPrefixes
}

func numberedGroupPrefix(name string) (string, bool) {
	idx := strings.LastIndexByte(name, '-')
	if idx <= 0 || idx == len(name)-1 {
		return "", false
	}
	suffix := name[idx+1:]
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return name[:idx], true
}

func extractMentions(text string, knownNames map[string]string, groupPrefixes map[string]struct{}) []string {
	if !strings.ContainsRune(text, '@') {
		return nil
	}
	matches := mentionTokenRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, m := range matches {
		atIdx := m[0]
		if atIdx > 0 {
			var prev rune
			if text[atIdx-1] < 0x80 {
				prev = rune(text[atIdx-1])
			} else {
				for _, r := range text[:atIdx] {
					prev = r
				}
			}
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) || prev == '.' || prev == '_' || prev == '+' {
				continue
			}
		}
		tok := text[m[2]:m[3]]
		lower := strings.ToLower(tok)
		var resolved string
		if lower == "all" {
			resolved = "all"
		} else if canon, ok := knownNames[lower]; ok {
			resolved = canon
		} else if _, ok := groupPrefixes[lower]; ok {
			resolved = lower
		} else {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	return out
}

func computeWakeTargets(members map[string]Member, post BoardPost) []string {
	var targets []string
	mentionSet := make(map[string]struct{}, len(post.Mentions))
	hasAll := false
	for _, mn := range post.Mentions {
		lower := strings.ToLower(mn)
		if lower == "all" {
			hasAll = true
		}
		mentionSet[lower] = struct{}{}
	}
	for name, m := range members {
		if name == post.Agent {
			continue
		}
		if m.Killed || m.State != MemberStateWaiting {
			continue
		}
		if post.Seq <= m.WaitSince {
			continue
		}
		if !m.MentionsOnly {
			targets = append(targets, name)
			continue
		}
		if hasAll {
			targets = append(targets, name)
			continue
		}
		if _, ok := mentionSet[strings.ToLower(name)]; ok {
			targets = append(targets, name)
			continue
		}
		if base, ok := numberedGroupPrefix(name); ok {
			if _, ok := mentionSet[strings.ToLower(base)]; ok {
				targets = append(targets, name)
				continue
			}
		}
	}
	sort.Strings(targets)
	return targets
}

func extractScreenshots(post BoardPost, stateDir string) []Screenshot {
	if !strings.Contains(post.Text, "Screenshot:") {
		return nil
	}
	stateRoot := filepath.Clean(stateDir)
	if eval, err := filepath.EvalSymlinks(stateRoot); err == nil {
		stateRoot = eval
	}
	var out []Screenshot
	for _, line := range strings.Split(post.Text, "\n") {
		line = strings.TrimSpace(line)
		m := screenshotLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		rawPath := strings.TrimSpace(m[1])
		caption := strings.TrimSpace(m[2])
		if rawPath == "" || !filepath.IsAbs(rawPath) || slices.Contains(strings.Split(filepath.ToSlash(rawPath), "/"), "..") {
			continue
		}
		cleanPath := filepath.Clean(rawPath)
		mime, ok := imageMIME(cleanPath)
		if !ok {
			continue
		}
		resolved := cleanPath
		if eval, err := filepath.EvalSymlinks(cleanPath); err == nil {
			resolved = eval
		}
		shot := Screenshot{
			Seq:     post.Seq,
			Agent:   post.Agent,
			Path:    resolved,
			Caption: caption,
			Time:    post.Time,
		}
		if isPathWithinRoot(resolved, stateRoot) {
			if fi, err := os.Stat(resolved); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 && fi.Size() <= maxScreenshotBytes {
				if data, err := os.ReadFile(resolved); err == nil {
					shot.DataURL = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
				}
			}
		}
		out = append(out, shot)
	}
	return out
}

func isPathWithinRoot(candidate, root string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == "." || rel == ".." {
		return false
	}
	return !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func imageMIME(path string) (string, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".webp":
		return "image/webp", true
	case ".gif":
		return "image/gif", true
	default:
		return "", false
	}
}

func truncateSnippet(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if collapsed == "" || maxRunes <= 0 {
		return collapsed
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 1 {
		return "…"
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}

func sortMembers(members []Member) {
	sort.Slice(members, func(i, j int) bool {
		ri := roleOrder(members[i].Role)
		rj := roleOrder(members[j].Role)
		if ri != rj {
			return ri < rj
		}
		si := memberStateOrder(members[i].State)
		sj := memberStateOrder(members[j].State)
		if si != sj {
			return si < sj
		}
		return members[i].Name < members[j].Name
	})
}

func roleOrder(role string) int {
	switch role {
	case RoleSwarmOrchestrator:
		return 0
	case RoleHardwareWatchdog:
		return 1
	case RoleMergeResolver:
		return 2
	case RoleFeatureOrchestrator:
		return 3
	case RoleSwarmWorker:
		return 4
	case RoleHITL:
		return 5
	default:
		return 6
	}
}

func memberStateOrder(state string) int {
	switch state {
	case MemberStateWorking:
		return 0
	case MemberStateWaiting:
		return 1
	case MemberStateStopped:
		return 2
	case MemberStateKilled:
		return 3
	default:
		return 4
	}
}

func findMergeResolver(members map[string]Member, repoPath string) string {
	target := normalizeRepoPath(repoPath)
	var fallback string
	for name, m := range members {
		if m.Killed || m.Role != RoleMergeResolver {
			continue
		}
		if normalizeRepoPath(m.RepoPath) == target {
			return name
		}
		if fallback == "" {
			fallback = name
		}
	}
	return fallback
}

func findSwarmOrchestrator(members map[string]Member) string {
	var best string
	for name, m := range members {
		if m.Killed || m.Role != RoleSwarmOrchestrator {
			continue
		}
		if best == "" || name < best {
			best = name
		}
	}
	return best
}

func featuresIDs(items []FeatureTask) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].ID
	}
	return out
}

func mergeIDs(items []MergeRequest) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].ID
	}
	return out
}

func nextNumericID(ids []string) int {
	maxN := 0
	for _, id := range ids {
		idx := strings.LastIndexByte(id, '-')
		if idx < 0 || idx == len(id)-1 {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(id[idx+1:], "%d", &n); err == nil && n > maxN {
			maxN = n
		}
	}
	return maxN
}

func normalizeRepoSlice(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, p := range in {
		clean := normalizeRepoPath(p)
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilPosts(p []BoardPost) []BoardPost {
	if p == nil {
		return []BoardPost{}
	}
	return p
}

func nonNilFeatures(f []FeatureTask) []FeatureTask {
	if f == nil {
		return []FeatureTask{}
	}
	return f
}

func nonNilMergeRequests(m []MergeRequest) []MergeRequest {
	if m == nil {
		return []MergeRequest{}
	}
	return m
}
