<script lang="ts">
  import LeaseReaperPanel from './LeaseReaperPanel.svelte';
  import { formatError, type BackendClient } from './backend';
  import {
    summarizeAuditReport,
    type LeaseStatusReportView,
    type WorktreeAuditReportView,
  } from './parity';

  interface Props {
    client: BackendClient;
    repoPath: string;
    activeThreadPaths?: string[];
    activeThreadBranches?: string[];
  }

  let { client, repoPath, activeThreadPaths = [], activeThreadBranches = [] }: Props = $props();

  let leaseStatus = $state<LeaseStatusReportView | null>(null);
  let auditReport = $state<WorktreeAuditReportView | null>(null);
  let loading = $state(false);
  let statusNotice = $state('');

  async function refreshLease(): Promise<void> {
    loading = true;
    statusNotice = '';
    try {
      leaseStatus = await client.getLeaseStatus(repoPath);
    } catch (err) {
      statusNotice = formatError(err);
    } finally {
      loading = false;
    }
  }

  async function runAudit(): Promise<void> {
    if (!repoPath) return;
    loading = true;
    statusNotice = '';
    try {
      auditReport = await client.auditWorktrees(repoPath, activeThreadPaths, activeThreadBranches);
    } catch (err) {
      statusNotice = formatError(err);
    } finally {
      loading = false;
    }
  }

  async function runReap(apply: boolean): Promise<void> {
    if (!repoPath) return;
    loading = true;
    statusNotice = '';
    try {
      const res = await client.reapWorktrees(repoPath, apply, activeThreadPaths, activeThreadBranches);
      const sum = summarizeAuditReport(res.audit ?? null);
      statusNotice = apply
        ? `Reaped ${res.removed_worktrees?.length ?? 0} worktree(s).`
        : `Dry run: ${sum.eligible} eligible, ${sum.blocked} blocked.`;
      if (res.audit) {
        auditReport = res.audit;
      } else {
        await runAudit();
      }
    } catch (err) {
      statusNotice = formatError(err);
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    const _r = repoPath;
    void _r;
    void refreshLease();
    if (repoPath) {
      void runAudit();
    }
  });
</script>

<div class="leases-tab-wrap">
  {#if statusNotice}
    <div class="leases-notice" role="status">{statusNotice}</div>
  {/if}
  <div class="leases-body">
    <LeaseReaperPanel
      {leaseStatus}
      {auditReport}
      {loading}
      onRefreshLease={() => void refreshLease()}
      onPausePool={(pool) => void client.pauseLeasePool(repoPath, pool).then(refreshLease)}
      onResumePool={(pool) => void client.resumeLeasePool(repoPath, pool).then(refreshLease)}
      onReapLeases={() => void client.reapLeases(repoPath).then(refreshLease)}
      onAuditWorktrees={() => void runAudit()}
      onReapDryRun={() => void runReap(false)}
      onReapApply={() => void runReap(true)}
    />
  </div>
</div>

<style>
  .leases-tab-wrap {
    display: flex;
    flex-direction: column;
    height: 100%;
    min-height: 0;
  }
  .leases-notice {
    padding: 6px 12px;
    font-size: 11px;
    border-bottom: 1px solid var(--border, #252a33);
    background: var(--surface, #12151a);
    color: var(--accent, #7cc4fa);
  }
  .leases-body {
    flex: 1;
    min-height: 0;
    overflow: auto;
  }
</style>
