<script lang="ts">
  import {
    deriveLeasePools,
    formatGateReason,
    formatLeaseTTL,
    formatMemoryGB,
    summarizeAuditReport,
    type LeaseStatusReportView,
    type WorktreeAuditReportView,
  } from './parity';

  interface Props {
    leaseStatus: LeaseStatusReportView | null;
    auditReport: WorktreeAuditReportView | null;
    loading?: boolean;
    onRefreshLease: () => void;
    onPausePool: (pool: string) => void;
    onResumePool: (pool: string) => void;
    onReapLeases: () => void;
    onAuditWorktrees: () => void;
    onReapDryRun: () => void;
    onReapApply: () => void;
  }

  let {
    leaseStatus,
    auditReport,
    loading = false,
    onRefreshLease,
    onPausePool,
    onResumePool,
    onReapLeases,
    onAuditWorktrees,
    onReapDryRun,
    onReapApply,
  }: Props = $props();

  let confirmingApply = $state(false);

  const pools = $derived(deriveLeasePools(leaseStatus));
  const auditSummary = $derived(summarizeAuditReport(auditReport));

  const ramUsedPct = $derived.by(() => {
    if (!leaseStatus || leaseStatus.ram_total_gb <= 0) return 0;
    const used = Math.max(0, leaseStatus.ram_total_gb - leaseStatus.ram_free_gb);
    return Math.min(100, Math.round((used / leaseStatus.ram_total_gb) * 100));
  });

  const vramUsedPct = $derived.by(() => {
    const gpu = leaseStatus?.gpu;
    if (!gpu || gpu.vram_total_mb <= 0) return 0;
    return Math.min(100, Math.round((gpu.vram_used_mb / gpu.vram_total_mb) * 100));
  });

  const canApplyReap = $derived(!loading && auditSummary.eligible > 0);

  function handleConfirmApply(): void {
    confirmingApply = false;
    onReapApply();
  }

  $effect(() => {
    if (auditSummary.eligible === 0) {
      confirmingApply = false;
    }
  });
</script>

<div class="lr-pane">
  <header class="lr-header">
    <div class="lr-title-group">
      <span class="lr-badge">LEASES &amp; REAPER</span>
      {#if leaseStatus}
        <span class="lr-meta tabular-nums">
          {pools.length} pool{pools.length === 1 ? '' : 's'} ·
          {leaseStatus.active.length} active ·
          {leaseStatus.waiters.length} waiting
        </span>
      {:else}
        <span class="lr-meta">No lease snapshot loaded</span>
      {/if}
    </div>
    <div class="lr-controls">
      <button type="button" class="lr-btn" disabled={loading} onclick={onReapLeases}>
        Reap Leases
      </button>
      <button type="button" class="lr-btn" disabled={loading} onclick={onRefreshLease}>
        {loading ? 'Loading…' : 'Refresh'}
      </button>
    </div>
  </header>

  <div class="lr-scroll">
    <!-- 1. Hardware Headroom -->
    <section class="lr-section">
      <div class="section-head">
        <h2>Hardware Headroom</h2>
        {#if leaseStatus?.priority}
          <span class="pill mono">priority:{leaseStatus.priority}</span>
        {/if}
      </div>

      {#if !leaseStatus}
        <div class="empty-row">Refresh to inspect RAM, GPU VRAM, and active lease pools.</div>
      {:else}
        <div class="headroom-grid">
          <div class="meter-card">
            <div class="meter-head">
              <span class="meter-label">System RAM</span>
              <span class="meter-value tabular-nums">
                {leaseStatus.ram_free_gb.toFixed(1)} GB free / {leaseStatus.ram_total_gb.toFixed(1)} GB
              </span>
            </div>
            <div
              class="meter-track"
              role="progressbar"
              aria-label="System RAM usage"
              aria-valuemin={0}
              aria-valuemax={100}
              aria-valuenow={ramUsedPct}
            >
              <div
                class="meter-fill"
                class:warn={ramUsedPct >= 80 && ramUsedPct < 92}
                class:err={ramUsedPct >= 92}
                style:width="{ramUsedPct}%"
              ></div>
            </div>
          </div>

          <div class="meter-card">
            <div class="meter-head">
              <span class="meter-label">GPU VRAM</span>
              {#if leaseStatus.gpu}
                <span class="meter-value tabular-nums">
                  {formatMemoryGB(leaseStatus.gpu.vram_free_mb)} free /
                  {formatMemoryGB(leaseStatus.gpu.vram_total_mb)}
                </span>
              {:else}
                <span class="muted">Unavailable</span>
              {/if}
            </div>
            {#if leaseStatus.gpu}
              <div
                class="meter-track"
                role="progressbar"
                aria-label="GPU VRAM usage"
                aria-valuemin={0}
                aria-valuemax={100}
                aria-valuenow={vramUsedPct}
              >
                <div
                  class="meter-fill"
                  class:warn={vramUsedPct >= 80 && vramUsedPct < 92}
                  class:err={vramUsedPct >= 92}
                  style:width="{vramUsedPct}%"
                ></div>
              </div>
              <div class="gpu-sub tabular-nums">
                <span>util {leaseStatus.gpu.util_pct}%</span>
                <span>{leaseStatus.gpu.temp_c}°C</span>
              </div>
            {:else}
              <div class="meter-track">
                <div class="meter-fill" style:width="0%"></div>
              </div>
            {/if}
          </div>
        </div>
      {/if}
    </section>

    <!-- 2. Lease Pools -->
    <section class="lr-section">
      <div class="section-head">
        <h2>Lease Pools</h2>
        <span class="pill tabular-nums">{pools.length}</span>
      </div>

      {#if pools.length === 0}
        <div class="empty-row">No hardware lease pools configured.</div>
      {:else}
        <div class="pool-grid">
          {#each pools as pool (pool.name)}
            <article class="pool-card" class:is-paused={pool.paused}>
              <div class="pool-head">
                <div class="pool-name-group">
                  <span class="pool-name mono">{pool.name}</span>
                  <span class="pill tabular-nums">
                    {pool.active}/{pool.max || '∞'}
                  </span>
                  {#if pool.waiters > 0}
                    <span class="pill warn tabular-nums">{pool.waiters} wait</span>
                  {/if}
                  {#if pool.paused}
                    <span class="state-chip paused">PAUSED</span>
                  {/if}
                </div>
                {#if pool.paused}
                  <button
                    type="button"
                    class="lr-btn small"
                    disabled={loading}
                    onclick={() => onResumePool(pool.name)}
                  >
                    Resume
                  </button>
                {:else}
                  <button
                    type="button"
                    class="lr-btn small"
                    disabled={loading}
                    onclick={() => onPausePool(pool.name)}
                  >
                    Pause
                  </button>
                {/if}
              </div>

              {#if pool.paused && pool.pausedReason}
                <div class="paused-reason">{pool.pausedReason}</div>
              {/if}

              {#if pool.holders.length === 0}
                <div class="empty-row">No active holders.</div>
              {:else}
                <div class="holder-list">
                  {#each pool.holders as holder (holder.id)}
                    <div class="holder-row">
                      <span class="holder-owner mono truncate" title={holder.owner}>
                        {holder.owner}
                      </span>
                      <span class="holder-pid mono muted tabular-nums">pid:{holder.pid}</span>
                      <span class="holder-cmd truncate" title={holder.cmd}>{holder.cmd || '—'}</span>
                      <span class="holder-ttl mono tabular-nums">
                        {formatLeaseTTL(holder.expires_at)}
                      </span>
                    </div>
                  {/each}
                </div>
              {/if}
            </article>
          {/each}
        </div>
      {/if}
    </section>

    <!-- 3. 6-Gate Worktree Audit & Reaper -->
    <section class="lr-section">
      <div class="section-head">
        <h2>6-Gate Worktree Audit</h2>
        <div class="lr-controls">
          <button type="button" class="lr-btn small" disabled={loading} onclick={onAuditWorktrees}>
            Audit
          </button>
          <button type="button" class="lr-btn small" disabled={loading} onclick={onReapDryRun}>
            Dry Run
          </button>
          <button
            type="button"
            class="lr-btn small danger-outline"
            disabled={!canApplyReap || confirmingApply}
            onclick={() => (confirmingApply = true)}
          >
            Reap Apply
          </button>
        </div>
      </div>

      {#if confirmingApply}
        <div class="confirm-bar" role="alertdialog" aria-label="Confirm worktree reap">
          <span>
            Remove <strong>{auditSummary.eligible}</strong> eligible worktree{auditSummary.eligible === 1
              ? ''
              : 's'} that passed all 6 safety gates?
          </span>
          <div class="lr-controls">
            <button
              type="button"
              class="lr-btn small"
              disabled={loading}
              onclick={() => (confirmingApply = false)}
            >
              Cancel
            </button>
            <button
              type="button"
              class="lr-btn small danger-solid"
              disabled={loading}
              onclick={handleConfirmApply}
            >
              Confirm Reap
            </button>
          </div>
        </div>
      {/if}

      {#if !auditReport}
        <div class="empty-row">Run Audit or Dry Run to evaluate all 6 fail-closed safety gates.</div>
      {:else}
        {#if auditReport.gate1_notice}
          <div class="audit-notice">{auditReport.gate1_notice}</div>
        {/if}
        {#if auditReport.process_check_error || auditReport.lease_check_error}
          <div class="audit-error" role="alert">
            {#if auditReport.process_check_error}
              <div>Process check error: {auditReport.process_check_error}</div>
            {/if}
            {#if auditReport.lease_check_error}
              <div>Lease check error: {auditReport.lease_check_error}</div>
            {/if}
          </div>
        {/if}

        <div class="summary-grid tabular-nums">
          <div class="stat-tile">
            <span class="stat-label">Total</span>
            <strong class="stat-value">{auditSummary.total}</strong>
          </div>
          <div class="stat-tile ok">
            <span class="stat-label">Eligible</span>
            <strong class="stat-value">{auditSummary.eligible}</strong>
          </div>
          <div class="stat-tile warn">
            <span class="stat-label">Blocked</span>
            <strong class="stat-value">{auditSummary.blocked}</strong>
          </div>
          <div class="stat-tile">
            <span class="stat-label">Pending G1</span>
            <strong class="stat-value">{auditSummary.pendingGate1}</strong>
          </div>
          <div class="stat-tile">
            <span class="stat-label">Protected</span>
            <strong class="stat-value">{auditSummary.protectedCount}</strong>
          </div>
          <div class="stat-tile">
            <span class="stat-label">Locked</span>
            <strong class="stat-value">{auditSummary.lockedCount}</strong>
          </div>
          <div class="stat-tile">
            <span class="stat-label">Orphans</span>
            <strong class="stat-value">{auditSummary.orphans}</strong>
          </div>
        </div>

        {#if auditReport.worktrees.length === 0}
          <div class="empty-row">No registered worktrees reported.</div>
        {:else}
          <div class="wt-list">
            {#each auditReport.worktrees as wt (wt.path)}
              {@const reasons = formatGateReason(wt)}
              <div class="wt-row" class:eligible={wt.classification === 'candidate_reap'}>
                <div class="wt-main">
                  <span class="wt-name mono truncate" title={wt.path}>{wt.name}</span>
                  {#if wt.branch}
                    <code class="branch-chip truncate">{wt.branch}</code>
                  {/if}
                  <span
                    class="class-chip"
                    class:is-eligible={wt.classification === 'candidate_reap'}
                    class:is-pending={wt.classification === 'candidate_pending_gate1'}
                    class:is-locked={wt.classification === 'locked'}
                  >
                    {wt.classification.replace(/_/g, ' ')}
                  </span>
                </div>
                <div class="gate-dots" aria-label="Safety gates G1 through G6">
                  <span
                    class="gate-dot"
                    class:g-ok={wt.gates.gate1_thread_inactive === 'pass'}
                    class:g-warn={wt.gates.gate1_thread_inactive === 'pending'}
                    class:g-err={wt.gates.gate1_thread_inactive === 'fail'}
                    title="Gate 1: thread inactive ({wt.gates.gate1_thread_inactive})"
                  >G1</span>
                  <span
                    class="gate-dot"
                    class:g-ok={wt.gates.gate2_no_process_or_lease}
                    class:g-err={!wt.gates.gate2_no_process_or_lease}
                    title="Gate 2: no process or lease"
                  >G2</span>
                  <span
                    class="gate-dot"
                    class:g-ok={wt.gates.gate3_unlocked_unprotected}
                    class:g-err={!wt.gates.gate3_unlocked_unprotected}
                    title="Gate 3: unlocked and unprotected"
                  >G3</span>
                  <span
                    class="gate-dot"
                    class:g-ok={wt.gates.gate4_clean_and_ignored_safe}
                    class:g-err={!wt.gates.gate4_clean_and_ignored_safe}
                    title="Gate 4: clean and ignored safe"
                  >G4</span>
                  <span
                    class="gate-dot"
                    class:g-ok={wt.gates.gate5_merged_and_pushed}
                    class:g-err={!wt.gates.gate5_merged_and_pushed}
                    title="Gate 5: merged and pushed"
                  >G5</span>
                  <span
                    class="gate-dot"
                    class:g-ok={wt.gates.gate6_old_enough}
                    class:g-err={!wt.gates.gate6_old_enough}
                    title="Gate 6: old enough"
                  >G6</span>
                </div>
                {#if reasons.length > 0}
                  <div class="wt-reasons muted">
                    {reasons.join(' · ')}
                  </div>
                {/if}
              </div>
            {/each}
          </div>
        {/if}
      {/if}
    </section>
  </div>
</div>

<style>
  .lr-pane {
    display: flex;
    flex-direction: column;
    height: 100%;
    min-height: 0;
    background: var(--bg, #0b0c0f);
    color: var(--text, var(--fg, #eceef2));
    font-size: var(--text-sm, 12px);
  }

  .lr-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 12px;
    min-height: 40px;
    border-bottom: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    background: var(--surface, var(--bg-surface, #181b23));
    flex-shrink: 0;
  }

  .lr-title-group {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .lr-badge {
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.06em;
    padding: 2px 6px;
    border-radius: var(--radius-xs, 4px);
    background: var(--accent-soft, rgba(94, 158, 255, 0.14));
    color: var(--accent, #5e9eff);
    flex-shrink: 0;
  }

  .lr-meta {
    font-size: 11px;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .lr-controls {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }

  .lr-btn {
    background: var(--bg, #0b0c0f);
    color: var(--text, var(--fg, #eceef2));
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 4px 8px;
    font-size: 11px;
    font-weight: 500;
    cursor: pointer;
  }

  .lr-btn.small {
    padding: 2px 7px;
    font-size: 10px;
  }

  .lr-btn:hover:not(:disabled) {
    border-color: var(--accent, #5e9eff);
  }

  .lr-btn.danger-outline:not(:disabled) {
    color: var(--err, #f85149);
    border-color: color-mix(in srgb, var(--err, #f85149) 40%, transparent);
  }

  .lr-btn.danger-outline:hover:not(:disabled) {
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    border-color: var(--err, #f85149);
  }

  .lr-btn.danger-solid {
    background: var(--err, #f85149);
    border-color: transparent;
    color: #ffffff;
  }

  .lr-scroll {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    padding: 12px;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .lr-section {
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-sm, 6px);
    background: var(--surface, var(--bg-surface, #181b23));
    padding: 10px 12px;
  }

  .section-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    margin-bottom: 8px;
    flex-wrap: wrap;
  }

  .section-head h2 {
    margin: 0;
    font-size: 11px;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.06em;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .pill {
    font-size: 10px;
    padding: 1px 6px;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .pill.warn {
    color: var(--warn, #d29922);
    border-color: color-mix(in srgb, var(--warn, #d29922) 45%, transparent);
  }

  .headroom-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 8px;
  }

  .meter-card {
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 8px 10px;
    display: flex;
    flex-direction: column;
    gap: 6px;
    min-height: 58px;
  }

  .meter-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
    font-size: 11px;
  }

  .meter-label {
    font-weight: 600;
  }

  .meter-value {
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .meter-track {
    height: 6px;
    width: 100%;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
    overflow: hidden;
  }

  .meter-fill {
    height: 100%;
    background: var(--accent, #5e9eff);
    border-radius: inherit;
    transition: width var(--dur-fast, 120ms) var(--ease-out, ease-out);
  }

  .meter-fill.warn {
    background: var(--warn, #d29922);
  }

  .meter-fill.err {
    background: var(--err, #f85149);
  }

  .gpu-sub {
    display: flex;
    gap: 10px;
    font-size: 10px;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .pool-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
    gap: 8px;
  }

  .pool-card {
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 8px 10px;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .pool-card.is-paused {
    border-color: color-mix(in srgb, var(--warn, #d29922) 45%, transparent);
  }

  .pool-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .pool-name-group {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
    min-width: 0;
  }

  .pool-name {
    font-weight: 700;
    font-size: 12px;
  }

  .state-chip {
    font-size: 9px;
    font-weight: 700;
    letter-spacing: 0.05em;
    padding: 1px 5px;
    border-radius: var(--radius-xs, 4px);
  }

  .state-chip.paused {
    background: var(--warn-soft, rgba(210, 153, 34, 0.15));
    color: var(--warn, #d29922);
  }

  .paused-reason {
    font-size: 11px;
    color: var(--warn, #d29922);
  }

  .holder-list {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .holder-row {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 11px;
    padding: 3px 6px;
    border-radius: var(--radius-xs, 4px);
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
  }

  .holder-owner {
    font-weight: 600;
    color: var(--accent, #5e9eff);
    max-width: 110px;
  }

  .holder-cmd {
    flex: 1;
    min-width: 0;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .holder-ttl {
    flex-shrink: 0;
    font-size: 10px;
  }

  .confirm-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    flex-wrap: wrap;
    padding: 8px 10px;
    margin-bottom: 8px;
    border-radius: var(--radius-xs, 4px);
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    border: 1px solid color-mix(in srgb, var(--err, #f85149) 40%, transparent);
    font-size: 11px;
  }

  .audit-notice {
    padding: 6px 9px;
    margin-bottom: 8px;
    border-radius: var(--radius-xs, 4px);
    background: var(--warn-soft, rgba(210, 153, 34, 0.15));
    color: var(--warn, #d29922);
    font-size: 11px;
  }

  .audit-error {
    padding: 6px 9px;
    margin-bottom: 8px;
    border-radius: var(--radius-xs, 4px);
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    color: var(--err, #f85149);
    font-size: 11px;
  }

  .summary-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(84px, 1fr));
    gap: 6px;
    margin-bottom: 10px;
  }

  .stat-tile {
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 6px 8px;
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-height: 46px;
  }

  .stat-tile.ok {
    border-color: color-mix(in srgb, var(--ok, #3fb950) 40%, transparent);
  }

  .stat-tile.ok .stat-value {
    color: var(--ok, #3fb950);
  }

  .stat-tile.warn {
    border-color: color-mix(in srgb, var(--warn, #d29922) 40%, transparent);
  }

  .stat-tile.warn .stat-value {
    color: var(--warn, #d29922);
  }

  .stat-label {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .stat-value {
    font-size: 14px;
    line-height: 1.2;
  }

  .wt-list {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .wt-row {
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 6px 8px;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .wt-row.eligible {
    border-color: color-mix(in srgb, var(--ok, #3fb950) 35%, transparent);
  }

  .wt-main {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .wt-name {
    font-weight: 600;
    font-size: 11px;
  }

  .branch-chip {
    font-family: var(--font-mono, monospace);
    font-size: 10px;
    padding: 1px 5px;
    border-radius: var(--radius-xs, 4px);
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
    color: var(--muted, var(--fg-muted, #939aa8));
    max-width: 180px;
  }

  .class-chip {
    margin-left: auto;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    padding: 1px 5px;
    border-radius: var(--radius-xs, 4px);
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
    color: var(--muted, var(--fg-muted, #939aa8));
    flex-shrink: 0;
  }

  .class-chip.is-eligible {
    background: var(--ok-soft, rgba(63, 185, 80, 0.14));
    color: var(--ok, #3fb950);
  }

  .class-chip.is-pending {
    background: var(--warn-soft, rgba(210, 153, 34, 0.15));
    color: var(--warn, #d29922);
  }

  .class-chip.is-locked {
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    color: var(--err, #f85149);
  }

  .gate-dots {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  .gate-dot {
    font-family: var(--font-mono, monospace);
    font-size: 9px;
    font-weight: 700;
    padding: 1px 4px;
    border-radius: 3px;
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .gate-dot.g-ok {
    background: var(--ok-soft, rgba(63, 185, 80, 0.14));
    color: var(--ok, #3fb950);
  }

  .gate-dot.g-warn {
    background: var(--warn-soft, rgba(210, 153, 34, 0.15));
    color: var(--warn, #d29922);
  }

  .gate-dot.g-err {
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    color: var(--err, #f85149);
  }

  .wt-reasons {
    font-size: 10px;
    line-height: 1.35;
  }

  .empty-row {
    color: var(--muted, var(--fg-muted, #939aa8));
    font-size: 11px;
    padding: 3px 0;
  }

  .mono {
    font-family: var(--font-mono, monospace);
  }

  .muted {
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .truncate {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .tabular-nums {
    font-variant-numeric: tabular-nums;
  }
</style>
