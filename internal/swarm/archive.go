package swarm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"apex/internal/exit"
	"apex/internal/store"
)

const (
	// DefaultArchiveMaxPosts triggers automatic context-leak checkpoint archiving when a quiet
	// live swarm accumulates at least this many board posts.
	DefaultArchiveMaxPosts = 80
	// DefaultArchiveRetainPosts is the number of most recent board posts kept on the live board
	// after a checkpoint archive (older posts move to the archive checkpoint).
	DefaultArchiveRetainPosts = 20
	// DefaultArchiveMaxCompletedFeatures triggers automatic checkpoint archiving when a quiet
	// live swarm accumulates at least this many completed/failed features.
	DefaultArchiveMaxCompletedFeatures = 4

	fileTranscriptMD = "transcript.md"
	fileCheckpoint   = "checkpoint.json"
	dirMemberLogs    = "member_logs"
	dirCheckpoints   = "checkpoints"
)

// ConcludeSwarmWithLogs concludes swarmID, writes a human-readable transcript.md plus any captured
// per-member conversation logs, and moves the entire swarm directory out of <stateDir>/swarms/
// into <stateDir>/swarms-archive/<swarmId>/.
func (s *Store) ConcludeSwarmWithLogs(swarmID, reflectionID string, memberLogs map[string][]json.RawMessage) (SwarmMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, alreadyArchived, err := s.requireAnySwarmDir(swarmID)
	if err != nil {
		return SwarmMeta{}, err
	}
	meta, err := readSwarmMeta(dir)
	if err != nil {
		return SwarmMeta{}, err
	}

	now := s.stamp()
	meta.Live = false
	if meta.ConcludedAt == "" {
		meta.ConcludedAt = now
	}
	if meta.ArchivedAt == "" {
		meta.ArchivedAt = now
	}
	if r := strings.TrimSpace(reflectionID); r != "" {
		meta.ReflectionID = r
	}

	archiveDir := s.ArchiveDir(swarmID)
	meta.ArchivePath = archiveDir

	if err := writeJSONAtomic(dir, fileSwarmJSON, meta); err != nil {
		return SwarmMeta{}, err
	}

	if err := writeMemberLogs(dir, memberLogs); err != nil {
		return SwarmMeta{}, err
	}

	snap, snapErr := s.loadSwarmFromDirLocked(dir)
	if snapErr == nil {
		hitlMsgs, _ := readHITLFile(dir)
		md := renderSwarmTranscriptMarkdown(snap, hitlMsgs)
		if err := store.Write(dir, fileTranscriptMD, []byte(md), os.Rename); err != nil {
			return SwarmMeta{}, err
		}
	}

	if !alreadyArchived {
		if err := s.moveDirToArchiveLocked(dir, archiveDir); err != nil {
			return SwarmMeta{}, err
		}
	}

	return meta, nil
}

// ArchiveStaleConcluded migrates any non-live swarm directories still sitting under <stateDir>/swarms/
// into <stateDir>/swarms-archive/<swarmId>/ so legacy concluded swarms do not linger in active listings.
func (s *Store) ArchiveStaleConcluded() ([]SwarmMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	root := s.SwarmsRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var migrated []SwarmMeta
	for _, e := range entries {
		if !e.IsDir() || !IsSafeID(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		meta, err := readSwarmMeta(dir)
		if err != nil || meta.Live {
			continue
		}
		now := s.stamp()
		if meta.ConcludedAt == "" {
			meta.ConcludedAt = now
		}
		if meta.ArchivedAt == "" {
			meta.ArchivedAt = now
		}
		archiveDir := s.ArchiveDir(meta.SwarmID)
		meta.ArchivePath = archiveDir
		if err := writeJSONAtomic(dir, fileSwarmJSON, meta); err != nil {
			return migrated, err
		}
		if snap, sErr := s.loadSwarmFromDirLocked(dir); sErr == nil {
			hitlMsgs, _ := readHITLFile(dir)
			md := renderSwarmTranscriptMarkdown(snap, hitlMsgs)
			_ = store.Write(dir, fileTranscriptMD, []byte(md), os.Rename)
		}
		if err := s.moveDirToArchiveLocked(dir, archiveDir); err != nil {
			return migrated, err
		}
		migrated = append(migrated, meta)
	}
	return migrated, nil
}

// ListArchivedSwarms returns snapshots for archived swarms under <stateDir>/swarms-archive/,
// sorted newest ConcludedAt/ArchivedAt first.
func (s *Store) ListArchivedSwarms() ([]SwarmSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	root := s.ArchiveRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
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
		if err != nil {
			return nil, err
		}
		if snap.ArchivePath == "" {
			snap.ArchivePath = dir
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool {
		ti := firstNonEmptyStr(out[i].ArchivedAt, out[i].ConcludedAt, out[i].CreatedAt)
		tj := firstNonEmptyStr(out[j].ArchivedAt, out[j].ConcludedAt, out[j].CreatedAt)
		if ti != tj {
			return ti > tj
		}
		return out[i].SwarmID < out[j].SwarmID
	})
	return out, nil
}

// ArchiveCompletedWork periodically or on-demand archives completed features, resolved merges,
// delivered HITL entries, retired non-core members, and older board messages from a live swarm into
// <stateDir>/swarms-archive/<swarmId>/checkpoints/<checkpointId>/ to prevent unbounded context leak.
//
// Returns (checkpoint, true, nil) when a checkpoint was written, or (zero, false, nil) when the
// swarm has not crossed thresholds (and Force is false) or has nothing archivable.
func (s *Store) ArchiveCompletedWork(swarmID string, opts ArchiveCheckpointOpts) (ArchiveCheckpoint, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	meta, err := readSwarmMeta(dir)
	if err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if !meta.Live {
		return ArchiveCheckpoint{}, false, fmt.Errorf("%w: swarm %q is not live", exit.Transition, swarmID)
	}

	maxPosts := opts.MaxPosts
	if maxPosts <= 0 {
		maxPosts = DefaultArchiveMaxPosts
	}
	retainPosts := opts.RetainPosts
	if retainPosts <= 0 {
		retainPosts = DefaultArchiveRetainPosts
	}
	maxCompleted := opts.MaxCompletedFeatures
	if maxCompleted <= 0 {
		maxCompleted = DefaultArchiveMaxCompletedFeatures
	}

	mf, err := readMembersFile(dir)
	if err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	knownNames, groupPrefixes := memberMatchSets(mf.Members)
	posts, err := readBoardFile(dir, knownNames, groupPrefixes)
	if err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	features, err := readFeaturesFile(dir)
	if err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	merges, err := readMergeQueueFile(dir)
	if err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	hitlMsgs, err := readHITLFile(dir)
	if err != nil {
		return ArchiveCheckpoint{}, false, err
	}

	// Partition features: keep in-flight features, archive completed/failed features.
	activeFeatures := make([]FeatureTask, 0, len(features))
	archivedFeatures := make([]FeatureTask, 0)
	archivedFeatureIDs := make(map[string]struct{})
	for _, f := range features {
		if f.Status == FeatureStatusCompleted || f.Status == FeatureStatusFailed {
			archivedFeatures = append(archivedFeatures, f)
			archivedFeatureIDs[f.ID] = struct{}{}
		} else {
			activeFeatures = append(activeFeatures, f)
		}
	}

	// Partition merge queue: archive resolved MRs whose features are completed/archived (or no longer active).
	activeFeatureSet := make(map[string]struct{}, len(activeFeatures))
	for _, f := range activeFeatures {
		activeFeatureSet[f.ID] = struct{}{}
	}
	activeMerges := make([]MergeRequest, 0, len(merges))
	archivedMerges := make([]MergeRequest, 0)
	for _, mr := range merges {
		_, stillActiveFeat := activeFeatureSet[mr.FeatureID]
		isResolved := mr.Status == MergeStatusApproved || mr.Status == MergeStatusRejected
		if isResolved && !stillActiveFeat {
			archivedMerges = append(archivedMerges, mr)
		} else {
			activeMerges = append(activeMerges, mr)
		}
	}

	// Partition HITL messages: archive delivered notices, keep undelivered.
	activeHITL := make([]HITLMessage, 0, len(hitlMsgs))
	archivedHITL := make([]HITLMessage, 0)
	for _, h := range hitlMsgs {
		if h.Delivered {
			archivedHITL = append(archivedHITL, h)
		} else {
			activeHITL = append(activeHITL, h)
		}
	}

	// Partition members: prune killed non-core members whose feature is not active.
	archivedMembers := make([]Member, 0)
	keptMembers := make(map[string]Member, len(mf.Members))
	for name, m := range mf.Members {
		m.Name = name
		isCore := m.Role == RoleHITL || m.Role == RoleSwarmOrchestrator || m.Role == RoleMergeResolver || m.Role == RoleHardwareWatchdog
		_, activeFeat := activeFeatureSet[m.FeatureID]
		if m.Killed && !isCore && !activeFeat {
			archivedMembers = append(archivedMembers, m)
		} else {
			keptMembers[name] = m
		}
	}

	// Partition board posts: archive older posts beyond retainPosts.
	var archivedPosts, keptPosts []BoardPost
	if len(posts) > retainPosts {
		cut := len(posts) - retainPosts
		archivedPosts = append(archivedPosts, posts[:cut]...)
		keptPosts = append(keptPosts, posts[cut:]...)
	} else {
		keptPosts = append(keptPosts, posts...)
	}

	thresholdMet := len(posts) >= maxPosts || len(archivedFeatures) >= maxCompleted
	hasArchivable := len(archivedPosts) > 0 || len(archivedFeatures) > 0 || len(archivedMerges) > 0 || len(archivedHITL) > 0 || len(archivedMembers) > 0
	if !hasArchivable || (!opts.Force && !thresholdMet) {
		return ArchiveCheckpoint{}, false, nil
	}

	// Track monotonic high-water marks BEFORE pruning so future IDs/seqs never collide.
	maxBoardSeq := meta.LastArchivedSeq
	for _, p := range posts {
		if p.Seq > maxBoardSeq {
			maxBoardSeq = p.Seq
		}
	}
	maxHITLSeq := meta.LastHITLSeq
	for _, h := range hitlMsgs {
		if h.Seq > maxHITLSeq {
			maxHITLSeq = h.Seq
		}
	}
	maxFeatNum := max(nextNumericID(featuresIDs(features)), meta.LastFeatureNum)
	maxMergeNum := max(nextNumericID(mergeIDs(merges)), meta.LastMergeNum)

	now := s.stamp()
	cpTS := s.now().UTC().Format("20060102-150405")
	cpID := fmt.Sprintf("cp-%s-seq%d-%s", cpTS, maxBoardSeq, randHex(2))
	cpDir := filepath.Join(s.ArchiveDir(swarmID), dirCheckpoints, cpID)
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		return ArchiveCheckpoint{}, false, err
	}

	cp := ArchiveCheckpoint{
		ID:               cpID,
		SwarmID:          swarmID,
		CreatedAt:        now,
		ArchivePath:      cpDir,
		ArchivedPosts:    len(archivedPosts),
		ArchivedFeatures: len(archivedFeatures),
		ArchivedMerges:   len(archivedMerges),
		ArchivedHITL:     len(archivedHITL),
		ArchivedMembers:  len(archivedMembers),
		RetainedPosts:    len(keptPosts),
		LastSeq:          maxBoardSeq,
	}

	// Persist immutable checkpoint artifacts first (safe against crash before live compaction).
	if err := writeJSONAtomic(cpDir, fileCheckpoint, cp); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONLAtomic(cpDir, fileBoardJSONL, archivedPosts); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONAtomic(cpDir, fileFeaturesJSON, nonNilFeatures(archivedFeatures)); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONAtomic(cpDir, fileMergeQueue, nonNilMergeRequests(archivedMerges)); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONLAtomic(cpDir, fileHITLInbox, archivedHITL); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	cpMD := renderCheckpointTranscriptMarkdown(meta, cp, archivedPosts, archivedFeatures, archivedMerges, archivedHITL)
	if err := store.Write(cpDir, fileTranscriptMD, []byte(cpMD), os.Rename); err != nil {
		return ArchiveCheckpoint{}, false, err
	}

	// Append one compact synthetic checkpoint pointer post so live agents & UI know history was archived
	// without losing seq monotonicity.
	pointerSeq := maxBoardSeq + 1
	pointerPost := BoardPost{
		Seq:     pointerSeq,
		Agent:   RoleHardwareWatchdog,
		Kind:    "archive_checkpoint",
		Channel: "system",
		Time:    now,
		Text: fmt.Sprintf("Archived wave history to %s (%d posts, %d features, %d merges, %d HITL notices compacted to prevent context leak).",
			cpDir, cp.ArchivedPosts, cp.ArchivedFeatures, cp.ArchivedMerges, cp.ArchivedHITL),
	}
	keptPosts = append(keptPosts, pointerPost)
	cp.RetainedPosts = len(keptPosts)
	cp.LastSeq = pointerSeq

	// Update metadata high-water marks + archive counters.
	meta.ArchiveCount++
	meta.LastArchivedAt = now
	meta.LastArchivedSeq = pointerSeq
	meta.LastHITLSeq = maxHITLSeq
	meta.LastFeatureNum = maxFeatNum
	meta.LastMergeNum = maxMergeNum

	// Compact live swarm files atomically.
	mf.Members = keptMembers
	if err := writeJSONAtomic(dir, fileMembersJSON, mf); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONAtomic(dir, fileFeaturesJSON, nonNilFeatures(activeFeatures)); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONAtomic(dir, fileMergeQueue, nonNilMergeRequests(activeMerges)); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONLAtomic(dir, fileHITLInbox, activeHITL); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONLAtomic(dir, fileBoardJSONL, keptPosts); err != nil {
		return ArchiveCheckpoint{}, false, err
	}
	if err := writeJSONAtomic(dir, fileSwarmJSON, meta); err != nil {
		return ArchiveCheckpoint{}, false, err
	}

	return cp, true, nil
}

func (s *Store) moveDirToArchiveLocked(srcDir, dstDir string) error {
	if err := os.MkdirAll(filepath.Dir(dstDir), 0o755); err != nil {
		return err
	}
	// If checkpoints were already written under dstDir (e.g., mid-life checkpoint archiving),
	// merge active files into dstDir rather than colliding on os.Rename!
	if info, err := os.Stat(dstDir); err == nil && info.IsDir() {
		if err := copyDirContents(srcDir, dstDir); err != nil {
			return err
		}
		return os.RemoveAll(srcDir)
	}
	if err := os.Rename(srcDir, dstDir); err == nil {
		return nil
	}
	// Cross-device fallback: copy cleanly then remove source.
	if err := copyDirContents(srcDir, dstDir); err != nil {
		return err
	}
	return os.RemoveAll(srcDir)
}

func copyDirContents(srcDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		src := filepath.Join(srcDir, e.Name())
		dst := filepath.Join(dstDir, e.Name())
		if e.IsDir() {
			if err := copyDirContents(src, dst); err != nil {
				return err
			}
			continue
		}
		if err := copyRegularFile(src, dst); err != nil {
			return err
		}
	}
	return nil
}

func copyRegularFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	return store.Write(filepath.Dir(dst), filepath.Base(dst), data, os.Rename)
}

func writeMemberLogs(dir string, memberLogs map[string][]json.RawMessage) error {
	if len(memberLogs) == 0 {
		return nil
	}
	logsDir := filepath.Join(dir, dirMemberLogs)
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		return err
	}
	names := make([]string, 0, len(memberLogs))
	for name := range memberLogs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entries := memberLogs[name]
		if len(entries) == 0 {
			continue
		}
		safe := sanitizeSlug(name)
		if safe == "" {
			safe = "member"
		}
		var buf bytes.Buffer
		for _, raw := range entries {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) == 0 {
				continue
			}
			buf.Write(trimmed)
			buf.WriteByte('\n')
		}
		if buf.Len() == 0 {
			continue
		}
		if err := store.Write(logsDir, safe+".jsonl", buf.Bytes(), os.Rename); err != nil {
			return err
		}
	}
	return nil
}

func renderSwarmTranscriptMarkdown(snap SwarmSnapshot, hitlMsgs []HITLMessage) string {
	var b strings.Builder
	title := strings.TrimSpace(snap.Title)
	if title == "" {
		title = snap.SwarmID
	}
	fmt.Fprintf(&b, "# Swarm Archive: %s\n\n", title)
	fmt.Fprintf(&b, "- **Swarm ID:** `%s`\n", snap.SwarmID)
	if snap.RootThreadID != "" {
		fmt.Fprintf(&b, "- **Parent TUI Thread:** `%s`\n", snap.RootThreadID)
	}
	if len(snap.RepoPaths) > 0 {
		fmt.Fprintf(&b, "- **Repositories:** `%s`\n", strings.Join(snap.RepoPaths, "`, `"))
	}
	if snap.CreatedAt != "" {
		fmt.Fprintf(&b, "- **Created:** %s\n", snap.CreatedAt)
	}
	if snap.ConcludedAt != "" {
		fmt.Fprintf(&b, "- **Concluded:** %s\n", snap.ConcludedAt)
	}
	if snap.ArchivedAt != "" {
		fmt.Fprintf(&b, "- **Archived:** %s\n", snap.ArchivedAt)
	}
	fmt.Fprintf(&b, "- **Summary:** %d members, %d features, %d merge requests, %d board posts\n\n",
		len(snap.Members), len(snap.Features), len(snap.MergeQueue), len(snap.Posts))

	if len(snap.Members) > 0 {
		b.WriteString("## Members\n\n")
		for _, m := range snap.Members {
			modelInfo := strings.TrimSpace(strings.Join(nonEmptySlice(m.Harness, m.Model), "/"))
			if modelInfo != "" {
				fmt.Fprintf(&b, "- `%s` (%s · %s · %s)\n", m.Name, m.Role, modelInfo, m.State)
			} else {
				fmt.Fprintf(&b, "- `%s` (%s · %s)\n", m.Name, m.Role, m.State)
			}
		}
		b.WriteString("\n")
	}

	writeFeaturesMarkdown(&b, snap.Features)
	writeMergesMarkdown(&b, snap.MergeQueue)
	writeHITLMarkdown(&b, hitlMsgs)
	writeBoardMarkdown(&b, snap.Posts)
	return b.String()
}

func renderCheckpointTranscriptMarkdown(
	meta SwarmMeta,
	cp ArchiveCheckpoint,
	posts []BoardPost,
	features []FeatureTask,
	merges []MergeRequest,
	hitlMsgs []HITLMessage,
) string {
	var b strings.Builder
	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = meta.SwarmID
	}
	fmt.Fprintf(&b, "# Swarm Checkpoint Archive: %s (%s)\n\n", title, cp.ID)
	fmt.Fprintf(&b, "- **Swarm ID:** `%s`\n", meta.SwarmID)
	fmt.Fprintf(&b, "- **Checkpoint ID:** `%s`\n", cp.ID)
	fmt.Fprintf(&b, "- **Archived At:** %s\n", cp.CreatedAt)
	fmt.Fprintf(&b, "- **Compacted:** %d posts, %d features, %d merges, %d HITL notices, %d retired members\n\n",
		cp.ArchivedPosts, cp.ArchivedFeatures, cp.ArchivedMerges, cp.ArchivedHITL, cp.ArchivedMembers)

	writeFeaturesMarkdown(&b, features)
	writeMergesMarkdown(&b, merges)
	writeHITLMarkdown(&b, hitlMsgs)
	writeBoardMarkdown(&b, posts)
	return b.String()
}

func writeFeaturesMarkdown(b *strings.Builder, features []FeatureTask) {
	if len(features) == 0 {
		return
	}
	b.WriteString("## Features\n\n")
	for _, f := range features {
		fmt.Fprintf(b, "### %s — %s (`%s`)\n\n", f.ID, f.Title, f.Status)
		if f.Branch != "" {
			fmt.Fprintf(b, "- **Branch:** `%s`\n", f.Branch)
		}
		if f.MergeRequestID != "" {
			fmt.Fprintf(b, "- **Merge Request:** `%s`\n", f.MergeRequestID)
		}
		if f.Summary != "" {
			fmt.Fprintf(b, "\n%s\n", strings.TrimSpace(f.Summary))
		}
		b.WriteString("\n")
	}
}

func writeMergesMarkdown(b *strings.Builder, merges []MergeRequest) {
	if len(merges) == 0 {
		return
	}
	b.WriteString("## Merge Verdicts\n\n")
	for _, mr := range merges {
		line := fmt.Sprintf("- `%s` (`%s`, %s -> %s): **%s**", mr.ID, mr.FeatureID, mr.Branch, mr.BaseBranch, mr.Status)
		if mr.MergeCommit != "" {
			line += fmt.Sprintf(" (`%s`)", mr.MergeCommit)
		}
		if mr.VerdictReason != "" {
			line += " — " + strings.TrimSpace(mr.VerdictReason)
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("\n")
}

func writeHITLMarkdown(b *strings.Builder, msgs []HITLMessage) {
	if len(msgs) == 0 {
		return
	}
	b.WriteString("## HITL Updates\n\n")
	for _, m := range msgs {
		fmt.Fprintf(b, "### #%d [%s] %s (%s)\n\n", m.Seq, m.Kind, m.Summary, m.From)
		if m.Body != "" {
			b.WriteString(strings.TrimSpace(m.Body) + "\n\n")
		}
	}
}

func writeBoardMarkdown(b *strings.Builder, posts []BoardPost) {
	if len(posts) == 0 {
		return
	}
	b.WriteString("## Board Conversation\n\n")
	for _, p := range posts {
		ch := ""
		if p.Channel != "" {
			ch = " [" + p.Channel + "]"
		}
		ts := ""
		if p.Time != "" {
			ts = " (" + p.Time + ")"
		}
		fmt.Fprintf(b, "### #%d `%s`%s%s\n\n%s\n\n", p.Seq, p.Agent, ch, ts, strings.TrimSpace(p.Text))
	}
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func nonEmptySlice(vals ...string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}
