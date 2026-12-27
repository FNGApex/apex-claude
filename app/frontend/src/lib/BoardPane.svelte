<script lang="ts">
  import { formatLedgerId, apexEventMatches } from './apex';
  import { parseApexError, type BackendClient } from './backend';
  import type {
    ApexChangedEvent,
    BoardAttentionItem,
    BoardSnapshot,
  } from './types';

  interface Props {
    client: BackendClient;
    repoPath: string;
    apexRevision: number;
    lastApexEvent: ApexChangedEvent | null;
    onOpenLedgerItem?: (repoPath: string, agent: string, itemId: number) => void;
    onLabelChange?: (label: string) => void;
  }

  let {
    client,
    repoPath,
    apexRevision,
    lastApexEvent,
    onOpenLedgerItem,
    onLabelChange,
  }: Props = $props();

  let snapshot = $state<BoardSnapshot | null>(null);
  let loading = $state(false);
  let error = $state('');
  let selectedCoordinator = $state<string>('');
  let statusFilter = $state<'all' | 'open' | 'in-progress' | 'closed'>('all');
  let resolvingId = $state<string | null>(null);

  let reqToken = 0;

  async function refresh(): Promise<void> {
    if (!repoPath) return;
    const token = ++reqToken;
    loading = true;
    error = '';
    try {
      const snap = await client.getBoard(repoPath, '');
      if (token !== reqToken) return;
      snapshot = snap;
      const needsCount = snap.needsYou?.length ?? 0;
      const label = needsCount > 0 ? `Board (${needsCount})` : 'Board';
      onLabelChange?.(label);
    } catch (err) {
      if (token !== reqToken) return;
      error = parseApexError(err).message;
    } finally {
      if (token === reqToken) {
        loading = false;
      }
    }
  }

  async function handleResolveNeed(item: BoardAttentionItem): Promise<void> {
    if (item.source !== 'board' || resolvingId) return;
    resolvingId = item.id;
    error = '';
    try {
      await client.resolveBoardNeed(repoPath, item.id, 'resolved in ApexCode Board');
      await refresh();
    } catch (err) {
      error = parseApexError(err).message;
    } finally {
      resolvingId = null;
    }
  }

  $effect(() => {
    const _repo = repoPath;
    void _repo;
    void refresh();
  });

  $effect(() => {
    const _rev = apexRevision;
    void _rev;
    if (!lastApexEvent || apexEventMatches(lastApexEvent, repoPath, 'ledger') || apexEventMatches(lastApexEvent, repoPath, 'workers')) {
      void refresh();
    }
  });

  const filteredCoordinators = $derived(
    (snapshot?.coordinators ?? []).filter(
      (c) => !selectedCoordinator || c.name === selectedCoordinator,
    ),
  );

  const filteredNeeds = $derived(
    (snapshot?.needsYou ?? []).filter(
      (n) =>
        !selectedCoordinator ||
        n.coordinator === selectedCoordinator ||
        n.coordinator.includes(selectedCoordinator),
    ),
  );

  const filteredItems = $derived(
    (snapshot?.items ?? []).filter((it) => {
      if (selectedCoordinator && it.coordinator !== selectedCoordinator) return false;
      if (statusFilter !== 'all' && it.status !== statusFilter) return false;
      return true;
    }),
  );

  const filteredQueue = $derived(
    (snapshot?.mergeQueue ?? []).filter(
      (m) => !selectedCoordinator || m.coordinator === selectedCoordinator,
    ),
  );

  function formatRelativeTime(iso?: string): string {
    if (!iso) return 'idle';
    const ts = Date.parse(iso);
    if (!Number.isFinite(ts)) return iso;
    const diffSec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
    if (diffSec < 60) return `${diffSec}s ago`;
    if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`;
    if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h ago`;
    return `${Math.floor(diffSec / 86400)}d ago`;
  }
</script>

<div class="board-pane">
  <header class="board-header">
    <div class="board-title-group">
      <span class="board-badge">BOARD</span>
      <span class="board-repo truncate" title={repoPath}>{repoPath.split(/[\\/]/).pop() || repoPath}</span>
      {#if snapshot}
        <span class="board-meta">
          {snapshot.coordinators.length} coordinator{snapshot.coordinators.length === 1 ? '' : 's'} ·
          {snapshot.needsYou.length} need{snapshot.needsYou.length === 1 ? '' : 's'}
        </span>
      {/if}
    </div>
    <div class="board-controls">
      <select
        class="board-select"
        aria-label="Filter coordinator"
        bind:value={selectedCoordinator}
      >
        <option value="">All coordinators</option>
        {#each snapshot?.coordinators ?? [] as c (c.name)}
          <option value={c.name}>{c.name}</option>
        {/each}
      </select>
      <button type="button" class="board-btn" onclick={() => void refresh()} disabled={loading}>
        {loading ? 'Refreshing…' : 'Refresh'}
      </button>
    </div>
  </header>

  {#if error}
    <div class="board-error" role="alert">{error}</div>
  {/if}

  <div class="board-scroll">
    <!-- 1. Pinned Needs You -->
    <section class="board-section needs-section">
      <div class="section-head">
        <h2>Needs You</h2>
        <span class="pill count-pill" class:warn={filteredNeeds.length > 0}>{filteredNeeds.length}</span>
      </div>
      {#if filteredNeeds.length === 0}
        <div class="empty-row">No pending approvals, blockers, questions, or overlaps.</div>
      {:else}
        <div class="needs-list">
          {#each filteredNeeds as n (n.id)}
            <div class="need-row kind-{n.kind}">
              <span class="kind-chip kind-{n.kind}">{n.kind}</span>
              <span class="need-coord">{n.coordinator}</span>
              <span class="need-summary">{n.summary}</span>
              {#if n.item}
                <span class="need-item">{n.item}</span>
              {/if}
              {#if n.source === 'board'}
                <button
                  type="button"
                  class="board-btn small"
                  disabled={resolvingId === n.id}
                  onclick={() => void handleResolveNeed(n)}
                >
                  {resolvingId === n.id ? '…' : 'Resolve'}
                </button>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- 2. Coordinator Cards -->
    <section class="board-section">
      <div class="section-head">
        <h2>Coordinators</h2>
        <span class="pill count-pill">{filteredCoordinators.length}</span>
      </div>
      {#if filteredCoordinators.length === 0}
        <div class="empty-row">No coordinator ledgers found under this repository.</div>
      {:else}
        <div class="coord-grid">
          {#each filteredCoordinators as c (c.name)}
            <article class="coord-card">
              <div class="coord-head">
                <span class="coord-name">{c.name}</span>
                <span class="coord-time">{formatRelativeTime(c.lastActivity)}</span>
              </div>
              <div class="coord-stats">
                <span>branch: <code>{c.branch || '—'}</code></span>
                <span>active: <strong>{c.inProgressCount}</strong></span>
                <span>open: {c.openCount}</span>
                <span>done: {c.closedCount}</span>
                <span>workers: {c.liveWorkers.length}</span>
              </div>
              {#if c.activeItems.length > 0}
                <div class="coord-active">
                  {#each c.activeItems as it (`${it.coordinator}:${it.id}`)}
                    <button
                      type="button"
                      class="active-item-link"
                      onclick={() => onOpenLedgerItem?.(repoPath, it.coordinator, it.id)}
                    >
                      <span class="mono">#{formatLedgerId(it.id)}</span>
                      <span class="truncate">{it.title}</span>
                      {#if it.claimActive && it.claimedBy}
                        <span class="claim-chip">{it.claimedBy}</span>
                      {/if}
                    </button>
                  {/each}
                </div>
              {/if}
              {#if c.ownedPaths.length > 0}
                <div class="coord-paths">
                  <span class="muted">owns:</span>
                  {#each c.ownedPaths as p (p)}
                    <code class="path-chip">{p}</code>
                  {/each}
                </div>
              {/if}
              {#if c.error}
                <div class="coord-err">{c.error}</div>
              {/if}
            </article>
          {/each}
        </div>
      {/if}
    </section>

    <!-- 3. Overlaps & Merge Queue -->
    <section class="board-section split-section">
      <div class="subpanel">
        <div class="section-head">
          <h2>Path Overlaps</h2>
          <span class="pill count-pill" class:danger={(snapshot?.overlaps.length ?? 0) > 0}>
            {snapshot?.overlaps.length ?? 0}
          </span>
        </div>
        {#if (snapshot?.overlaps.length ?? 0) === 0}
          <div class="empty-row">No overlapping path claims.</div>
        {:else}
          <div class="overlap-list">
            {#each snapshot?.overlaps ?? [] as ov, idx (`${ov.coordinatorA}:${ov.pathA}:${ov.coordinatorB}:${ov.pathB}:${idx}`)}
              <div class="overlap-row">
                <strong>{ov.coordinatorA}</strong> <code>{ov.pathA}</code>
                <span class="muted">↔</span>
                <strong>{ov.coordinatorB}</strong> <code>{ov.pathB}</code>
              </div>
            {/each}
          </div>
        {/if}
      </div>

      <div class="subpanel">
        <div class="section-head">
          <h2>Merge Queue</h2>
          <span class="pill count-pill">{filteredQueue.length}</span>
        </div>
        {#if filteredQueue.length === 0}
          <div class="empty-row">Merge queue is empty.</div>
        {:else}
          <div class="mq-list">
            {#each filteredQueue as m (m.id)}
              <div class="mq-row">
                <span class="mono">{m.id}</span>
                <span class="mq-status st-{m.status}">{m.status}</span>
                <span class="mq-coord">{m.coordinator}</span>
                <code class="truncate">{m.branch} → {m.base}</code>
              </div>
            {/each}
          </div>
        {/if}
      </div>
    </section>

    <!-- 4. Filterable Items -->
    <section class="board-section">
      <div class="section-head">
        <h2>Items</h2>
        <div class="status-pills">
          {#each ['all', 'in-progress', 'open', 'closed'] as st (st)}
            <button
              type="button"
              class="filter-pill"
              class:active={statusFilter === st}
              onclick={() => (statusFilter = st as typeof statusFilter)}
            >
              {st}
            </button>
          {/each}
        </div>
      </div>
      {#if filteredItems.length === 0}
        <div class="empty-row">No matching items.</div>
      {:else}
        <div class="items-list">
          {#each filteredItems as it (`${it.coordinator}:${it.id}`)}
            <button
              type="button"
              class="item-row"
              onclick={() => onOpenLedgerItem?.(repoPath, it.coordinator, it.id)}
            >
              <span class="item-coord">{it.coordinator}</span>
              <span class="mono">#{formatLedgerId(it.id)}</span>
              <span class="item-status st-{it.status}">{it.status}</span>
              <span class="item-title truncate">{it.title}</span>
              {#if it.claimActive && it.claimedBy}
                <span class="claim-chip">claimed:{it.claimedBy}</span>
              {/if}
            </button>
          {/each}
        </div>
      {/if}
    </section>
  </div>
</div>

<style>
  .board-pane {
    display: flex;
    flex-direction: column;
    height: 100%;
    min-height: 0;
    background: var(--bg, #0d0f12);
    color: var(--text, #e6e8ec);
    font-size: 12px;
  }

  .board-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 12px;
    border-bottom: 1px solid var(--border, #252a33);
    background: var(--surface, #12151a);
    flex-shrink: 0;
  }

  .board-title-group {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .board-badge {
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.06em;
    padding: 2px 6px;
    border-radius: 3px;
    background: var(--accent-soft, rgba(99, 179, 237, 0.16));
    color: var(--accent, #7cc4fa);
  }

  .board-repo {
    font-weight: 600;
  }

  .board-meta {
    color: var(--muted, #8b95a5);
    font-size: 11px;
  }

  .board-controls {
    display: flex;
    align-items: center;
    gap: 6px;
  }

  .board-select,
  .board-btn {
    background: var(--bg, #0d0f12);
    color: var(--text, #e6e8ec);
    border: 1px solid var(--border, #2a313c);
    border-radius: 4px;
    padding: 4px 8px;
    font-size: 11px;
    cursor: pointer;
  }

  .board-btn.small {
    padding: 2px 6px;
    font-size: 10px;
  }

  .board-btn:hover:not(:disabled) {
    border-color: var(--accent, #7cc4fa);
  }

  .board-error {
    padding: 6px 12px;
    background: rgba(239, 68, 68, 0.14);
    color: #fca5a5;
    border-bottom: 1px solid rgba(239, 68, 68, 0.35);
    font-size: 11px;
  }

  .board-scroll {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    padding: 12px;
    display: flex;
    flex-direction: column;
    gap: 14px;
  }

  .board-section {
    border: 1px solid var(--border, #252a33);
    border-radius: 6px;
    background: var(--surface, #12151a);
    padding: 10px 12px;
  }

  .needs-section {
    border-color: rgba(245, 158, 11, 0.35);
  }

  .section-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    margin-bottom: 8px;
  }

  .section-head h2 {
    margin: 0;
    font-size: 11px;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.06em;
    color: var(--muted, #9aa4b2);
  }

  .pill {
    font-size: 10px;
    padding: 1px 6px;
    border-radius: 999px;
    background: var(--bg, #0d0f12);
    border: 1px solid var(--border, #2a313c);
    color: var(--muted, #9aa4b2);
  }

  .pill.warn {
    color: #fbbf24;
    border-color: rgba(245, 158, 11, 0.45);
  }

  .pill.danger {
    color: #f87171;
    border-color: rgba(239, 68, 68, 0.45);
  }

  .empty-row {
    color: var(--muted, #8b95a5);
    font-size: 11px;
    padding: 4px 0;
  }

  .needs-list,
  .overlap-list,
  .mq-list,
  .items-list {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .need-row {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 5px 8px;
    border-radius: 4px;
    background: var(--bg, #0d0f12);
    border: 1px solid var(--border, #252a33);
  }

  .kind-chip {
    font-size: 10px;
    text-transform: uppercase;
    padding: 1px 5px;
    border-radius: 3px;
    font-weight: 600;
  }

  .kind-approval {
    background: rgba(245, 158, 11, 0.18);
    color: #fbbf24;
  }

  .kind-blocker,
  .kind-overlap {
    background: rgba(239, 68, 68, 0.18);
    color: #f87171;
  }

  .kind-question,
  .kind-thread {
    background: rgba(99, 179, 237, 0.16);
    color: #7cc4fa;
  }

  .need-coord,
  .item-coord,
  .mq-coord {
    font-weight: 600;
    color: var(--accent, #7cc4fa);
    min-width: 72px;
  }

  .need-summary {
    flex: 1;
    min-width: 0;
  }

  .need-item {
    font-family: var(--font-mono, monospace);
    color: var(--muted, #8b95a5);
    font-size: 11px;
  }

  .coord-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
    gap: 8px;
  }

  .coord-card {
    background: var(--bg, #0d0f12);
    border: 1px solid var(--border, #252a33);
    border-radius: 5px;
    padding: 8px 10px;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .coord-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }

  .coord-name {
    font-weight: 700;
    font-size: 12px;
  }

  .coord-time {
    color: var(--muted, #8b95a5);
    font-size: 10px;
  }

  .coord-stats {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    font-size: 11px;
    color: var(--muted, #9aa4b2);
  }

  .coord-active {
    display: flex;
    flex-direction: column;
    gap: 3px;
  }

  .active-item-link,
  .item-row {
    display: flex;
    align-items: center;
    gap: 6px;
    width: 100%;
    text-align: left;
    background: transparent;
    border: 1px solid transparent;
    border-radius: 4px;
    padding: 3px 6px;
    color: var(--text, #e6e8ec);
    cursor: pointer;
    font-size: 11px;
  }

  .active-item-link:hover,
  .item-row:hover {
    background: rgba(255, 255, 255, 0.04);
    border-color: var(--border, #2a313c);
  }

  .coord-paths {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px;
    font-size: 10px;
  }

  .path-chip,
  .claim-chip {
    font-family: var(--font-mono, monospace);
    font-size: 10px;
    padding: 1px 5px;
    border-radius: 3px;
    background: rgba(255, 255, 255, 0.06);
  }

  .claim-chip {
    color: #93c5fd;
  }

  .coord-err {
    color: #f87171;
    font-size: 11px;
  }

  .split-section {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
    gap: 12px;
  }

  .subpanel {
    min-width: 0;
  }

  .overlap-row,
  .mq-row {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 6px;
    border-radius: 4px;
    background: var(--bg, #0d0f12);
    font-size: 11px;
  }

  .mq-status,
  .item-status {
    font-size: 10px;
    padding: 1px 5px;
    border-radius: 3px;
    text-transform: uppercase;
  }

  .st-running,
  .st-in-progress {
    background: rgba(59, 130, 246, 0.2);
    color: #93c5fd;
  }

  .st-queued,
  .st-open {
    background: rgba(255, 255, 255, 0.08);
    color: var(--muted, #9aa4b2);
  }

  .st-merged,
  .st-closed {
    background: rgba(34, 197, 94, 0.18);
    color: #86efac;
  }

  .st-failed,
  .st-cancelled {
    background: rgba(239, 68, 68, 0.18);
    color: #fca5a5;
  }

  .status-pills {
    display: flex;
    gap: 4px;
  }

  .filter-pill {
    background: var(--bg, #0d0f12);
    border: 1px solid var(--border, #2a313c);
    color: var(--muted, #9aa4b2);
    border-radius: 4px;
    padding: 2px 7px;
    font-size: 10px;
    cursor: pointer;
  }

  .filter-pill.active {
    color: var(--text, #e6e8ec);
    border-color: var(--accent, #7cc4fa);
  }

  .mono {
    font-family: var(--font-mono, monospace);
  }

  .muted {
    color: var(--muted, #8b95a5);
  }

  .truncate {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .item-title {
    flex: 1;
    min-width: 0;
  }
</style>
