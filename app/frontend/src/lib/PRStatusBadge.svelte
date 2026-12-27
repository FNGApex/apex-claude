<script lang="ts">
  import {
    formatPRReviewLabel,
    formatPRStateLabel,
    prCheckTone,
    type PRFailedCheck,
    type PRLinkView,
  } from './parity';

  interface Props {
    links: PRLinkView[];
    onToggleWatch: (url: string, watched: boolean) => void;
    onViewCILogs: (ownerRepo: string, runId: string) => Promise<string>;
    onRerunCI: (ownerRepo: string, runId: string, failedOnly: boolean) => Promise<void>;
    onUnlink: (url: string) => void;
  }

  let {
    links,
    onToggleWatch,
    onViewCILogs,
    onRerunCI,
    onUnlink,
  }: Props = $props();

  let expandedUrl = $state<string | null>(null);
  let activeLogRunId = $state<string | null>(null);
  let logText = $state('');
  let logLoading = $state(false);
  let logError = $state('');
  let rerunningKey = $state<string | null>(null);
  let rerunNotice = $state('');
  let stripEl = $state<HTMLDivElement | null>(null);

  const expandedPR = $derived(
    expandedUrl ? (links.find((l) => l.url === expandedUrl) ?? null) : null,
  );

  function togglePR(url: string): void {
    if (expandedUrl === url) {
      closeDrawer();
      return;
    }
    expandedUrl = url;
    activeLogRunId = null;
    logText = '';
    logError = '';
    rerunNotice = '';
  }

  function closeDrawer(): void {
    expandedUrl = null;
    activeLogRunId = null;
    logText = '';
    logError = '';
    rerunNotice = '';
  }

  async function handleViewLogs(pr: PRLinkView, check: PRFailedCheck): Promise<void> {
    if (!check.runId || logLoading) return;
    activeLogRunId = check.runId;
    logText = '';
    logError = '';
    logLoading = true;
    try {
      logText = await onViewCILogs(pr.ownerRepo, check.runId);
    } catch (err) {
      logError = err instanceof Error ? err.message : 'Failed to load CI logs.';
    } finally {
      logLoading = false;
    }
  }

  async function handleRerun(
    pr: PRLinkView,
    check: PRFailedCheck,
    failedOnly: boolean,
  ): Promise<void> {
    if (!check.runId || rerunningKey) return;
    const key = `${check.runId}:${failedOnly ? 'failed' : 'all'}`;
    rerunningKey = key;
    rerunNotice = '';
    logError = '';
    try {
      await onRerunCI(pr.ownerRepo, check.runId, failedOnly);
      rerunNotice = failedOnly
        ? `Requested rerun of failed jobs for ${check.name}.`
        : `Requested full CI rerun for ${check.name}.`;
    } catch (err) {
      logError = err instanceof Error ? err.message : 'Failed to rerun CI.';
    } finally {
      rerunningKey = null;
    }
  }

  function handleKeydown(event: KeyboardEvent): void {
    if (event.key !== 'Escape' || !expandedUrl || event.defaultPrevented) return;
    if (stripEl && !stripEl.contains(document.activeElement)) return;
    event.preventDefault();
    closeDrawer();
  }
</script>

<svelte:window onkeydown={handleKeydown} />

{#if links.length > 0}
  <div bind:this={stripEl} class="pr-strip" role="region" aria-label="Linked pull requests">
    <div class="pr-chips">
      {#each links as pr (pr.url)}
        {@const stateLabel = formatPRStateLabel(pr)}
        {@const tone = prCheckTone(pr.lastState?.checks.status)}
        {@const reviewLabel = formatPRReviewLabel(pr.lastState?.reviewDecision)}
        <button
          type="button"
          class="pr-chip"
          class:active={expandedUrl === pr.url}
          aria-expanded={expandedUrl === pr.url}
          title={pr.lastState?.title || pr.url}
          onclick={() => togglePR(pr.url)}
        >
          <span
            class="check-dot tone-{tone}"
            aria-label="Checks {pr.lastState?.checks.status ?? 'none'}"
          ></span>
          <span class="pr-num mono">#{pr.number}</span>
          {#if stateLabel !== 'UNKNOWN'}
            <span class="pr-state state-{stateLabel.toLowerCase()}">{stateLabel}</span>
          {/if}
          {#if reviewLabel}
            <span class="pr-review review-{reviewLabel.toLowerCase()}">{reviewLabel}</span>
          {/if}
          {#if pr.watched}
            <span class="watch-indicator" title="Watching PR updates" aria-label="Watched">●</span>
          {/if}
        </button>
      {/each}
    </div>

    {#if expandedPR}
      {@const checks = expandedPR.lastState?.checks}
      {@const failedChecks = checks?.failed ?? []}
      <div class="pr-drawer" role="region" aria-label="PR #{expandedPR.number} details">
        <div class="drawer-head">
          <div class="drawer-title-group">
            <a
              href={expandedPR.url}
              target="_blank"
              rel="noopener noreferrer"
              class="drawer-link mono"
            >
              {expandedPR.ownerRepo}#{expandedPR.number}
            </a>
            {#if expandedPR.lastState?.title}
              <span class="drawer-title truncate">{expandedPR.lastState.title}</span>
            {/if}
          </div>
          <div class="drawer-actions">
            <button
              type="button"
              class="pr-btn"
              aria-pressed={expandedPR.watched}
              onclick={() => onToggleWatch(expandedPR.url, !expandedPR.watched)}
            >
              {expandedPR.watched ? 'Unwatch' : 'Watch'}
            </button>
            <button
              type="button"
              class="pr-btn danger-hover"
              onclick={() => {
                onUnlink(expandedPR.url);
                closeDrawer();
              }}
            >
              Unlink
            </button>
            <button
              type="button"
              class="pr-btn"
              aria-label="Close PR details"
              onclick={closeDrawer}
            >
              Close
            </button>
          </div>
        </div>

        {#if expandedPR.lastState}
          <div class="drawer-meta mono">
            <span>{expandedPR.lastState.headRefName} → {expandedPR.lastState.baseRefName}</span>
            {#if checks}
              <span class="tabular-nums">
                checks: {checks.passing} pass / {checks.failing} fail / {checks.pending} pending
              </span>
            {/if}
          </div>
        {/if}

        {#if rerunNotice}
          <div class="pr-notice" role="status">{rerunNotice}</div>
        {/if}

        {#if logError}
          <div class="pr-error" role="alert">{logError}</div>
        {/if}

        {#if failedChecks.length > 0}
          <div class="failed-list">
            <div class="failed-head">Failed Checks ({failedChecks.length})</div>
            {#each failedChecks as check (`${check.name}:${check.runId ?? ''}`)}
              <div class="failed-row">
                <div class="failed-info">
                  <span class="failed-name truncate">{check.name}</span>
                  {#if check.conclusion}
                    <span class="failed-conclusion mono">{check.conclusion}</span>
                  {/if}
                </div>
                <div class="failed-actions">
                  {#if check.runId}
                    <button
                      type="button"
                      class="pr-btn"
                      disabled={logLoading && activeLogRunId === check.runId}
                      onclick={() => void handleViewLogs(expandedPR, check)}
                    >
                      {logLoading && activeLogRunId === check.runId ? 'Loading…' : 'View Logs'}
                    </button>
                    <button
                      type="button"
                      class="pr-btn rerun-btn"
                      disabled={rerunningKey !== null}
                      onclick={() => void handleRerun(expandedPR, check, true)}
                    >
                      {rerunningKey === `${check.runId}:failed`
                        ? 'Rerunning…'
                        : 'Rerun Failed'}
                    </button>
                    <button
                      type="button"
                      class="pr-btn"
                      disabled={rerunningKey !== null}
                      onclick={() => void handleRerun(expandedPR, check, false)}
                    >
                      Rerun All
                    </button>
                  {/if}
                  {#if check.detailsUrl}
                    <a
                      href={check.detailsUrl}
                      target="_blank"
                      rel="noopener noreferrer"
                      class="pr-btn-link"
                    >
                      Details
                    </a>
                  {/if}
                </div>
              </div>
            {/each}
          </div>
        {:else if checks && checks.status === 'passing'}
          <div class="muted small-msg">All {checks.total} checks passing.</div>
        {:else if checks && checks.status === 'pending'}
          <div class="muted small-msg">{checks.pending} check(s) still running.</div>
        {/if}

        {#if activeLogRunId && (logLoading || logText)}
          <div class="log-panel">
            <div class="log-head mono">
              <span>Run {activeLogRunId}</span>
              <button
                type="button"
                class="pr-btn"
                onclick={() => {
                  activeLogRunId = null;
                  logText = '';
                }}
              >
                Hide Logs
              </button>
            </div>
            <pre class="ci-log">{logLoading ? 'Loading CI logs…' : logText}</pre>
          </div>
        {/if}
      </div>
    {/if}
  </div>
{/if}

<style>
  .pr-strip {
    display: flex;
    flex-direction: column;
    gap: 6px;
    font-size: 11px;
    color: var(--text, var(--fg, #eceef2));
  }

  .pr-chips {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
  }

  .pr-chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 2px 7px;
    border-radius: var(--radius-pill, 999px);
    background: var(--surface, var(--bg-surface, #181b23));
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    color: var(--text, var(--fg, #eceef2));
    font-size: 11px;
    line-height: 1.4;
    cursor: pointer;
  }

  .pr-chip:hover,
  .pr-chip.active {
    border-color: var(--accent, #5e9eff);
  }

  .check-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    flex-shrink: 0;
  }

  .check-dot.tone-ok {
    background: var(--ok, #3fb950);
  }

  .check-dot.tone-err {
    background: var(--err, #f85149);
  }

  .check-dot.tone-warn {
    background: var(--warn, #d29922);
  }

  .check-dot.tone-muted {
    background: var(--muted, var(--fg-muted, #939aa8));
  }

  .pr-num {
    font-weight: 600;
  }

  .pr-state,
  .pr-review {
    font-size: 9px;
    font-weight: 700;
    letter-spacing: 0.04em;
    padding: 0 4px;
    border-radius: 3px;
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .pr-state.state-open {
    background: var(--ok-soft, rgba(63, 185, 80, 0.14));
    color: var(--ok, #3fb950);
  }

  .pr-state.state-merged {
    background: var(--accent-soft, rgba(94, 158, 255, 0.14));
    color: var(--accent, #5e9eff);
  }

  .pr-state.state-closed {
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    color: var(--err, #f85149);
  }

  .pr-review.review-approved {
    color: var(--ok, #3fb950);
  }

  .pr-review.review-changes {
    color: var(--err, #f85149);
  }

  .pr-review.review-review {
    color: var(--warn, #d29922);
  }

  .watch-indicator {
    font-size: 8px;
    color: var(--accent, #5e9eff);
    line-height: 1;
  }

  .pr-drawer {
    background: var(--surface, var(--bg-surface, #181b23));
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-sm, 6px);
    padding: 10px 12px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .drawer-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    flex-wrap: wrap;
  }

  .drawer-title-group {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .drawer-link {
    font-weight: 700;
    color: var(--accent, #5e9eff);
    text-decoration: none;
    flex-shrink: 0;
  }

  .drawer-link:hover {
    text-decoration: underline;
  }

  .drawer-title {
    font-weight: 500;
  }

  .drawer-actions,
  .failed-actions {
    display: flex;
    align-items: center;
    gap: 5px;
    flex-shrink: 0;
    flex-wrap: wrap;
  }

  .drawer-meta {
    display: flex;
    flex-wrap: wrap;
    gap: 12px;
    font-size: 10px;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .pr-btn,
  .pr-btn-link {
    background: var(--bg, #0b0c0f);
    color: var(--text, var(--fg, #eceef2));
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 2px 7px;
    font-size: 10px;
    font-weight: 500;
    cursor: pointer;
    text-decoration: none;
    display: inline-flex;
    align-items: center;
  }

  .pr-btn:hover:not(:disabled),
  .pr-btn-link:hover {
    border-color: var(--accent, #5e9eff);
  }

  .pr-btn.rerun-btn:not(:disabled) {
    color: var(--warn, #d29922);
    border-color: color-mix(in srgb, var(--warn, #d29922) 40%, transparent);
  }

  .pr-btn.danger-hover:hover:not(:disabled) {
    color: var(--err, #f85149);
    border-color: color-mix(in srgb, var(--err, #f85149) 45%, transparent);
  }

  .pr-notice {
    padding: 5px 8px;
    border-radius: var(--radius-xs, 4px);
    background: var(--ok-soft, rgba(63, 185, 80, 0.14));
    color: var(--ok, #3fb950);
    font-size: 11px;
  }

  .pr-error {
    padding: 5px 8px;
    border-radius: var(--radius-xs, 4px);
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    color: var(--err, #f85149);
    font-size: 11px;
  }

  .failed-list {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .failed-head {
    font-size: 10px;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--err, #f85149);
  }

  .failed-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    flex-wrap: wrap;
    padding: 5px 8px;
    border-radius: var(--radius-xs, 4px);
    background: var(--bg, #0b0c0f);
    border: 1px solid color-mix(in srgb, var(--err, #f85149) 28%, transparent);
  }

  .failed-info {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .failed-name {
    font-weight: 600;
  }

  .failed-conclusion {
    font-size: 10px;
    color: var(--err, #f85149);
  }

  .log-panel {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .log-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    font-size: 10px;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .ci-log {
    margin: 0;
    padding: 8px;
    max-height: 220px;
    overflow: auto;
    border-radius: var(--radius-xs, 4px);
    background: var(--bg-code, #090a0d);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    color: var(--text, var(--fg, #eceef2));
    font-family: var(--font-mono, monospace);
    font-size: 10px;
    line-height: 1.4;
    white-space: pre-wrap;
    word-break: break-word;
  }

  .small-msg {
    font-size: 11px;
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
