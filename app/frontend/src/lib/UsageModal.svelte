<script module lang="ts">
  export interface UsageBudgetConfig {
    harnessId: string;
    limitTokens: number;
    limitCostUsd?: number;
    period: 'daily' | 'weekly' | 'monthly' | string;
    updatedAt?: string;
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
    limitTokens: number;
    limitPeriod: string;
    usedPercent: number;
    remainingTokens: number;
    remainingPercent: number;
    nativeContextSize?: number;
    customLimit?: boolean;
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
    budgets: Record<string, UsageBudgetConfig>;
  }
</script>

<script lang="ts">
  interface Props {
    open: boolean;
    snapshot: UsageStatsSnapshot | null;
    loading: boolean;
    windowDays: number;
    onClose: () => void;
    onChangeWindow: (days: number) => void;
    onSaveBudget: (harnessId: string, limitTokens: number, period: string) => void | Promise<void>;
    onRefresh: () => void;
  }

  let {
    open,
    snapshot,
    loading,
    windowDays,
    onClose,
    onChangeWindow,
    onSaveBudget,
    onRefresh,
  }: Props = $props();

  const WINDOWS = [
    { days: 1, label: '24h' },
    { days: 7, label: '7d' },
    { days: 30, label: '30d' },
  ] as const;

  const PERIODS = [
    { value: 'daily', label: 'Daily' },
    { value: 'weekly', label: 'Weekly' },
    { value: 'monthly', label: 'Monthly' },
  ] as const;

  // Chart geometry
  const CHART_W = 680;
  const CHART_H = 196;
  const PAD_L = 48;
  const PAD_R = 16;
  const PAD_T = 16;
  const PAD_B = 28;
  const PLOT_W = CHART_W - PAD_L - PAD_R;
  const PLOT_H = CHART_H - PAD_T - PAD_B;

  let hoveredIdx = $state<number | null>(null);
  let editingHarness = $state<string | null>(null);
  let editLimitInput = $state('');
  let editPeriod = $state('weekly');
  let savingHarness = $state<string | null>(null);
  let editError = $state<string | null>(null);

  const series = $derived(snapshot?.series ?? []);
  const providers = $derived(snapshot?.providers ?? []);
  const models = $derived(snapshot?.models ?? []);

  const maxSeriesTokens = $derived.by(() => {
    let m = 0;
    for (const pt of series) {
      if (pt.totalTokens > m) m = pt.totalTokens;
    }
    return m;
  });

  const yAxisMax = $derived.by(() => {
    if (maxSeriesTokens <= 0) return 1000;
    const mag = Math.pow(10, Math.floor(Math.log10(maxSeriesTokens)));
    const norm = maxSeriesTokens / mag;
    const nice = norm <= 1.2 ? 1.2 : norm <= 2 ? 2 : norm <= 5 ? 5 : 10;
    return Math.ceil(nice * mag);
  });

  const yTicks = $derived([0, 0.25, 0.5, 0.75, 1].map((frac) => ({
    frac,
    value: Math.round(yAxisMax * frac),
    y: PAD_T + PLOT_H * (1 - frac),
  })));

  const chartPoints = $derived.by(() => {
    const n = series.length;
    if (n === 0) return [];
    const stepX = n === 1 ? 0 : PLOT_W / (n - 1);
    const barW = Math.max(4, Math.min(22, (PLOT_W / Math.max(n, 1)) * 0.58));
    return series.map((pt, i) => {
      const x = n === 1 ? PAD_L + PLOT_W / 2 : PAD_L + i * stepX;
      const ratio = yAxisMax > 0 ? Math.min(1, pt.totalTokens / yAxisMax) : 0;
      const y = PAD_T + PLOT_H * (1 - ratio);
      const barH = Math.max(0, PAD_T + PLOT_H - y);
      return { pt, i, x, y, barW, barH };
    });
  });

  const linePath = $derived.by(() => {
    if (chartPoints.length === 0) return '';
    return chartPoints
      .map((p, idx) => `${idx === 0 ? 'M' : 'L'} ${p.x.toFixed(1)} ${p.y.toFixed(1)}`)
      .join(' ');
  });

  const areaPath = $derived.by(() => {
    if (chartPoints.length === 0) return '';
    const first = chartPoints[0];
    const last = chartPoints[chartPoints.length - 1];
    const baseY = (PAD_T + PLOT_H).toFixed(1);
    return `${linePath} L ${last.x.toFixed(1)} ${baseY} L ${first.x.toFixed(1)} ${baseY} Z`;
  });

  const hoveredPoint = $derived(
    hoveredIdx !== null && hoveredIdx >= 0 && hoveredIdx < chartPoints.length
      ? chartPoints[hoveredIdx]
      : null,
  );

  const maxModelTokens = $derived.by(() => {
    let m = 0;
    for (const row of models) {
      if (row.totalTokens > m) m = row.totalTokens;
    }
    return m;
  });

  function shouldShowXLabel(index: number, total: number): boolean {
    if (total <= 8) return true;
    if (index === 0 || index === total - 1) return true;
    const stride = total <= 14 ? 2 : total <= 24 ? 4 : 5;
    return index % stride === 0;
  }

  function formatTokens(n: number): string {
    if (!Number.isFinite(n) || n <= 0) return '0';
    if (n >= 1_000_000_000) return `${(n / 1_000_000_000).toFixed(2)}B`;
    if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(n >= 10_000_000 ? 1 : 2)}M`;
    if (n >= 1_000) return `${(n / 1_000).toFixed(n >= 100_000 ? 0 : 1)}K`;
    return Math.round(n).toLocaleString();
  }

  function formatCost(usd: number): string {
    if (!Number.isFinite(usd) || usd <= 0) return '$0.00';
    if (usd < 0.01) return `$${usd.toFixed(4)}`;
    return `$${usd.toFixed(2)}`;
  }

  function formatTooltipTime(pt: UsageTimePoint): string {
    const dt = new Date(pt.timestamp);
    if (Number.isNaN(dt.getTime())) return pt.label;
    if (snapshot?.granularity === 'hour') {
      return dt.toLocaleString(undefined, {
        month: 'short',
        day: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
      });
    }
    return dt.toLocaleDateString(undefined, {
      weekday: 'short',
      month: 'short',
      day: 'numeric',
    });
  }

  function usageTone(usedPercent: number): 'ok' | 'warn' | 'err' {
    if (usedPercent >= 90) return 'err';
    if (usedPercent >= 75) return 'warn';
    return 'ok';
  }

  function parseTokenInput(raw: string): number | null {
    const trimmed = raw.trim().toLowerCase().replace(/,/g, '').replace(/_/g, '');
    if (!trimmed) return null;
    const match = /^(\d+(?:\.\d+)?)\s*([kmb])?$/.exec(trimmed);
    if (!match) return null;
    const base = Number(match[1]);
    if (!Number.isFinite(base) || base <= 0) return null;
    const suffix = match[2];
    const mult = suffix === 'b' ? 1e9 : suffix === 'm' ? 1e6 : suffix === 'k' ? 1e3 : 1;
    const val = Math.round(base * mult);
    return val > 0 ? val : null;
  }

  function startEditBudget(p: ProviderUsageBucket): void {
    editingHarness = p.harnessId;
    editLimitInput = formatEditableLimit(p.limitTokens);
    editPeriod = p.limitPeriod || 'weekly';
    editError = null;
  }

  function formatEditableLimit(limit: number): string {
    if (limit >= 1_000_000 && limit % 1_000_000 === 0) return `${limit / 1_000_000}M`;
    if (limit >= 1_000 && limit % 1_000 === 0) return `${limit / 1_000}K`;
    return String(limit);
  }

  function cancelEditBudget(): void {
    editingHarness = null;
    editError = null;
  }

  async function submitBudget(harnessId: string): Promise<void> {
    const parsed = parseTokenInput(editLimitInput);
    if (parsed === null) {
      editError = 'Enter a positive number (e.g. 5M, 500K, or 1000000)';
      return;
    }
    savingHarness = harnessId;
    editError = null;
    try {
      await onSaveBudget(harnessId, parsed, editPeriod);
      editingHarness = null;
    } catch (err) {
      editError = err instanceof Error ? err.message : String(err);
    } finally {
      savingHarness = null;
    }
  }

  function handleKeydown(event: KeyboardEvent): void {
    if (!open) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      if (editingHarness !== null) {
        cancelEditBudget();
      } else {
        onClose();
      }
    }
  }

  $effect(() => {
    if (!open) {
      hoveredIdx = null;
      editingHarness = null;
      editError = null;
    }
  });
</script>

<svelte:window onkeydown={handleKeydown} />

{#if open}
  <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
  <div
    class="backdrop"
    data-slot="modal-backdrop"
    role="dialog"
    aria-modal="true"
    aria-labelledby="usage-modal-title"
    tabindex="-1"
    onclick={(e) => {
      if (e.target === e.currentTarget) onClose();
    }}
    onkeydown={handleKeydown}
  >
    <div class="modal" data-slot="modal-sheet">
      <header class="modal-head" data-slot="modal-header">
        <div class="head-title">
          <span class="head-icon" aria-hidden="true">
            <svg width="15" height="15" viewBox="0 0 16 16" fill="none">
              <path
                d="M2.5 12.5V8.5M6.2 12.5V5.5M9.8 12.5V7M13.5 12.5V3.5"
                stroke="currentColor"
                stroke-width="1.6"
                stroke-linecap="round"
              />
            </svg>
          </span>
          <div>
            <h2 id="usage-modal-title" class="modal-heading">Usage &amp; Limits</h2>
            <span class="head-sub">Token consumption, estimated cost, and per-provider quota</span>
          </div>
        </div>

        <div class="head-controls">
          <div class="segmented" role="group" aria-label="Time range">
            {#each WINDOWS as w (w.days)}
              <button
                type="button"
                class="seg-btn"
                class:active={windowDays === w.days}
                onclick={() => onChangeWindow(w.days)}
              >
                {w.label}
              </button>
            {/each}
          </div>

          <button
            type="button"
            class="btn-icon"
            onclick={onRefresh}
            disabled={loading}
            aria-label="Refresh usage"
            title="Refresh"
          >
            <svg
              class:spin={loading}
              width="14"
              height="14"
              viewBox="0 0 16 16"
              fill="none"
              aria-hidden="true"
            >
              <path
                d="M13.5 8a5.5 5.5 0 1 1-1.35-3.6M13.5 2.75v2.75h-2.75"
                stroke="currentColor"
                stroke-width="1.5"
                stroke-linecap="round"
                stroke-linejoin="round"
              />
            </svg>
          </button>

          <button
            type="button"
            class="btn-icon"
            onclick={onClose}
            aria-label="Close usage dashboard"
            title="Close (Esc)"
          >
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
              <path
                d="M4 4l8 8M12 4l-8 8"
                stroke="currentColor"
                stroke-width="1.6"
                stroke-linecap="round"
              />
            </svg>
          </button>
        </div>
      </header>

      <div class="modal-body" data-slot="modal-body">
        {#if loading && !snapshot}
          <div class="empty-state">Loading usage metrics…</div>
        {:else}
          <!-- SUMMARY KPI STRIP -->
          <section class="kpi-grid" aria-label="Usage summary">
            <div class="kpi-card">
              <span class="kpi-label">Total Tokens</span>
              <strong class="kpi-value mono">{formatTokens(snapshot?.totalTokens ?? 0)}</strong>
              <span class="kpi-meta mono">
                {formatTokens(snapshot?.totalInputTokens ?? 0)} in ·
                {formatTokens(snapshot?.totalOutputTokens ?? 0)} out ·
                {formatTokens(snapshot?.totalCachedTokens ?? 0)} cached
              </span>
            </div>
            <div class="kpi-card">
              <span class="kpi-label">Estimated Cost</span>
              <strong class="kpi-value mono">{formatCost(snapshot?.totalEstimatedCostUsd ?? 0)}</strong>
              <span class="kpi-meta">ACP reported + token pricing</span>
            </div>
            <div class="kpi-card">
              <span class="kpi-label">Completed Turns</span>
              <strong class="kpi-value mono">{(snapshot?.totalTurns ?? 0).toLocaleString()}</strong>
              <span class="kpi-meta">Across {windowDays === 1 ? 'last 24h' : `last ${windowDays}d`}</span>
            </div>
            <div class="kpi-card">
              <span class="kpi-label">Active Sessions</span>
              <strong class="kpi-value mono">{(snapshot?.totalSessions ?? 0).toLocaleString()}</strong>
              <span class="kpi-meta">Live &amp; persisted threads</span>
            </div>
          </section>

          <!-- USAGE OVER TIME CHART -->
          <section class="section" aria-labelledby="usage-chart-heading">
            <div class="section-head">
              <div>
                <h3 id="usage-chart-heading" class="section-title">Usage Over Time</h3>
                <span class="section-sub">
                  {snapshot?.granularity === 'hour' ? 'Hourly' : 'Daily'} token volume — hover any bucket for details
                </span>
              </div>
              {#if hoveredPoint}
                <div class="chart-inline-readout mono">
                  <span class="readout-time">{formatTooltipTime(hoveredPoint.pt)}</span>
                  <span class="readout-val">{formatTokens(hoveredPoint.pt.totalTokens)} tok</span>
                  <span class="readout-muted">{hoveredPoint.pt.turnCount} turns</span>
                  <span class="readout-muted">{formatCost(hoveredPoint.pt.estimatedCostUsd)}</span>
                </div>
              {/if}
            </div>

            <div
              class="chart-card"
              role="img"
              aria-label="Usage over time chart"
              onmouseleave={() => (hoveredIdx = null)}
            >
              {#if chartPoints.length === 0}
                <div class="chart-empty">No usage recorded in this time window.</div>
              {:else}
                <svg
                  class="chart-svg"
                  viewBox="0 0 {CHART_W} {CHART_H}"
                  preserveAspectRatio="xMidYMid meet"
                >
                  <defs>
                    <linearGradient id="usage-area-grad" x1="0" y1="0" x2="0" y2="1">
                      <stop offset="0%" stop-color="var(--accent)" stop-opacity="0.32" />
                      <stop offset="100%" stop-color="var(--accent)" stop-opacity="0.02" />
                    </linearGradient>
                  </defs>

                  <!-- Y-axis gridlines & labels -->
                  {#each yTicks as tick (tick.frac)}
                    <line
                      x1={PAD_L}
                      y1={tick.y}
                      x2={CHART_W - PAD_R}
                      y2={tick.y}
                      class="grid-line"
                    />
                    <text x={PAD_L - 8} y={tick.y + 3.5} text-anchor="end" class="axis-label">
                      {formatTokens(tick.value)}
                    </text>
                  {/each}

                  <!-- Area fill -->
                  {#if maxSeriesTokens > 0}
                    <path d={areaPath} fill="url(#usage-area-grad)" />
                  {/if}

                  <!-- Subtle bars for each bucket -->
                  {#each chartPoints as p (p.i)}
                    {#if p.barH > 0}
                      <rect
                        x={p.x - p.barW / 2}
                        y={p.y}
                        width={p.barW}
                        height={p.barH}
                        rx="2"
                        class="chart-bar"
                        class:hovered={hoveredIdx === p.i}
                      />
                    {/if}
                  {/each}

                  <!-- Trend line -->
                  {#if maxSeriesTokens > 0}
                    <path d={linePath} fill="none" class="chart-line" />
                  {/if}

                  <!-- Active hover vertical guide & point -->
                  {#if hoveredPoint}
                    <line
                      x1={hoveredPoint.x}
                      y1={PAD_T}
                      x2={hoveredPoint.x}
                      y2={PAD_T + PLOT_H}
                      class="hover-guide"
                    />
                    <circle cx={hoveredPoint.x} cy={hoveredPoint.y} r="4.5" class="hover-dot" />
                  {/if}

                  <!-- X-axis labels -->
                  {#each chartPoints as p (p.i)}
                    {#if shouldShowXLabel(p.i, chartPoints.length)}
                      <text x={p.x} y={CHART_H - 8} text-anchor="middle" class="axis-label">
                        {p.pt.label}
                      </text>
                    {/if}
                  {/each}

                  <!-- Interactive hover columns -->
                  {#each chartPoints as p (p.i)}
                    {@const hitW = PLOT_W / Math.max(chartPoints.length, 1)}
                    <rect
                      x={p.x - hitW / 2}
                      y={PAD_T}
                      width={hitW}
                      height={PLOT_H}
                      fill="transparent"
                      class="hit-col"
                      role="presentation"
                      onmouseenter={() => (hoveredIdx = p.i)}
                    />
                  {/each}
                </svg>

                {#if hoveredPoint}
                  {@const tipLeftPct = Math.min(82, Math.max(18, (hoveredPoint.x / CHART_W) * 100))}
                  <div class="chart-tooltip" style="left: {tipLeftPct}%;">
                    <div class="tip-title">{formatTooltipTime(hoveredPoint.pt)}</div>
                    <div class="tip-row">
                      <span>Total</span>
                      <strong class="mono">{formatTokens(hoveredPoint.pt.totalTokens)}</strong>
                    </div>
                    <div class="tip-row muted">
                      <span>In / Out / Cached</span>
                      <span class="mono">
                        {formatTokens(hoveredPoint.pt.inputTokens)} /
                        {formatTokens(hoveredPoint.pt.outputTokens)} /
                        {formatTokens(hoveredPoint.pt.cachedTokens)}
                      </span>
                    </div>
                    <div class="tip-row muted">
                      <span>Turns · Cost</span>
                      <span class="mono">
                        {hoveredPoint.pt.turnCount} · {formatCost(hoveredPoint.pt.estimatedCostUsd)}
                      </span>
                    </div>
                  </div>
                {/if}
              {/if}
            </div>
          </section>

          <!-- PER-PROVIDER REMAINING USAGE CARDS -->
          <section class="section" aria-labelledby="usage-providers-heading">
            <div class="section-head">
              <div>
                <h3 id="usage-providers-heading" class="section-title">Provider Quota &amp; Remaining Usage</h3>
                <span class="section-sub">Edit any provider's token budget to match your actual plan limit</span>
              </div>
            </div>

            <div class="provider-grid">
              {#each providers as p (p.harnessId)}
                {@const tone = usageTone(p.usedPercent)}
                {@const barPct = Math.min(100, Math.max(0, p.usedPercent))}
                <article class="provider-card">
                  <div class="provider-head">
                    <div class="provider-title-row">
                      <span class="provider-name">{p.displayName}</span>
                      <span class="period-pill">{p.limitPeriod}</span>
                    </div>
                    <span class="rem-badge tone-{tone} mono">
                      {p.remainingPercent.toFixed(1)}% left
                    </span>
                  </div>

                  <div
                    class="progress-track"
                    role="progressbar"
                    aria-valuenow={Math.round(barPct)}
                    aria-valuemin={0}
                    aria-valuemax={100}
                    aria-label="{p.displayName} quota usage"
                  >
                    <div class="progress-fill tone-{tone}" style="width: {barPct}%;"></div>
                  </div>

                  <div class="quota-numbers mono">
                    <span>
                      <strong>{formatTokens(p.totalTokens)}</strong>
                      <span class="muted"> / {formatTokens(p.limitTokens)}</span>
                    </span>
                    <span class="muted">{formatTokens(p.remainingTokens)} left</span>
                  </div>

                  <div class="provider-meta">
                    <span>{p.turnCount} turns · {p.sessionCount} sessions</span>
                    <span class="mono">{formatCost(p.estimatedCostUsd)}</span>
                  </div>
                  {#if p.nativeContextSize && p.nativeContextSize > 0}
                    <div class="provider-native mono">
                      ACP context window: {formatTokens(p.nativeContextSize)}
                    </div>
                  {/if}

                  {#if editingHarness === p.harnessId}
                    <form
                      class="budget-form"
                      onsubmit={(e) => {
                        e.preventDefault();
                        void submitBudget(p.harnessId);
                      }}
                    >
                      <div class="budget-inputs">
                        <input
                          type="text"
                          class="budget-input mono"
                          bind:value={editLimitInput}
                          placeholder="e.g. 5M"
                          aria-label="Token limit for {p.displayName}"
                        />
                        <select
                          class="budget-select"
                          bind:value={editPeriod}
                          aria-label="Quota period for {p.displayName}"
                        >
                          {#each PERIODS as per (per.value)}
                            <option value={per.value}>{per.label}</option>
                          {/each}
                        </select>
                      </div>
                      {#if editError}
                        <div class="budget-error">{editError}</div>
                      {/if}
                      <div class="budget-actions">
                        <button
                          type="submit"
                          class="btn-primary"
                          disabled={savingHarness === p.harnessId}
                        >
                          {savingHarness === p.harnessId ? 'Saving…' : 'Save'}
                        </button>
                        <button type="button" class="btn-ghost" onclick={cancelEditBudget}>
                          Cancel
                        </button>
                      </div>
                    </form>
                  {:else}
                    <div class="provider-foot">
                      <button
                        type="button"
                        class="btn-link"
                        onclick={() => startEditBudget(p)}
                      >
                        Edit limit
                      </button>
                      {#if p.customLimit}
                        <span class="custom-tag">Custom</span>
                      {/if}
                    </div>
                  {/if}
                </article>
              {/each}
            </div>
          </section>

          <!-- PER-MODEL BREAKDOWN TABLE -->
          <section class="section" aria-labelledby="usage-models-heading">
            <div class="section-head">
              <div>
                <h3 id="usage-models-heading" class="section-title">Model Breakdown</h3>
                <span class="section-sub">Sorted by total tokens in the selected window</span>
              </div>
            </div>

            {#if models.length === 0}
              <div class="table-empty">No model activity recorded in this time window.</div>
            {:else}
              <div class="table-wrap">
                <table class="model-table">
                  <thead>
                    <tr>
                      <th>Model</th>
                      <th class="num">Turns</th>
                      <th class="num">Input</th>
                      <th class="num">Output</th>
                      <th class="num">Cached</th>
                      <th class="num">Total</th>
                      <th class="num">Est. Cost</th>
                    </tr>
                  </thead>
                  <tbody>
                    {#each models as row (`${row.harnessId}:${row.model}`)}
                      {@const sharePct =
                        maxModelTokens > 0 ? Math.max(2, (row.totalTokens / maxModelTokens) * 100) : 0}
                      <tr>
                        <td>
                          <div class="model-cell">
                            <span class="model-name mono">{row.model}</span>
                            <span class="harness-chip">{row.harnessId}</span>
                          </div>
                          <div class="share-track">
                            <div class="share-fill" style="width: {sharePct}%;"></div>
                          </div>
                        </td>
                        <td class="num mono">{row.turnCount}</td>
                        <td class="num mono muted">{formatTokens(row.inputTokens)}</td>
                        <td class="num mono muted">{formatTokens(row.outputTokens)}</td>
                        <td class="num mono muted">{formatTokens(row.cachedTokens)}</td>
                        <td class="num mono strong">{formatTokens(row.totalTokens)}</td>
                        <td class="num mono">{formatCost(row.estimatedCostUsd)}</td>
                      </tr>
                    {/each}
                  </tbody>
                </table>
              </div>
            {/if}
          </section>
        {/if}
      </div>
    </div>
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: var(--backdrop, rgba(4, 5, 8, 0.68));
    backdrop-filter: blur(8px);
    -webkit-backdrop-filter: blur(8px);
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 20px;
    z-index: 60;
    overscroll-behavior: contain;
    animation: um-fade-in 120ms cubic-bezier(0.22, 1, 0.36, 1);
  }

  .modal {
    width: min(820px, calc(100vw - 32px));
    max-height: min(88vh, 840px);
    background: var(--bg-elevated, #13151b);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xl, 14px);
    box-shadow: var(--shadow-lg, 0 24px 60px rgba(0, 0, 0, 0.62));
    color: var(--fg, #eceef2);
    font-family: var(--font-sans, system-ui, sans-serif);
    display: flex;
    flex-direction: column;
    overflow: hidden;
    animation: um-pop-in 160ms cubic-bezier(0.22, 1, 0.36, 1);
  }

  .mono {
    font-family: var(--font-mono, ui-monospace, monospace);
    font-variant-numeric: tabular-nums;
  }

  .muted {
    color: var(--fg-muted, #939aa8);
  }

  .strong {
    font-weight: 600;
    color: var(--fg, #eceef2);
  }

  .modal-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 14px 18px;
    border-bottom: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    background: var(--bg, #0b0c0f);
    flex-shrink: 0;
    flex-wrap: wrap;
  }

  .head-title {
    display: flex;
    align-items: center;
    gap: 10px;
    min-width: 0;
  }

  .head-icon {
    width: 28px;
    height: 28px;
    border-radius: var(--radius-sm, 6px);
    background: var(--accent-soft, rgba(94, 158, 255, 0.14));
    color: var(--accent, #5e9eff);
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
  }

  .modal-heading {
    margin: 0;
    font-size: 14px;
    font-weight: 600;
    letter-spacing: -0.01em;
    color: var(--fg, #eceef2);
  }

  .head-sub {
    display: block;
    font-size: 11px;
    color: var(--fg-muted, #939aa8);
  }

  .head-controls {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .segmented {
    display: inline-flex;
    background: var(--bg-elevated, #13151b);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-sm, 6px);
    padding: 2px;
    gap: 2px;
  }

  .seg-btn {
    border: none;
    background: transparent;
    color: var(--fg-muted, #939aa8);
    font-size: 11px;
    font-weight: 500;
    padding: 4px 9px;
    border-radius: 4px;
    cursor: pointer;
    transition: background-color 120ms ease, color 120ms ease;
  }

  .seg-btn:hover {
    color: var(--fg, #eceef2);
  }

  .seg-btn.active {
    background: var(--accent-soft, rgba(94, 158, 255, 0.16));
    color: var(--accent, #5e9eff);
    font-weight: 600;
  }

  .btn-icon {
    width: 28px;
    height: 28px;
    padding: 0;
    border-radius: var(--radius-sm, 6px);
    border: 1px solid transparent;
    background: transparent;
    color: var(--fg-muted, #939aa8);
    display: inline-flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    transition: background-color 120ms ease, color 120ms ease;
  }

  .btn-icon:hover:not(:disabled) {
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
    color: var(--fg, #eceef2);
  }

  .btn-icon:disabled {
    opacity: 0.5;
    cursor: default;
  }

  .spin {
    animation: um-spin 0.9s linear infinite;
  }

  .modal-body {
    padding: 18px 20px 22px;
    overflow-y: auto;
    overscroll-behavior: contain;
    display: flex;
    flex-direction: column;
    gap: 20px;
    flex: 1 1 auto;
    min-height: 0;
  }

  .empty-state,
  .chart-empty,
  .table-empty {
    padding: 28px 16px;
    text-align: center;
    font-size: 12px;
    color: var(--fg-muted, #939aa8);
    border: 1px dashed var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-md, 8px);
  }

  .kpi-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(165px, 1fr));
    gap: 10px;
  }

  .kpi-card {
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-md, 8px);
    padding: 11px 13px;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .kpi-label {
    font-size: 11px;
    color: var(--fg-muted, #939aa8);
    text-transform: uppercase;
    letter-spacing: 0.04em;
  }

  .kpi-value {
    font-size: 18px;
    font-weight: 600;
    color: var(--fg, #eceef2);
    line-height: 1.2;
  }

  .kpi-meta {
    font-size: 11px;
    color: var(--fg-muted, #939aa8);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .section {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .section-head {
    display: flex;
    align-items: flex-end;
    justify-content: space-between;
    gap: 12px;
    flex-wrap: wrap;
  }

  .section-title {
    margin: 0;
    font-size: 13px;
    font-weight: 600;
    color: var(--fg, #eceef2);
  }

  .section-sub {
    display: block;
    font-size: 11px;
    color: var(--fg-muted, #939aa8);
  }

  .chart-inline-readout {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: 11px;
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-sm, 6px);
    padding: 4px 8px;
  }

  .readout-time {
    color: var(--fg, #eceef2);
    font-weight: 500;
  }

  .readout-val {
    color: var(--accent, #5e9eff);
    font-weight: 600;
  }

  .readout-muted {
    color: var(--fg-muted, #939aa8);
  }

  .chart-card {
    position: relative;
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-md, 8px);
    padding: 10px 10px 6px;
  }

  .chart-svg {
    width: 100%;
    height: auto;
    display: block;
    overflow: visible;
  }

  .grid-line {
    stroke: var(--border, rgba(255, 255, 255, 0.08));
    stroke-width: 1;
    stroke-dasharray: 2 3;
  }

  .axis-label {
    fill: var(--fg-muted, #939aa8);
    font-size: 10px;
    font-family: var(--font-mono, ui-monospace, monospace);
  }

  .chart-bar {
    fill: var(--accent, #5e9eff);
    fill-opacity: 0.22;
    transition: fill-opacity 100ms ease;
  }

  .chart-bar.hovered {
    fill-opacity: 0.52;
  }

  .chart-line {
    stroke: var(--accent, #5e9eff);
    stroke-width: 2;
    stroke-linejoin: round;
    stroke-linecap: round;
  }

  .hover-guide {
    stroke: var(--border-strong, rgba(255, 255, 255, 0.2));
    stroke-width: 1;
    stroke-dasharray: 3 3;
  }

  .hover-dot {
    fill: var(--accent, #5e9eff);
    stroke: var(--bg, #0b0c0f);
    stroke-width: 2;
  }

  .hit-col {
    cursor: crosshair;
  }

  .chart-tooltip {
    position: absolute;
    top: 10px;
    transform: translateX(-50%);
    pointer-events: none;
    background: var(--bg-elevated, #13151b);
    border: 1px solid var(--border-strong, rgba(255, 255, 255, 0.17));
    border-radius: var(--radius-sm, 6px);
    padding: 7px 10px;
    box-shadow: var(--shadow-md, 0 10px 28px rgba(0, 0, 0, 0.48));
    min-width: 176px;
    z-index: 5;
    display: flex;
    flex-direction: column;
    gap: 3px;
    font-size: 11px;
  }

  .tip-title {
    font-weight: 600;
    color: var(--fg, #eceef2);
    margin-bottom: 2px;
  }

  .tip-row {
    display: flex;
    justify-content: space-between;
    gap: 10px;
  }

  .provider-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(228px, 1fr));
    gap: 10px;
  }

  .provider-card {
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-md, 8px);
    padding: 12px 13px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .provider-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .provider-title-row {
    display: flex;
    align-items: center;
    gap: 6px;
  }

  .provider-name {
    font-size: 13px;
    font-weight: 600;
    color: var(--fg, #eceef2);
  }

  .period-pill {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    color: var(--fg-muted, #939aa8);
    background: var(--bg-elevated, #13151b);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: 999px;
    padding: 1px 6px;
  }

  .rem-badge {
    font-size: 11px;
    font-weight: 600;
    padding: 2px 7px;
    border-radius: 999px;
  }

  .rem-badge.tone-ok {
    color: var(--ok, #3fb950);
    background: var(--ok-soft, rgba(63, 185, 80, 0.14));
  }

  .rem-badge.tone-warn {
    color: var(--warn, #d29922);
    background: var(--warn-soft, rgba(210, 153, 34, 0.15));
  }

  .rem-badge.tone-err {
    color: var(--err, #f85149);
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
  }

  .progress-track {
    width: 100%;
    height: 7px;
    border-radius: 999px;
    background: var(--bg-elevated, #13151b);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.06));
    overflow: hidden;
  }

  .progress-fill {
    height: 100%;
    border-radius: 999px;
    transition: width 220ms cubic-bezier(0.22, 1, 0.36, 1);
  }

  .progress-fill.tone-ok {
    background: var(--ok, #3fb950);
  }

  .progress-fill.tone-warn {
    background: var(--warn, #d29922);
  }

  .progress-fill.tone-err {
    background: var(--err, #f85149);
  }

  .quota-numbers {
    display: flex;
    justify-content: space-between;
    font-size: 11px;
    gap: 6px;
  }

  .provider-meta {
    display: flex;
    justify-content: space-between;
    font-size: 11px;
    color: var(--fg-muted, #939aa8);
  }

  .provider-native {
    font-size: 10px;
    color: var(--fg-muted, #939aa8);
  }

  .provider-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding-top: 4px;
    border-top: 1px solid var(--border-subtle, rgba(255, 255, 255, 0.06));
  }

  .btn-link {
    border: none;
    background: transparent;
    color: var(--accent, #5e9eff);
    font-size: 11px;
    font-weight: 500;
    padding: 2px 0;
    cursor: pointer;
  }

  .btn-link:hover {
    text-decoration: underline;
  }

  .custom-tag {
    font-size: 10px;
    color: var(--fg-muted, #939aa8);
  }

  .budget-form {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding-top: 6px;
    border-top: 1px solid var(--border-subtle, rgba(255, 255, 255, 0.06));
  }

  .budget-inputs {
    display: flex;
    gap: 6px;
  }

  .budget-input,
  .budget-select {
    background: var(--bg-elevated, #13151b);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.12));
    border-radius: var(--radius-xs, 4px);
    color: var(--fg, #eceef2);
    font-size: 11px;
    padding: 4px 7px;
  }

  .budget-input {
    flex: 1 1 auto;
    min-width: 0;
  }

  .budget-input:focus,
  .budget-select:focus {
    outline: none;
    border-color: var(--accent, #5e9eff);
  }

  .budget-error {
    font-size: 11px;
    color: var(--err, #f85149);
  }

  .budget-actions {
    display: flex;
    gap: 6px;
  }

  .btn-primary {
    border: none;
    border-radius: var(--radius-xs, 4px);
    background: var(--accent, #5e9eff);
    color: var(--accent-fg, #ffffff);
    font-size: 11px;
    font-weight: 600;
    padding: 4px 10px;
    cursor: pointer;
  }

  .btn-primary:disabled {
    opacity: 0.6;
    cursor: default;
  }

  .btn-ghost {
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--fg-muted, #939aa8);
    font-size: 11px;
    padding: 4px 9px;
    cursor: pointer;
  }

  .btn-ghost:hover {
    color: var(--fg, #eceef2);
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
  }

  .table-wrap {
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-md, 8px);
    background: var(--bg, #0b0c0f);
    overflow-x: auto;
  }

  .model-table {
    width: 100%;
    border-collapse: collapse;
    font-size: 12px;
  }

  .model-table th {
    text-align: left;
    font-size: 10px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    color: var(--fg-muted, #939aa8);
    padding: 8px 11px;
    border-bottom: 1px solid var(--border, rgba(255, 255, 255, 0.095));
  }

  .model-table td {
    padding: 8px 11px;
    border-bottom: 1px solid var(--border-subtle, rgba(255, 255, 255, 0.05));
    vertical-align: middle;
  }

  .model-table tbody tr:last-child td {
    border-bottom: none;
  }

  .model-table .num {
    text-align: right;
    white-space: nowrap;
  }

  .model-cell {
    display: flex;
    align-items: center;
    gap: 6px;
  }

  .model-name {
    font-size: 12px;
    color: var(--fg, #eceef2);
  }

  .harness-chip {
    font-size: 10px;
    text-transform: uppercase;
    color: var(--fg-muted, #939aa8);
    background: var(--bg-elevated, #13151b);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: 4px;
    padding: 1px 5px;
  }

  .share-track {
    margin-top: 4px;
    height: 3px;
    width: 100%;
    max-width: 160px;
    border-radius: 999px;
    background: var(--bg-elevated, #13151b);
    overflow: hidden;
  }

  .share-fill {
    height: 100%;
    border-radius: 999px;
    background: var(--accent, #5e9eff);
    opacity: 0.7;
  }

  @keyframes um-fade-in {
    from {
      opacity: 0;
    }
    to {
      opacity: 1;
    }
  }

  @keyframes um-pop-in {
    from {
      opacity: 0;
      transform: translateY(6px) scale(0.985);
    }
    to {
      opacity: 1;
      transform: translateY(0) scale(1);
    }
  }

  @keyframes um-spin {
    to {
      transform: rotate(360deg);
    }
  }
</style>
