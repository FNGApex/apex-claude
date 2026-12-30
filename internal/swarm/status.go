package swarm

import (
	"slices"
	"time"
)

// HardwareToolStatus deliberately excludes commands and free-form purpose and
// decision text. Snapshots also cross host, event and archive boundaries.
type HardwareToolStatus struct {
	ID          string `json:"id"`
	RequestedBy string `json:"requestedBy"`
	ToolName    string `json:"toolName"`
	Pool        string `json:"pool,omitempty"`
	CommitSHA   string `json:"commitSha,omitempty"`
	ExpiresAt   string `json:"expiresAt,omitempty"`
	Status      string `json:"status"`
	CreatedAt   string `json:"createdAt"`
	DecidedAt   string `json:"decidedAt,omitempty"`
}

func hardwareToolStatuses(requests []HardwareToolRequest) []HardwareToolStatus {
	const recentLimit = 5
	var pending []HardwareToolStatus
	var decisions [recentLimit]HardwareToolStatus
	var times [recentLimit]time.Time
	n := 0
	for _, r := range requests {
		item := HardwareToolStatus{
			ID: r.ID, RequestedBy: r.RequestedBy, ToolName: r.ToolName, Pool: r.Pool,
			CommitSHA: r.CommitSHA, ExpiresAt: r.ExpiresAt,
			Status: r.Status, CreatedAt: r.CreatedAt, DecidedAt: r.DecidedAt,
		}
		switch r.Status {
		case ToolRequestPending:
			pending = append(pending, item)
		case ToolRequestApproved, ToolRequestRejected:
			// Requests may be decided out of order. Keep only the newest
			// decisions while loading the snapshot, independent of history size.
			at, _ := time.Parse(time.RFC3339Nano, item.DecidedAt)
			i := 0
			for i < n && at.Before(times[i]) {
				i++
			}
			if i < recentLimit {
				copy(times[i+1:], times[i:])
				copy(decisions[i+1:], decisions[i:])
				times[i], decisions[i] = at, item
				n = min(n+1, recentLimit)
			}
		}
	}
	return append(pending, decisions[:n]...)
}

// StatusOptions controls MCP output only. Omission selects compact mode.
type StatusOptions struct {
	Compact       *bool `json:"compact,omitempty"`
	IncludePosts  bool  `json:"includePosts,omitempty"`
	IncludeKilled bool  `json:"includeKilled,omitempty"`
	PostLimit     int   `json:"postLimit,omitempty"`
}

// Status returns a projection without changing the source snapshot. Counts
// describe the whole swarm, even when posts or retired members are hidden.
func (s SwarmSnapshot) Status(opts StatusOptions) SwarmSnapshot {
	compact := opts.Compact == nil || *opts.Compact
	s.Lock = s.Lock.Redacted()
	s.ToolRequests = slices.Clone(s.ToolRequests)
	for i := range s.ToolRequests {
		r := &s.ToolRequests[i]
		r.ToolName = statusPreview(r.ToolName, 80)
		r.Pool = statusPreview(r.Pool, 80)
	}
	posts := s.Posts
	s.Posts = []BoardPost{}
	if opts.IncludePosts {
		limit := opts.PostLimit
		if limit <= 0 {
			limit = 5
		}
		for _, p := range posts[max(0, len(posts)-min(limit, 50)):] {
			p.Text = statusPreview(p.Text, 512)
			s.Posts = append(s.Posts, p)
		}
	}
	// The plan duplicates member briefs, including those of retired members.
	// Screenshots can contain inline image data.
	s.Plan, s.Screenshots = nil, nil
	members := s.Members
	s.Members = make([]Member, 0, len(members))
	for _, m := range members {
		if !opts.IncludeKilled && (m.Killed || m.State == MemberStateKilled) {
			continue
		}
		if compact {
			m = Member{Name: m.Name, Role: m.Role, State: m.State, Killed: m.Killed,
				FeatureID: m.FeatureID, SpawnedBy: m.SpawnedBy, Branch: m.Branch,
				WaitSince: m.WaitSince, MentionsOnly: m.MentionsOnly,
				LastReadSeq: m.LastReadSeq, LastPostSeq: m.LastPostSeq, ReflectionID: m.ReflectionID}
		} else {
			m.Task = statusPreview(m.Task, 4096)
			m.LastPostSnippet = statusPreview(m.LastPostSnippet, maxBoardSnippetRunes)
		}
		s.Members = append(s.Members, m)
	}
	if !compact {
		s.Title = statusPreview(s.Title, 256)
		s.SleepReason = statusPreview(s.SleepReason, 512)
		s.Features = slices.Clone(s.Features)
		for i := range s.Features {
			f := &s.Features[i]
			f.Title = statusPreview(f.Title, 256)
			f.Prompt = statusPreview(f.Prompt, 4096)
			f.Summary = statusPreview(f.Summary, 1024)
		}
		s.MergeQueue = slices.Clone(s.MergeQueue)
		for i := range s.MergeQueue {
			m := &s.MergeQueue[i]
			m.VerdictReason = statusPreview(m.VerdictReason, 1024)
			m.HoldReason = statusPreview(m.HoldReason, 1024)
		}
		if s.Watchdog != nil {
			w := *s.Watchdog
			w.TopProcesses = ProjectProcesses(w.TopProcesses)
			s.Watchdog = &w
		}
		return s
	}

	s.Title = truncateSnippet(s.Title, 120)
	s.Watchdog, s.Placement = nil, nil
	s.SleepReason = truncateSnippet(s.SleepReason, 120)
	features := s.Features
	s.Features = make([]FeatureTask, 0, len(features))
	for _, f := range features {
		switch f.Status {
		case FeatureStatusMerged, FeatureStatusCompleted, FeatureStatusFailed:
			continue
		}
		s.Features = append(s.Features, FeatureTask{
			ID: f.ID, Title: truncateSnippet(f.Title, 100), Status: f.Status,
			Branch: f.Branch, RepoPath: f.RepoPath, OrchestratorName: f.OrchestratorName,
			MergeRequestID: f.MergeRequestID,
		})
	}
	queue := s.MergeQueue
	s.MergeQueue = make([]MergeRequest, 0, len(queue))
	recent := 0
	for i := len(queue) - 1; i >= 0; i-- {
		m := queue[i]
		if m.Status == MergeStatusApproved || m.Status == MergeStatusRejected {
			recent++
			if recent > 3 {
				continue
			}
		}
		m.VerdictReason = truncateSnippet(m.VerdictReason, 120)
		m.HoldReason = truncateSnippet(m.HoldReason, 120)
		m.ReviewedBy = truncateSnippet(m.ReviewedBy, 80)
		s.MergeQueue = append(s.MergeQueue, m)
	}
	slices.Reverse(s.MergeQueue)
	return s
}

// Preserve whitespace and UTF-8 boundaries in previews of code and prompts.
func statusPreview(text string, limit int) string {
	for i := range text {
		if limit == 0 {
			return text[:i] + "…"
		}
		limit--
	}
	return text
}

// BoardReadResult keeps both MCP text and structuredContent object-shaped.
type BoardReadResult struct {
	Posts []BoardPost `json:"posts"`
	Count int         `json:"count"`
}

func NewBoardReadResult(posts []BoardPost) BoardReadResult {
	return BoardReadResult{Posts: nonNilPosts(posts), Count: len(posts)}
}
