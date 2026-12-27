import { describe, expect, it } from 'vitest';
import {
  deriveLeasePools,
  formatByteSize,
  formatGateReason,
  formatLeaseTTL,
  formatMemoryGB,
  formatPRBadgeLabel,
  formatPRReviewLabel,
  formatPRStateLabel,
  prCheckTone,
  summarizeAuditReport,
  type LeaseStatusReportView,
  type PRLinkView,
  type WorktreeAuditEntryView,
  type WorktreeAuditReportView,
} from './parity';

function makePR(overrides: Partial<PRLinkView> = {}): PRLinkView {
  return {
    threadId: 'thread-1',
    url: 'https://github.com/org/repo/pull/123',
    ownerRepo: 'org/repo',
    number: 123,
    watched: true,
    linkedAt: '2026-12-27T00:00:00Z',
    updatedAt: '2026-12-27T00:05:00Z',
    lastState: {
      number: 123,
      title: 'Add parity components',
      url: 'https://github.com/org/repo/pull/123',
      state: 'OPEN',
      isDraft: false,
      headRefName: 'feat/parity',
      baseRefName: 'main',
      headRefOid: 'deadbeef',
      mergeable: 'MERGEABLE',
      reviewDecision: 'APPROVED',
      checks: {
        status: 'passing',
        total: 4,
        passing: 4,
        failing: 0,
        pending: 0,
        skipped: 0,
      },
    },
    ...overrides,
  };
}

function makeWorktree(overrides: Partial<WorktreeAuditEntryView> = {}): WorktreeAuditEntryView {
  return {
    name: 'wt-1',
    path: '/repo/.apex/workers/wt-1',
    is_main: false,
    is_current: false,
    exists: true,
    branch: 'worker/001-fix',
    dirty_files: 0,
    gates: {
      gate1_thread_inactive: 'pass',
      gate2_no_process_or_lease: true,
      gate3_unlocked_unprotected: true,
      gate4_clean_and_ignored_safe: true,
      gate5_merged_and_pushed: true,
      gate6_old_enough: true,
    },
    classification: 'candidate_reap',
    ...overrides,
  };
}

function makeAuditReport(overrides: Partial<WorktreeAuditReportView> = {}): WorktreeAuditReportView {
  return {
    root: '/repo',
    timestamp_utc: '2026-12-27T12:00:00Z',
    gate1_provided: true,
    integration_refs: ['origin/main'],
    protected_branches: ['main'],
    stale_hours: 24,
    counts: {
      total_registered: 4,
      protected: 1,
      locked: 1,
      clean: 3,
      dirty: 1,
      merged_any: 2,
      candidates_ready: 1,
      candidates_pending_gate1: 1,
      active_or_held: 0,
      orphans: 2,
      empty_orphans: 1,
    },
    worktrees: [
      makeWorktree({ name: 'wt-ready', classification: 'candidate_reap' }),
      makeWorktree({
        name: 'main',
        is_main: true,
        classification: 'protected',
        gates: {
          gate1_thread_inactive: 'fail',
          gate2_no_process_or_lease: true,
          gate3_unlocked_unprotected: false,
          gate4_clean_and_ignored_safe: false,
          gate5_merged_and_pushed: false,
          gate6_old_enough: false,
        },
        dirty_files: 2,
        failed_gates: ['gate3_unlocked_unprotected'],
      }),
      makeWorktree({
        name: 'wt-locked',
        locked: true,
        locked_reason: 'manual pin',
        classification: 'locked',
      }),
      makeWorktree({
        name: 'wt-pending',
        classification: 'candidate_pending_gate1',
        blocking_leases: ['gpu:lease-9'],
      }),
    ],
    elapsed_ms: 42.5,
    ...overrides,
  };
}

describe('parity helpers', () => {
  describe('formatPRBadgeLabel & formatPRStateLabel', () => {
    it('formats open, draft, merged, closed, and unknown PR states', () => {
      expect(formatPRBadgeLabel(makePR())).toBe('#123 · OPEN');
      expect(
        formatPRBadgeLabel(
          makePR({
            number: 45,
            lastState: { ...makePR().lastState!, state: 'OPEN', isDraft: true },
          }),
        ),
      ).toBe('#45 · DRAFT');
      expect(
        formatPRBadgeLabel(
          makePR({
            number: 99,
            lastState: { ...makePR().lastState!, state: 'MERGED', isDraft: false },
          }),
        ),
      ).toBe('#99 · MERGED');
      expect(
        formatPRBadgeLabel(
          makePR({
            number: 100,
            lastState: { ...makePR().lastState!, state: 'CLOSED', isDraft: false },
          }),
        ),
      ).toBe('#100 · CLOSED');
      expect(formatPRBadgeLabel(makePR({ lastState: undefined }))).toBe('#123');
      expect(formatPRStateLabel(makePR({ lastState: undefined }))).toBe('UNKNOWN');
      expect(
        formatPRStateLabel(
          makePR({ lastState: { ...makePR().lastState!, state: 'SOMETHING_ELSE' } }),
        ),
      ).toBe('UNKNOWN');
      expect(formatPRBadgeLabel(makePR({ number: 0, lastState: undefined }))).toBe('#?');
    });
  });

  describe('prCheckTone', () => {
    it('maps check statuses to semantic tones', () => {
      expect(prCheckTone('passing')).toBe('ok');
      expect(prCheckTone('PASSING')).toBe('ok');
      expect(prCheckTone('failing')).toBe('err');
      expect(prCheckTone('pending')).toBe('warn');
      expect(prCheckTone('none')).toBe('muted');
      expect(prCheckTone(undefined)).toBe('muted');
      expect(prCheckTone('unknown')).toBe('muted');
    });
  });

  describe('formatPRReviewLabel', () => {
    it('returns compact labels for known review decisions', () => {
      expect(formatPRReviewLabel('APPROVED')).toBe('APPROVED');
      expect(formatPRReviewLabel('CHANGES_REQUESTED')).toBe('CHANGES');
      expect(formatPRReviewLabel('REVIEW_REQUIRED')).toBe('REVIEW');
      expect(formatPRReviewLabel('')).toBe('');
      expect(formatPRReviewLabel(undefined)).toBe('');
    });
  });

  describe('formatMemoryGB & formatByteSize', () => {
    it('formats MB values to GB with one decimal place', () => {
      expect(formatMemoryGB(0)).toBe('0.0 GB');
      expect(formatMemoryGB(-512)).toBe('0.0 GB');
      expect(formatMemoryGB(Number.NaN)).toBe('0.0 GB');
      expect(formatMemoryGB(512)).toBe('0.5 GB');
      expect(formatMemoryGB(2048)).toBe('2.0 GB');
      expect(formatMemoryGB(24576)).toBe('24.0 GB');
      expect(formatMemoryGB(12288)).toBe('12.0 GB');
    });

    it('formats byte sizes cleanly', () => {
      expect(formatByteSize(0)).toBe('0 B');
      expect(formatByteSize(-10)).toBe('0 B');
      expect(formatByteSize(512)).toBe('512 B');
      expect(formatByteSize(1536)).toBe('1.5 KB');
      expect(formatByteSize(2 * 1024 * 1024)).toBe('2.0 MB');
    });
  });

  describe('formatLeaseTTL', () => {
    const now = 1_700_000_000;

    it('handles missing, invalid, and expired expirations', () => {
      expect(formatLeaseTTL(null, now)).toBe('no expiry');
      expect(formatLeaseTTL(undefined, now)).toBe('no expiry');
      expect(formatLeaseTTL('', now)).toBe('no expiry');
      expect(formatLeaseTTL(0, now)).toBe('no expiry');
      expect(formatLeaseTTL(-1, now)).toBe('no expiry');
      expect(formatLeaseTTL('not-a-date', now)).toBe('unknown');
      expect(formatLeaseTTL(now, now)).toBe('expired');
      expect(formatLeaseTTL(now - 30, now)).toBe('expired');
    });

    it('formats numeric epoch seconds across ranges', () => {
      expect(formatLeaseTTL(now + 45, now)).toBe('45s');
      expect(formatLeaseTTL(now + 192, now)).toBe('3m 12s');
      expect(formatLeaseTTL(now + 3600 * 2 + 300, now)).toBe('2h 05m');
      expect(formatLeaseTTL(now + 86400 + 3600 * 4, now)).toBe('1d 4h');
    });

    it('formats ISO timestamp strings', () => {
      const iso = new Date((now + 125) * 1000).toISOString();
      expect(formatLeaseTTL(iso, now)).toBe('2m 05s');
    });
  });

  describe('deriveLeasePools', () => {
    it('merges pool config, paused state, active holders, and waiters in sorted order', () => {
      expect(deriveLeasePools(null)).toEqual([]);

      const report: LeaseStatusReportView = {
        time: 1_700_000_000,
        lease_dir: '/tmp/leases',
        priority: 'normal',
        ram_free_gb: 20,
        ram_total_gb: 64,
        gpu: null,
        pools: {
          gpu: { max: 2, minFreeVramMb: 4000, defaultTtlSec: 1800 },
          build: { max: 4, minFreeRamGb: 8 },
        },
        paused: { gpu: 'maintenance' },
        active: [
          {
            id: 'l1',
            pool: 'gpu',
            owner: 'worker-001',
            pid: 4242,
            managed: true,
            cmd: 'pytest -m gpu',
            acquired_at: 1_699_999_000,
            heartbeat_at: 1_699_999_990,
            expires_at: 1_700_000_600,
          },
          {
            id: 'l2',
            pool: 'orphan-pool',
            owner: 'worker-002',
            pid: 5151,
            managed: false,
            cmd: 'custom-task',
            acquired_at: 1_699_999_500,
            heartbeat_at: 1_699_999_990,
            expires_at: 1_700_000_120,
          },
        ],
        waiters: [
          {
            id: 'w1',
            pool: 'gpu',
            pid: 6000,
            owner: 'worker-003',
            created_at: 1_699_999_995,
          },
        ],
        reaped_now: 0,
        recent_history: [],
      };

      const pools = deriveLeasePools(report);
      expect(pools.map((p) => p.name)).toEqual(['build', 'gpu', 'orphan-pool']);
      expect(pools[0]).toMatchObject({ name: 'build', max: 4, active: 0, waiters: 0, paused: false });
      expect(pools[1]).toMatchObject({
        name: 'gpu',
        max: 2,
        active: 1,
        waiters: 1,
        paused: true,
        pausedReason: 'maintenance',
      });
      expect(pools[2]).toMatchObject({
        name: 'orphan-pool',
        max: 0,
        active: 1,
        waiters: 0,
        paused: false,
      });
    });
  });

  describe('summarizeAuditReport & formatGateReason', () => {
    it('returns empty summary for null report', () => {
      expect(summarizeAuditReport(null)).toEqual({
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
      });
    });

    it('summarizes eligible vs blocked counts and extracts per-worktree gate reasons', () => {
      const summary = summarizeAuditReport(makeAuditReport());
      expect(summary.total).toBe(4);
      expect(summary.eligible).toBe(1);
      expect(summary.blocked).toBe(3);
      expect(summary.pendingGate1).toBe(1);
      expect(summary.protectedCount).toBe(1);
      expect(summary.lockedCount).toBe(1);
      expect(summary.orphans).toBe(2);
      expect(summary.emptyOrphans).toBe(1);
      expect(summary.blockedItems).toHaveLength(3);

      const mainItem = summary.blockedItems.find((i) => i.name === 'main');
      expect(mainItem?.reasons).toContain('gate3_unlocked_unprotected');
      expect(mainItem?.reasons).toContain('2 dirty files');

      const lockedItem = summary.blockedItems.find((i) => i.name === 'wt-locked');
      expect(lockedItem?.reasons).toContain('locked: manual pin');

      const pendingItem = summary.blockedItems.find((i) => i.name === 'wt-pending');
      expect(pendingItem?.reasons).toContain('lease: gpu:lease-9');
    });

    it('formats fallback classification reason when no explicit blocker is attached', () => {
      const entry = makeWorktree({
        classification: 'active_or_held',
        dirty_files: 0,
        locked: false,
        failed_gates: [],
      });
      expect(formatGateReason(entry)).toEqual(['active or held']);
    });
  });
});
