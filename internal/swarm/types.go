// Package swarm implements the TUI-agnostic cross-ACP Swarm state machine,
// Antigravity-inspired persistent board store, deterministic Hardware Watchdog,
// and daemon discovery/RPC client for apex-swarmd.
package swarm

import "encoding/json"

// BackendApexSwarmd identifies swarms hosted by the persistent apex-swarmd daemon.
const BackendApexSwarmd = "apex-swarmd"

// Strict role constants for Swarm Mode topology.
const (
	RoleHITL                = "hitl"
	RoleSwarmOrchestrator   = "swarm-orchestrator"
	RoleFeatureOrchestrator = "feature-orchestrator"
	RoleMergeResolver       = "merge-resolver"
	RoleHardwareWatchdog    = "hardware-watchdog"
	RoleSwarmWorker         = "swarm-worker"
)

// Member availability classes.
const (
	AvailabilityHigh      = "high"
	AvailabilityMedium    = "medium"
	AvailabilityEphemeral = "ephemeral"
)

// Member lifecycle states (aligned with AgySwarmMember / SwarmPane.svelte).
const (
	MemberStateWorking = "working"
	MemberStateWaiting = "waiting"
	MemberStateStopped = "stopped"
	MemberStateKilled  = "killed"
)

// FeatureTask statuses.
const (
	FeatureStatusQueued        = "queued"
	FeatureStatusImplementing  = "implementing"
	FeatureStatusInMergeReview = "in_merge_review"
	FeatureStatusRejected      = "rejected"
	FeatureStatusMerged        = "merged"
	FeatureStatusCompleted     = "completed"
	FeatureStatusFailed        = "failed"
)

// MergeRequest statuses.
const (
	MergeStatusQueued    = "queued"
	MergeStatusReviewing = "reviewing"
	MergeStatusApproved  = "approved"
	MergeStatusRejected  = "rejected"
)

// HardwareToolRequest statuses.
const (
	ToolRequestPending  = "pending"
	ToolRequestApproved = "approved"
	ToolRequestRejected = "rejected"
)

// HITLMessage kinds.
const (
	HITLKindUpdate         = "update"
	HITLKindCompleted      = "completed"
	HITLKindEscalation     = "escalation"
	HITLKindApprovalNeeded = "approval_needed"
)

// Capabilities defines the strict permission matrix derived from a member's role.
type Capabilities struct {
	CanSpawnSubagents      bool `json:"canSpawnSubagents"`
	CanManageSwarm         bool `json:"canManageSwarm"`
	CanDispatchWorkers     bool `json:"canDispatchWorkers"`
	CanRenderMergeVerdict  bool `json:"canRenderMergeVerdict"`
	CanApproveHardwareTool bool `json:"canApproveHardwareTool"`
}

// RoleCapabilities returns the strict capability policy for role.
// Unknown roles receive no capabilities.
func RoleCapabilities(role string) Capabilities {
	switch role {
	case RoleHITL:
		return Capabilities{
			CanSpawnSubagents: true,
			CanManageSwarm:    true,
		}
	case RoleSwarmOrchestrator:
		return Capabilities{
			CanSpawnSubagents:  true,
			CanManageSwarm:     true,
			CanDispatchWorkers: true,
		}
	case RoleFeatureOrchestrator:
		return Capabilities{
			CanSpawnSubagents:  true,
			CanDispatchWorkers: true,
		}
	case RoleMergeResolver:
		return Capabilities{
			CanSpawnSubagents:     true,
			CanRenderMergeVerdict: true,
		}
	case RoleHardwareWatchdog:
		return Capabilities{
			CanApproveHardwareTool: true,
		}
	case RoleSwarmWorker:
		return Capabilities{}
	default:
		return Capabilities{}
	}
}

// ValidRole reports whether role is one of the six defined swarm roles.
func ValidRole(role string) bool {
	switch role {
	case RoleHITL,
		RoleSwarmOrchestrator,
		RoleFeatureOrchestrator,
		RoleMergeResolver,
		RoleHardwareWatchdog,
		RoleSwarmWorker:
		return true
	default:
		return false
	}
}

// RoleAvailability returns the default availability class for role.
func RoleAvailability(role string) string {
	switch role {
	case RoleHITL, RoleSwarmOrchestrator, RoleMergeResolver, RoleHardwareWatchdog:
		return AvailabilityHigh
	case RoleFeatureOrchestrator:
		return AvailabilityMedium
	case RoleSwarmWorker:
		return AvailabilityEphemeral
	default:
		return AvailabilityEphemeral
	}
}

// ValidMemberState reports whether state is a valid member lifecycle state.
func ValidMemberState(state string) bool {
	switch state {
	case MemberStateWorking, MemberStateWaiting, MemberStateStopped, MemberStateKilled:
		return true
	default:
		return false
	}
}

// ValidHITLKind reports whether kind is a valid HITLMessage kind.
func ValidHITLKind(kind string) bool {
	switch kind {
	case HITLKindUpdate, HITLKindCompleted, HITLKindEscalation, HITLKindApprovalNeeded:
		return true
	default:
		return false
	}
}

// SwarmMeta is the persisted metadata stored in swarm.json.
type SwarmMeta struct {
	Version         int      `json:"version"`
	SwarmID         string   `json:"swarmId"`
	Title           string   `json:"title"`
	Backend         string   `json:"backend"`
	RootThreadID    string   `json:"rootThreadId,omitempty"`
	RepoPaths       []string `json:"repoPaths"`
	CreatedAt       string   `json:"createdAt"`
	ConcludedAt     string   `json:"concludedAt,omitempty"`
	ArchivedAt      string   `json:"archivedAt,omitempty"`
	ArchivePath     string   `json:"archivePath,omitempty"`
	ArchiveCount    int      `json:"archiveCount,omitempty"`
	LastArchivedAt  string   `json:"lastArchivedAt,omitempty"`
	LastArchivedSeq int      `json:"lastArchivedSeq,omitempty"`
	LastHITLSeq     int      `json:"lastHitlSeq,omitempty"`
	LastFeatureNum  int      `json:"lastFeatureNum,omitempty"`
	LastMergeNum    int      `json:"lastMergeNum,omitempty"`
	Live            bool     `json:"live"`
	Elastic         bool     `json:"elastic"`
	ReflectionID    string   `json:"reflectionId,omitempty"`
}

// SwarmSnapshot is the unified swarm snapshot mirroring AgySwarmSnapshot fields
// plus cross-ACP orchestration extensions for SwarmPane.svelte and CLI tools.
type SwarmSnapshot struct {
	SwarmID          string            `json:"swarmId"`
	Title            string            `json:"title"`
	Backend          string            `json:"backend"`
	RootThreadID     string            `json:"rootThreadId,omitempty"`
	RepoPaths        []string          `json:"repoPaths"`
	CreatedAt        string            `json:"createdAt,omitempty"`
	ConcludedAt      string            `json:"concludedAt,omitempty"`
	ArchivedAt       string            `json:"archivedAt,omitempty"`
	ArchivePath      string            `json:"archivePath,omitempty"`
	ArchiveCount     int               `json:"archiveCount,omitempty"`
	LastArchivedAt   string            `json:"lastArchivedAt,omitempty"`
	Live             bool              `json:"live"`
	Elastic          bool              `json:"elastic"`
	WorkingCount     int               `json:"workingCount"`
	WaitingCount     int               `json:"waitingCount"`
	StoppedCount     int               `json:"stoppedCount"`
	KilledCount      int               `json:"killedCount"`
	PostCount        int               `json:"postCount"`
	Members          []Member          `json:"members"`
	Plan             *Plan             `json:"plan,omitempty"`
	Posts            []BoardPost       `json:"posts"`
	Screenshots      []Screenshot      `json:"screenshots,omitempty"`
	Features         []FeatureTask     `json:"features"`
	MergeQueue       []MergeRequest    `json:"mergeQueue"`
	Watchdog         *HardwareSnapshot `json:"watchdog,omitempty"`
	PendingHITLCount int               `json:"pendingHitlCount"`
	ReflectionCount  int               `json:"reflectionCount"`
}

// ArchiveCheckpointOpts controls periodic/on-demand context-leak checkpoint archiving on a live swarm.
type ArchiveCheckpointOpts struct {
	MaxPosts             int  `json:"maxPosts,omitempty"`
	RetainPosts          int  `json:"retainPosts,omitempty"`
	MaxCompletedFeatures int  `json:"maxCompletedFeatures,omitempty"`
	Force                bool `json:"force,omitempty"`
}

// ArchiveCheckpoint summarizes one mid-life conversation/wave archive written for a live swarm.
type ArchiveCheckpoint struct {
	ID               string `json:"id"`
	SwarmID          string `json:"swarmId"`
	CreatedAt        string `json:"createdAt"`
	ArchivePath      string `json:"archivePath"`
	ArchivedPosts    int    `json:"archivedPosts"`
	ArchivedFeatures int    `json:"archivedFeatures"`
	ArchivedMerges   int    `json:"archivedMerges"`
	ArchivedHITL     int    `json:"archivedHitl"`
	ArchivedMembers  int    `json:"archivedMembers"`
	RetainedPosts    int    `json:"retainedPosts"`
	LastSeq          int    `json:"lastSeq"`
}

// Member describes a single participant in a cross-ACP swarm.
type Member struct {
	Name            string `json:"name"`
	Role            string `json:"role"`
	Availability    string `json:"availability,omitempty"`
	Harness         string `json:"harness,omitempty"`
	AccountID       string `json:"accountId,omitempty"`
	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
	Tier            string `json:"tier,omitempty"`
	RepoPath        string `json:"repoPath,omitempty"`
	FeatureID       string `json:"featureId,omitempty"`
	WorktreePath    string `json:"worktreePath,omitempty"`
	Branch          string `json:"branch,omitempty"`
	State           string `json:"state"`
	WaitSince       int    `json:"waitSince,omitempty"`
	MentionsOnly    bool   `json:"mentionsOnly,omitempty"`
	LastReadSeq     int    `json:"lastReadSeq,omitempty"`
	LastPostSeq     int    `json:"lastPostSeq,omitempty"`
	LastPostTime    string `json:"lastPostTime,omitempty"`
	LastPostSnippet string `json:"lastPostSnippet,omitempty"`
	Task            string `json:"task,omitempty"`
	Killed          bool   `json:"killed"`
	ReflectionID    string `json:"reflectionId,omitempty"`
}

// Goal holds the optional plan.json goal summary.
type Goal struct {
	Title string `json:"title"`
	Line  string `json:"line"`
}

// PlanThread describes a workstream grouping inside plan.json.
type PlanThread struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Goal  string   `json:"goal"`
	Tasks []string `json:"tasks"`
}

// Plan is the optional plan.json metadata for a swarm.
type Plan struct {
	Goal    *Goal             `json:"goal,omitempty"`
	Tasks   map[string]string `json:"tasks,omitempty"`
	Threads []PlanThread      `json:"threads,omitempty"`
}

// BoardPost is a single message entry in board.jsonl.
type BoardPost struct {
	Seq       int      `json:"seq"`
	Agent     string   `json:"agent"`
	Text      string   `json:"text"`
	Time      string   `json:"time,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Channel   string   `json:"channel,omitempty"`
	RequestID string   `json:"requestId,omitempty"`
	Mentions  []string `json:"mentions,omitempty"`
}

// Screenshot is a validated screenshot reference parsed from a board post.
type Screenshot struct {
	Seq     int    `json:"seq"`
	Agent   string `json:"agent"`
	Path    string `json:"path"`
	Caption string `json:"caption"`
	Time    string `json:"time,omitempty"`
	DataURL string `json:"dataUrl,omitempty"`
}

// PostResult returns the persisted post alongside wake targets and extracted screenshots.
type PostResult struct {
	Post        BoardPost    `json:"post"`
	WakeTargets []string     `json:"wakeTargets,omitempty"`
	Screenshots []Screenshot `json:"screenshots,omitempty"`
}

// FeatureTask tracks one major feature request owned by a Feature Orchestrator.
type FeatureTask struct {
	ID               string   `json:"id"`
	Title            string   `json:"title"`
	Prompt           string   `json:"prompt"`
	RepoPath         string   `json:"repoPath"`
	Branch           string   `json:"branch"`
	WorktreePath     string   `json:"worktreePath,omitempty"`
	OrchestratorName string   `json:"orchestratorName,omitempty"`
	WorkerNames      []string `json:"workerNames,omitempty"`
	Status           string   `json:"status"`
	MergeRequestID   string   `json:"mergeRequestId,omitempty"`
	Summary          string   `json:"summary,omitempty"`
	ReflectionID     string   `json:"reflectionId,omitempty"`
	CreatedAt        string   `json:"createdAt"`
	UpdatedAt        string   `json:"updatedAt"`
}

// MergeRequest tracks a feature branch submitted to a repository's sequential Merge Resolver.
type MergeRequest struct {
	ID            string `json:"id"`
	FeatureID     string `json:"featureId"`
	RepoPath      string `json:"repoPath"`
	Branch        string `json:"branch"`
	BaseBranch    string `json:"baseBranch"`
	SubmittedBy   string `json:"submittedBy"`
	ResolverName  string `json:"resolverName,omitempty"`
	Status        string `json:"status"`
	VerdictReason string `json:"verdictReason,omitempty"`
	MergeCommit   string `json:"mergeCommit,omitempty"`
	CreatedAt     string `json:"createdAt"`
	UpdatedAt     string `json:"updatedAt"`
}

// HardwareToolRequest represents an on-demand request for hardware-intensive tooling/wrappers
// routed to the Hardware Watchdog role.
type HardwareToolRequest struct {
	ID           string `json:"id"`
	RequestedBy  string `json:"requestedBy"`
	SwarmID      string `json:"swarmId,omitempty"`
	ToolName     string `json:"toolName"`
	Purpose      string `json:"purpose"`
	Command      string `json:"command,omitempty"`
	Pool         string `json:"pool,omitempty"`
	Status       string `json:"status"`
	DecisionNote string `json:"decisionNote,omitempty"`
	CreatedAt    string `json:"createdAt"`
	DecidedAt    string `json:"decidedAt,omitempty"`
}

// HITLMessage is a persisted message destined for the operator's parent HITL thread.
type HITLMessage struct {
	Seq       int    `json:"seq"`
	SwarmID   string `json:"swarmId"`
	From      string `json:"from"`
	Kind      string `json:"kind"`
	FeatureID string `json:"featureId,omitempty"`
	Summary   string `json:"summary"`
	Body      string `json:"body,omitempty"`
	CreatedAt string `json:"createdAt"`
	Delivered bool   `json:"delivered"`
}

// WatchdogPolicy defines deterministic admission thresholds for host resources.
type WatchdogPolicy struct {
	MinFreeDiskGB          float64 `json:"minFreeDiskGb"`
	MaxRAMPercent          float64 `json:"maxRamPercent"`
	MaxLoadPerCPU          float64 `json:"maxLoadPerCpu"`
	MaxConcurrentCheckouts int     `json:"maxConcurrentCheckouts"`
}

// DefaultWatchdogPolicy returns the standard host safety policy.
func DefaultWatchdogPolicy() WatchdogPolicy {
	return WatchdogPolicy{
		MinFreeDiskGB:          5.0,
		MaxRAMPercent:          90.0,
		MaxLoadPerCPU:          4.0,
		MaxConcurrentCheckouts: 3,
	}
}

// HardwareSnapshot reports live host resource telemetry and lease pressure.
type HardwareSnapshot struct {
	Timestamp       string            `json:"timestamp"`
	CPUCount        int               `json:"cpuCount"`
	Load1           float64           `json:"load1"`
	Load5           float64           `json:"load5"`
	Load15          float64           `json:"load15"`
	LoadPerCPU      float64           `json:"loadPerCpu"`
	CPUPercent      float64           `json:"cpuPercent"`
	RAMTotalGB      float64           `json:"ramTotalGb"`
	RAMFreeGB       float64           `json:"ramFreeGb"`
	RAMUsedPercent  float64           `json:"ramUsedPercent"`
	DiskPath        string            `json:"diskPath,omitempty"`
	DiskFreeGB      float64           `json:"diskFreeGb"`
	DiskTotalGB     float64           `json:"diskTotalGb"`
	ActiveLeases    int               `json:"activeLeases"`
	QueuedWaiters   int               `json:"queuedWaiters"`
	PausedPools     map[string]string `json:"pausedPools,omitempty"`
	ActiveCheckouts int               `json:"activeCheckouts"`
	Throttled       bool              `json:"throttled"`
	Reasons         []string          `json:"reasons,omitempty"`
}

// WatchdogState is persisted in watchdog.json.
type WatchdogState struct {
	Policy       WatchdogPolicy        `json:"policy"`
	Latest       *HardwareSnapshot     `json:"latest,omitempty"`
	ToolRequests []HardwareToolRequest `json:"toolRequests"`
}

// DaemonInfo is stored at <stateDir>/swarmd.json (0600) for daemon discovery.
type DaemonInfo struct {
	PID       int    `json:"pid"`
	URL       string `json:"url"`
	Token     string `json:"token"`
	Version   string `json:"version"`
	StartedAt string `json:"startedAt"`
}

// DaemonEvent is one Server-Sent Event emitted by GET <url>/events.
type DaemonEvent struct {
	ID   string          `json:"id,omitempty"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// CreateSwarmOpts configures Store.CreateSwarm.
type CreateSwarmOpts struct {
	SwarmID      string   `json:"swarmId,omitempty"`
	Title        string   `json:"title"`
	RootThreadID string   `json:"rootThreadId,omitempty"`
	RepoPaths    []string `json:"repoPaths,omitempty"`
}

// CreateFeatureOpts configures Store.CreateFeature.
type CreateFeatureOpts struct {
	ID               string   `json:"id,omitempty"`
	Title            string   `json:"title"`
	Prompt           string   `json:"prompt,omitempty"`
	RepoPath         string   `json:"repoPath,omitempty"`
	Branch           string   `json:"branch,omitempty"`
	WorktreePath     string   `json:"worktreePath,omitempty"`
	OrchestratorName string   `json:"orchestratorName,omitempty"`
	WorkerNames      []string `json:"workerNames,omitempty"`
}

// SubmitMergeRequestOpts configures Store.SubmitMergeRequest.
type SubmitMergeRequestOpts struct {
	FeatureID    string `json:"featureId"`
	RepoPath     string `json:"repoPath,omitempty"`
	Branch       string `json:"branch,omitempty"`
	BaseBranch   string `json:"baseBranch,omitempty"`
	SubmittedBy  string `json:"submittedBy,omitempty"`
	ResolverName string `json:"resolverName,omitempty"`
}
