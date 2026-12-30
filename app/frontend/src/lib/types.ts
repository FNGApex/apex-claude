export type WindowKind = 'main' | 'secondary' | 'detached' | 'settings';

export interface WindowInfo {
  id: string;
  kind: WindowKind;
  title: string;
  threadId?: string;
}

export interface SettingsNavigateEvent {
  tab: string;
}

export interface MainPaneRequest {
  kind: 'ledger' | 'worker-diff';
  repoPath: string;
  agent?: string;
  itemId?: number;
  workerId?: string;
  mode?: 'active' | 'split';
  label?: string;
}

export type RedockReason = 'redock' | 'closed' | 'terminated' | 'archived';

export interface RedockEvent {
  threadId: string;
  windowId: string;
  reason: RedockReason;
}

/**
 * Mirrors `apex where --json` keys from the Go backend (`apex/app/internal/shell.WorkspaceInfo`).
 */
export interface WorkspaceInfo {
  root: string;
  layout: string;
  state: string;
  skills: string;
  framing: string;
  workers?: string;
  workersEnabled: boolean;
  live: string;
  git: string;
  tiers: string;
  config?: string;
  offloaded?: boolean;
  environment?: string;
}

export type WindowRoute =
  | { kind: 'main'; id: 'main' }
  | { kind: 'secondary'; id: string }
  | { kind: 'detached'; id: string; threadId: string }
  | { kind: 'settings'; id: string; tab?: string };

// --- CP2: Workspaces ---

export type WorkspaceKind = 'single-repo' | 'multi-repo' | 'directory';

export interface WorkspaceRepoInfo {
  path: string;
  name: string;
  branch: string;
}

export interface Workspace {
  id: string;
  name: string;
  roots: string[];
  kind: WorkspaceKind;
  pinned: boolean;
  repos: WorkspaceRepoInfo[];
  configPath?: string;
  stateDir?: string;
  offloaded?: boolean;
  envTarget?: string;
  envSummary?: string;
  sandboxMode?: string;
  hasApex?: boolean;
}

// --- Static Per-Repo Config, Guided Onboarding & Offloading (Item 112) ---

export type ProjectWorkflowMode = '' | 'apexcode' | 't3' | 'mono-harness' | 'multi-harness' | 'multi-agent';
export type ProjectEnvTarget = '' | 'local' | 'wsl' | 'tart' | 'vm' | 'remote';
export type HostKeyPolicy = '' | 'accept-new' | 'strict' | 'pinned';
export type SandboxMode = '' | 'off' | 'workspace' | 'strict';
export type SandboxNetworkPolicy = '' | 'allow' | 'loopback' | 'deny';
export type HelperMode = '' | 'auto' | 'required' | 'off';
export type ProjectSourceMode = 'existing' | 'clone' | 'new';
export type ProjectStateMode = 'local' | 'offloaded' | 'keep';
export type RelocateMode = 'move' | 'copy' | 'relink';

export interface ProjectSandboxConfig {
  mode?: SandboxMode;
  network?: SandboxNetworkPolicy;
  readOnlyPaths?: string[];
  writablePaths?: string[];
  denyPaths?: string[];
  scrubEnv?: boolean;
  allowFallback?: boolean;
}

export interface SandboxCapabilities {
  os: string;
  arch: string;
  backend: string; // 'seatbelt' | 'bwrap' | 'process-isolation' | 'none'
  available: boolean;
  networkIsolation: boolean;
  fsReadOnlyEnforced: boolean;
  detail: string;
}

export interface BundledHelperBinary {
  os: string;
  arch: string;
  filename: string;
  path?: string;
  sha256: string;
  sizeBytes: number;
  verified: boolean;
}

export interface HelperBundleInfo {
  available: boolean;
  dir?: string;
  version?: string;
  protocolVersion?: number;
  binaries: BundledHelperBinary[];
  error?: string;
}

export interface HelperBootstrapResult {
  workspaceId?: string;
  target: string;
  helperPath: string;
  os: string;
  arch: string;
  version: string;
  protocolVersion: number;
  sha256: string;
  uploaded: boolean;
  verified: boolean;
  sandboxCaps?: SandboxCapabilities;
  detail: string;
}

export interface ProjectMeta {
  name?: string;
  description?: string;
  workflow?: ProjectWorkflowMode;
  tags?: string[];
}

export interface ProjectDirectoriesConfig {
  projectDir?: string;
  stateDir?: string;
  workersDir?: string;
  skillsDir?: string;
}

export interface ProjectDefaultsConfig {
  harness?: string;
  model?: string;
  effort?: string;
  tiers?: Record<string, string>;
}

export interface ProjectEnvironmentConfig {
  target?: ProjectEnvTarget;
  distro?: string;
  vmName?: string;
  host?: string;
  user?: string;
  port?: number;
  workDir?: string;
  mounts?: string[];
  credentialId?: string;
  hostKeyPolicy?: HostKeyPolicy;
  knownHostsPath?: string;
  hostFingerprint?: string;
  forwardMcp?: boolean;
  autoStart?: boolean;
  headless?: boolean;
  envAllowlist?: string[];
  metadata?: Record<string, string>;
  sandbox?: ProjectSandboxConfig;
  helperMode?: HelperMode;
  helperPath?: string;
  remoteDaemonAddr?: string;
  remoteTlsCaCert?: string;
}

// --- Project Environments: WSL, Tart, VM / Remote (Item 113) ---

export type EnvironmentState =
  | 'unknown'
  | 'stopped'
  | 'starting'
  | 'running'
  | 'stopping'
  | 'ready'
  | 'error'
  | 'unavailable';

export interface EnvironmentMountSpec {
  raw: string;
  hostPath: string;
  guestPath: string;
  readOnly: boolean;
  tag?: string;
}

export interface EnvironmentStatus {
  workspaceId?: string;
  repoRoot: string;
  target: ProjectEnvTarget | string;
  state: EnvironmentState;
  summary: string;
  detail?: string;
  error?: string;
  hostOs: string;
  supportedOnHost: boolean;
  guestIp?: string;
  guestWorkDir?: string;
  distro?: string;
  vmName?: string;
  host?: string;
  user?: string;
  port?: number;
  credentialId?: string;
  credentialBound?: boolean;
  hostKeyPolicy?: string;
  forwardMcp: boolean;
  mounts?: EnvironmentMountSpec[];
  canStart: boolean;
  canStop: boolean;
  canAttach: boolean;
  checkedAt: string;
  sandboxMode?: string;
  sandboxNetwork?: string;
  sandboxBackend?: string;
  helperMode?: string;
  helperInstalled?: boolean;
  helperVersion?: string;
  helperPath?: string;
}

export interface WSLDistroInfo {
  name: string;
  state: string;
  version: string;
  default: boolean;
}

export interface TartVMInfo {
  name: string;
  source?: string;
  state: string;
  ip?: string;
  diskGb?: number;
}

export interface EnvironmentDiscovery {
  hostOs: string;
  wslAvailable: boolean;
  wslDistros: WSLDistroInfo[];
  tartAvailable: boolean;
  tartVms: TartVMInfo[];
  sshAvailable: boolean;
}

export interface EnvironmentProbeResult {
  status: EnvironmentStatus;
  reachable: boolean;
  guestOs?: string;
  guestWorkDirOk: boolean;
  gitBranch?: string;
  availableAgents: string[];
  warnings?: string[];
  error?: string;
  helperInstalled?: boolean;
  helperVersion?: string;
  helperPath?: string;
  sandboxCaps?: SandboxCapabilities;
}

export interface EnvAttachResult {
  launched: boolean;
  command: string;
  detail: string;
}

export interface EnvPathMapResult {
  inputPath: string;
  mappedPath: string;
  direction: string;
  matched: boolean;
  envTarget: string;
}

export interface EnvGitStatusEntry {
  path: string;
  status: string;
}

export interface EnvGitStatus {
  branch: string;
  guestDir: string;
  files: EnvGitStatusEntry[];
  diff: string;
  truncated: boolean;
}

export interface ProjectConfig {
  version: number;
  project?: ProjectMeta;
  directories?: ProjectDirectoriesConfig;
  defaults?: ProjectDefaultsConfig;
  environment?: ProjectEnvironmentConfig;
}

export interface ProjectInspection {
  path: string;
  root: string;
  name: string;
  isGit: boolean;
  branch: string;
  layout: string;
  hasApex: boolean;
  agents: string[];
  hasConfig: boolean;
  configPath?: string;
  configError?: string;
  config?: ProjectConfig;
  resolvedStateDir: string;
  resolvedWorkersDir: string;
  resolvedSkillsDir: string;
  offloaded: boolean;
  alreadyRegisteredId?: string;
  suggestedOffloadDir?: string;
  defaultProjectsDir: string;
  defaultOffloadRoot?: string;
}

export interface OnboardProjectRequest {
  source: ProjectSourceMode;
  path?: string;
  parentDir?: string;
  cloneUrl?: string;
  name?: string;
  initGit?: boolean;
  stateMode: ProjectStateMode;
  offloadStateDir?: string;
  offloadWorkersDir?: string;
  skillsDir?: string;
  rootConfigFile?: boolean;
  migrateExistingState?: boolean;
  writeConfig: boolean;
  workflow?: ProjectWorkflowMode;
  defaultHarness?: string;
  defaultModel?: string;
  defaultEffort?: string;
  tiers?: Record<string, string>;
  environment?: ProjectEnvironmentConfig;
  description?: string;
  tags?: string[];
}

export interface OnboardProjectResult {
  workspace: Workspace;
  root: string;
  configPath?: string;
  resolvedStateDir: string;
  offloaded: boolean;
  migratedFiles?: number;
  needsApexInit: boolean;
  apexInitPrompt: string;
}

export interface RelocateWorkspaceRequest {
  workspaceId: string;
  targetDir: string;
  targetIsParent?: boolean;
  mode?: RelocateMode;
  updateConfig?: boolean;
}

export interface RelocateWorkspaceResult {
  workspace: Workspace;
  oldRoot: string;
  newRoot: string;
  mode: RelocateMode;
  moved: boolean;
  updatedThreads: number;
}

export interface ProjectConfigSnapshot {
  root: string;
  exists: boolean;
  configPath?: string;
  useRootFile: boolean;
  config: ProjectConfig;
  resolvedStateDir: string;
  resolvedWorkersDir: string;
  resolvedSkillsDir: string;
  offloaded: boolean;
  error?: string;
}

export interface SaveProjectConfigRequest {
  repoPath: string;
  config: ProjectConfig;
  useRootFile?: boolean;
}

export interface OffloadApexStateRequest {
  repoPath: string;
  targetStateDir: string;
  targetWorkersDir?: string;
  copyOnly?: boolean;
  useRootFile?: boolean;
}

export interface OffloadApexStateResult {
  root: string;
  configPath: string;
  oldStateDir: string;
  newStateDir: string;
  oldWorkersDir?: string;
  newWorkersDir?: string;
  copiedFiles: number;
  copyOnly: boolean;
  offloaded: boolean;
}

export interface AddWorkspaceRequest {
  name?: string;
  roots: string[];
}

export interface CloneWorkspaceRequest {
  url: string;
  parentDir?: string;
  name?: string;
}

// --- CP1 + CP2: Multi-thread ACP types ---

export type RunState =
  | 'stopped'
  | 'starting'
  | 'idle'
  | 'running'
  | 'waiting-permission'
  | 'error';

export type ToolCallStatus = 'pending' | 'in_progress' | 'completed' | 'failed';

export type PermissionOptionKind =
  | 'allow_once'
  | 'allow_always'
  | 'reject_once'
  | 'reject_always';

export type PermissionOutcome = 'selected' | 'cancelled';

export type StopReason =
  | 'end_turn'
  | 'max_tokens'
  | 'max_turn_requests'
  | 'refusal'
  | 'cancelled';

export interface AgentInfo {
  id: string;
  name: string;
  badge: string;
  available: boolean;
  detail?: string;
}

export interface CreateThreadRequest {
  workspaceId: string;
  scratch?: boolean;
  harness?: string;
  accountId?: string;
  model?: string;
  effort?: string;
  title?: string;
  cwd?: string;
  role?: ThreadRole;
}

export interface QuickLaunchOptions {
  harness: string;
  accountId?: string;
  workspaceId: string;
  scratch?: boolean;
  model?: string;
  effort?: string;
  initialPrompt?: string;
  swarm?: boolean;
  hostPolicy?: SwarmHostPolicy;
  workloadClass?: WorkloadClass | '';
}

export type ThreadRole = 'orchestrator' | 'worker' | string;

export type A2ADirection = 'incoming' | 'outgoing';

export type TitleSource = 'default' | 'auto' | 'user';

export interface ThreadInfo extends SwarmSessionFields {
  threadId: string;
  title: string;
  titleSource?: TitleSource;
  workspaceId: string;
  scratch?: boolean;
  harness: string;
  accountId?: string;
  cwd: string;
  branch: string;
  state: RunState;
  archived?: boolean;
  archivedAt?: string;
  sessionId: string;
  model: string;
  effort?: string;
  error: string;
  createdAt: string;
  lastActiveAt?: string;
  parentThreadId?: string;
  workerId?: string;
  workerRepoPath?: string;
  role?: ThreadRole;
  recovering?: boolean;
  crashCount?: number;
  envTarget?: string;
  envSummary?: string;
  guestCwd?: string;
  sandboxMode?: string;
  sandboxBackend?: string;
  /** Open `ask_question` cards waiting for the operator. */
  pendingQuestionCount?: number;
}

export interface ThreadRoster {
  version: number;
  threads: ThreadInfo[];
}

export interface ToolLocation {
  path: string;
  line?: number;
}

export interface ToolContent {
  type: 'text' | 'diff' | 'terminal';
  text?: string;
  path?: string;
  oldText?: string;
  newText?: string;
  terminalId?: string;
}

export interface PlanEntry {
  content: string;
  status: string;
  priority?: string;
}

export interface PermissionOption {
  optionId: string;
  name: string;
  kind: PermissionOptionKind;
}

export interface SessionMode {
  id: string;
  name: string;
  description?: string;
}

export interface ConfigOptionValue {
  value: string;
  name: string;
  description?: string;
  group?: string;
}

export interface ConfigOption {
  id: string;
  name: string;
  description?: string;
  category?: string;
  type: string;
  currentValue: string;
  options?: ConfigOptionValue[];
}

export interface AvailableCommand {
  name: string;
  description?: string;
  hint?: string;
}

export interface FileMatch {
  path: string;
  name: string;
  dir?: string;
  size?: number;
}

export interface PermissionRequest {
  requestId: string;
  toolCallId?: string;
  title: string;
  toolKind?: string;
  rawInput?: unknown;
  content?: ToolContent[];
  locations?: ToolLocation[];
  options: PermissionOption[];
}

export interface PermissionResponse {
  requestId: string;
  optionId?: string;
  outcome: PermissionOutcome;
}

export interface QuestionOption {
  label: string;
  description?: string;
}

/** One question of an agent's `ask_question` call. Every text is agent-written: render it as plain text only. */
export interface AgentQuestion {
  question: string;
  options: QuestionOption[];
  isMultiSelect: boolean;
  allowOther: boolean;
}

/** An open `ask_question` card. */
export interface QuestionRequest {
  requestId: string;
  questions: AgentQuestion[];
  createdAt?: string;
}

/** The answer to the question at the same index: selected option labels and/or free text. */
export interface QuestionAnswer {
  selected: string[];
  other?: string;
}

export interface QuestionResponse {
  requestId: string;
  outcome: 'answered' | 'dismissed';
  answers?: QuestionAnswer[];
}

export type QuestionOutcome = QuestionResponse['outcome'] | 'cancelled';

export type SessionEventKind =
  | 'state'
  | 'user_message'
  | 'steer_read'
  | 'agent_chunk'
  | 'thought_chunk'
  | 'tool_call'
  | 'tool_update'
  | 'plan'
  | 'permission_request'
  | 'permission_resolved'
  | 'question_request'
  | 'question_resolved'
  | 'turn_complete'
  | 'system'
  | 'error'
  | 'clear'
  | 'a2a_message';

export type PromptDeliveryMode = 'soft' | 'hard' | 'interrupt';

export interface QueuedPromptItem {
  id: string;
  text: string;
  files?: string[];
  mode: PromptDeliveryMode;
  queuedAt?: string;
}

export interface SubmitPromptResult {
  delivery: 'sent' | 'queued' | 'steering' | 'interrupting';
  queueId?: string;
  depth: number;
}

export interface ShellCommandResult {
  toolCallId: string;
  cwd: string;
}

export interface ThreadHistoryPage {
  threadId: string;
  events: SessionEvent[];
  hasMore: boolean;
  oldestSeq: number;
  totalCount: number;
}

/**
 * Flat camelCase wire DTO emitted on Wails event `session:event`
 * and carried inside `SessionSnapshot.events`.
 */
export interface SessionEvent {
  seq: number;
  timestamp: string;
  threadId: string;
  sessionId?: string;
  kind: SessionEventKind;

  // state
  state?: RunState;
  harness?: string;
  model?: string;
  effort?: string;
  branch?: string;
  cwd?: string;
  permissionMode?: string;
  availableModes?: SessionMode[];
  configOptions?: ConfigOption[];
  availableCommands?: AvailableCommand[];
  contextUsed?: number;
  contextSize?: number;
  costAmount?: number;
  costCurrency?: string;
  error?: string;
  recovering?: boolean;
  crashCount?: number;
  queuedPrompts?: QueuedPromptItem[];
  activeToolCount?: number;
  queuePaused?: boolean;
  hasEarlierHistory?: boolean;
  envTarget?: string;
  envSummary?: string;
  guestCwd?: string;
  sandboxMode?: string;
  sandboxBackend?: string;

  // user_message | agent_chunk | thought_chunk | steer_read
  text?: string;
  delivery?: PromptDeliveryMode;
  targetSeq?: number;

  // tool_call | tool_update | permission_request
  toolCallId?: string;
  title?: string;
  toolKind?: string;
  status?: ToolCallStatus;
  rawInput?: unknown;
  rawOutput?: unknown;
  content?: ToolContent[];
  locations?: ToolLocation[];

  // plan
  entries?: PlanEntry[];

  // permission_request | permission_resolved
  requestId?: string;
  options?: PermissionOption[];
  optionId?: string;
  outcome?: PermissionOutcome | QuestionOutcome;

  // question_request
  questions?: AgentQuestion[];

  // turn_complete
  stopReason?: StopReason | string;

  // system | error
  message?: string;

  // system swarm HITL metadata
  swarmId?: string;
  swarmFrom?: string;
  swarmKind?: string;
  swarmFeatureId?: string;
  swarmSummary?: string;
  swarmBody?: string;

  // a2a_message (CP5)
  a2aFrom?: string;
  a2aFromThreadId?: string;
  a2aTo?: string;
  a2aToThreadId?: string;
  a2aDirection?: A2ADirection;
  a2aSummary?: string;
  a2aBody?: string;
}

export interface SessionSnapshot extends SwarmSessionFields {
  threadId: string;
  workspaceId: string;
  scratch?: boolean;
  title: string;
  titleSource?: TitleSource;
  sessionId: string;
  state: RunState;
  archived?: boolean;
  harness: string;
  accountId?: string;
  model: string;
  effort?: string;
  branch: string;
  cwd: string;
  permissionMode: string;
  availableModes?: SessionMode[];
  configOptions?: ConfigOption[];
  availableCommands?: AvailableCommand[];
  contextUsed?: number;
  contextSize?: number;
  costAmount?: number;
  costCurrency?: string;
  error: string;
  lastActiveAt?: string;
  lastSeq: number;
  truncated: boolean;
  hasEarlierHistory?: boolean;
  pendingPermissions: PermissionRequest[];
  pendingQuestions?: QuestionRequest[];
  queuedPrompts?: QueuedPromptItem[];
  activeToolCount?: number;
  queuePaused?: boolean;
  events: SessionEvent[];
  parentThreadId?: string;
  workerId?: string;
  workerRepoPath?: string;
  role?: ThreadRole;
  recovering?: boolean;
  crashCount?: number;
  envTarget?: string;
  envSummary?: string;
  guestCwd?: string;
  sandboxMode?: string;
  sandboxBackend?: string;
}

// --- CP4: Inherent Apex Environment (ApexService) ---

export type ApexErrorCode =
  | 'usage'
  | 'not-found'
  | 'transition'
  | 'corrupt'
  | 'conflict'
  | 'env'
  | 'outside-workspace'
  | 'not-git'
  | 'workers-disabled'
  | 'policy';

export interface ParsedApexError {
  code: ApexErrorCode | null;
  message: string;
  raw: string;
}

export type ApexChangedScope = 'ledger' | 'workers' | 'all';

export interface ApexChangedEvent {
  repoPath: string;
  scope: ApexChangedScope;
}

export interface LedgerCounts {
  open: number;
  inProgress: number;
  closed: number;
}

export interface BoardPathClaim {
  coordinator: string;
  item?: string;
  paths: string[];
  updatedAt: string;
  expiresAt: string;
}

export interface BoardPathOverlap {
  coordinatorA: string;
  pathA: string;
  itemA?: string;
  coordinatorB: string;
  pathB: string;
  itemB?: string;
}

export interface BoardMergeEntry {
  id: string;
  coordinator: string;
  branch: string;
  base: string;
  item?: string;
  checkCmd?: string;
  status: string;
  note?: string;
  createdAt: string;
  updatedAt: string;
}

export interface BoardAttentionItem {
  id: string;
  coordinator: string;
  kind: string;
  summary: string;
  item?: string;
  source: string;
  createdAt?: string;
  resolved?: boolean;
  resolution?: string;
}

export interface BoardItem {
  coordinator: string;
  id: number;
  idFormatted: string;
  title: string;
  kind: string;
  status: string;
  created: string;
  closed?: string;
  reason?: string;
  claimedBy?: string;
  claimedUntil?: string;
  claimActive?: boolean;
  path: string;
}

export interface BoardWorkerSummary {
  id: string;
  slug: string;
  branch: string;
  item?: string;
  state: string;
  worktree?: string;
}

export interface BoardCoordinatorCard {
  name: string;
  branch?: string;
  checkout?: string;
  lastActivity?: string;
  openCount: number;
  inProgressCount: number;
  closedCount: number;
  activeItems: BoardItem[];
  liveWorkers: BoardWorkerSummary[];
  ownedPaths: string[];
  openThreads?: string[];
  error?: string;
}

export interface BoardSnapshot {
  repoRoot: string;
  stateDir: string;
  generatedAt: string;
  coordinators: BoardCoordinatorCard[];
  items: BoardItem[];
  needsYou: BoardAttentionItem[];
  ownership: BoardPathClaim[];
  overlaps: BoardPathOverlap[];
  mergeQueue: BoardMergeEntry[];
}

export interface AgentLedger {
  agent: string;
  layout: string;
  dir: string;
  perTicket: boolean;
  concurrent: boolean;
  ticket: string;
  counts: LedgerCounts;
  error?: string;
}

export interface GitPolicyRow {
  key: string;
  value: string;
}

export type WorkerMergePolicy = 'on-request' | 'after-verification' | string;

export interface GitPolicy {
  path: string;
  exists: boolean;
  rows: GitPolicyRow[];
  workerMerge: WorkerMergePolicy;
  conventional: boolean;
  markdown: string;
}

export interface TiersTable {
  heading: string;
  columns: string[];
  rows: string[][];
}

export interface TiersDoc {
  path: string;
  exists: boolean;
  tables: TiersTable[];
  knownTiers: string[];
  markdown: string;
}

export interface ApexRepoOverview {
  root: string;
  name: string;
  isGit: boolean;
  branch: string;
  hasApex: boolean;
  layout: string;
  statePath: string;
  workersEnabled: boolean;
  agents: AgentLedger[];
  gitPolicy: GitPolicy;
  tiers: TiersDoc;
  configPath?: string;
  offloaded?: boolean;
  envTarget?: string;
  config?: ProjectConfig;
  configError?: string;
}

export type LedgerItemKind = 'task' | 'followup';
export type LedgerItemStatus = 'open' | 'in-progress' | 'closed';

export interface LedgerItem {
  id: number;
  title: string;
  kind: LedgerItemKind | string;
  status: LedgerItemStatus | string;
  created: string;
  closed?: string;
  reason?: string;
}

export interface LedgerItemDetail extends LedgerItem {
  agent: string;
  path: string;
  body: string;
}

export interface LedgerItemList {
  root: string;
  agent: string;
  dir: string;
  ticket: string;
  items: LedgerItem[];
  counts: LedgerCounts;
}

export type WorkerState = 'active' | 'merged' | 'removed';
export type WorktreeState = 'ok' | 'missing' | 'drift' | 'branch' | '';

export interface WorkerCounts {
  active: number;
  merged: number;
  removed: number;
}

export interface WorkerInfo {
  id: string;
  slug: string;
  state: WorkerState | string;
  branch: string;
  base: string;
  baseSha: string;
  skills: string[];
  item?: string;
  created: string;
  merged?: string;
  mergedSha?: string;
  removed?: string;
  external: boolean;
  worktreePath: string;
  worktreeState: WorktreeState;
  head: string;
  dirty: number;
  ahead: number;
  behind: number;
  liveError?: string;
}

export interface WorkerListResult {
  root: string;
  enabled: boolean;
  workers: WorkerInfo[];
  counts: WorkerCounts;
}

export interface SpawnWorkerRequest {
  repoPath: string;
  slug: string;
  base?: string;
  skills?: string[];
  item?: string;
}

export type DiffFileStatus = 'A' | 'M' | 'D' | 'R' | 'C' | 'T';

export interface DiffFileStat {
  path: string;
  oldPath?: string;
  status: DiffFileStatus | string;
  additions: number;
  deletions: number;
  binary: boolean;
}

export interface WorkingTreeFile {
  path: string;
  status: string;
}

export interface WorkingTreeDiff {
  files: WorkingTreeFile[];
  diff: string;
  truncated: boolean;
}

export interface WorkerDiff {
  worker: WorkerInfo;
  from: string;
  to: string;
  files: DiffFileStat[];
  diff: string;
  diffBytes: number;
  truncated: boolean;
  filesTruncated: boolean;
  workingTree: WorkingTreeDiff;
}

export interface MergeWorkerRequest {
  repoPath: string;
  id: string;
  message: string;
}

export interface MergeWorkerResult {
  merged: boolean;
  worker?: WorkerInfo;
  mergedSha?: string;
  conflict: boolean;
  conflictFiles: string[];
  policy: GitPolicy;
}

export interface RemoveWorkerRequest {
  repoPath: string;
  id: string;
  force: boolean;
  purge: boolean;
}

export interface PruneWorkersResult {
  removed: string[];
  skipped: string[];
}

export interface SkillSummary {
  name: string;
  ref: string;
  description: string;
  kind: string;
  tags: string[];
  triggers: string[];
  tier?: string;
  inputs: string[];
  outputs: string[];
  verify: string[];
  requires: string[];
  path: string;
  source: string;
  domain: string;
  shadows: string[];
  score?: number;
  issues: string[];
}

export interface SkillDetail extends SkillSummary {
  body: string;
}

export interface SkillListResult {
  skills: SkillSummary[];
  warnings: string[];
}

// --- CP6: Persistence, Resume & Multi-Harness Polish ---

export type UITheme =
  | 'dark-tui'
  | 'midnight-black'
  | 'high-contrast'
  | 'tokyo-night'
  | 'gruvbox-dark'
  | 'nord'
  | 'catppuccin-mocha'
  | 'light-tui'
  | 'solarized-light';

export type SidebarSide = 'left' | 'right';
export type SidebarSectionId = 'workspaces' | 'threads' | 'apex' | 'windows';

export interface SidebarPlacement {
  workspaces: SidebarSide;
  threads: SidebarSide;
  apex: SidebarSide;
  windows: SidebarSide;
}

export interface ACPUIPrefs {
  defaultModel?: string;
  defaultEffort?: string;
  showThoughts?: boolean;
  autoExpandTools?: boolean;
  midRunDelivery?: 'queue' | 'steer';
}

export interface ThreadsUsagePrefs {
  enabled?: boolean;
  show5h?: boolean;
  showWeekly?: boolean;
  harnesses?: string[];
}

export interface UIPrefs {
  theme: UITheme;
  fontSize: number;
  uiScale: number;
  showSystemLogs?: boolean;
  defaultHarness?: string;
  defaultProjectsDir?: string;
  defaultOffloadRoot?: string;
  leftSidebarWidth?: number;
  leftSidebarCollapsed?: boolean;
  rightSidebarCollapsed?: boolean;
  sidebarPlacement?: SidebarPlacement;
  acpPrefs?: Record<string, ACPUIPrefs>;
  usageDisplay?: ThreadsUsagePrefs;
}

export interface UIState {
  activeWorkspaceId: string;
  layoutJson: string;
  windowLayouts?: Record<string, string>;
  prefs: UIPrefs;
}

export type MCPTransport = 'stdio' | 'http' | 'sse';

export interface GlobalMCPServer {
  id: string;
  name: string;
  transport: MCPTransport;
  enabled: boolean;
  command?: string;
  args?: string[];
  env?: Record<string, string>;
  url?: string;
  headers?: Record<string, string>;
}

export type HarnessHealthStatus = 'ready' | 'missing' | 'auth-needed' | 'error';

export interface HarnessHealth {
  id: string;
  name: string;
  badge: string;
  status: HarnessHealthStatus;
  path: string;
  version: string;
  detail: string;
}

export interface HarnessAccount {
  id: string;
  harness: string;
  label: string;
  configDir: string;
  authStatus: 'ready' | 'auth-needed';
  authDetail?: string;
  hasApiKey: boolean;
  active: boolean;
  createdAt: string;
}

export interface ManagedHarnessStatus {
  id: string;
  name: string;
  badge: string;
  installKind: 'npm' | 'claude-sdk' | 'uv' | 'binary';
  installPackage?: string;
  installSummary: string;
  installDir: string;
  installed: boolean;
  binPath?: string;
  version?: string;
  detectedSource?: string;
  authEnvKey: string;
  activeAccountId?: string;
  accounts: HarnessAccount[];
}

export interface SignInResult {
  launched: boolean;
  command: string;
  detail: string;
}

export type ModelSource = 'acp' | 'custom';

export interface RegisteredModel {
  id: string;
  name: string;
  source: ModelSource;
  enabled: boolean;
  efforts?: string[];
  seenAt?: string;
}

export interface ProviderModelCatalog {
  harnessId: string;
  accountId?: string;
  accountLabel?: string;
  name: string;
  badge: string;
  currentModelId?: string;
  lastProbedAt?: string;
  probeError?: string;
  driftDetected?: boolean;
  driftSummary?: string;
  models: RegisteredModel[];
}

export interface ModelRepositorySnapshot {
  version: number;
  path: string;
  updatedAt?: string;
  providers: ProviderModelCatalog[];
  accounts?: ProviderModelCatalog[];
}

export type FileEntryKind = 'dir' | 'text' | 'image' | 'pdf' | 'audio' | 'video' | 'binary';

export interface DirEntry {
  name: string;
  path: string;
  isDir: boolean;
  size: number;
  modTime?: string;
  ext?: string;
  kind: FileEntryKind;
}

export interface DirListing {
  path: string;
  parent?: string;
  entries: DirEntry[];
  truncated?: boolean;
  envTarget?: string;
  envScope?: 'host' | 'guest';
}

export interface FilePreview {
  path: string;
  name: string;
  kind: Exclude<FileEntryKind, 'dir'>;
  mime: string;
  lang?: string;
  size: number;
  modTime?: string;
  text?: string;
  dataBase64?: string;
  truncated?: boolean;
  message?: string;
  envTarget?: string;
  envScope?: 'host' | 'guest';
}

export interface OpenFileEvent {
  rootPath: string;
  filePath?: string;
  title?: string;
  mode: 'tab' | 'split';
  threadId?: string;
  lineStart?: number;
  lineEnd?: number;
}

// --- Native transcript / swarm member log ---

export interface SwarmLogEntry {
  stepIndex: number;
  type: string;
  status?: string;
  createdAt?: string;
  model?: string;
  content?: string;
  toolNames?: string[];
}

// --- Credential Vault & Built-in MCP ---

export type VaultCredentialKind = 'secret' | 'password' | 'auth_code' | 'ssh_key';

export type VaultEnvTag = '' | 'dev' | 'staging' | 'prod';

export interface VaultCredentialSummary {
  id: string;
  name: string;
  kind: VaultCredentialKind;
  scope: string;
  envTag?: string;
  notes?: string;
  hasSecret: boolean;
  createdAt: string;
  updatedAt: string;

  // Secret metadata
  envVar?: string;
  autoInjectShell?: boolean;

  // Password metadata
  domains?: string[];
  username?: string;
  linkedAuthCodeId?: string;
  allowAgentRead?: boolean;

  // Auth code metadata
  issuer?: string;
  account?: string;
  digits?: number;
  period?: number;
  algorithm?: string;

  // SSH Key metadata
  sshPublicKey?: string;
  sshKeyFingerprint?: string;
  hasPassphrase?: boolean;
  allowedHosts?: string[];
}

export interface VaultCredentialDetail extends VaultCredentialSummary {
  value?: string;
  password?: string;
  seed?: string;
  sshPrivateKey?: string;
  sshPassphrase?: string;
}

export interface VaultCredentialInput {
  id?: string;
  name: string;
  kind: VaultCredentialKind;
  scope?: string;
  envTag?: string;
  notes?: string;

  // Secret fields
  envVar?: string;
  value?: string;
  autoInjectShell?: boolean;

  // Password fields
  domains?: string[];
  username?: string;
  password?: string;
  linkedAuthCodeId?: string;
  allowAgentRead?: boolean;

  // Auth code fields
  issuer?: string;
  account?: string;
  seed?: string;
  digits?: number;
  period?: number;
  algorithm?: string;

  // SSH Key fields
  sshPrivateKey?: string;
  sshPassphrase?: string;
  sshPublicKey?: string;
  allowedHosts?: string[];
}

export interface VaultOTPAuthParams {
  issuer: string;
  account: string;
  seed: string;
  digits: number;
  period: number;
  algorithm: string;
}

export interface VaultAuthCodeResult {
  credentialId: string;
  name: string;
  issuer?: string;
  account?: string;
  code: string;
  expiresInSeconds: number;
  period: number;
}

export interface VaultAuditEntry {
  id: string;
  timestamp: string;
  action: string;
  outcome: string;
  caller?: string;
  credentialId?: string;
  credentialName?: string;
  credentialKind?: VaultCredentialKind | string;
  credentialIds?: string[];
  target?: string;
  workspaceId?: string;
  scrubbedCount?: number;
  detail?: string;
}

export interface VaultStatus {
  initialized: boolean;
  storageBackend: string;
  credentialCount: number;
  secretCount: number;
  passwordCount: number;
  authCodeCount: number;
  sshKeyCount?: number;
}

export interface VaultMCPConfig {
  internalEnabled: boolean;
  externalEnabled: boolean;
  externalPort: number;
  browserInternalEnabled: boolean;
  browserExternalEnabled: boolean;
}

export interface VaultMCPStatus {
  internalEnabled: boolean;
  internalUrl?: string;
  externalEnabled: boolean;
  externalPort: number;
  externalUrl?: string;
  externalToken?: string;
  externalRunning: boolean;
  externalError?: string;
  browserInternalEnabled: boolean;
  browserExternalEnabled: boolean;
}

// --- Phase 2: Chromium Agentic Browser & Built-in MCP ---

export type BrowserTabState =
  | 'idle'
  | 'active'
  | 'loading'
  | 'awaiting_human'
  | 'crashed'
  | 'closed'
  | string;

export type BrowserInputMode = 'agent' | 'human';

export type BrowserEnginePreference = 'auto' | 'cef' | 'chromium' | 'gecko';

export interface BrowserRect {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface BrowserVaultMatch {
  id: string;
  name: string;
  kind: VaultCredentialKind | string;
  username?: string;
  issuer?: string;
  account?: string;
  domains?: string[];
  linkedAuthCodeId?: string;
}

export interface BrowserTabInfo {
  tabId: string;
  url: string;
  committedUrl: string;
  origin?: string;
  title: string;
  state: BrowserTabState;
  inputMode: BrowserInputMode;
  engine: string;
  profile?: string;
  width: number;
  height: number;
  snapshotEpoch: number;
  humanReason?: string;
  hasTaintedFields?: boolean;
  nativeWindowOpen?: boolean;
  embedded?: boolean;
  vaultMatches: BrowserVaultMatch[];
  error?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface BrowserStatus {
  configuredEngine: string;
  activeEngine: string;
  availableEngines: string[];
  chromiumBinary?: string;
  geckoBinary?: string;
  embeddedCef?: boolean;
  openTabs: number;
  workerRunning: boolean;
  lastError?: string;
}

export interface BrowserDOMRef {
  ref: string;
  role: string;
  tag: string;
  name?: string;
  label?: string;
  text?: string;
  value?: string;
  inputType?: string;
  autocomplete?: string;
  placeholder?: string;
  href?: string;
  tainted?: boolean;
  visible?: boolean;
  disabled?: boolean;
  checked?: boolean;
  focused?: boolean;
  frameOrigin?: string;
  rect?: BrowserRect;
}

export interface BrowserSnapshotResult {
  tabId: string;
  committedUrl: string;
  origin?: string;
  title?: string;
  snapshotEpoch: number;
  refs: BrowserDOMRef[];
  treeText: string;
  humanRequired?: boolean;
  humanReason?: string;
}

export interface BrowserConsoleEntry {
  seq: number;
  timestamp: string;
  level: string;
  text: string;
  sourceUrl?: string;
  line?: number;
}

export interface BrowserNetworkEntry {
  requestId: string;
  timestamp: string;
  method: string;
  url: string;
  host?: string;
  status: number;
  contentType?: string;
  blocked?: boolean;
  blockReason?: string;
  durationMs?: number;
  sizeBytes?: number;
  error?: string;
}

export interface BrowserNavigateResult {
  tabId: string;
  status: string;
  httpStatus?: number;
  committedUrl: string;
  origin?: string;
  title: string;
  snapshotEpoch: number;
  vaultMatches: BrowserVaultMatch[];
  humanChallenge?: string;
}

export interface BrowserFillLoginResult {
  filled: boolean;
  credentialId: string;
  credentialName?: string;
  matchedDomain: string;
  submitted?: boolean;
}

export interface BrowserFillAuthCodeResult {
  filled: boolean;
  credentialId: string;
  credentialName?: string;
  expiresInSeconds: number;
  submitted?: boolean;
}

export interface BrowserScreenshotResult {
  tabId: string;
  mimeType: string;
  dataBase64: string;
  width: number;
  height: number;
  redactedCount?: number;
  snapshotEpoch?: number;
}

export interface BrowserMCPConfig {
  internalEnabled: boolean;
  externalEnabled: boolean;
  externalPort: number;
  engine: BrowserEnginePreference | string;
  customBinaryPath?: string;
}

export interface BrowserMCPStatus {
  internalEnabled: boolean;
  internalUrl?: string;
  externalEnabled: boolean;
  externalPort: number;
  externalUrl?: string;
  externalToken?: string;
  externalRunning: boolean;
  externalError?: string;
  engine: BrowserEnginePreference | string;
  customBinaryPath?: string;
  activeEngine: string;
  availableEngines: string[];
  chromiumBinary?: string;
  geckoBinary?: string;
  embeddedCef?: boolean;
  openTabs: number;
}

export interface BrowserOpenEvent {
  tabId: string;
  url: string;
  title: string;
}

export interface BrowserHumanEvent {
  tabId: string;
  url: string;
  reason: string;
}

export interface BrowserHostContext {
  readonly windowId: string;
  readonly overlaySuppressed: boolean;
  readonly uiScale: number;
}

// --- GA Agentic Browser Diagnostics, Telemetry & Error Logs ---

export type BrowserErrorCategory =
  | 'load'
  | 'cdp'
  | 'console'
  | 'crash'
  | 'policy_blocked'
  | 'tool_error'
  | 'input_error'
  | string;

export type BrowserTelemetryMode = 'agentic' | 'human';

export interface BrowserErrorLogEntry {
  id: number;
  timestamp: string;
  category: BrowserErrorCategory;
  severity: 'error' | 'warn' | string;
  source: string;
  tabId?: string;
  mode?: string;
  action?: string;
  code?: string;
  url?: string;
  message: string;
}

export interface BrowserActionCounts {
  navigations: number;
  clicks: number;
  types: number;
  scrolls: number;
  screenshots: number;
  snapshots: number;
  evals: number;
  autofills: number;
  other: number;
  total: number;
}

export interface BrowserModeTelemetry {
  actions: BrowserActionCounts;
  successCount: number;
  failureCount: number;
  turns: number;
  durationMs: number;
}

export interface BrowserLatencyStats {
  count: number;
  lastMs: number;
  avgMs: number;
  p50Ms: number;
  maxMs: number;
}

export interface BrowserTelemetryStats {
  totalActions: number;
  successCount: number;
  failureCount: number;
  byMode: Record<string, BrowserModeTelemetry>;
  modeSwitches: number;
  awaitingHumanCount: number;
  errorsByCategory: Record<string, number>;
  latency: BrowserLatencyStats;
  navigationLatency: BrowserLatencyStats;
}

export interface BrowserTabTelemetry {
  tabId: string;
  currentMode: BrowserTelemetryMode | string;
  createdAt: string;
  updatedAt: string;
  closed: boolean;
  stats: BrowserTelemetryStats;
}

export interface BrowserTelemetrySnapshot {
  version: number;
  updatedAt: string;
  aggregate: BrowserTelemetryStats;
  tabs: Record<string, BrowserTabTelemetry>;
}

export interface BrowserDiagnosticsExport {
  exportedAt: string;
  telemetry: BrowserTelemetrySnapshot;
  errors: BrowserErrorLogEntry[];
}

// --- Vault Browser CSV Import & Agent Entry Request Prompts ---

export interface BrowserImportPreviewEntry {
  row: number;
  name: string;
  domains: string[];
  username?: string;
  hasTOTP?: boolean;
  duplicate?: boolean;
}

export interface BrowserImportPreview {
  detectedFormat: string;
  totalRows: number;
  validRows: number;
  duplicateCount: number;
  skippedCount: number;
  entries: BrowserImportPreviewEntry[];
  warnings?: string[];
}

export interface BrowserImportRequest {
  csvText: string;
  scope?: string;
  duplicateMode?: 'skip' | 'update';
  allowAgentRead?: boolean;
}

export interface BrowserImportResult {
  detectedFormat: string;
  imported: number;
  updated: number;
  skipped: number;
  authCodesImported: number;
  warnings?: string[];
}

export interface DetectedBrowser {
  id: string;
  name: string;
  installed: boolean;
  binaryPath?: string;
  profileFound: boolean;
  exportUrl: string;
  exportSteps: string;
  canLaunchExport: boolean;
}

export interface DiscoveredBrowserCSV {
  path: string;
  filename: string;
  dirLabel: string;
  browserHint: string;
  detectedFormat: string;
  totalRows: number;
  validRows: number;
  duplicateCount: number;
  sizeBytes: number;
  modTime: string;
}

export interface BrowserFileImportRequest {
  filePath: string;
  scope?: string;
  duplicateMode?: 'skip' | 'update';
  allowAgentRead?: boolean;
  deleteSourceAfterImport?: boolean;
}

export interface LaunchBrowserExportResult {
  browserId: string;
  browserName: string;
  exportUrl: string;
  launched: boolean;
  detail: string;
}

export interface DiscoveredDotEnvFile {
  path: string;
  relPath: string;
  filename: string;
  workspaceId?: string;
  workspaceName?: string;
  inferredEnvTag?: string;
  totalKeys: number;
  secretKeys: number;
  duplicateCount: number;
  sizeBytes: number;
  modTime: string;
}

export interface DotEnvPreviewEntry {
  line: number;
  key: string;
  suggestedName: string;
  likelySecret: boolean;
  duplicate?: boolean;
  empty?: boolean;
  valueLength: number;
}

export interface DotEnvImportPreview {
  filePath?: string;
  filename?: string;
  inferredEnvTag?: string;
  totalLines: number;
  validKeys: number;
  secretKeys: number;
  duplicateCount: number;
  skippedCount: number;
  entries: DotEnvPreviewEntry[];
  warnings?: string[];
}

export interface DotEnvImportRequest {
  filePath?: string;
  envText?: string;
  filenameHint?: string;
  scope?: string;
  envTag?: string;
  duplicateMode?: 'skip' | 'update';
  autoInjectShell?: boolean;
  secretsOnly?: boolean;
  selectedKeys?: string[];
  namePrefix?: string;
}

export interface DotEnvImportResult {
  filename?: string;
  imported: number;
  updated: number;
  skipped: number;
  warnings?: string[];
}

export interface VaultEntryRequest {
  id: string;
  threadId?: string;
  caller?: string;
  kind: VaultCredentialKind;
  name: string;
  reason: string;
  envVar?: string;
  domains?: string[];
  username?: string;
  issuer?: string;
  account?: string;
  allowedHosts?: string[];
  scope?: string;
  createdAt?: string;
}

export interface ResolveVaultRequestInput {
  requestId: string;
  approved: boolean;
  reason?: string;
  credential?: VaultCredentialInput;
}

export interface ResolveVaultRequestResult {
  requestId: string;
  approved: boolean;
  reason?: string;
  credential?: VaultCredentialSummary;
}

// --- Local Open-Source Voice Mode (whisper.cpp) ---

export interface VoiceConfig {
  enabled: boolean;
  modelId: string;
  autoSend: boolean;
  livePreview: boolean;
  holdDelayMs: number;
  language: string;
  customBinaryPath?: string;
  customServerUrl?: string;
}

export interface VoiceModelInfo {
  id: string;
  name: string;
  filename: string;
  sizeBytes: number;
  sizeLabel: string;
  description: string;
  multilingual: boolean;
  installed: boolean;
  path?: string;
  actualBytes?: number;
}

export interface VoiceStatus {
  config: VoiceConfig;
  engineInstalled: boolean;
  engineBinary?: string;
  engineKind: 'whisper-server' | 'whisper-cli' | 'custom-url' | '' | string;
  serverRunning: boolean;
  activeModelId: string;
  activeModelReady: boolean;
  downloading: boolean;
  downloadTarget?: string;
  downloadProgress: number;
  models: VoiceModelInfo[];
  lastError?: string;
  platformHint?: string;
}

export interface TranscribeAudioRequest {
  audioBase64: string;
  isPreview?: boolean;
  language?: string;
  prompt?: string;
}

export interface TranscriptResult {
  text: string;
  rawText?: string;
  durationMs: number;
  modelId: string;
  engineKind: string;
  isPreview: boolean;
}

export interface ProviderUsageBucket {
  harnessId: string;
  displayName: string;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  totalTokens: number;
  turnCount: number;
  sessionCount: number;
  estimatedCostUsd: number;
  reportedCostUsd?: number;
}

export interface ModelUsageBucket {
  model: string;
  harnessId: string;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  totalTokens: number;
  turnCount: number;
  sessionCount: number;
  estimatedCostUsd: number;
}

export interface UsageTimePoint {
  timestamp: string;
  label: string;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  totalTokens: number;
  turnCount: number;
  estimatedCostUsd: number;
  byHarness?: Record<string, number>;
}

export interface UsageStatsSnapshot {
  windowDays: number;
  granularity: 'hour' | 'day' | string;
  generatedAt: string;
  totalInputTokens: number;
  totalOutputTokens: number;
  totalCachedTokens: number;
  totalTokens: number;
  totalTurns: number;
  totalSessions: number;
  totalEstimatedCostUsd: number;
  providers: ProviderUsageBucket[];
  models: ModelUsageBucket[];
  series: UsageTimePoint[];
}

export interface VoiceCaptureReadyResult {
  ready: boolean;
  error?: string;
  missingPath?: string;
}

// --- Persistent Cross-ACP Swarm Orchestration (`apex-swarmd` / `SwarmService`) ---

export type SwarmRole =
  | 'hitl'
  | 'swarm-orchestrator'
  | 'feature-orchestrator'
  | 'merge-resolver'
  | 'hardware-watchdog'
  | 'swarm-worker'
  | string;

export type SwarmAvailability = 'high' | 'medium' | 'ephemeral' | string;

export type SwarmMemberState = 'working' | 'waiting' | 'stopped' | 'killed';

export type SwarmFeatureStatus =
  | 'queued'
  | 'implementing'
  | 'in_merge_review'
  | 'rejected'
  | 'merged'
  | 'completed'
  | 'failed'
  | string;

export type SwarmMergeStatus = 'queued' | 'reviewing' | 'approved' | 'rejected' | string;

export type SwarmToolRequestStatus = 'pending' | 'approved' | 'rejected' | string;

export type SwarmHITLKind = 'update' | 'completed' | 'escalation' | 'approval_needed' | string;

interface SwarmSessionFields {
  remoteHostId?: string;
  remoteHostName?: string;
  remoteSwarmId?: string;
  remoteNetworkMode?: SwarmNetworkMode;
  swarmPowerState?: SwarmPowerState;
  swarmLock?: SwarmLock | null;
  lockOwned?: boolean;
  lockHolderLabel?: string;
}

export type SwarmPowerState = 'awake' | 'sleeping' | 'waking';

export type SwarmNetworkMode = 'local' | 'lan' | 'tunnel';

export interface SwarmLock {
  lockId: string;
  swarmId: string;
  clientId: string;
  clientLabel?: string;
  sessionId?: string;
  acquiredAt: string;
  heartbeatAt: string;
  expiresAt: string;
  ttlSeconds: number;
  fencingToken: number;
  /** Client-only: local epoch ms at which this client received the lock from the host. */
  checkedAt?: number;
}

export interface SwarmHostProfile {
  id: string;
  name: string;
  url: string;
  mode: SwarmNetworkMode;
  defaultRepoPath?: string;
  createdAt?: string;
  lastSeenAt?: string;
  hasToken?: boolean;
}

export interface SwarmHostInfo {
  version: string;
  pid: number;
  hostName?: string;
  os?: string;
  arch?: string;
  url?: string;
  advertiseUrl?: string;
  listenAddr?: string;
  networkMode?: SwarmNetworkMode;
  startedAt?: string;
  capabilities?: string[];
  defaultRepoPath?: string;
  swarmCount: number;
  hardware?: HostHardwareProfile;
  watchdog?: SwarmHardwareSnapshot | null;
}

export interface SwarmHostStatus {
  profile: SwarmHostProfile;
  connected: boolean;
  hostInfo?: SwarmHostInfo | null;
  swarmCount: number;
  error?: string;
}

export interface HostHarnessAccountRemoval {
  providerLogoutSkipped: boolean;
}

export interface HostHarnessAccount {
  id: string;
  label: string;
  active: boolean;
  authStatus: 'ready' | 'auth-needed';
  authDetail?: string;
  hasApiKey?: boolean;
  /** Ready only through a login of the whole host, not of this account. */
  shared?: boolean;
}

export interface HostHarness {
  id: string;
  name: string;
  badge?: string;
  /** Only a managed install can be used for accounts. */
  installed: boolean;
  onPath?: boolean;
  installing?: boolean;
  installError?: string;
  binPath?: string;
  version?: string;
  loginSupported: boolean;
  /** Why sign-in is not offered. */
  loginNote?: string;
  accounts: HostHarnessAccount[];
}

export type HostHarnessLoginState =
  | 'starting' | 'waiting' | 'verifying' | 'succeeded' | 'failed' | 'cancelled' | 'timed-out';

export interface HostHarnessLoginPrompt {
  kind: 'device-code' | 'paste-code';
  /** An https URL, or empty if the host sent anything else. */
  url: string;
  userCode?: string;
}

/** One sign-in on a paired host. `seq` grows with every change of any sign-in there. */
export interface HostHarnessLogin {
  loginId: string;
  harness: string;
  accountId: string;
  state: HostHarnessLoginState;
  seq: number;
  prompt?: HostHarnessLoginPrompt;
  acceptsInput: boolean;
  message?: string;
  expiresAt?: string;
}

export interface SwarmHostHarnesses {
  hostId: string;
  /** False if the host's apex-swarmd is too old. */
  supported: boolean;
  /** Older hosts may support accounts alone. */
  installSupported?: boolean;
  harnesses: HostHarness[];
  logins: HostHarnessLogin[];
}

export interface SwarmHostHarnessEvent {
  hostId: string;
  login?: HostHarnessLogin;
  harness?: HostHarness;
  /** Events were missed: read the state again. */
  resync?: boolean;
}

export interface AddSwarmHostRequest {
  name: string;
  url: string;
  token: string;
  mode?: SwarmNetworkMode;
  defaultRepoPath?: string;
}

export interface LocalPairingInfo {
  running: boolean;
  networkMode: SwarmNetworkMode;
  url: string;
  advertiseUrl?: string;
  listenAddr?: string;
  token: string;
  hostName?: string;
  commandHint?: string;
}

export interface AttachHostSessionRequest {
  hostId: string;
  swarmId: string;
  forceTakeover?: boolean;
  harness?: string;
  model?: string;
  effort?: string;
  cwd?: string;
  title?: string;
  autoApprove?: boolean;
}

export interface SwarmDaemonStatus {
  clientId?: string;
  networkMode?: SwarmNetworkMode;
  hostName?: string;
  advertiseUrl?: string;
  running: boolean;
  url: string;
  pid: number;
  version: string;
  stateDir: string;
  error?: string;
}

export interface SwarmMeta {
  version: number;
  swarmId: string;
  title: string;
  backend: string;
  rootThreadId?: string;
  repoPaths: string[];
  createdAt: string;
  concludedAt?: string;
  archivedAt?: string;
  archivePath?: string;
  archiveCount?: number;
  lastArchivedAt?: string;
  live: boolean;
  elastic: boolean;
  reflectionId?: string;
}

export interface SwarmArchiveCheckpoint {
  id: string;
  swarmId: string;
  createdAt: string;
  archivePath: string;
  archivedPosts: number;
  archivedFeatures: number;
  archivedMerges: number;
  archivedHitl: number;
  archivedMembers: number;
  retainedPosts: number;
  lastSeq: number;
}

export interface ApexSwarmMember {
  name: string;
  role: SwarmRole;
  availability?: SwarmAvailability;
  harness?: string;
  accountId?: string;
  model?: string;
  effort?: string;
  tier?: string;
  repoPath?: string;
  featureId?: string;
  spawnedBy?: string;
  worktreePath?: string;
  branch?: string;
  state: SwarmMemberState;
  waitSince?: number;
  mentionsOnly?: boolean;
  lastReadSeq?: number;
  lastPostSeq?: number;
  lastPostTime?: string;
  lastPostSnippet?: string;
  task?: string;
  killed: boolean;
  reflectionId?: string;
}

export interface SwarmGoal {
  title: string;
  line: string;
}

export interface SwarmPlanThread {
  id: string;
  title: string;
  goal: string;
  tasks: string[];
}

export interface SwarmPlan {
  goal?: SwarmGoal;
  tasks?: Record<string, string>;
  threads?: SwarmPlanThread[];
}

export interface SwarmBoardPost {
  seq: number;
  agent: string;
  text: string;
  time?: string;
  kind?: string;
  channel?: string;
  requestId?: string;
  mentions?: string[];
}

export interface SwarmScreenshot {
  seq: number;
  agent: string;
  path: string;
  caption: string;
  time?: string;
  dataUrl?: string;
}

export interface SwarmPostResult {
  post: SwarmBoardPost;
  wakeTargets?: string[];
  screenshots?: SwarmScreenshot[];
}

export interface SwarmFeatureTask {
  id: string;
  title: string;
  prompt: string;
  repoPath: string;
  branch: string;
  worktreePath?: string;
  orchestratorName?: string;
  workerNames?: string[];
  status: SwarmFeatureStatus;
  mergeRequestId?: string;
  summary?: string;
  reflectionId?: string;
  createdAt: string;
  updatedAt: string;
}

export interface SwarmMergeRequest {
  id: string;
  featureId: string;
  repoPath: string;
  branch: string;
  baseBranch: string;
  submittedBy: string;
  resolverName?: string;
  status: SwarmMergeStatus;
  verdictReason?: string;
  mergeCommit?: string;
  createdAt: string;
  updatedAt: string;
}

export interface SwarmHardwareToolRequest {
  id: string;
  requestedBy: string;
  swarmId?: string;
  toolName: string;
  purpose: string;
  command?: string;
  pool?: string;
  status: SwarmToolRequestStatus;
  decisionNote?: string;
  createdAt: string;
  decidedAt?: string;
}

export interface SwarmHITLMessage {
  seq: number;
  swarmId: string;
  from: string;
  kind: SwarmHITLKind;
  featureId?: string;
  summary: string;
  body?: string;
  createdAt: string;
  delivered: boolean;
}

export interface GPUInfo {
  index: number;
  name: string;
  vramTotalMb?: number;
  vramFreeMb?: number;
  utilPct?: number;
  tempC?: number;
  driverVersion?: string;
  cudaVersion?: string;
}

export interface ProcessTelemetry {
  pid: number;
  name: string;
  cpuPct?: number;
  memMb?: number;
  gpuMemMb?: number;
  command?: string;
}

export type WorkloadClass =
  | 'linux_dev'
  | 'linux_only'
  | 'cpu_heavy'
  | 'ram_heavy'
  | 'gpu_cuda'
  | 'general'
  | 'windows_only';

export type SwarmHostPolicy = 'local' | 'auto';

export interface PlacementRequest {
  workloadClass?: WorkloadClass | '';
  requiredHarness?: string;
  minRamFreeGb?: number;
  minVramFreeMb?: number;
  requiredTags?: string[];
  preferredTags?: string[];
  excludeHostIds?: string[];
  allowLocalFallback?: boolean;
}

export interface PlacementCandidate {
  hostId: string;
  name: string;
  eligible: boolean;
  score: number;
  availableSlots: number;
  rejectReason?: string;
}

export interface PlacementDecision {
  selectedHostId: string;
  selectedHostName: string;
  workloadClass: WorkloadClass;
  score: number;
  reason: string;
  fallbackUsed: boolean;
  candidates: PlacementCandidate[];
}

export interface SwarmPlacementInfo {
  hostPolicy?: SwarmHostPolicy | string;
  selectedHostId?: string;
  selectedHostName?: string;
  workloadClass?: WorkloadClass | string;
  score?: number;
  reason?: string;
  fallbackUsed?: boolean;
  remoteHeadCommit?: string;
  remoteBranch?: string;
  localHeadCommit?: string;
  commitsMatch?: boolean;
  repoSyncNote?: string;
}

export interface WorkloadSlotOffer {
  class: WorkloadClass;
  available?: number;
  max?: number;
  score?: number;
  pressure?: 'idle' | 'available' | 'busy' | 'throttled' | 'unavailable';
  reason?: string;
}

export interface HostHardwareProfile {
  os?: string;
  arch?: string;
  shell?: string;
  cpuModel?: string;
  cpuCores?: number;
  cpuScore?: number;
  ramTotalGb?: number;
  gpus?: GPUInfo[];
  diskPath?: string;
  diskFreeGb?: number;
  diskTotalGb?: number;
  readyHarnesses?: string[];
  tags?: string[];
}

export interface HostHardwarePrefs {
  tags?: string[];
  cpuWeight?: number;
  maxCpuHeavySlots?: number;
  maxAgentSlots?: number;
  autoRouteDisabled?: boolean;
}

export type FleetSyncBranchRequest = {
  hostId: string;
  repoPath: string;
} & (
  | { direction: 'push' | 'fetch'; branch: string; expectedCommit?: never; expectedSwarmId?: never }
  | { direction: 'push'; branch?: never; expectedCommit: string; expectedSwarmId: string }
);

export interface FleetSyncBranchResult {
  ok: boolean;
  direction: 'push' | 'fetch';
  hostId: string;
  branch: string;
  commitSha: string;
  quarantineRef: string;
  summary: string;
}

export interface FleetPreferences {
  preferLinux: boolean;
  hosts: Record<string, HostHardwarePrefs>;
}

export interface FleetHostTelemetry {
  hostId: string;
  name: string;
  reachable: boolean;
  lastSeenAt?: string;
  hardware?: HostHardwareProfile;
  watchdog?: Partial<SwarmHardwareSnapshot>;
}

export type FleetAdvisorySeverity = 'info' | 'warn' | 'critical';

export interface FleetAdvisory {
  key: string;
  condition: string;
  severity: FleetAdvisorySeverity;
  hostId: string;
  hostName: string;
  targetHostId?: string;
  targetHostName?: string;
  summary: string;
  recommendation: string;
  evidence?: string[];
}

export interface FleetWatcherSkillStatus {
  installed: boolean;
  skillName: string;
  installHint: string;
}

export interface FleetTelemetrySnapshot {
  hosts: FleetHostTelemetry[];
  advisories?: FleetAdvisory[];
}

export interface SwarmHardwareSnapshot {
  cpuUnknown?: boolean;
  gpus?: GPUInfo[];
  topProcesses?: ProcessTelemetry[];
  slots?: WorkloadSlotOffer[];
  timestamp: string;
  cpuCount: number;
  load1: number;
  load5: number;
  load15: number;
  loadPerCpu: number;
  cpuPercent: number;
  ramTotalGb: number;
  ramFreeGb: number;
  ramUsedPercent: number;
  diskPath?: string;
  diskFreeGb: number;
  diskTotalGb: number;
  activeLeases: number;
  queuedWaiters: number;
  leasesUnknown?: boolean;
  pausedPools?: Record<string, string>;
  activeCheckouts: number;
  throttled: boolean;
  reasons?: string[];
}

export interface ApexSwarmSnapshot {
  hostId?: string;
  hostName?: string;
  powerState?: SwarmPowerState;
  sleepingAt?: string;
  sleepReason?: string;
  lastActivityAt?: string;
  autoSleepAfterSec?: number;
  hostSessionId?: string;
  lock?: SwarmLock | null;
  swarmId: string;
  title: string;
  backend: string;
  rootThreadId?: string;
  repoPaths: string[];
  createdAt?: string;
  concludedAt?: string;
  archivedAt?: string;
  archivePath?: string;
  archiveCount?: number;
  lastArchivedAt?: string;
  live: boolean;
  elastic: boolean;
  workingCount: number;
  waitingCount: number;
  stoppedCount: number;
  killedCount: number;
  postCount: number;
  members: ApexSwarmMember[];
  plan?: SwarmPlan;
  posts: SwarmBoardPost[];
  screenshots?: SwarmScreenshot[];
  features: SwarmFeatureTask[];
  mergeQueue: SwarmMergeRequest[];
  watchdog?: SwarmHardwareSnapshot;
  placement?: SwarmPlacementInfo;
  pendingHitlCount: number;
  reflectionCount: number;
  /** Set when the payload had no member or post arrays. */
  partial?: boolean;
}

export interface CreateSwarmRequest {
  title: string;
  syncBranch?: boolean;
  rootThreadId?: string;
  repoPaths?: string[];
  preferredHarness?: string;
  hostPolicy?: SwarmHostPolicy;
  workloadClass?: WorkloadClass | '';
}

export interface SubmitSwarmFeatureRequest {
  swarmId: string;
  prompt: string;
  title?: string;
  repoPath?: string;
  tier?: string;
  preferredHarness?: string;
}

export type SwarmReflectionStatus = 'pending' | 'consumed' | string;

export interface SwarmReflection {
  id: string;
  swarmId?: string;
  featureId?: string;
  repoPath?: string;
  role: SwarmRole;
  agentName: string;
  harness?: string;
  model?: string;
  createdAt: string;
  status: SwarmReflectionStatus;
  consumedAt?: string;
  consumedBy?: string;
  summary: string;
  wentRight?: string[];
  wentWrong?: string[];
  inconsistencies?: string[];
  toolingProposals?: string[];
  evidence?: string[];
  notes?: string;
  path?: string;
}

export interface SwarmReflectionStats {
  pending: number;
  consumed: number;
  total: number;
  byRole: Record<string, number>;
  bySwarm: Record<string, number>;
  oldestPending?: string;
  newestPending?: string;
}

// --- Per-ACP Usage Limits & Capability Tiers (`UsageService`) ---

export type QuotaStatus = 'healthy' | 'constrained' | 'throttled' | 'cooldown' | string;

export interface UsageWindow {
  name: string;
  utilization: number;
  resetsAt?: string;
  remainingTokens?: number;
  limitTokens?: number;
  source: string;
}

export interface AccountUsage {
  harness: string;
  accountId: string;
  label?: string;
  active?: boolean;
  modelFamily: string;
  inputTokens: number;
  outputTokens: number;
  totalTokens: number;
  costUsd: number;
  turnCount: number;
  windows?: UsageWindow[];
  cooldownUntil?: string;
  cooldownReason?: string;
  lastUpdated?: string;
  headroom: number;
  status: QuotaStatus;
}

export interface UsageSnapshot {
  updatedAt: string;
  accounts: AccountUsage[];
}

export interface FamilyRef {
  harness: string;
  modelFamily: string;
  effort?: string;
}

export interface ProviderTier {
  tier: string;
  members: FamilyRef[];
}

export interface TierCandidate {
  harness: string;
  accountId: string;
  model: string;
  modelFamily: string;
  effort?: string;
  available: boolean;
}

export interface QuotaRouteRequest {
  tier: string;
  effort?: string;
  harness?: string;
  accountId?: string;
  preferredHarness?: string;
  excludeHarnesses?: string[];
  requireHealthy?: boolean;
  candidates?: TierCandidate[];
  customTiers?: Record<string, FamilyRef[]>;
}

export interface ScoredCandidate {
  candidate: TierCandidate;
  headroom: number;
  status: QuotaStatus;
  score: number;
  preferred: boolean;
  reason?: string;
}

export interface QuotaRouteDecision {
  selected: TierCandidate;
  tier: string;
  headroom: number;
  status: QuotaStatus;
  reason: string;
  fallbackUsed: boolean;
  alternates?: ScoredCandidate[];
}

export interface ClearCooldownRequest {
  harness: string;
  accountId: string;
  modelFamily: string;
}

export interface SwarmQuotaHostContext {
  readonly swarmHosts?: SwarmHostStatus[];
  readonly onOpenSwarmHosts?: (openThread?: (threadId: string) => void) => void;
  readonly onRefreshSwarmHosts?: () => Promise<void>;
  readonly apexSwarms: Record<string, ApexSwarmSnapshot>;
  readonly daemonStatus: SwarmDaemonStatus | null;
  readonly watchdog: SwarmHardwareSnapshot | null;
  readonly usageSnapshot: UsageSnapshot | null;
  readonly providerTiers: ProviderTier[];
  readonly onApexSwarmSnapshot: (snap: ApexSwarmSnapshot) => void;
  readonly onDaemonStatus: (status: SwarmDaemonStatus) => void;
  readonly onOpenSettingsModels: () => void;
  readonly onRunImproveCycle: (repoPath?: string, swarmId?: string) => void;
}
