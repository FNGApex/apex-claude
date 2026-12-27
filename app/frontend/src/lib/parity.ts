/**
 * Shared TypeScript payload types and pure formatting/state helpers for
 * ApexCode Phase 2 & T3-parity UI components.
 *
 * Interfaces mirror the Go JSON tags in:
 * - app/internal/prwatch/prwatch.go
 * - app/internal/scheduler/scheduler.go
 * - app/internal/htmlpreview/preview.go
 * - internal/worker/audit.go
 * - internal/lease/lease.go
 * - internal/config/config.go
 */

// --- Pull Requests (app/internal/prwatch) ---

export type PRChecksStatus = 'none' | 'pending' | 'passing' | 'failing';

export interface PRFailedCheck {
  name: string;
  conclusion?: string;
  detailsUrl?: string;
  runId?: string;
}

export interface PRChecksSummary {
  status: PRChecksStatus;
  total: number;
  passing: number;
  failing: number;
  pending: number;
  skipped: number;
  failed?: PRFailedCheck[];
}

export interface PRStateView {
  number: number;
  title: string;
  url: string;
  state: string;
  isDraft: boolean;
  headRefName: string;
  baseRefName: string;
  headRefOid: string;
  mergeable: string;
  reviewDecision: string;
  checks: PRChecksSummary;
}

export interface PRLinkView {
  threadId: string;
  url: string;
  ownerRepo: string;
  number: number;
  watched: boolean;
  linkedAt: string;
  updatedAt: string;
  lastState?: PRStateView;
  lastChecked?: string;
}

// --- Scheduled Tasks (app/internal/scheduler) ---

export interface ScheduledTaskView {
  id: string;
  threadId: string;
  title: string;
  prompt: string;
  cronExpression?: string;
  runAt?: string;
  exactTiming: boolean;
  maxIterations?: number;
  runCount: number;
  paused: boolean;
  createdAt: string;
  lastRunAt?: string;
  nextRunAt?: string;
  lastError?: string;
}

// --- Sandboxed HTML Previews (app/internal/htmlpreview) ---

export interface HTMLPreviewView {
  id: string;
  threadId: string;
  title: string;
  width?: number;
  height?: number;
  bytes: number;
  createdAt: string;
  sandbox: string;
  csp: string;
  networkNote: string;
  srcdoc?: string;
}

// --- Blind Secret Requests ---

export type SecretDeliveryMode = 'env' | 'file';

export interface SecretRequestView {
  id: string;
  label: string;
  prompt: string;
  delivery: SecretDeliveryMode;
  envVar?: string;
  threadId?: string;
  caller?: string;
  createdAt?: string;
  expiresAt?: string;
}

// --- 6-Gate Worktree Audit & Reap (internal/worker/audit.go) ---

export interface IgnoredEntryView {
  path: string;
  size_bytes: number;
  large?: boolean;
}

export type Gate1Status = 'pass' | 'fail' | 'pending';

export interface WorktreeAuditGatesView {
  gate1_thread_inactive: Gate1Status;
  gate2_no_process_or_lease: boolean;
  gate3_unlocked_unprotected: boolean;
  gate4_clean_and_ignored_safe: boolean;
  gate5_merged_and_pushed: boolean;
  gate6_old_enough: boolean;
}

export type WorktreeClassification =
  | 'protected'
  | 'locked'
  | 'candidate_reap'
  | 'candidate_pending_gate1'
  | 'active_or_held'
  | (string & {});

export interface WorktreeAuditEntryView {
  name: string;
  path: string;
  is_main: boolean;
  is_current: boolean;
  exists: boolean;
  head?: string;
  branch?: string;
  detached?: boolean;
  locked?: boolean;
  locked_reason?: string;
  prunable?: boolean;
  dirty_files: number;
  status_error?: string;
  non_allowlisted_ignored?: IgnoredEntryView[];
  merged_into?: string[];
  commit_age_hours?: number | null;
  mtime_age_hours?: number | null;
  effective_age_hours?: number | null;
  blocking_processes?: string[];
  blocking_leases?: string[];
  gates: WorktreeAuditGatesView;
  failed_gates?: string[];
  classification: WorktreeClassification;
  size_mib?: number | null;
  file_count?: number | null;
  hardlinked_files_warning?: boolean;
}

export interface OrphanDirEntryView {
  name: string;
  path: string;
  empty: boolean;
  has_dot_git: boolean;
  age_hours?: number | null;
  size_mib?: number | null;
  file_count?: number | null;
}

export interface WorktreeAuditCountsView {
  total_registered: number;
  protected: number;
  locked: number;
  clean: number;
  dirty: number;
  merged_any: number;
  candidates_ready: number;
  candidates_pending_gate1: number;
  active_or_held: number;
  orphans: number;
  empty_orphans: number;
}

export interface WorktreeAuditReportView {
  root: string;
  timestamp_utc: string;
  gate1_provided: boolean;
  gate1_notice?: string;
  process_check_error?: string;
  lease_check_error?: string;
  integration_refs: string[];
  protected_branches: string[];
  worktrees_parents?: string[];
  stale_hours: number;
  counts: WorktreeAuditCountsView;
  worktrees: WorktreeAuditEntryView[];
  orphans?: OrphanDirEntryView[];
  total_worktrees_mib?: number | null;
  total_orphans_mib?: number | null;
  elapsed_ms: number;
}

export interface WorktreeReapResultView {
  dry_run: boolean;
  audit: WorktreeAuditReportView | null;
  removed_worktrees?: string[];
  removed_empty_orphans?: string[];
  skipped_worktrees?: string[];
  errors?: string[];
  pruned_metadata?: boolean;
}

// --- Hardware Lease Pools (internal/lease/lease.go & internal/config/config.go) ---

export interface LeaseGPUStatsView {
  vram_free_mb: number;
  vram_used_mb: number;
  vram_total_mb: number;
  util_pct: number;
  temp_c: number;
}

export interface LeaseHolderView {
  id: string;
  pool: string;
  owner: string;
  pid: number;
  pid_start_time?: number;
  managed: boolean;
  cmd: string;
  acquired_at: number;
  heartbeat_at: number;
  expires_at: number;
}

export interface LeaseWaiterView {
  id: string;
  pool: string;
  pid: number;
  pid_start_time?: number;
  owner: string;
  created_at: number;
}

export interface LeaseHistoryEventView {
  id: string;
  pool: string;
  owner: string;
  event: string;
  at: number;
}

export interface LeasePoolConfigView {
  max?: number;
  defaultTtlSec?: number;
  maxRuntimeSec?: number;
  minFreeRamGb?: number;
  minFreeVramMb?: number;
}

export interface LeasePoolStatusView {
  name: string;
  max: number;
  active: number;
  waiters: number;
  paused: boolean;
  pausedReason?: string;
  minFreeRamGb?: number;
  minFreeVramMb?: number;
  maxRuntimeSec?: number;
  defaultTtlSec?: number;
  holders: LeaseHolderView[];
}

export interface LeaseStatusReportView {
  time: number;
  lease_dir: string;
  priority: string;
  ram_free_gb: number;
  ram_total_gb: number;
  gpu: LeaseGPUStatsView | null;
  pools: Record<string, LeasePoolConfigView>;
  paused: Record<string, string>;
  active: LeaseHolderView[];
  waiters: LeaseWaiterView[];
  reaped_now: number;
  recent_history: LeaseHistoryEventView[];
}

// --- Pure Helpers ---

export type PRTone = 'ok' | 'err' | 'warn' | 'muted';

export type PRStateLabel = 'DRAFT' | 'OPEN' | 'MERGED' | 'CLOSED' | 'UNKNOWN';

/**
 * Returns the normalized display state for a linked PR.
 * Draft PRs that are still open display as DRAFT.
 */
export function formatPRStateLabel(pr: PRLinkView): PRStateLabel {
  const raw = pr.lastState?.state?.trim().toUpperCase();
  if (!raw) return 'UNKNOWN';
  if (raw === 'OPEN' && pr.lastState?.isDraft) return 'DRAFT';
  if (raw === 'OPEN' || raw === 'MERGED' || raw === 'CLOSED') return raw;
  return 'UNKNOWN';
}

/**
 * Returns a compact badge label for a linked PR chip, e.g. `#123 · OPEN`.
 */
export function formatPRBadgeLabel(pr: PRLinkView): string {
  const num = Number.isFinite(pr.number) && pr.number > 0 ? `#${pr.number}` : '#?';
  const state = formatPRStateLabel(pr);
  if (state === 'UNKNOWN') return num;
  return `${num} · ${state}`;
}

/**
 * Maps a PR checks status string to a semantic UI tone.
 */
export function prCheckTone(status: PRChecksStatus | string | undefined): PRTone {
  switch (status?.toLowerCase()) {
    case 'passing':
      return 'ok';
    case 'failing':
      return 'err';
    case 'pending':
      return 'warn';
    default:
      return 'muted';
  }
}

/**
 * Returns a compact review decision badge label, or empty string when absent.
 */
export function formatPRReviewLabel(decision?: string): string {
  switch (decision?.trim().toUpperCase()) {
    case 'APPROVED':
      return 'APPROVED';
    case 'CHANGES_REQUESTED':
      return 'CHANGES';
    case 'REVIEW_REQUIRED':
      return 'REVIEW';
    default:
      return '';
  }
}

/**
 * Formats a memory value in MB (MiB) as a GB string with one decimal place.
 */
export function formatMemoryGB(mb: number): string {
  if (!Number.isFinite(mb) || mb <= 0) return '0.0 GB';
  return `${(mb / 1024).toFixed(1)} GB`;
}

/**
 * Formats a byte count into a compact human-readable label.
 */
export function formatByteSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

/**
 * Formats a lease expiration timestamp (Unix epoch seconds or ISO string) as a
 * compact remaining TTL string relative to `nowSec` (defaults to current epoch seconds).
 */
export function formatLeaseTTL(
  expiresAt: number | string | null | undefined,
  nowSec: number = Date.now() / 1000,
): string {
  if (expiresAt === null || expiresAt === undefined || expiresAt === '') {
    return 'no expiry';
  }
  let targetSec: number;
  if (typeof expiresAt === 'number') {
    if (!Number.isFinite(expiresAt) || expiresAt <= 0) return 'no expiry';
    targetSec = expiresAt;
  } else {
    const parsedMs = Date.parse(expiresAt);
    if (!Number.isFinite(parsedMs)) return 'unknown';
    targetSec = parsedMs / 1000;
  }

  const remaining = Math.floor(targetSec - nowSec);
  if (remaining <= 0) return 'expired';
  if (remaining < 60) return `${remaining}s`;
  if (remaining < 3600) {
    const mins = Math.floor(remaining / 60);
    const secs = remaining % 60;
    return `${mins}m ${String(secs).padStart(2, '0')}s`;
  }
  if (remaining < 86400) {
    const hrs = Math.floor(remaining / 3600);
    const mins = Math.floor((remaining % 3600) / 60);
    return `${hrs}h ${String(mins).padStart(2, '0')}m`;
  }
  const days = Math.floor(remaining / 86400);
  const hrs = Math.floor((remaining % 86400) / 3600);
  return `${days}d ${hrs}h`;
}

/**
 * Joins raw `LeaseStatusReportView` maps and arrays into sorted per-pool status rows.
 */
export function deriveLeasePools(report: LeaseStatusReportView | null): LeasePoolStatusView[] {
  if (!report) return [];
  const names = new Set<string>();
  for (const name of Object.keys(report.pools ?? {})) names.add(name);
  for (const name of Object.keys(report.paused ?? {})) names.add(name);
  for (const h of report.active ?? []) names.add(h.pool);
  for (const w of report.waiters ?? []) names.add(w.pool);

  const sorted = [...names].sort((a, b) => a.localeCompare(b));
  return sorted.map((name) => {
    const cfg = report.pools?.[name] ?? {};
    const holders = (report.active ?? []).filter((h) => h.pool === name);
    const waiterCount = (report.waiters ?? []).filter((w) => w.pool === name).length;
    const pausedMap = report.paused ?? {};
    const isPaused = Object.prototype.hasOwnProperty.call(pausedMap, name);
    const reason = isPaused ? pausedMap[name] : undefined;
    return {
      name,
      max: cfg.max ?? 0,
      active: holders.length,
      waiters: waiterCount,
      paused: isPaused,
      pausedReason: reason,
      minFreeRamGb: cfg.minFreeRamGb,
      minFreeVramMb: cfg.minFreeVramMb,
      maxRuntimeSec: cfg.maxRuntimeSec,
      defaultTtlSec: cfg.defaultTtlSec,
      holders,
    };
  });
}

export interface AuditBlockedItem {
  name: string;
  path: string;
  classification: string;
  reasons: string[];
}

export interface AuditSummaryView {
  total: number;
  eligible: number;
  blocked: number;
  pendingGate1: number;
  protectedCount: number;
  lockedCount: number;
  activeOrHeld: number;
  orphans: number;
  emptyOrphans: number;
  blockedItems: AuditBlockedItem[];
}

/**
 * Formats concrete human-readable gate blocking reasons for one worktree audit entry.
 */
export function formatGateReason(entry: WorktreeAuditEntryView): string[] {
  const reasons: string[] = [];
  if (entry.failed_gates && entry.failed_gates.length > 0) {
    reasons.push(...entry.failed_gates);
  }
  if (entry.is_main && reasons.length === 0) {
    reasons.push('main worktree');
  }
  if (entry.is_current && reasons.length === 0) {
    reasons.push('current working tree');
  }
  if (entry.locked) {
    reasons.push(entry.locked_reason ? `locked: ${entry.locked_reason}` : 'locked');
  }
  if (entry.status_error) {
    reasons.push(`status error: ${entry.status_error}`);
  }
  if (entry.dirty_files > 0) {
    reasons.push(`${entry.dirty_files} dirty file${entry.dirty_files === 1 ? '' : 's'}`);
  }
  if (entry.blocking_processes && entry.blocking_processes.length > 0) {
    reasons.push(`process: ${entry.blocking_processes.join(', ')}`);
  }
  if (entry.blocking_leases && entry.blocking_leases.length > 0) {
    reasons.push(`lease: ${entry.blocking_leases.join(', ')}`);
  }
  if (entry.non_allowlisted_ignored && entry.non_allowlisted_ignored.length > 0) {
    reasons.push(
      `${entry.non_allowlisted_ignored.length} ignored file${entry.non_allowlisted_ignored.length === 1 ? '' : 's'}`,
    );
  }
  if (reasons.length === 0 && entry.classification !== 'candidate_reap') {
    reasons.push(entry.classification.replace(/_/g, ' '));
  }
  return reasons;
}

/**
 * Computes summary counts and per-worktree blocking reasons from a 6-gate audit report.
 */
export function summarizeAuditReport(report: WorktreeAuditReportView | null): AuditSummaryView {
  if (!report) {
    return {
      total: 0,
      eligible: 0,
      blocked: 0,
      pendingGate1: 0,
      protectedCount: 0,
      lockedCount: 0,
      activeOrHeld: 0,
      orphans: 0,
      emptyOrphans: 0,
      blockedItems: [],
    };
  }

  const counts = report.counts;
  const total = counts?.total_registered ?? report.worktrees?.length ?? 0;
  const eligible = counts?.candidates_ready ?? 0;
  const blocked = Math.max(0, total - eligible);
  const blockedItems: AuditBlockedItem[] = (report.worktrees ?? [])
    .filter((entry) => entry.classification !== 'candidate_reap')
    .map((entry) => ({
      name: entry.name,
      path: entry.path,
      classification: entry.classification,
      reasons: formatGateReason(entry),
    }));

  return {
    total,
    eligible,
    blocked,
    pendingGate1: counts?.candidates_pending_gate1 ?? 0,
    protectedCount: counts?.protected ?? 0,
    lockedCount: counts?.locked ?? 0,
    activeOrHeld: counts?.active_or_held ?? 0,
    orphans: counts?.orphans ?? report.orphans?.length ?? 0,
    emptyOrphans: counts?.empty_orphans ?? 0,
    blockedItems,
  };
}
