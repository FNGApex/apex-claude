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

// Member lifecycle states (aligned with SwarmPane.svelte).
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

// Swarm power states. A sleeping swarm stays live: its members, worktrees, board, and HITL inbox are kept.
const (
	PowerStateAwake    = "awake"
	PowerStateSleeping = "sleeping"
	PowerStateWaking   = "waking"
)

// Exclusive attachment lock lease bounds, in seconds.
const (
	DefaultLockTTLSeconds = 60
	MinLockTTLSeconds     = 10
	MaxLockTTLSeconds     = 600
)

// HostSessionState is the lifecycle state of a host-owned ACP session.
type HostSessionState = string

// Host-owned ACP session states.
const (
	HostSessionStopped  HostSessionState = "stopped"
	HostSessionStarting HostSessionState = "starting"
	HostSessionIdle     HostSessionState = "idle"
	HostSessionBusy     HostSessionState = "busy"
	HostSessionSleeping HostSessionState = "sleeping"
	HostSessionError    HostSessionState = "error"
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

// ValidPowerState reports whether state is a valid swarm power state.
func ValidPowerState(state string) bool {
	switch state {
	case PowerStateAwake, PowerStateSleeping, PowerStateWaking:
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

	PowerState        string `json:"powerState,omitempty"`
	SleepingAt        string `json:"sleepingAt,omitempty"`
	SleepReason       string `json:"sleepReason,omitempty"`
	LastActivityAt    string `json:"lastActivityAt,omitempty"`
	AutoSleepAfterSec int    `json:"autoSleepAfterSec,omitempty"`
	HostSessionID     string `json:"hostSessionId,omitempty"`
	// LastFencingToken is the highest fencing token ever issued for this swarm. It never decreases.
	LastFencingToken int64 `json:"lastFencingToken,omitempty"`
}

// SwarmLock is the exclusive attachment lease a client holds on a swarm, persisted in lock.json.
type SwarmLock struct {
	LockID       string `json:"lockId"`
	SwarmID      string `json:"swarmId"`
	ClientID     string `json:"clientId"`
	ClientLabel  string `json:"clientLabel,omitempty"`
	SessionID    string `json:"sessionId,omitempty"`
	AcquiredAt   string `json:"acquiredAt"`
	HeartbeatAt  string `json:"heartbeatAt"`
	ExpiresAt    string `json:"expiresAt"`
	TTLSeconds   int    `json:"ttlSeconds"`
	FencingToken int64  `json:"fencingToken"`
}

// SwarmSnapshot is the unified swarm snapshot with cross-ACP orchestration
// fields for SwarmPane.svelte and CLI tools.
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

	ToolRequests []HardwareToolStatus `json:"toolRequests,omitempty"`

	PowerState        string              `json:"powerState,omitempty"`
	SleepingAt        string              `json:"sleepingAt,omitempty"`
	SleepReason       string              `json:"sleepReason,omitempty"`
	LastActivityAt    string              `json:"lastActivityAt,omitempty"`
	AutoSleepAfterSec int                 `json:"autoSleepAfterSec,omitempty"`
	HostSessionID     string              `json:"hostSessionId,omitempty"`
	HostID            string              `json:"hostId,omitempty"`
	HostName          string              `json:"hostName,omitempty"`
	Placement         *SwarmPlacementInfo `json:"placement,omitempty"`
	Lock              *SwarmLock          `json:"lock,omitempty"`
	// LockError reports that lock.json of a live swarm cannot be read, so who holds the swarm is unknown: Lock is nil, yet
	// the swarm must not be treated as unlocked. Forced acquire or release repairs it.
	LockError string `json:"lockError,omitempty"`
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
	SpawnedBy       string `json:"spawnedBy,omitempty"`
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
	ID                string `json:"id"`
	FeatureID         string `json:"featureId"`
	RepoPath          string `json:"repoPath"`
	Branch            string `json:"branch"`
	BaseBranch        string `json:"baseBranch"`
	SubmittedBy       string `json:"submittedBy"`
	ResolverName      string `json:"resolverName,omitempty"`
	Status            string `json:"status"`
	VerdictReason     string `json:"verdictReason,omitempty"`
	MergeCommit       string `json:"mergeCommit,omitempty"`
	Hold              bool   `json:"hold,omitempty"`
	HoldReason        string `json:"holdReason,omitempty"`
	ReviewedCommitSHA string `json:"reviewedCommitSha,omitempty"`
	ReviewedTreeSHA   string `json:"reviewedTreeSha,omitempty"`
	ReviewedBy        string `json:"reviewedBy,omitempty"`
	CreatedAt         string `json:"createdAt"`
	UpdatedAt         string `json:"updatedAt"`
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
	CommitSHA    string `json:"commitSha,omitempty"`
	ExpiresAt    string `json:"expiresAt,omitempty"`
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
	GPUs            []GPUInfo           `json:"gpus,omitempty"`
	TopProcesses    []ProcessTelemetry  `json:"topProcesses,omitempty"`
	Slots           []WorkloadSlotOffer `json:"slots,omitempty"`
	CPUUnknown      bool                `json:"cpuUnknown,omitempty"`
	Timestamp       string              `json:"timestamp"`
	CPUCount        int                 `json:"cpuCount"`
	Load1           float64             `json:"load1"`
	Load5           float64             `json:"load5"`
	Load15          float64             `json:"load15"`
	LoadPerCPU      float64             `json:"loadPerCpu"`
	CPUPercent      float64             `json:"cpuPercent"`
	RAMTotalGB      float64             `json:"ramTotalGb"`
	RAMFreeGB       float64             `json:"ramFreeGb"`
	RAMUsedPercent  float64             `json:"ramUsedPercent"`
	DiskPath        string              `json:"diskPath,omitempty"`
	DiskFreeGB      float64             `json:"diskFreeGb"`
	DiskTotalGB     float64             `json:"diskTotalGb"`
	LeasesUnknown   bool                `json:"leasesUnknown,omitempty"` // Ignore both lease counts when true.
	ActiveLeases    int                 `json:"activeLeases"`
	QueuedWaiters   int                 `json:"queuedWaiters"`
	PausedPools     map[string]string   `json:"pausedPools,omitempty"`
	ActiveCheckouts int                 `json:"activeCheckouts"`
	Throttled       bool                `json:"throttled"`
	Reasons         []string            `json:"reasons,omitempty"`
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

	HostName     string   `json:"hostName,omitempty"`
	ListenAddr   string   `json:"listenAddr,omitempty"`
	AdvertiseURL string   `json:"advertiseUrl,omitempty"`
	NetworkMode  string   `json:"networkMode,omitempty"` // "local" | "lan" | "tunnel"
	Capabilities []string `json:"capabilities,omitempty"`
}

// HostInfo describes a swarm host. It is the result of the host.info RPC and never carries the bearer token.
type HostInfo struct {
	Hardware        *HostHardwareProfile `json:"hardware,omitempty"`
	Version         string               `json:"version"`
	PID             int                  `json:"pid"`
	HostName        string               `json:"hostName,omitempty"`
	OS              string               `json:"os,omitempty"`
	Arch            string               `json:"arch,omitempty"`
	URL             string               `json:"url,omitempty"`
	AdvertiseURL    string               `json:"advertiseUrl,omitempty"`
	ListenAddr      string               `json:"listenAddr,omitempty"`
	NetworkMode     string               `json:"networkMode,omitempty"` // "local" | "lan" | "tunnel"
	StartedAt       string               `json:"startedAt,omitempty"`
	Capabilities    []string             `json:"capabilities,omitempty"`
	DefaultRepoPath string               `json:"defaultRepoPath,omitempty"`
	SwarmCount      int                  `json:"swarmCount"`
	Watchdog        *HardwareSnapshot    `json:"watchdog,omitempty"`
}

// HostPermissionOption is one choice offered by a pending ACP permission request.
type HostPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// HostPendingPermission is an ACP permission request awaiting a decision from the attached client.
type HostPendingPermission struct {
	RequestID  string                 `json:"requestId"`
	ToolCallID string                 `json:"toolCallId,omitempty"`
	Title      string                 `json:"title,omitempty"`
	Kind       string                 `json:"kind,omitempty"`
	RawInput   json.RawMessage        `json:"rawInput,omitempty"`
	Options    []HostPermissionOption `json:"options"`
}

// HostSessionEvent is one transcript entry of a host-owned ACP session. Kind is one of state, user_message,
// agent_chunk, thought_chunk, tool_call, permission, permission_resolved, usage, system, error, or turn_done.
type HostSessionEvent struct {
	Seq          int64                  `json:"seq"`
	Time         string                 `json:"time"`
	Kind         string                 `json:"kind"`
	Text         string                 `json:"text,omitempty"`
	ToolCallID   string                 `json:"toolCallId,omitempty"`
	ToolTitle    string                 `json:"toolTitle,omitempty"`
	ToolKind     string                 `json:"toolKind,omitempty"`
	ToolStatus   string                 `json:"toolStatus,omitempty"`
	RawInput     json.RawMessage        `json:"rawInput,omitempty"`
	RawOutput    json.RawMessage        `json:"rawOutput,omitempty"`
	Permission   *HostPendingPermission `json:"permission,omitempty"`
	ContextUsed  int64                  `json:"contextUsed,omitempty"`
	ContextSize  int64                  `json:"contextSize,omitempty"`
	CostAmount   float64                `json:"costAmount,omitempty"`
	CostCurrency string                 `json:"costCurrency,omitempty"`
	Error        string                 `json:"error,omitempty"`
}

// HostSessionSnapshot is the full state of a host-owned ACP session, sent to clients when they attach.
type HostSessionSnapshot struct {
	SwarmID                string                  `json:"swarmId"`
	SessionID              string                  `json:"sessionId"`
	ACPSessionID           string                  `json:"acpSessionId,omitempty"`
	State                  HostSessionState        `json:"state"`
	Harness                string                  `json:"harness,omitempty"`
	AccountID              string                  `json:"accountId,omitempty"`
	Model                  string                  `json:"model,omitempty"`
	Mode                   string                  `json:"mode,omitempty"`
	Effort                 string                  `json:"effort,omitempty"`
	Cwd                    string                  `json:"cwd,omitempty"`
	AutoApprovePermissions bool                    `json:"autoApprovePermissions"`
	ContextUsed            int64                   `json:"contextUsed,omitempty"`
	ContextSize            int64                   `json:"contextSize,omitempty"`
	CostAmount             float64                 `json:"costAmount,omitempty"`
	CostCurrency           string                  `json:"costCurrency,omitempty"`
	Error                  string                  `json:"error,omitempty"`
	Lock                   *SwarmLock              `json:"lock,omitempty"`
	PendingPermissions     []HostPendingPermission `json:"pendingPermissions"`
	Events                 []HostSessionEvent      `json:"events"`
	LastSeq                int64                   `json:"lastSeq"`
	// Truncated reports that Events starts later than requested. Page back with beforeSeq set to the first event's Seq.
	Truncated bool `json:"truncated,omitempty"`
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
	FeatureID         string `json:"featureId"`
	RepoPath          string `json:"repoPath,omitempty"`
	Branch            string `json:"branch,omitempty"`
	BaseBranch        string `json:"baseBranch,omitempty"`
	SubmittedBy       string `json:"submittedBy,omitempty"`
	ResolverName      string `json:"resolverName,omitempty"`
	ReviewedCommitSHA string `json:"reviewedCommitSha,omitempty"`
	ReviewedTreeSHA   string `json:"reviewedTreeSha,omitempty"`
	ReviewedBy        string `json:"reviewedBy,omitempty"`
}

// MergeReview records optional clearance supplied with a merge approval.
type MergeReview struct {
	ReviewedCommitSHA string `json:"reviewedCommitSha,omitempty"`
	ReviewedTreeSHA   string `json:"reviewedTreeSha,omitempty"`
	ReviewedBy        string `json:"reviewedBy,omitempty"`
}

type WorkloadClass string

const (
	WorkloadLinuxDev    WorkloadClass = "linux_dev"
	WorkloadCPUHeavy    WorkloadClass = "cpu_heavy"
	WorkloadRAMHeavy    WorkloadClass = "ram_heavy"
	WorkloadGPUCUDA     WorkloadClass = "gpu_cuda"
	WorkloadGeneral     WorkloadClass = "general"
	WorkloadWindowsOnly WorkloadClass = "windows_only"
)

// SwarmPlacementInfo records fleet scheduler placement and repo-sync details for a swarm.
type SwarmPlacementInfo struct {
	HostPolicy       string        `json:"hostPolicy,omitempty"`
	SelectedHostID   string        `json:"selectedHostId,omitempty"`
	SelectedHostName string        `json:"selectedHostName,omitempty"`
	WorkloadClass    WorkloadClass `json:"workloadClass,omitempty"`
	Score            float64       `json:"score,omitempty"`
	Reason           string        `json:"reason,omitempty"`
	FallbackUsed     bool          `json:"fallbackUsed,omitempty"`
	RemoteHeadCommit string        `json:"remoteHeadCommit,omitempty"`
	RemoteBranch     string        `json:"remoteBranch,omitempty"`
	LocalHeadCommit  string        `json:"localHeadCommit,omitempty"`
	CommitsMatch     *bool         `json:"commitsMatch,omitempty"`
	RepoSyncNote     string        `json:"repoSyncNote,omitempty"`
}

type GPUInfo struct {
	Index         int      `json:"index"`
	Name          string   `json:"name"`
	VRAMTotalMB   int      `json:"vramTotalMb,omitempty"`
	VRAMFreeMB    *int     `json:"vramFreeMb,omitempty"`
	UtilPct       *float64 `json:"utilPct,omitempty"`
	TempC         *float64 `json:"tempC,omitempty"`
	DriverVersion string   `json:"driverVersion,omitempty"`
	CUDAVersion   string   `json:"cudaVersion,omitempty"`
}

type ProcessTelemetry struct {
	PID      int      `json:"pid"`
	Name     string   `json:"name"`
	CPUPct   *float64 `json:"cpuPct,omitempty"`
	MemMB    int      `json:"memMb,omitempty"`
	GPUMemMB int      `json:"gpuMemMb,omitempty"`
	Command  string   `json:"command,omitempty"`
}

type WorkloadSlotOffer struct {
	Class     WorkloadClass `json:"class"`
	Available int           `json:"available"`
	Max       int           `json:"max"`
	Score     float64       `json:"score"`
	Pressure  string        `json:"pressure"`
	Reason    string        `json:"reason"`
}

type HostHardwareProfile struct {
	OS             string    `json:"os"`
	Arch           string    `json:"arch"`
	Shell          string    `json:"shell,omitempty"`
	CPUModel       string    `json:"cpuModel,omitempty"`
	CPUCores       int       `json:"cpuCores"`
	CPUScore       float64   `json:"cpuScore,omitempty"`
	RAMTotalGB     float64   `json:"ramTotalGb"`
	GPUs           []GPUInfo `json:"gpus,omitempty"`
	DiskPath       string    `json:"diskPath,omitempty"`
	DiskFreeGB     float64   `json:"diskFreeGb"`
	DiskTotalGB    float64   `json:"diskTotalGb"`
	ReadyHarnesses []string  `json:"readyHarnesses,omitempty"`
	Tags           []string  `json:"tags,omitempty"`
}
