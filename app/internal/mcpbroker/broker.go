// Package mcpbroker serves ApexCode's in-process Model Context Protocol (MCP) broker over localhost Streamable HTTP.
//
// Each ACP child session receives its own cryptographic bearer token in session/new's mcpServers header list, binding
// every tool call to an authenticated caller threadId without trusting tool arguments. The package uses only the Go
// standard library and never imports Wails.
package mcpbroker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// ServerName and ServerVersion identify the broker in MCP initialize responses.
	ServerName    = "apexcode-mcp"
	ServerVersion = "0.1.0-dev"

	// DefaultProtocolVersion is returned when the client asks for an unknown MCP version.
	DefaultProtocolVersion = "2025-06-18"

	maxRequestBytes = 1 << 20 // 1 MiB
	tokenBytes      = 32      // 256-bit random secret

	listenerShutdownTimeout = 2 * time.Second
)

var supportedProtocolVersions = []string{
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

// JSON-RPC 2.0 standard error codes.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

// Tool names exposed by the broker.
const (
	ToolListSessions          = "list_sessions"
	ToolSendMessage           = "send_message"
	ToolLaunchThread          = "launch_thread"
	ToolSpawnSubagent         = "spawn_subagent"
	ToolSpawnInternalSubagent = "spawn_internal_subagent"
	ToolDelegateWorker        = "delegate_worker"
	ToolWorkerStatus          = "worker_status"
	ToolGetAppState           = "get_app_state"
	ToolConfigureSettings     = "configure_settings"
	ToolManageAppWindow       = "manage_app_window"
	ToolManageMCPServers      = "manage_mcp_servers"
	ToolReadApexCodeGuide     = "read_apexcode_guide"
	ToolOpenFile              = "open_file"

	// OrchestrationParityBackend tools.
	ToolDelegateTask  = "delegate_task"
	ToolTaskStatus    = "task_status"
	ToolTaskCancel    = "task_cancel"
	ToolSettleThread  = "settle_thread"
	ToolHandoffThread = "handoff_thread"

	// ToolsParityBackend tools.
	ToolLinkPullRequest  = "link_pull_request"
	ToolWatchPullRequest = "watch_pull_request"
	ToolCILogs           = "ci_logs"
	ToolCIRerun          = "ci_rerun"
	ToolScheduleTask     = "schedule_task"
	ToolHTMLPreview      = "html_preview"
	ToolHTMLRender       = "html_render"
	ToolRequestSecret    = "request_secret"

	// SwarmQuotaBackend tools.
	ToolSwarmStart       = "swarm_start"
	ToolSwarmRequest     = "swarm_request"
	ToolSwarmStatus      = "swarm_status"
	ToolSwarmPost        = "swarm_post"
	ToolSwarmRead        = "swarm_read"
	ToolSwarmConclude    = "swarm_conclude"
	ToolFleetTelemetry   = "fleet_telemetry"
	ToolFleetSelectHost  = "fleet_select_host"
	ToolFleetSyncBranch  = "fleet_sync_branch"
	ToolQuotaStatus      = "quota_status"
	ToolQuotaSelect      = "quota_select"
	ToolReflectionList   = "reflection_list"
	ToolReflectionDigest = "reflection_digest"

	// BackgroundCommandBackend tools.
	ToolRunBackgroundCommand = "run_background_command"
	ToolBgCommandStatus      = "bg_command_status"
	ToolBgCommandOutput      = "bg_command_output"
	ToolBgCommandStop        = "bg_command_stop"
)

// ServerInstructions is returned in MCP initialize responses so every ACP agent knows how to use ApexCode's
// cross-ACP communication and app-control tools.
const ServerInstructions = `ApexCode provides native cross-ACP communication and app-control tools via this MCP server:
- launch_thread: Start an independent top-level peer thread on any ACP harness (agy, claude, codex, grok, vibe) with optional model, effort, workspace/cwd, skills, and initial prompt. Communicates peer-to-peer via send_message; does not auto-report.
- spawn_subagent: Start a cross-ACP child subagent on any ACP harness (can differ from your own) nested under your thread. Auto-reports its final result back to you; use for parallel slices or delegating to another provider/model.
- spawn_internal_subagent: Start a same-harness child subagent locked to your current ACP harness (e.g. a lighter model or fresh context on the same provider). Auto-reports its final result back to you.
- list_sessions / send_message: Discover active threads and message any peer or child thread directly (self-prompting is blocked).
- delegate_worker / worker_status: Spawn and monitor git-worktree-isolated Apex workers when .apex/workers/ is enabled.
- get_app_state / configure_settings / manage_app_window / manage_mcp_servers: Inspect and configure ApexCode settings, windows, workspaces, and global MCP servers.
- open_file: Open a local file (text/code, image, PDF) or directory in an ApexCode File Browser tab for the user to inspect (optional mode: "tab" or "split").
- read_apexcode_guide: Passive guide tool—call with an optional topic (overview, architecture, settings, windows, mcp, comms, shortcuts, all) whenever you need to understand how ApexCode works.
- swarm_start / swarm_request / swarm_status / swarm_post / swarm_read / swarm_conclude: Manage persistent elastic cross-ACP swarms hosted by apex-swarmd.
- quota_status / quota_select: Inspect provider usage headroom/cooldowns and select the best equivalent harness/model for a capability tier.
- reflection_list / reflection_digest: List sign-off reflections or generate a Markdown digest for improvement cycles.
When listed in tools/list: delegate_task / task_status / task_cancel run and track child tasks; settle_thread / handoff_thread close out or continue a thread; link_pull_request, watch_pull_request, ci_logs, ci_rerun, schedule_task, html_preview, html_render and request_secret cover pull requests, CI, scheduling, previews and secrets.
- When listed in tools/list: run_background_command / bg_command_status / bg_command_output / bg_command_stop run long shell commands (builds, tests, servers) without blocking. End your turn instead of polling; ApexCode wakes you when the command exits or its notifyOnPattern matches.
- When listed in tools/list: ask_question shows the operator an interactive question card (choices, multi-select, free text) and returns structured answers. Prefer it over any question tool built into your harness, which may not reach the operator here.`

// ErrBrokerClosed is returned when issuing tokens on a closed broker.
var ErrBrokerClosed = errors.New("mcpbroker: broker closed")

// ListSessionsArgs filters list_sessions.
type ListSessionsArgs struct {
	WorkspaceID    string `json:"workspaceId,omitempty"`
	IncludeStopped bool   `json:"includeStopped,omitempty"`
}

// SessionSummary is one thread row returned by list_sessions.
type SessionSummary struct {
	ThreadID       string `json:"threadId"`
	Title          string `json:"title"`
	WorkspaceID    string `json:"workspaceId"`
	Harness        string `json:"harness"`
	State          string `json:"state"`
	Role           string `json:"role,omitempty"`
	ParentThreadID string `json:"parentThreadId,omitempty"`
	WorkerID       string `json:"workerId,omitempty"`
	Cwd            string `json:"cwd"`
}

// ListSessionsResult is the structured output of list_sessions.
type ListSessionsResult struct {
	CallerThreadID string           `json:"callerThreadId"`
	Sessions       []SessionSummary `json:"sessions"`
}

// SendMessageArgs are the arguments to send_message.
type SendMessageArgs struct {
	To      string `json:"to"`
	Body    string `json:"body"`
	Summary string `json:"summary,omitempty"`
	// Delivery is "" or "queue" (FIFO after the active turn) or "steer" (nudge the active turn without cancelling it).
	Delivery string `json:"delivery,omitempty"`
}

// SendMessageResult is the structured output of send_message.
type SendMessageResult struct {
	Delivered    bool   `json:"delivered"`
	Delivery     string `json:"delivery"` // "woken" | "queued" | "steering"
	FromThreadID string `json:"fromThreadId"`
	ToThreadID   string `json:"toThreadId"`
	ToTitle      string `json:"toTitle"`
	QueueDepth   int    `json:"queueDepth"`
}

// DelegateWorkerArgs are the arguments to delegate_worker.
type DelegateWorkerArgs struct {
	Slug     string   `json:"slug"`
	Brief    string   `json:"brief"`
	Harness  string   `json:"harness,omitempty"`
	Title    string   `json:"title,omitempty"`
	RepoPath string   `json:"repoPath,omitempty"`
	Base     string   `json:"base,omitempty"`
	Item     string   `json:"item,omitempty"`
	Skills   []string `json:"skills,omitempty"`
	// SparseProfile names a worktrees.sparseProfiles entry in .apex/config.json.
	SparseProfile string `json:"sparseProfile,omitempty"`
}

// DelegateWorkerResult is the structured output of delegate_worker.
type DelegateWorkerResult struct {
	WorkerID       string `json:"workerId"`
	ThreadID       string `json:"threadId"`
	ParentThreadID string `json:"parentThreadId"`
	Title          string `json:"title"`
	Harness        string `json:"harness"`
	Branch         string `json:"branch"`
	Base           string `json:"base"`
	WorktreePath   string `json:"worktreePath"`
	RepoPath       string `json:"repoPath"`
	State          string `json:"state"`
}

// WorkerStatusArgs filters worker_status.
type WorkerStatusArgs struct {
	WorkerID string `json:"workerId,omitempty"`
}

// DelegatedWorkerStatus is one delegated worker's combined ACP and git worktree status.
type DelegatedWorkerStatus struct {
	WorkerID     string `json:"workerId"`
	ThreadID     string `json:"threadId"`
	Title        string `json:"title"`
	Harness      string `json:"harness"`
	State        string `json:"state"`
	WorkerState  string `json:"workerState"`
	Branch       string `json:"branch"`
	WorktreePath string `json:"worktreePath"`
	Ahead        int    `json:"ahead"`
	Dirty        int    `json:"dirty"`
	LastOutput   string `json:"lastOutput"`
}

// WorkerStatusResult is the structured output of worker_status.
type WorkerStatusResult struct {
	Workers []DelegatedWorkerStatus `json:"workers"`
}

// LaunchThreadArgs are the arguments to launch_thread (top-level peer thread).
type LaunchThreadArgs struct {
	Title       string   `json:"title,omitempty"`
	Prompt      string   `json:"prompt,omitempty"`
	Harness     string   `json:"harness,omitempty"`
	AccountID   string   `json:"accountId,omitempty"`
	Model       string   `json:"model,omitempty"`
	Effort      string   `json:"effort,omitempty"`
	WorkspaceID string   `json:"workspaceId,omitempty"`
	Cwd         string   `json:"cwd,omitempty"`
	Skills      []string `json:"skills,omitempty"`
}

// LaunchThreadResult is the structured output of launch_thread.
type LaunchThreadResult struct {
	ThreadID    string `json:"threadId"`
	Title       string `json:"title"`
	WorkspaceID string `json:"workspaceId"`
	Harness     string `json:"harness"`
	AccountID   string `json:"accountId,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Cwd         string `json:"cwd"`
	State       string `json:"state"`
}

// SpawnSubagentArgs are the arguments to spawn_subagent (cross-ACP child subagent) and spawn_internal_subagent
// (same-harness child subagent).
type SpawnSubagentArgs struct {
	Brief     string   `json:"brief"`
	Title     string   `json:"title,omitempty"`
	Role      string   `json:"role,omitempty"`
	Harness   string   `json:"harness,omitempty"`
	AccountID string   `json:"accountId,omitempty"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Cwd       string   `json:"cwd,omitempty"`
	Skills    []string `json:"skills,omitempty"`
}

// SpawnSubagentResult is the structured output of spawn_subagent and spawn_internal_subagent.
type SpawnSubagentResult struct {
	ThreadID       string `json:"threadId"`
	ParentThreadID string `json:"parentThreadId"`
	Title          string `json:"title"`
	Harness        string `json:"harness"`
	AccountID      string `json:"accountId,omitempty"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	Cwd            string `json:"cwd"`
	Mode           string `json:"mode"` // "cross-acp" | "internal"
	State          string `json:"state"`
}

// AppStateResult is the read-only snapshot returned by get_app_state.
type AppStateResult struct {
	StateDir          string `json:"stateDir,omitempty"`
	GuidePath         string `json:"guidePath,omitempty"`
	ActiveWorkspaceID string `json:"activeWorkspaceId,omitempty"`
	UIPrefs           any    `json:"uiPrefs,omitempty"`
	Workspaces        any    `json:"workspaces,omitempty"`
	Windows           any    `json:"windows,omitempty"`
	MCPServers        any    `json:"mcpServers,omitempty"`
	Harnesses         any    `json:"harnesses,omitempty"`
	Models            any    `json:"models,omitempty"`
}

// ConfigureSettingsArgs patches ApexCode UI preferences; omitted fields stay unchanged.
type ConfigureSettingsArgs struct {
	Theme                 *string                       `json:"theme,omitempty"`
	FontSize              *int                          `json:"fontSize,omitempty"`
	UIScale               *float64                      `json:"uiScale,omitempty"`
	ShowSystemLogs        *bool                         `json:"showSystemLogs,omitempty"`
	DefaultHarness        *string                       `json:"defaultHarness,omitempty"`
	LeftSidebarWidth      *int                          `json:"leftSidebarWidth,omitempty"`
	LeftSidebarCollapsed  *bool                         `json:"leftSidebarCollapsed,omitempty"`
	RightSidebarCollapsed *bool                         `json:"rightSidebarCollapsed,omitempty"`
	SidebarPlacement      *ConfigureSidebarPlacement    `json:"sidebarPlacement,omitempty"`
	ACPPrefs              map[string]ConfigureACPUIPref `json:"acpPrefs,omitempty"`
}

// ConfigureSidebarPlacement moves sidebar sections between "left" and "right".
type ConfigureSidebarPlacement struct {
	Workspaces *string `json:"workspaces,omitempty"`
	Threads    *string `json:"threads,omitempty"`
	Apex       *string `json:"apex,omitempty"`
	Windows    *string `json:"windows,omitempty"`
}

// ConfigureACPUIPref patches per-harness ACP preferences.
type ConfigureACPUIPref struct {
	DefaultModel    *string `json:"defaultModel,omitempty"`
	DefaultEffort   *string `json:"defaultEffort,omitempty"`
	ShowThoughts    *bool   `json:"showThoughts,omitempty"`
	AutoExpandTools *bool   `json:"autoExpandTools,omitempty"`
	MidRunDelivery  *string `json:"midRunDelivery,omitempty"` // "queue" | "steer"
}

// SteerNudgeDrainer is an optional interface implemented by Backend to drain all pending
// mid-run steer messages for a thread when an MCP tool call completes, injecting them all
// at once as a <user_steer_nudge> content block without cancelling the active turn.
type SteerNudgeDrainer interface {
	DrainSteerNudge(threadID string) []string
}

// SwarmStartArgs are the arguments to swarm_start.
type SwarmStartArgs struct {
	Title            string   `json:"title"`
	RepoPaths        []string `json:"repoPaths,omitempty"`
	PreferredHarness string   `json:"preferredHarness,omitempty"`
	HostPolicy       string   `json:"hostPolicy,omitempty"`
	WorkloadClass    string   `json:"workloadClass,omitempty"`
	SyncBranch       bool     `json:"syncBranch,omitempty"`
}

type FleetSyncBranchArgs struct {
	Direction string `json:"direction"`
	HostID    string `json:"hostId"`
	RepoPath  string `json:"repoPath"`
	Branch    string `json:"branch"`
}

// FleetSelectHostArgs are the arguments to fleet_select_host.
type FleetSelectHostArgs struct {
	WorkloadClass      string   `json:"workloadClass,omitempty"`
	RequiredHarness    string   `json:"requiredHarness,omitempty"`
	MinRAMFreeGB       float64  `json:"minRamFreeGb,omitempty"`
	MinVRAMFreeMB      int      `json:"minVramFreeMb,omitempty"`
	RequiredTags       []string `json:"requiredTags,omitempty"`
	PreferredTags      []string `json:"preferredTags,omitempty"`
	ExcludeHostIDs     []string `json:"excludeHostIds,omitempty"`
	AllowLocalFallback *bool    `json:"allowLocalFallback,omitempty"`
}

// SwarmRequestArgs are the arguments to swarm_request.
type SwarmRequestArgs struct {
	SwarmID          string `json:"swarmId"`
	Prompt           string `json:"prompt"`
	Title            string `json:"title,omitempty"`
	RepoPath         string `json:"repoPath,omitempty"`
	Tier             string `json:"tier,omitempty"`
	PreferredHarness string `json:"preferredHarness,omitempty"`
}

// SwarmStatusArgs are the arguments to swarm_status.
type SwarmStatusArgs struct {
	SwarmID       string `json:"swarmId,omitempty"`
	Compact       *bool  `json:"compact,omitempty"`
	IncludePosts  bool   `json:"includePosts,omitempty"`
	IncludeKilled bool   `json:"includeKilled,omitempty"`
	PostLimit     int    `json:"postLimit,omitempty"`
}

// SwarmPostArgs are the arguments to swarm_post.
type SwarmPostArgs struct {
	SwarmID string `json:"swarmId"`
	Text    string `json:"text"`
	Channel string `json:"channel,omitempty"`
}

// SwarmReadArgs are the arguments to swarm_read.
type SwarmReadArgs struct {
	SwarmID string `json:"swarmId"`
	Since   int    `json:"since,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Seqs    []int  `json:"seqs,omitempty"`
}

// SwarmConcludeArgs are the arguments to swarm_conclude.
type SwarmConcludeArgs struct {
	SwarmID      string `json:"swarmId"`
	ReflectionID string `json:"reflectionId,omitempty"`
}

// QuotaSelectArgs are the arguments to quota_select.
type QuotaSelectArgs struct {
	Tier             string   `json:"tier"`
	Effort           string   `json:"effort,omitempty"`
	AccountID        string   `json:"accountId,omitempty"`
	PreferredHarness string   `json:"preferredHarness,omitempty"`
	ExcludeHarnesses []string `json:"excludeHarnesses,omitempty"`
	RequireHealthy   bool     `json:"requireHealthy,omitempty"`
}

// ReflectionFilterArgs are the arguments to reflection_list and reflection_digest.
type ReflectionFilterArgs struct {
	RepoPath string `json:"repoPath,omitempty"`
	Status   string `json:"status,omitempty"`
	SwarmID  string `json:"swarmId,omitempty"`
}

type FleetBackend interface {
	FleetTelemetryEnabled(threadID string) bool
	FleetTelemetry(context.Context, string) (any, error)
}

// FleetSelectBackend is an optional extension of FleetBackend exposing read-only host placement selection.
type FleetSelectBackend interface {
	FleetSelectHost(ctx context.Context, threadID string, args FleetSelectHostArgs) (any, error)
}

// FleetSyncBackend grants branch transfer separately from read-only telemetry.
type FleetSyncBackend interface {
	FleetSyncEnabled(threadID string) bool
	FleetSyncBranch(ctx context.Context, threadID string, args FleetSyncBranchArgs) (any, error)
}

// SwarmQuotaBackend is an optional interface implemented by Backend to expose persistent
// cross-ACP swarm, quota routing, and reflection tools without breaking minimal mocks.
type SwarmQuotaBackend interface {
	SwarmQuotaEnabled() bool
	SwarmStart(ctx context.Context, callerThreadID string, args SwarmStartArgs) (any, error)
	SwarmRequest(ctx context.Context, callerThreadID string, args SwarmRequestArgs) (any, error)
	SwarmStatus(ctx context.Context, callerThreadID string, args SwarmStatusArgs) (any, error)
	SwarmPost(ctx context.Context, callerThreadID string, args SwarmPostArgs) (any, error)
	SwarmRead(ctx context.Context, callerThreadID string, args SwarmReadArgs) (any, error)
	SwarmConclude(ctx context.Context, callerThreadID string, args SwarmConcludeArgs) (any, error)
	QuotaStatus(ctx context.Context, callerThreadID string) (any, error)
	QuotaSelect(ctx context.Context, callerThreadID string, args QuotaSelectArgs) (any, error)
	ReflectionList(ctx context.Context, callerThreadID string, args ReflectionFilterArgs) (any, error)
	ReflectionDigest(ctx context.Context, callerThreadID string, args ReflectionFilterArgs) (any, error)
}

// ConfigureSettingsResult returns the updated normalized UI preferences.
type ConfigureSettingsResult struct {
	UIPrefs any `json:"uiPrefs"`
}

// ManageAppWindowArgs controls ApexCode windows, workspace focus, and clean app restart (no self-prompting).
type ManageAppWindowArgs struct {
	Action      string `json:"action"` // spawn_secondary | focus_window | close_window | detach_thread | redock_thread | set_active_workspace | restart
	WindowID    string `json:"windowId,omitempty"`
	ThreadID    string `json:"threadId,omitempty"`
	WorkspaceID string `json:"workspaceId,omitempty"`
	Title       string `json:"title,omitempty"`
	Reason      string `json:"reason,omitempty"`
	DelayMs     int    `json:"delayMs,omitempty"`
}

// ManageAppWindowResult reports the outcome of manage_app_window.
type ManageAppWindowResult struct {
	Action            string `json:"action"`
	OK                bool   `json:"ok"`
	Window            any    `json:"window,omitempty"`
	ActiveWorkspaceID string `json:"activeWorkspaceId,omitempty"`
	Scheduled         bool   `json:"scheduled,omitempty"`
	AlreadyScheduled  bool   `json:"alreadyScheduled,omitempty"`
	DelayMs           int    `json:"delayMs,omitempty"`
	ExePath           string `json:"exePath,omitempty"`
	Reason            string `json:"reason,omitempty"`
}

// ManageMCPServersArgs lists, creates/updates, toggles, or deletes global MCP servers.
type ManageMCPServersArgs struct {
	Action    string            `json:"action"` // list | save | toggle | delete
	ID        string            `json:"id,omitempty"`
	Name      string            `json:"name,omitempty"`
	Transport string            `json:"transport,omitempty"` // stdio | http | sse
	Enabled   *bool             `json:"enabled,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
}

// ManageMCPServersResult returns the current (secret-redacted) list of global MCP servers.
type ManageMCPServersResult struct {
	Action  string `json:"action"`
	Servers any    `json:"servers"`
}

// ReadApexCodeGuideArgs selects an optional topic from ApexCode's internal passive guide.
type ReadApexCodeGuideArgs struct {
	Topic string `json:"topic,omitempty"` // all | overview | architecture | settings | windows | mcp | comms | shortcuts
}

// ReadApexCodeGuideResult returns the requested guide section and available topics.
type ReadApexCodeGuideResult struct {
	Topic     string   `json:"topic"`
	Topics    []string `json:"topics"`
	GuidePath string   `json:"guidePath,omitempty"`
	Content   string   `json:"content"`
}

// OpenFileArgs requests opening a local file or directory in an ApexCode File Browser tab.
type OpenFileArgs struct {
	Path  string `json:"path"`
	Mode  string `json:"mode,omitempty"`  // "tab" (default) | "split"
	Title string `json:"title,omitempty"` // optional custom tab title
}

// OpenFileResult reports the resolved file/directory opened in the UI.
type OpenFileResult struct {
	OK       bool   `json:"ok"`
	Path     string `json:"path"`
	RootPath string `json:"rootPath"`
	IsDir    bool   `json:"isDir"`
	Mode     string `json:"mode"`
}

// Backend executes authenticated MCP tool calls for callerThreadID.
type Backend interface {
	ListSessions(ctx context.Context, callerThreadID string, args ListSessionsArgs) (ListSessionsResult, error)
	SendMessage(ctx context.Context, callerThreadID string, args SendMessageArgs) (SendMessageResult, error)
	LaunchThread(ctx context.Context, callerThreadID string, args LaunchThreadArgs) (LaunchThreadResult, error)
	SpawnSubagent(ctx context.Context, callerThreadID string, args SpawnSubagentArgs) (SpawnSubagentResult, error)
	SpawnInternalSubagent(ctx context.Context, callerThreadID string, args SpawnSubagentArgs) (SpawnSubagentResult, error)
	DelegateWorker(ctx context.Context, callerThreadID string, args DelegateWorkerArgs) (DelegateWorkerResult, error)
	WorkerStatus(ctx context.Context, callerThreadID string, args WorkerStatusArgs) (WorkerStatusResult, error)
	GetAppState(ctx context.Context, callerThreadID string) (AppStateResult, error)
	ConfigureSettings(ctx context.Context, callerThreadID string, args ConfigureSettingsArgs) (ConfigureSettingsResult, error)
	ManageAppWindow(ctx context.Context, callerThreadID string, args ManageAppWindowArgs) (ManageAppWindowResult, error)
	ManageMCPServers(ctx context.Context, callerThreadID string, args ManageMCPServersArgs) (ManageMCPServersResult, error)
	ReadApexCodeGuide(ctx context.Context, callerThreadID string, args ReadApexCodeGuideArgs) (ReadApexCodeGuideResult, error)
	OpenFile(ctx context.Context, callerThreadID string, args OpenFileArgs) (OpenFileResult, error)
}

// DelegateTaskArgs are the arguments to delegate_task.
type DelegateTaskArgs struct {
	Task          string   `json:"task"`
	Role          string   `json:"role,omitempty"`
	Harness       string   `json:"harness,omitempty"`
	Model         string   `json:"model,omitempty"`
	Effort        string   `json:"effort,omitempty"`
	Isolation     string   `json:"isolation,omitempty"` // "shared" (default) | "worktree"
	SparseProfile string   `json:"sparseProfile,omitempty"`
	Mode          string   `json:"mode,omitempty"` // "async" (default) | "wait"
	TimeoutMs     int      `json:"timeoutMs,omitempty"`
	Title         string   `json:"title,omitempty"`
	Slug          string   `json:"slug,omitempty"`
	Base          string   `json:"base,omitempty"`
	Item          string   `json:"item,omitempty"`
	Skills        []string `json:"skills,omitempty"`
}

// DelegateTaskResult is the structured output of delegate_task. TaskID is the child's threadId.
type DelegateTaskResult struct {
	TaskID        string `json:"taskId"`
	ChildThreadID string `json:"childThreadId"`
	Status        string `json:"status"`
	WorkState     string `json:"workState"` // "working" | "result_available" | "cancelled" | "error"
	Summary       string `json:"summary,omitempty"`
	WaitTimedOut  bool   `json:"waitTimedOut,omitempty"`
	Branch        string `json:"branch,omitempty"`
	WorktreePath  string `json:"worktreePath,omitempty"`
}

// TaskStatusArgs are the arguments to task_status.
type TaskStatusArgs struct {
	TaskID string `json:"taskId"`
}

// TaskStatusResult is the structured output of task_status.
type TaskStatusResult struct {
	TaskID       string `json:"taskId"`
	Status       string `json:"status"`
	WorkState    string `json:"workState"`
	Summary      string `json:"summary,omitempty"`
	Branch       string `json:"branch,omitempty"`
	WorktreePath string `json:"worktreePath,omitempty"`
}

// TaskCancelArgs are the arguments to task_cancel.
type TaskCancelArgs struct {
	TaskID string `json:"taskId"`
	Reason string `json:"reason,omitempty"`
}

// TaskCancelResult is the structured output of task_cancel.
type TaskCancelResult struct {
	TaskID    string `json:"taskId"`
	Status    string `json:"status"`
	WorkState string `json:"workState"`
	Reason    string `json:"reason,omitempty"`
}

// SettleThreadArgs are the arguments to settle_thread. Archive defaults to true.
type SettleThreadArgs struct {
	ThreadID string `json:"threadId"`
	Archive  *bool  `json:"archive,omitempty"`
}

// SettleThreadResult is the structured output of settle_thread.
type SettleThreadResult struct {
	ThreadID string `json:"threadId"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	Archived bool   `json:"archived"`
	Summary  string `json:"summary,omitempty"`
}

// HandoffThreadArgs are the arguments to handoff_thread.
type HandoffThreadArgs struct {
	ThreadID  string `json:"threadId,omitempty"` // default: the caller
	TargetEnv string `json:"targetEnv,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Harness   string `json:"harness,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

// HandoffThreadResult is the structured output of handoff_thread.
type HandoffThreadResult struct {
	SourceThreadID string `json:"sourceThreadId"`
	TargetThreadID string `json:"targetThreadId"`
	TargetEnv      string `json:"targetEnv"`
	Branch         string `json:"branch,omitempty"`
}

// OrchestrationParityBackend is an optional Backend extension; its tools are listed only when implemented.
type OrchestrationParityBackend interface {
	DelegateTask(ctx context.Context, callerThreadID string, args DelegateTaskArgs) (DelegateTaskResult, error)
	TaskStatus(ctx context.Context, callerThreadID string, args TaskStatusArgs) (TaskStatusResult, error)
	TaskCancel(ctx context.Context, callerThreadID string, args TaskCancelArgs) (TaskCancelResult, error)
	SettleThread(ctx context.Context, callerThreadID string, args SettleThreadArgs) (SettleThreadResult, error)
	HandoffThread(ctx context.Context, callerThreadID string, args HandoffThreadArgs) (HandoffThreadResult, error)
}

// LinkPRArgs are the arguments to link_pull_request.
type LinkPRArgs struct {
	URL  string   `json:"url,omitempty"`
	URLs []string `json:"urls,omitempty"`
}

// WatchPRArgs are the arguments to watch_pull_request.
type WatchPRArgs struct {
	URL   string `json:"url"`
	Watch *bool  `json:"watch,omitempty"` // default true
}

// CILogsArgs are the arguments to ci_logs.
type CILogsArgs struct {
	Repo     string `json:"repo,omitempty"`
	RunID    string `json:"runId"`
	MaxBytes int    `json:"maxBytes,omitempty"`
}

// CIRerunArgs are the arguments to ci_rerun.
type CIRerunArgs struct {
	Repo       string `json:"repo,omitempty"`
	RunID      string `json:"runId"`
	FailedOnly bool   `json:"failedOnly,omitempty"`
}

// ScheduleTaskArgs are the arguments to schedule_task.
type ScheduleTaskArgs struct {
	Action          string `json:"action"` // create | list | pause | resume | delete
	ID              string `json:"id,omitempty"`
	Title           string `json:"title,omitempty"`
	Prompt          string `json:"prompt,omitempty"`
	CronExpression  string `json:"cronExpression,omitempty"`
	RunAt           string `json:"runAt,omitempty"`
	DurationSeconds int    `json:"durationSeconds,omitempty"`
	MaxIterations   int    `json:"maxIterations,omitempty"`
	ExactTiming     bool   `json:"exactTiming,omitempty"`
}

// HTMLPreviewArgs are the arguments to html_preview.
type HTMLPreviewArgs struct {
	Title    string `json:"title,omitempty"`
	HTML     string `json:"html,omitempty"`
	FilePath string `json:"filePath,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

// HTMLRenderArgs are the arguments to html_render.
type HTMLRenderArgs struct {
	PreviewID string `json:"previewId"`
}

// SecretDelivery distinguishes an omitted delivery from an explicit JSON null.
type SecretDelivery string

func (d *SecretDelivery) UnmarshalJSON(raw []byte) error {
	var mode *string
	if err := json.Unmarshal(raw, &mode); err != nil || mode == nil || (*mode != "" && *mode != "file") {
		return errors.New(SecretDeliveryError)
	}
	*d = "file"
	return nil
}

// RequestSecretArgs are the arguments to request_secret.
type RequestSecretArgs struct {
	Label      string         `json:"label"`
	Prompt     string         `json:"prompt,omitempty"`
	Delivery   SecretDelivery `json:"delivery,omitempty"`
	TimeoutSec int            `json:"timeoutSec,omitempty"`
}

// ToolsParityBackend is an optional Backend extension; its tools are listed only when implemented.
type ToolsParityBackend interface {
	LinkPullRequest(ctx context.Context, callerThreadID string, args LinkPRArgs) (any, error)
	WatchPullRequest(ctx context.Context, callerThreadID string, args WatchPRArgs) (any, error)
	CILogs(ctx context.Context, callerThreadID string, args CILogsArgs) (any, error)
	CIRerun(ctx context.Context, callerThreadID string, args CIRerunArgs) (any, error)
	ScheduleTask(ctx context.Context, callerThreadID string, args ScheduleTaskArgs) (any, error)
	HTMLPreview(ctx context.Context, callerThreadID string, args HTMLPreviewArgs) (any, error)
	HTMLRender(ctx context.Context, callerThreadID string, args HTMLRenderArgs) (any, error)
	RequestSecret(ctx context.Context, callerThreadID string, args RequestSecretArgs) (any, error)
}

// Background command states reported by BgCommandInfo.Status.
const (
	BgStatusRunning  = "running"
	BgStatusExited   = "exited"    // exit code 0
	BgStatusFailed   = "failed"    // non-zero exit code, or the process could not be waited for
	BgStatusStopped  = "stopped"   // ended by bg_command_stop
	BgStatusTimedOut = "timed_out" // killed after timeoutSeconds
)

// RunBackgroundCommandArgs are the arguments to run_background_command.
type RunBackgroundCommandArgs struct {
	Command         string `json:"command"`
	Cwd             string `json:"cwd,omitempty"` // default: the caller thread's cwd
	Label           string `json:"label,omitempty"`
	TimeoutSeconds  int    `json:"timeoutSeconds,omitempty"`  // 0 = no timeout, max 86400
	NotifyOnExit    *bool  `json:"notifyOnExit,omitempty"`    // default true
	NotifyOnPattern string `json:"notifyOnPattern,omitempty"` // RE2; wakes the caller once on the first matching line
}

// RunBackgroundCommandResult is returned by run_background_command as soon as the process has started.
type RunBackgroundCommandResult struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Command   string `json:"command"`
	Cwd       string `json:"cwd"`
	PID       int    `json:"pid"`
	Status    string `json:"status"`
	LogPath   string `json:"logPath"`
	StartedAt string `json:"startedAt"` // RFC 3339
}

// BgCommandStatusArgs are the arguments to bg_command_status.
type BgCommandStatusArgs struct {
	ID        string `json:"id,omitempty"`        // empty lists every command of the caller thread
	TailLines *int   `json:"tailLines,omitempty"` // default 20
}

// BgCommandInfo describes one background command.
type BgCommandInfo struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	Command        string `json:"command"`
	Cwd            string `json:"cwd"`
	PID            int    `json:"pid"`
	Status         string `json:"status"`
	ExitCode       *int   `json:"exitCode"` // null while running or when unknown
	DurationMs     int64  `json:"durationMs"`
	LogPath        string `json:"logPath"`
	StartedAt      string `json:"startedAt"`
	FinishedAt     string `json:"finishedAt,omitempty"`
	PatternMatched bool   `json:"patternMatched"`
	Tail           string `json:"tail"`
}

// BgCommandList is returned by bg_command_status without an id.
type BgCommandList struct {
	Tasks []BgCommandInfo `json:"tasks"`
}

// BgCommandOutputArgs are the arguments to bg_command_output. OffsetBytes and TailLines are mutually exclusive.
type BgCommandOutputArgs struct {
	ID          string `json:"id"`
	OffsetBytes *int64 `json:"offsetBytes,omitempty"` // default 0
	MaxBytes    int    `json:"maxBytes,omitempty"`    // default 32768, cap 262144
	TailLines   *int   `json:"tailLines,omitempty"`
}

// BgCommandOutputResult is one slice of a background command's combined stdout and stderr log.
type BgCommandOutputResult struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	LogPath         string `json:"logPath"`
	TotalBytes      int64  `json:"totalBytes"` // bytes in the log now
	OffsetBytes     int64  `json:"offsetBytes"`
	NextOffsetBytes int64  `json:"nextOffsetBytes"`
	Truncated       bool   `json:"truncated"`           // log bytes in the requested range were left out of output
	LogCapped       bool   `json:"logCapped,omitempty"` // the log reached its size limit; later output was not stored
	Output          string `json:"output"`
}

// BgCommandStopArgs are the arguments to bg_command_stop.
type BgCommandStopArgs struct {
	ID    string `json:"id"`
	Force bool   `json:"force,omitempty"` // skip the graceful termination period
}

// BgCommandStopResult is the final state of a stopped background command.
type BgCommandStopResult struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exitCode"`
	DurationMs int64  `json:"durationMs"`
}

// BackgroundCommandBackend is an optional Backend extension; its tools are listed only when implemented.
// BgCommandStatus returns a BgCommandInfo when args.ID is set, else a BgCommandList.
type BackgroundCommandBackend interface {
	RunBackgroundCommand(ctx context.Context, callerThreadID string, args RunBackgroundCommandArgs) (RunBackgroundCommandResult, error)
	BgCommandStatus(ctx context.Context, callerThreadID string, args BgCommandStatusArgs) (any, error)
	BgCommandOutput(ctx context.Context, callerThreadID string, args BgCommandOutputArgs) (BgCommandOutputResult, error)
	BgCommandStop(ctx context.Context, callerThreadID string, args BgCommandStopArgs) (BgCommandStopResult, error)
}

// Broker is an in-process Streamable HTTP MCP server bound to 127.0.0.1:<ephemeral>.
type Broker struct {
	backend    Backend
	ln         net.Listener
	srv        *http.Server
	baseCtx    context.Context
	baseCancel context.CancelFunc
	keepAlive  time.Duration // interval between writes on an ask_question event stream

	mu           sync.RWMutex
	closed       bool
	threadTokens map[string]string // threadId -> hex bearer token

	closeOnce sync.Once
	closeErr  error
}

// Start binds an ephemeral listener on 127.0.0.1:0 and begins serving /mcp.
func Start(backend Backend) (*Broker, error) {
	if backend == nil {
		return nil, errors.New("mcpbroker: nil backend")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("mcpbroker: listen 127.0.0.1:0: %w", err)
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	b := &Broker{
		backend:      backend,
		ln:           ln,
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
		keepAlive:    sseKeepAlive,
		threadTokens: make(map[string]string),
	}
	b.srv = &http.Server{
		Handler:           http.HandlerFunc(b.serveHTTP),
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = b.srv.Serve(ln)
	}()
	return b, nil
}

// Addr returns the listener's "127.0.0.1:<port>" address.
func (b *Broker) Addr() string { return b.ln.Addr().String() }

// URL returns the full Streamable HTTP MCP endpoint URL ("http://127.0.0.1:<port>/mcp").
func (b *Broker) URL() string { return "http://" + b.Addr() + "/mcp" }

// IssueToken generates and registers a fresh 256-bit bearer token for threadID, replacing any previous token for that
// thread.
func (b *Broker) IssueToken(threadID string) (string, error) {
	if strings.TrimSpace(threadID) == "" {
		return "", errors.New("mcpbroker: empty threadId")
	}
	var raw [tokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("mcpbroker: generate token: %w", err)
	}
	tok := hex.EncodeToString(raw[:])

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "", ErrBrokerClosed
	}
	b.threadTokens[threadID] = tok
	return tok, nil
}

// RevokeThread invalidates any bearer token currently issued to threadID.
func (b *Broker) RevokeThread(threadID string) {
	b.mu.Lock()
	delete(b.threadTokens, threadID)
	b.mu.Unlock()
}

// RevokeAll invalidates every issued bearer token.
func (b *Broker) RevokeAll() {
	b.mu.Lock()
	clear(b.threadTokens)
	b.mu.Unlock()
}

// Close revokes all tokens, cancels in-flight request contexts, shuts down the HTTP server, and closes the localhost
// listener. It is idempotent and safe for concurrent calls.
func (b *Broker) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), listenerShutdownTimeout)
	defer cancel()
	return b.shutdownContext(ctx)
}

// shutdownContext tears the broker down once; repeated and concurrent calls wait for that teardown and return its
// result. Connections still open when ctx ends are force-closed and the context error is returned.
func (b *Broker) shutdownContext(ctx context.Context) error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		clear(b.threadTokens)
		b.mu.Unlock()

		if b.baseCancel != nil {
			b.baseCancel()
		}
		// http.Server closes the listeners it serves, so it has to go first.
		err := ignoreClosed(b.srv.Shutdown(ctx))
		if err != nil {
			err = errors.Join(err, ignoreClosed(b.srv.Close()))
		}
		// Shutdown does not know about ln if Serve has not registered it yet.
		b.closeErr = errors.Join(err, ignoreClosed(b.ln.Close()))
	})
	return b.closeErr
}

// ignoreClosed drops the error from closing an already closed listener or connection.
func ignoreClosed(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (b *Broker) authenticate(authHeader string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(authHeader), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if len(token) != tokenBytes*2 {
		return "", false
	}
	tokenBuf := []byte(token)

	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return "", false
	}
	var matchedID string
	matched := 0
	for id, candidate := range b.threadTokens {
		if len(candidate) == len(tokenBuf) && subtle.ConstantTimeCompare(tokenBuf, []byte(candidate)) == 1 {
			matchedID = id
			matched = 1
		}
	}
	return matchedID, matched == 1
}

func validHost(raw string) bool {
	if raw == "" {
		return false
	}
	host := raw
	if strings.Contains(raw, ":") {
		h, port, err := net.SplitHostPort(raw)
		if err != nil || port == "" {
			return false
		}
		host = h
	}
	return host == "127.0.0.1" || strings.EqualFold(host, "localhost")
}

func validOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	h := u.Hostname()
	return h == "127.0.0.1" || strings.EqualFold(h, "localhost") || h == "::1"
}

func (b *Broker) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// 1. Authenticate per-thread bearer token first: missing, invalid, or revoked tokens always get 401.
	callerID, ok := b.authenticate(r.Header.Get("Authorization"))
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	// 2. DNS-rebinding & CSRF guards: localhost Host and (when present) localhost Origin only.
	if !validHost(r.Host) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden host"})
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !validOrigin(origin) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden origin"})
		return
	}

	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// MCP Streamable HTTP allows returning 405 when server-initiated SSE streams are not offered.
		w.Header().Set("Allow", "POST, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "SSE stream not offered; use POST"})
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		ctx := b.withSecretSession(r.Context(), r.Header.Get("Authorization"))
		b.handlePost(w, r.WithContext(ctx), callerID)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (b *Broker) handlePost(w http.ResponseWriter, r *http.Request, callerID string) {
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
			return
		}
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body exceeds 1 MiB"})
			return
		}
		writeJSON(w, http.StatusBadRequest, rpcErrResp(json.RawMessage("null"), codeParseError, "failed to read request body"))
		return
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		writeJSON(w, http.StatusBadRequest, rpcErrResp(json.RawMessage("null"), codeParseError, "empty request body"))
		return
	}

	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			writeJSON(w, http.StatusOK, rpcErrResp(json.RawMessage("null"), codeParseError, "invalid JSON: "+err.Error()))
			return
		}
		if len(batch) == 0 {
			writeJSON(w, http.StatusOK, rpcErrResp(json.RawMessage("null"), codeInvalidRequest, "empty batch"))
			return
		}
		var responses []rpcResponse
		for _, item := range batch {
			if resp, hasResp := b.processOne(r.Context(), callerID, item); hasResp {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, http.StatusOK, responses)
		return
	}

	if reqID, token, ok := streamedToolCall(r, trimmed); ok {
		serveEventStream(r.Context(), w, reqID, token, b.keepAlive, func(callCtx context.Context) rpcResponse {
			resp, _ := b.processOne(callCtx, callerID, trimmed)
			return resp
		})
		return
	}

	resp, hasResp := b.processOne(r.Context(), callerID, trimmed)
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (b *Broker) processOne(ctx context.Context, callerID string, raw json.RawMessage) (rpcResponse, bool) {
	var env rpcEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return rpcErrResp(json.RawMessage("null"), codeParseError, "invalid JSON: "+err.Error()), true
	}
	if env.JSONRPC != "2.0" {
		id := normalizeID(env.ID)
		return rpcErrResp(id, codeInvalidRequest, "jsonrpc must be \"2.0\""), true
	}

	hasID := len(env.ID) > 0 && string(bytes.TrimSpace(env.ID)) != "null"

	// Client response message (no method, carries result or error).
	if env.Method == "" {
		if len(env.Result) > 0 || len(env.Error) > 0 {
			return rpcResponse{}, false
		}
		return rpcErrResp(normalizeID(env.ID), codeInvalidRequest, "missing method"), true
	}

	// JSON-RPC notification (no id): MCP Streamable HTTP acknowledges with 202 Accepted and empty body.
	if !hasID {
		return rpcResponse{}, false
	}

	res, rpcErr := b.dispatch(ctx, callerID, env.Method, env.Params)
	if rpcErr != nil {
		return rpcResponse{JSONRPC: "2.0", ID: env.ID, Error: rpcErr}, true
	}
	return rpcResponse{JSONRPC: "2.0", ID: env.ID, Result: res}, true
}

func normalizeID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func rpcErrResp(id json.RawMessage, code int, msg string) rpcResponse {
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: msg},
	}
}

func (b *Broker) dispatch(ctx context.Context, callerID, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "initialize":
		var req struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(params) > 0 && string(bytes.TrimSpace(params)) != "null" {
			if err := json.Unmarshal(params, &req); err != nil {
				return nil, &rpcError{Code: codeInvalidParams, Message: "initialize params: " + err.Error()}
			}
		}
		version := DefaultProtocolVersion
		if slices.Contains(supportedProtocolVersions, req.ProtocolVersion) {
			version = req.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    ServerName,
				"version": ServerVersion,
			},
			"instructions": ServerInstructions,
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		tools := toolDefinitions()
		if _, ok := b.backend.(OrchestrationParityBackend); ok {
			tools = append(tools, orchestrationToolDefinitions()...)
		}
		if _, ok := b.backend.(ToolsParityBackend); ok {
			tools = append(tools, parityToolDefinitions()...)
		}
		if _, ok := b.backend.(BackgroundCommandBackend); ok {
			tools = append(tools, backgroundCommandToolDefinitions()...)
		}
		if qb, ok := b.backend.(QuestionBackend); ok && qb.CanAskQuestion(callerID) {
			tools = append(tools, questionToolDefinitions()...)
		}
		if fleet, ok := b.backend.(FleetBackend); ok && fleet.FleetTelemetryEnabled(callerID) {
			tools = append(tools, toolDefinition{Name: ToolFleetTelemetry, Description: "Read-only. Inspect local and paired host hardware and shared workload capacity. Does not reserve slots or route work.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}})
			if _, canSelect := b.backend.(FleetSelectBackend); canSelect {
				tools = append(tools, fleetSelectHostToolDefinition())
			}
		}
		if syncer, ok := b.backend.(FleetSyncBackend); ok && syncer.FleetSyncEnabled(callerID) {
			tools = append(tools, fleetSyncBranchToolDefinition())
		}
		if sq, ok := b.backend.(SwarmQuotaBackend); ok && sq.SwarmQuotaEnabled() {
			tools = append(tools, swarmQuotaToolDefinitions()...)
		}
		return map[string]any{
			"tools": tools,
		}, nil

	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Meta      json.RawMessage `json:"_meta,omitempty"`
		}
		if err := decodeStrict(params, &call); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "tools/call params: " + err.Error()}
		}
		if call.Name == "" {
			return nil, &rpcError{Code: codeInvalidParams, Message: "tools/call requires name"}
		}
		out, rpcErr := b.callTool(ctx, callerID, call.Name, call.Arguments)
		if rpcErr != nil {
			return nil, rpcErr
		}
		if res, ok := out.(callToolResult); ok {
			if drainer, ok := b.backend.(SteerNudgeDrainer); ok {
				if nudges := drainer.DrainSteerNudge(callerID); len(nudges) > 0 {
					res.Content = append(res.Content, textContent{
						Type: "text",
						Text: formatUserSteerNudge(nudges),
					})
					return res, nil
				}
			}
		}
		return out, nil

	default:
		return nil, &rpcError{Code: codeMethodNotFound, Message: "method not found: " + method}
	}
}

func (b *Broker) callTool(ctx context.Context, callerID, name string, rawArgs json.RawMessage) (any, *rpcError) {
	switch name {
	case ToolListSessions:
		var args ListSessionsArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "list_sessions arguments: " + err.Error()}
		}
		res, err := b.backend.ListSessions(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolSendMessage:
		var args SendMessageArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "send_message arguments: " + err.Error()}
		}
		res, err := b.backend.SendMessage(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolLaunchThread:
		var args LaunchThreadArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "launch_thread arguments: " + err.Error()}
		}
		res, err := b.backend.LaunchThread(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolSpawnSubagent:
		var args SpawnSubagentArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "spawn_subagent arguments: " + err.Error()}
		}
		res, err := b.backend.SpawnSubagent(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolSpawnInternalSubagent:
		var args SpawnSubagentArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "spawn_internal_subagent arguments: " + err.Error()}
		}
		res, err := b.backend.SpawnInternalSubagent(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolDelegateWorker:
		var args DelegateWorkerArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "delegate_worker arguments: " + err.Error()}
		}
		res, err := b.backend.DelegateWorker(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolWorkerStatus:
		var args WorkerStatusArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "worker_status arguments: " + err.Error()}
		}
		res, err := b.backend.WorkerStatus(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolGetAppState:
		if err := decodeOptionalStrict(rawArgs, &struct{}{}); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "get_app_state arguments: " + err.Error()}
		}
		res, err := b.backend.GetAppState(ctx, callerID)
		return toolOutcome(res, err), nil

	case ToolConfigureSettings:
		var args ConfigureSettingsArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "configure_settings arguments: " + err.Error()}
		}
		res, err := b.backend.ConfigureSettings(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolManageAppWindow:
		var args ManageAppWindowArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "manage_app_window arguments: " + err.Error()}
		}
		res, err := b.backend.ManageAppWindow(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolManageMCPServers:
		var args ManageMCPServersArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "manage_mcp_servers arguments: " + err.Error()}
		}
		res, err := b.backend.ManageMCPServers(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolReadApexCodeGuide:
		var args ReadApexCodeGuideArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "read_apexcode_guide arguments: " + err.Error()}
		}
		res, err := b.backend.ReadApexCodeGuide(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolOpenFile:
		var args OpenFileArgs
		if err := decodeStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "open_file arguments: " + err.Error()}
		}
		res, err := b.backend.OpenFile(ctx, callerID, args)
		return toolOutcome(res, err), nil

	case ToolFleetTelemetry:
		fleet, ok := b.backend.(FleetBackend)
		if !ok || !fleet.FleetTelemetryEnabled(callerID) {
			return nil, &rpcError{Code: codeInvalidParams, Message: "fleet_telemetry unavailable"}
		}
		if decodeOptionalStrict(rawArgs, &struct{}{}) != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "fleet_telemetry takes no arguments"}
		}
		res, err := fleet.FleetTelemetry(ctx, callerID)
		return toolOutcome(res, err), nil
	case ToolFleetSelectHost:
		fleet, ok := b.backend.(FleetBackend)
		selector, canSelect := b.backend.(FleetSelectBackend)
		if !ok || !canSelect || !fleet.FleetTelemetryEnabled(callerID) {
			return nil, &rpcError{Code: codeInvalidParams, Message: "fleet_select_host unavailable"}
		}
		var args FleetSelectHostArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "fleet_select_host arguments: " + err.Error()}
		}
		res, err := selector.FleetSelectHost(ctx, callerID, args)
		return toolOutcome(res, err), nil
	case ToolFleetSyncBranch:
		syncer, ok := b.backend.(FleetSyncBackend)
		if !ok || !syncer.FleetSyncEnabled(callerID) {
			auditFleetSync(callerID, name, "denied")
			return nil, &rpcError{Code: codeInvalidParams, Message: "fleet_sync_branch unavailable"}
		}
		var args FleetSyncBranchArgs
		if decodeStrict(rawArgs, &args) != nil || (args.Direction != "push" && args.Direction != "fetch") ||
			strings.TrimSpace(args.HostID) == "" || strings.TrimSpace(args.Branch) == "" || strings.TrimSpace(args.RepoPath) == "" {
			auditFleetSync(callerID, name, "invalid")
			return nil, &rpcError{Code: codeInvalidParams, Message: "fleet_sync_branch requires direction (push or fetch), hostId, repoPath and branch"}
		}
		res, err := syncer.FleetSyncBranch(ctx, callerID, args)
		auditFleetSyncResult(callerID, name, err)
		out := toolOutcome(res, err)
		if err != nil && res != nil {
			// A host refusal carries a safe, structured remediation alongside isError.
			out.StructuredContent = res
		}
		return out, nil
	case ToolSwarmStart, ToolSwarmRequest, ToolSwarmStatus, ToolSwarmPost, ToolSwarmRead, ToolSwarmConclude,
		ToolQuotaStatus, ToolQuotaSelect, ToolReflectionList, ToolReflectionDigest:
		sq, ok := b.backend.(SwarmQuotaBackend)
		if !ok || !sq.SwarmQuotaEnabled() {
			return nil, &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf("tool %q is not supported by this backend", name)}
		}
		return b.callSwarmQuotaTool(ctx, sq, callerID, name, rawArgs)

	case ToolAskQuestion:
		return b.callAskQuestion(ctx, callerID, rawArgs)
	}

	if p, ok := b.backend.(OrchestrationParityBackend); ok {
		switch name {
		case ToolDelegateTask:
			return invoke(ctx, callerID, name, rawArgs, p.DelegateTask)
		case ToolTaskStatus:
			return invoke(ctx, callerID, name, rawArgs, p.TaskStatus)
		case ToolTaskCancel:
			return invoke(ctx, callerID, name, rawArgs, p.TaskCancel)
		case ToolSettleThread:
			return invoke(ctx, callerID, name, rawArgs, p.SettleThread)
		case ToolHandoffThread:
			return invoke(ctx, callerID, name, rawArgs, p.HandoffThread)
		}
	}
	if p, ok := b.backend.(ToolsParityBackend); ok {
		switch name {
		case ToolLinkPullRequest:
			return invoke(ctx, callerID, name, rawArgs, p.LinkPullRequest)
		case ToolWatchPullRequest:
			return invoke(ctx, callerID, name, rawArgs, p.WatchPullRequest)
		case ToolCILogs:
			return invoke(ctx, callerID, name, rawArgs, p.CILogs)
		case ToolCIRerun:
			return invoke(ctx, callerID, name, rawArgs, p.CIRerun)
		case ToolScheduleTask:
			return invoke(ctx, callerID, name, rawArgs, p.ScheduleTask)
		case ToolHTMLPreview:
			return invoke(ctx, callerID, name, rawArgs, p.HTMLPreview)
		case ToolHTMLRender:
			return invoke(ctx, callerID, name, rawArgs, p.HTMLRender)
		case ToolRequestSecret:
			var args *RequestSecretArgs
			if err := decodeStrict(rawArgs, &args); err != nil || args == nil {
				// Decoder errors can include untrusted field names.
				return nil, &rpcError{Code: codeInvalidParams, Message: "Invalid request_secret arguments. " + SecretDeliveryError}
			}
			args.Delivery = "file"
			res, err := func() (out any, err error) {
				panicked := true
				defer func() {
					if r := recover(); r != nil || panicked {
						out = nil
						err = errors.New("secret request failed")
					}
				}()
				res, callErr := p.RequestSecret(ctx, callerID, *args)
				panicked = false
				if callErr != nil {
					return nil, sanitizeRequestSecretError(callErr)
				}
				return res, nil
			}()
			return toolOutcome(res, err), nil
		}
	}
	if p, ok := b.backend.(BackgroundCommandBackend); ok {
		switch name {
		case ToolRunBackgroundCommand:
			return invoke(ctx, callerID, name, rawArgs, p.RunBackgroundCommand)
		case ToolBgCommandStatus:
			return invoke(ctx, callerID, name, rawArgs, p.BgCommandStatus)
		case ToolBgCommandOutput:
			return invoke(ctx, callerID, name, rawArgs, p.BgCommandOutput)
		case ToolBgCommandStop:
			return invoke(ctx, callerID, name, rawArgs, p.BgCommandStop)
		}
	}
	return nil, &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf("unknown tool %q", name)}
}

// Only record the authenticated caller and fixed labels. Arguments, RPC errors
// and results can contain local paths, credentials or remote-controlled text.
func auditFleetSync(callerID, tool, outcome string) {
	slog.Info("fleet sync audit", "caller", callerID, "tool", tool, "outcome", outcome)
}

func auditFleetSyncResult(callerID, tool string, err error) {
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	auditFleetSync(callerID, tool, outcome)
}

func (b *Broker) callSwarmQuotaTool(ctx context.Context, sq SwarmQuotaBackend, callerID, name string, rawArgs json.RawMessage) (any, *rpcError) {
	switch name {
	case ToolSwarmStart:
		var args SwarmStartArgs
		if err := decodeStrict(rawArgs, &args); err != nil {
			if args.SyncBranch {
				auditFleetSync(callerID, name, "invalid")
				return nil, &rpcError{Code: codeInvalidParams, Message: "invalid swarm_start syncBranch arguments"}
			}
			return nil, &rpcError{Code: codeInvalidParams, Message: "swarm_start arguments: " + err.Error()}
		}
		if args.SyncBranch {
			if syncer, ok := b.backend.(FleetSyncBackend); !ok || !syncer.FleetSyncEnabled(callerID) {
				auditFleetSync(callerID, name, "denied")
				return nil, &rpcError{Code: codeInvalidParams, Message: "swarm_start syncBranch unavailable"}
			}
		}
		res, err := sq.SwarmStart(ctx, callerID, args)
		if args.SyncBranch {
			auditFleetSyncResult(callerID, name, err)
		}
		return toolOutcome(res, err), nil
	case ToolSwarmRequest:
		var args SwarmRequestArgs
		if err := decodeStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "swarm_request arguments: " + err.Error()}
		}
		res, err := sq.SwarmRequest(ctx, callerID, args)
		return toolOutcome(res, err), nil
	case ToolSwarmStatus:
		var args SwarmStatusArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "swarm_status arguments: " + err.Error()}
		}
		res, err := sq.SwarmStatus(ctx, callerID, args)
		if strings.TrimSpace(args.SwarmID) == "" {
			res = map[string]any{"swarms": res}
		}
		return toolOutcome(res, err), nil
	case ToolSwarmPost:
		var args SwarmPostArgs
		if err := decodeStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "swarm_post arguments: " + err.Error()}
		}
		res, err := sq.SwarmPost(ctx, callerID, args)
		return toolOutcome(res, err), nil
	case ToolSwarmRead:
		var args SwarmReadArgs
		if err := decodeStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "swarm_read arguments: " + err.Error()}
		}
		res, err := sq.SwarmRead(ctx, callerID, args)
		return toolOutcome(res, err), nil
	case ToolSwarmConclude:
		var args SwarmConcludeArgs
		if err := decodeStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "swarm_conclude arguments: " + err.Error()}
		}
		res, err := sq.SwarmConclude(ctx, callerID, args)
		return toolOutcome(res, err), nil
	case ToolQuotaStatus:
		if err := decodeOptionalStrict(rawArgs, &struct{}{}); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "quota_status arguments: " + err.Error()}
		}
		res, err := sq.QuotaStatus(ctx, callerID)
		return toolOutcome(res, err), nil
	case ToolQuotaSelect:
		var args QuotaSelectArgs
		if err := decodeStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "quota_select arguments: " + err.Error()}
		}
		res, err := sq.QuotaSelect(ctx, callerID, args)
		return toolOutcome(res, err), nil
	case ToolReflectionList:
		var args ReflectionFilterArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "reflection_list arguments: " + err.Error()}
		}
		res, err := sq.ReflectionList(ctx, callerID, args)
		return toolOutcome(res, err), nil
	case ToolReflectionDigest:
		var args ReflectionFilterArgs
		if err := decodeOptionalStrict(rawArgs, &args); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "reflection_digest arguments: " + err.Error()}
		}
		res, err := sq.ReflectionDigest(ctx, callerID, args)
		return toolOutcome(res, err), nil
	default:
		return nil, &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf("unknown tool %q", name)}
	}
}

// invoke strictly decodes rawArgs for one optional-interface tool and calls it.
func invoke[A, R any](ctx context.Context, callerID, name string, rawArgs json.RawMessage, fn func(context.Context, string, A) (R, error)) (any, *rpcError) {
	var args A
	if err := decodeOptionalStrict(rawArgs, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: name + " arguments: " + err.Error()}
	}
	res, err := fn(ctx, callerID, args)
	return toolOutcome(res, err), nil
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callToolResult struct {
	Content           []textContent `json:"content"`
	StructuredContent any           `json:"structuredContent,omitempty"`
	IsError           bool          `json:"isError,omitempty"`
}

func formatUserSteerNudge(messages []string) string {
	var b strings.Builder
	b.WriteString("<user_steer_nudge>\n")
	b.WriteString("The user sent steering input while your turn is in progress. Incorporate all items below immediately without dropping your current work:\n")
	// send_message steer shares this channel: a peer agent's text must not carry the user's authority.
	if slices.ContainsFunc(messages, func(m string) bool { return strings.HasPrefix(m, "[A2A message from ") }) {
		b.WriteString("Items headed [A2A message from ...] were sent by a peer agent, not by the user.\n")
	}
	for i, msg := range messages {
		if len(messages) > 1 {
			fmt.Fprintf(&b, "\n[%d] %s\n", i+1, strings.TrimSpace(msg))
		} else {
			fmt.Fprintf(&b, "\n%s\n", strings.TrimSpace(msg))
		}
	}
	b.WriteString("</user_steer_nudge>")
	return b.String()
}

func toolOutcome(res any, err error) callToolResult {
	if err != nil {
		return callToolResult{
			Content: []textContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		}
	}
	b, mErr := json.Marshal(res)
	if mErr != nil {
		return callToolResult{
			Content: []textContent{{Type: "text", Text: mErr.Error()}},
			IsError: true,
		}
	}
	return callToolResult{
		Content:           []textContent{{Type: "text", Text: string(b)}},
		StructuredContent: res,
	}
}

func decodeOptionalStrict(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	return decodeStrict(trimmed, dst)
}

func decodeStrict(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        ToolListSessions,
			Description: "List active ACP threads across ApexCode workspaces, including callerThreadId, role, parentThreadId, and workerId.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspaceId": map[string]any{
						"type":        "string",
						"description": "Optional workspaceId filter.",
					},
					"includeStopped": map[string]any{
						"type":        "boolean",
						"description": "Include stopped sessions in the list (default false).",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSendMessage,
			Description: "Send a native A2A message to another thread by threadId or unique title. Wakes idle sessions immediately via session/prompt or queues in FIFO order if busy.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"to": map[string]any{
						"type":        "string",
						"description": "Target threadId (e.g. \"t2\") or unique thread title.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Plain-text message body.",
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Optional one-line summary (max 120 chars).",
					},
					"delivery": map[string]any{
						"type":        "string",
						"enum":        []string{"queue", "steer"},
						"description": "For a busy target: \"queue\" (default) runs after its turn; \"steer\" nudges the active turn without cancelling it.",
					},
				},
				"required":             []string{"to", "body"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolLaunchThread,
			Description: "Launch a new independent top-level ACP thread on any harness (agy, claude, codex, grok, vibe) with optional model, effort, workspace, skills, and initial prompt. Communicates peer-to-peer via send_message and does not auto-report.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title": map[string]any{
						"type":        "string",
						"description": "Optional display title for the new top-level thread.",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "Optional initial prompt to deliver once the ACP session starts.",
					},
					"harness": map[string]any{
						"type":        "string",
						"description": "Optional ACP harness id (agy, claude, codex, grok, vibe). Defaults to caller's harness.",
					},
					"accountId": map[string]any{
						"type":        "string",
						"description": "Optional account id or label (from get_app_state harnesses/models) to launch under. Defaults to the harness's active account.",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model id for the new session (see per-account models in get_app_state).",
					},
					"effort": map[string]any{
						"type":        "string",
						"description": "Optional reasoning effort level (e.g. low, medium, high, xhigh, max).",
					},
					"workspaceId": map[string]any{
						"type":        "string",
						"description": "Optional target workspaceId. Defaults to caller's workspace.",
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional working directory inside the target workspace.",
					},
					"skills": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional Apex Agent skill names to invoke at session start (e.g. [\"main\"]).",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSpawnSubagent,
			Description: "Spawn a cross-ACP child subagent thread nested under the caller on any ACP harness (agy, claude, codex, grok, vibe), send the task brief, and automatically report completion back to the caller.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"brief": map[string]any{
						"type":        "string",
						"description": "Task assignment brief sent to the subagent via session/prompt.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional display title for the subagent thread.",
					},
					"role": map[string]any{
						"type":        "string",
						"description": "Optional short role label (e.g. \"reviewer\", \"researcher\").",
					},
					"harness": map[string]any{
						"type":        "string",
						"description": "Target ACP harness id (agy, claude, codex, grok, vibe). Defaults to caller's harness.",
					},
					"accountId": map[string]any{
						"type":        "string",
						"description": "Optional account id or label (from get_app_state harnesses/models) for the target harness.",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model id for the subagent session (see per-account models in get_app_state).",
					},
					"effort": map[string]any{
						"type":        "string",
						"description": "Optional reasoning effort level.",
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional working directory inside the caller's workspace.",
					},
					"skills": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional skill names prepended to the brief.",
					},
				},
				"required":             []string{"brief"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSpawnInternalSubagent,
			Description: "Spawn a same-harness internal child subagent nested under the caller (locked to the caller's current ACP harness), send the task brief, and automatically report completion back to the caller.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"brief": map[string]any{
						"type":        "string",
						"description": "Task assignment brief sent to the internal subagent via session/prompt.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional display title for the subagent thread.",
					},
					"role": map[string]any{
						"type":        "string",
						"description": "Optional short role label (e.g. \"researcher\", \"verifier\").",
					},
					"accountId": map[string]any{
						"type":        "string",
						"description": "Optional account id or label on the same harness (from get_app_state harnesses/models).",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model id on the same harness (see per-account models in get_app_state).",
					},
					"effort": map[string]any{
						"type":        "string",
						"description": "Optional reasoning effort level.",
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional working directory inside the caller's workspace.",
					},
					"skills": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional skill names prepended to the brief.",
					},
				},
				"required":             []string{"brief"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolDelegateWorker,
			Description: "Spawn an isolated apex worker git worktree and child ACP thread nested under the caller, send the task brief, and automatically report completion back to the caller.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"slug": map[string]any{
						"type":        "string",
						"description": "Kebab-case worker slug (e.g. \"oauth-middleware\").",
					},
					"brief": map[string]any{
						"type":        "string",
						"description": "Task assignment brief sent to the worker via session/prompt.",
					},
					"harness": map[string]any{
						"type":        "string",
						"description": "Optional ACP harness id (agy, claude, codex, grok, vibe).",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional display title for the worker thread.",
					},
					"repoPath": map[string]any{
						"type":        "string",
						"description": "Optional absolute git repository path within the caller's workspace.",
					},
					"base": map[string]any{
						"type":        "string",
						"description": "Optional base branch name (defaults to the repo's current branch).",
					},
					"item": map[string]any{
						"type":        "string",
						"description": "Optional ledger item id or agent/id.",
					},
					"skills": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional skill names recorded in the worker manifest.",
					},
					"sparseProfile": map[string]any{
						"type":        "string",
						"description": "Optional .apex/config.json worktrees.sparseProfiles name for a sparse checkout.",
					},
				},
				"required":             []string{"slug", "brief"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolWorkerStatus,
			Description: "Inspect the live ACP run state, git worktree ahead/dirty counts, and latest output of the caller's delegated workers.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workerId": map[string]any{
						"type":        "string",
						"description": "Optional workerId (e.g. \"001\") or child threadId filter.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolGetAppState,
			Description: "Read ApexCode's live configuration and state: UI preferences (theme, fontSize, uiScale, sidebars, acpPrefs), workspaces, open windows, global MCP servers (secrets redacted), and installed harnesses.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolConfigureSettings,
			Description: "Update ApexCode UI preferences (theme, fontSize, uiScale, showSystemLogs, defaultHarness, leftSidebarCollapsed, rightSidebarCollapsed, sidebarPlacement, acpPrefs). Only provided fields are modified; changes persist and broadcast immediately.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"theme": map[string]any{
						"type": "string",
						"enum": []string{
							"dark-tui",
							"midnight-black",
							"high-contrast",
							"tokyo-night",
							"gruvbox-dark",
							"nord",
							"catppuccin-mocha",
							"light-tui",
							"solarized-light",
						},
						"description": "UI theme.",
					},
					"fontSize": map[string]any{
						"type":        "integer",
						"description": "Monospace font size in px (11-18).",
					},
					"uiScale": map[string]any{
						"type":        "number",
						"description": "Native WebView zoom scale (0.75-2.5, e.g. 1.0 = 100%).",
					},
					"showSystemLogs": map[string]any{
						"type":        "boolean",
						"description": "Show internal system log notices in chat scrollback.",
					},
					"defaultHarness": map[string]any{
						"type":        "string",
						"description": "Default ACP harness id (agy, claude, codex, grok, vibe).",
					},
					"leftSidebarCollapsed": map[string]any{
						"type":        "boolean",
						"description": "false pins the left sidebar open; true auto-collapses it.",
					},
					"rightSidebarCollapsed": map[string]any{
						"type":        "boolean",
						"description": "false pins the right sidebar open; true auto-collapses it.",
					},
					"sidebarPlacement": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"workspaces": map[string]any{"type": "string", "enum": []string{"left", "right"}},
							"threads":    map[string]any{"type": "string", "enum": []string{"left", "right"}},
							"apex":       map[string]any{"type": "string", "enum": []string{"left", "right"}},
							"windows":    map[string]any{"type": "string", "enum": []string{"left", "right"}},
						},
						"additionalProperties": false,
					},
					"acpPrefs": map[string]any{
						"type":        "object",
						"description": "Per-harness defaults merged by harness id (defaultModel, defaultEffort, showThoughts, autoExpandTools).",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolManageAppWindow,
			Description: "Control ApexCode windows, workspace focus, or queue a clean detached app restart (spawn_secondary, focus_window, close_window, detach_thread, redock_thread, set_active_workspace, restart). Cannot self-prompt or close the main window.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"spawn_secondary", "focus_window", "close_window", "detach_thread", "redock_thread", "set_active_workspace", "restart"},
						"description": "Window, workspace, or app lifecycle action to perform.",
					},
					"windowId": map[string]any{
						"type":        "string",
						"description": "Target window id (for focus_window, close_window).",
					},
					"threadId": map[string]any{
						"type":        "string",
						"description": "Target thread id (for detach_thread, redock_thread).",
					},
					"workspaceId": map[string]any{
						"type":        "string",
						"description": "Target workspace id (for set_active_workspace).",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional window title (for spawn_secondary).",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Optional reason for restarting ApexCode (for restart).",
					},
					"delayMs": map[string]any{
						"type":        "integer",
						"description": "Optional delay in milliseconds before quitting so the MCP response returns cleanly first (for restart, default 1200).",
					},
				},
				"required":             []string{"action"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolManageMCPServers,
			Description: "List, save (create/update), toggle, or delete ApexCode global MCP servers injected into all ACP sessions (stdio, http, or sse). Env and header secret values are redacted in responses.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"list", "save", "toggle", "delete"},
						"description": "Operation to perform.",
					},
					"id": map[string]any{
						"type":        "string",
						"description": "Server id (required for toggle/delete; optional for save to update an existing server).",
					},
					"name": map[string]any{
						"type":        "string",
						"description": "Unique server name (required for save; \"apexcode\" is reserved).",
					},
					"transport": map[string]any{
						"type":        "string",
						"enum":        []string{"stdio", "http", "sse"},
						"description": "MCP transport type (for save).",
					},
					"enabled": map[string]any{
						"type":        "boolean",
						"description": "Enable or disable the server (defaults to true on save; required for toggle).",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "Executable command (for stdio save).",
					},
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Command arguments (for stdio save).",
					},
					"env": map[string]any{
						"type":        "object",
						"description": "Environment variable map (for stdio save).",
					},
					"url": map[string]any{
						"type":        "string",
						"description": "http:// or https:// endpoint URL (for http/sse save).",
					},
					"headers": map[string]any{
						"type":        "object",
						"description": "HTTP headers map (for http/sse save).",
					},
				},
				"required":             []string{"action"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolReadApexCodeGuide,
			Description: "Passive internal guide tool: read documentation explaining ApexCode's architecture, state files, settings, windows, global MCP servers, cross-ACP communication, and keyboard shortcuts.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic": map[string]any{
						"type":        "string",
						"enum":        []string{"all", "overview", "architecture", "settings", "windows", "mcp", "comms", "shortcuts"},
						"description": "Optional topic section to read (default \"all\").",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolOpenFile,
			Description: "Open a local file (text/code, image, PDF) or directory in an ApexCode File Browser tab so the user can view it directly.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "File or directory path (absolute, ~, or relative to your thread's working directory).",
					},
					"mode": map[string]any{
						"type":        "string",
						"enum":        []string{"tab", "split"},
						"description": "Where to open the tab: \"tab\" (default, in the active pane) or \"split\" (side-by-side split pane).",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional custom label for the opened tab.",
					},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
		},
	}
}

func objectSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(typ, desc string, enum ...string) map[string]any {
	p := map[string]any{"type": typ, "description": desc}
	if len(enum) > 0 {
		p["enum"] = enum
	}
	return p
}

func stringArray(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

func orchestrationToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{ToolDelegateTask, "Delegate a task to a child agent, in the shared workspace or an isolated git worktree. Async mode returns at once and reports back on completion; wait mode blocks up to 45s for the result.", objectSchema(map[string]any{
			"task":          prop("string", "The task brief."),
			"role":          prop("string", "Optional short role label."),
			"harness":       prop("string", "Optional ACP harness id (agy, claude, codex, grok, vibe)."),
			"model":         prop("string", "Optional model id."),
			"effort":        prop("string", "Optional reasoning effort level."),
			"isolation":     prop("string", "Default \"shared\".", "shared", "worktree"),
			"sparseProfile": prop("string", "Sparse-checkout profile (worktree only)."),
			"mode":          prop("string", "Default \"async\".", "async", "wait"),
			"timeoutMs":     prop("integer", "Wait-mode timeout, default 30000, capped at 45000."),
			"title":         prop("string", "Optional child thread title."),
			"slug":          prop("string", "Worker slug (worktree only; derived from title or task)."),
			"base":          prop("string", "Base branch (worktree only)."),
			"item":          prop("string", "Ledger item id (worktree only)."),
			"skills":        stringArray("Optional skill names."),
		}, "task")},
		{ToolTaskStatus, "Inspect a task you delegated: work state, latest summary, branch and worktree.", objectSchema(map[string]any{
			"taskId": prop("string", "Task id returned by delegate_task."),
		}, "taskId")},
		{ToolTaskCancel, "Stop a task you delegated.", objectSchema(map[string]any{
			"taskId": prop("string", "Task id returned by delegate_task."),
			"reason": prop("string", "Optional reason."),
		}, "taskId")},
		{ToolSettleThread, "Stop another thread and (by default) archive it; the transcript is kept.", objectSchema(map[string]any{
			"threadId": prop("string", "Thread to settle (not your own)."),
			"archive":  prop("boolean", "Archive after stopping (default true)."),
		}, "threadId")},
		{ToolHandoffThread, "Continue a thread's work in a new thread, optionally in another environment's workspace.", objectSchema(map[string]any{
			"threadId":  prop("string", "Source thread (default: yours)."),
			"targetEnv": prop("string", "\"local\", an environment target, or a workspace name or id (default: the source's workspace)."),
			"summary":   prop("string", "What the continuation needs to know."),
			"harness":   prop("string", "Optional ACP harness id."),
			"model":     prop("string", "Optional model id."),
			"effort":    prop("string", "Optional reasoning effort level."),
		})},
	}
}

func parityToolDefinitions() []toolDefinition {
	delivery := prop("string", "Return only the path to a temporary file.", "file")
	delivery["default"] = "file"
	return []toolDefinition{
		{ToolLinkPullRequest, "Link one or more pull requests to your thread.", objectSchema(map[string]any{
			"url":  prop("string", "Pull request URL."),
			"urls": stringArray("Several pull request URLs."),
		})},
		{ToolWatchPullRequest, "Watch or unwatch a pull request.", objectSchema(map[string]any{
			"url":   prop("string", "Pull request URL."),
			"watch": prop("boolean", "false stops watching (default true)."),
		}, "url")},
		{ToolCILogs, "Read the logs of a CI run.", objectSchema(map[string]any{
			"repo":     prop("string", "Repository."),
			"runId":    prop("string", "CI run id."),
			"maxBytes": prop("integer", "Log size cap."),
		}, "runId")},
		{ToolCIRerun, "Rerun a CI run.", objectSchema(map[string]any{
			"repo":       prop("string", "Repository."),
			"runId":      prop("string", "CI run id."),
			"failedOnly": prop("boolean", "Rerun only failed jobs."),
		}, "runId")},
		{ToolScheduleTask, "Create, list, pause, resume or delete non-blocking background timers and cron schedules. Returns immediately so the thread stays idle and interactive; ApexCode wakes the thread in the background when due. Always prefer this over built-in blocking schedule/sleep tools.", objectSchema(map[string]any{
			"action":          prop("string", "Operation.", "create", "list", "pause", "resume", "delete"),
			"id":              prop("string", "Schedule id (pause, resume, delete)."),
			"title":           prop("string", "Schedule title."),
			"prompt":          prop("string", "Prompt to run when due."),
			"durationSeconds": prop("integer", "One-shot delay in seconds from now (alternative to runAt or cronExpression)."),
			"cronExpression":  prop("string", "Recurring cron schedule."),
			"runAt":           prop("string", "One-time RFC3339 run time."),
			"maxIterations":   prop("integer", "Stop after this many runs."),
			"exactTiming":     prop("boolean", "Disable timing jitter."),
		}, "action")},
		{ToolHTMLPreview, "Create an HTML preview from inline HTML or a file.", objectSchema(map[string]any{
			"title":    prop("string", "Preview title."),
			"html":     prop("string", "Inline HTML."),
			"filePath": prop("string", "HTML file path."),
			"width":    prop("integer", "Viewport width."),
			"height":   prop("integer", "Viewport height."),
		})},
		{ToolHTMLRender, "Show a created HTML preview to the user.", objectSchema(map[string]any{
			"previewId": prop("string", "Id returned by html_preview."),
		}, "previewId")},
		{ToolRequestSecret, "Ask the user for a secret. On approval, this tool returns only the path to a temporary file " +
			"(POSIX mode 0600, protected permissions on Windows), never the secret value. " +
			"The file expires 15 minutes from creation, or earlier on session end or app shutdown. " +
			"Pass the path to the program. Never read, print or copy the contents. Do not bypass restrictions or expose the secret in model context. " +
			"Codex Windows sandbox commands running as separate sandbox accounts cannot read the file. Commands running as the operator may still have access. " +
			"If access is denied, ask the operator to perform the step or use a separately configured named vault credential through permitted vault tools where available.", objectSchema(map[string]any{
			"label":      prop("string", "Short label."),
			"prompt":     prop("string", "Why it is needed."),
			"delivery":   delivery,
			"timeoutSec": prop("integer", "Seconds to wait for approval."),
		}, "label")},
	}
}

func backgroundCommandToolDefinitions() []toolDefinition {
	bounded := func(desc string, lo, hi int) map[string]any {
		p := prop("integer", desc)
		p["minimum"] = lo
		if hi > 0 {
			p["maximum"] = hi
		}
		return p
	}
	id := prop("string", "Command id returned by run_background_command.")
	return []toolDefinition{
		{ToolRunBackgroundCommand, "Start a long-running shell command (build, test suite, server, watcher) in the background and return immediately. " +
			"End your turn instead of polling: ApexCode wakes you with the exit code and output tail when it finishes. " +
			"The whole process tree ends when the shell exits or is stopped, so run servers in the foreground of the command and do not daemonize them. " +
			"Runs in PowerShell on Windows, /bin/sh elsewhere. Not available to sandboxed, non-local or remote-hosted threads.", objectSchema(map[string]any{
			"command":         prop("string", "Shell command to run."),
			"cwd":             prop("string", "Working directory (default: your thread's cwd)."),
			"label":           prop("string", "Optional short label."),
			"timeoutSeconds":  bounded("Kill the command after this many seconds; 0 (default) = no timeout, max 86400.", 0, 86400),
			"notifyOnExit":    prop("boolean", "Wake you when the command finishes (default true)."),
			"notifyOnPattern": prop("string", "RE2 regex; wakes you once on the first matching stdout or stderr line (e.g. a server's ready message)."),
		}, "command")},
		{ToolBgCommandStatus, "Inspect your background commands: status, exit code, duration and output tail. " +
			"Statuses: running, exited (exit code 0), failed (non-zero), stopped (by bg_command_stop), timed_out. " +
			"Omit id to list your own commands. Do not poll while waiting; end your turn and ApexCode wakes you.", objectSchema(map[string]any{
			"id":        prop("string", "Command id; omit to list all of your commands."),
			"tailLines": bounded("Output lines to include per command (default 20).", 0, 0),
		})},
		{ToolBgCommandOutput, "Read a slice of a background command's combined stdout and stderr log. " +
			"Page forward by passing the returned nextOffsetBytes as offsetBytes, or use tailLines for the end of the log. " +
			"offsetBytes and tailLines are mutually exclusive.", objectSchema(map[string]any{
			"id":          id,
			"offsetBytes": bounded("Byte offset to read from (default 0). Not with tailLines.", 0, 0),
			"maxBytes":    bounded("Most bytes to return (default 32768, cap 262144).", 1, 262144),
			"tailLines":   bounded("Return the last N lines. Not with offsetBytes.", 0, 0),
		}, "id")},
		{ToolBgCommandStop, "Stop a background command and its whole process tree. Stopping suppresses the exit wake-up.", objectSchema(map[string]any{
			"id":    id,
			"force": prop("boolean", "Skip the graceful termination period."),
		}, "id")},
	}
}

func fleetSyncBranchToolDefinition() toolDefinition {
	return toolDefinition{
		Name:        ToolFleetSyncBranch,
		Description: "Transfer a branch between a local repository and a paired host's default repository into a quarantine ref. No checkout or merge. Operator or orchestrator only.",
		InputSchema: objectSchema(map[string]any{
			"direction": prop("string", "Push to the host or fetch from the host.", "push", "fetch"),
			"hostId":    prop("string", "Paired host ID."),
			"repoPath":  prop("string", "Absolute local repository root within the caller's workspace."),
			"branch":    prop("string", "Explicit short branch name, e.g. feature/fix."),
		}, "direction", "hostId", "repoPath", "branch"),
	}
}

func fleetWorkloadClassProperty() map[string]any {
	return prop("string", "Optional workload class for auto placement. linux_dev can fall back to local Windows. linux_only requires Linux.",
		"linux_dev", "linux_only", "cpu_heavy", "ram_heavy", "gpu_cuda", "general", "windows_only")
}

func fleetSelectHostToolDefinition() toolDefinition {
	return toolDefinition{
		Name:        ToolFleetSelectHost,
		Description: "Read-only. Deterministically select the best local or paired host for a workload class and hardware constraints. Does not create a swarm or reserve slots.",
		InputSchema: objectSchema(map[string]any{
			"workloadClass":      fleetWorkloadClassProperty(),
			"requiredHarness":    prop("string", "Optional required ready harness id (claude, agy, codex, grok, vibe)."),
			"minRamFreeGb":       prop("number", "Optional minimum free RAM in GiB (non-negative)."),
			"minVramFreeMb":      prop("integer", "Optional minimum free GPU VRAM in MiB (non-negative)."),
			"requiredTags":       stringArray("Optional tags the host must carry."),
			"preferredTags":      stringArray("Optional tie-breaking preferred tags."),
			"excludeHostIds":     stringArray("Optional host IDs to exclude."),
			"allowLocalFallback": prop("boolean", "Allow local fallback when no host has open slots and all hard requirements are met. Defaults to false for linux_only and true otherwise. linux_only always requires Linux."),
		}),
	}
}

func swarmQuotaToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        ToolSwarmStart,
			Description: "Create and start a persistent elastic cross-ACP swarm hosted by apex-swarmd (linked to the caller thread). Denied for delegated workers.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":            map[string]any{"type": "string", "description": "Short title for the swarm."},
					"repoPaths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional repository paths managed by the swarm."},
					"preferredHarness": map[string]any{"type": "string", "description": "Optional preferred harness (claude, agy, codex, grok, vibe)."},
					"hostPolicy":       map[string]any{"type": "string", "enum": []string{"local", "auto"}, "description": "Optional host placement policy: \"local\" (default) or \"auto\" (fleet scheduler)."},
					"workloadClass":    fleetWorkloadClassProperty(),
					"syncBranch":       prop("boolean", "For auto placement with one local repository, push the current branch into quarantine before a remote start. Operator or orchestrator only. Defaults to false."),
				},
				"required":             []string{"title"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSwarmRequest,
			Description: "Submit a feature request to an existing persistent swarm. Denied for delegated workers.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"swarmId":          map[string]any{"type": "string", "description": "Target swarm id."},
					"prompt":           map[string]any{"type": "string", "description": "Feature request prompt."},
					"title":            map[string]any{"type": "string", "description": "Optional short feature title."},
					"repoPath":         map[string]any{"type": "string", "description": "Optional target repository path."},
					"tier":             map[string]any{"type": "string", "description": "Optional capability tier (fast, standard, deep, audit, security)."},
					"preferredHarness": map[string]any{"type": "string", "description": "Optional preferred harness."},
				},
				"required":             []string{"swarmId", "prompt"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSwarmStatus,
			Description: "Inspect one persistent swarm (by swarmId) or list all in {swarms}. Includes pending and recent hardware requests. Compact by default.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"swarmId":       map[string]any{"type": "string", "description": "Optional swarm id."},
					"compact":       map[string]any{"type": "boolean", "description": "Summarize active work without prompts (default true). Set false for details and telemetry."},
					"includePosts":  map[string]any{"type": "boolean", "description": "Include recent board previews (default false). Use swarm_read for complete posts."},
					"includeKilled": map[string]any{"type": "boolean", "description": "Include killed members (default false)."},
					"postLimit":     map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": "Recent posts per swarm when includePosts is true (default 5, maximum 50)."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSwarmPost,
			Description: "Post a message to a persistent swarm board.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"swarmId": map[string]any{"type": "string", "description": "Target swarm id."},
					"text":    map[string]any{"type": "string", "description": "Message text."},
					"channel": map[string]any{"type": "string", "description": "Optional board channel."},
				},
				"required":             []string{"swarmId", "text"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSwarmRead,
			Description: "Read messages from a persistent swarm board. Returns {posts, count}.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"swarmId": map[string]any{"type": "string", "description": "Target swarm id."},
					"since":   map[string]any{"type": "integer", "description": "Return posts with seq > since."},
					"limit":   map[string]any{"type": "integer", "description": "Max posts to return."},
					"seqs":    map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Exact sequence numbers to fetch."},
				},
				"required":             []string{"swarmId"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolSwarmConclude,
			Description: "Explicitly conclude a persistent swarm while preserving board history and reflections. Denied for delegated workers.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"swarmId":      map[string]any{"type": "string", "description": "Target swarm id."},
					"reflectionId": map[string]any{"type": "string", "description": "Optional sign-off reflection id."},
				},
				"required":             []string{"swarmId"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolQuotaStatus,
			Description: "Return cross-provider usage limits, headroom, windows, and active rate-limit cooldowns.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolQuotaSelect,
			Description: "Select the best available provider/account/model candidate for a capability tier using live quota headroom.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tier":             map[string]any{"type": "string", "description": "Capability tier (fast, standard, deep, audit, security)."},
					"effort":           map[string]any{"type": "string", "description": "Optional effort override."},
					"preferredHarness": map[string]any{"type": "string", "description": "Optional preferred harness."},
					"excludeHarnesses": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional harnesses to exclude."},
					"requireHealthy":   map[string]any{"type": "boolean", "description": "Require healthy status (no constrained/throttled fallback)."},
				},
				"required":             []string{"tier"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolReflectionList,
			Description: "List stored sign-off reflections filtered by repoPath, status, or swarmId.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repoPath": map[string]any{"type": "string", "description": "Optional repository path."},
					"status":   map[string]any{"type": "string", "description": "Optional status filter (pending, consumed, all)."},
					"swarmId":  map[string]any{"type": "string", "description": "Optional swarm id filter."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolReflectionDigest,
			Description: "Build a structured Markdown digest of stored reflections for an improvement cycle.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repoPath": map[string]any{"type": "string", "description": "Optional repository path."},
					"status":   map[string]any{"type": "string", "description": "Optional status filter (pending, consumed, all)."},
					"swarmId":  map[string]any{"type": "string", "description": "Optional swarm id filter."},
				},
				"additionalProperties": false,
			},
		},
	}
}
