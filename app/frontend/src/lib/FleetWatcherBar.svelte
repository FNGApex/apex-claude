<script lang="ts">
  import { onMount } from 'svelte';
  import { formatSafeError, type BackendClient } from './backend';
  import {
    FLEET_WATCHER_SKILL,
    activateFleetWatcher,
    advisoryConditionLabel,
    findFleetWatcherThread,
    fleetWatcherStatus,
    groupFleetAdvisories,
  } from './fleetAlerts';
  import type {
    FleetTelemetrySnapshot,
    FleetWatcherSkillStatus,
    ThreadInfo,
  } from './types';

  interface Props {
    client: BackendClient;
    telemetry?: FleetTelemetrySnapshot;
    onFocusThread?: (threadId: string) => void;
    initialThread?: ThreadInfo;
    initialSkillStatus?: FleetWatcherSkillStatus | null;
  }

  let {
    client,
    telemetry,
    onFocusThread,
    initialThread,
    initialSkillStatus = null,
  }: Props = $props();

  let alive = false;
  let loadedThread = $state<ThreadInfo | undefined>(undefined);
  let hasLoadedThread = $state(false);
  let watcherThread = $derived(hasLoadedThread ? loadedThread : initialThread);

  let loadedSkillStatus = $state<FleetWatcherSkillStatus | null>(null);
  let hasLoadedSkillStatus = $state(false);
  let skillStatus = $derived(hasLoadedSkillStatus ? loadedSkillStatus : initialSkillStatus);

  let launching = $state(false);
  let error = $state('');

  let status = $derived(fleetWatcherStatus(watcherThread));
  let grouped = $derived(groupFleetAdvisories(telemetry?.advisories));
  let skillMissing = $derived(!!skillStatus && !skillStatus.installed && !watcherThread);

  function setThread(thread: ThreadInfo | undefined) {
    loadedThread = thread;
    hasLoadedThread = true;
  }

  function setSkillStatus(next: FleetWatcherSkillStatus | null) {
    loadedSkillStatus = next;
    hasLoadedSkillStatus = true;
  }

  onMount(() => {
    alive = true;
    void client.listThreads().then((roster) => {
      if (alive) setThread(findFleetWatcherThread(roster.threads));
    }).catch(() => {});

    void client.checkFleetWatcherSkill().then((next) => {
      if (alive) setSkillStatus(next);
    }).catch((err) => {
      if (alive) error = `Could not check fleet watcher skill. ${formatSafeError(err)}`;
    });

    const offThreads = typeof client.onThreadsChanged === 'function'
      ? client.onThreadsChanged((roster) => {
          if (alive) setThread(findFleetWatcherThread(roster.threads));
        })
      : undefined;

    return () => {
      alive = false;
      offThreads?.();
    };
  });

  async function handleAction() {
    if (launching) return;
    launching = true;
    error = '';
    try {
      const result = await activateFleetWatcher(client, {
        skillStatus,
        onFocusThread,
        onThreadResolved: (thread) => {
          if (alive) setThread(thread);
        },
        onSkillStatus: (next) => {
          if (alive) setSkillStatus(next);
        },
      });
      if (!alive) return;
      if (result.status === 'skill-missing') {
        setSkillStatus(result.skillStatus);
      } else if (result.status === 'created' && result.promptError !== undefined) {
        error = `Agent started, but the initial prompt failed. ${formatSafeError(result.promptError)}`;
      }
    } catch (err) {
      if (alive) error = `Could not launch Fleet Hardware Agent. ${formatSafeError(err)}`;
    } finally {
      if (alive) launching = false;
    }
  }
</script>

<div class="watcher-bar" role="region" aria-label="Fleet Hardware Agent">
  <div class="header">
    <div class="meta">
      <strong>Fleet Hardware Agent</strong>
      <span class="status-pill" data-state={status.state}>{status.statusLabel}</span>
      {#if grouped.counts.total > 0}
        {#if grouped.counts.critical > 0}
          <span class="badge critical">{grouped.counts.critical} critical</span>
        {/if}
        {#if grouped.counts.warn > 0}
          <span class="badge warn">{grouped.counts.warn} warn</span>
        {/if}
        {#if grouped.counts.info > 0}
          <span class="badge info">{grouped.counts.info} info</span>
        {/if}
      {:else if telemetry}
        <span class="badge ok">No advisories</span>
      {/if}
    </div>
    <button
      type="button"
      class="action"
      class:primary={!status.active}
      disabled={launching || skillMissing}
      onclick={handleAction}
    >
      {launching ? 'Starting…' : status.actionLabel}
    </button>
  </div>

  {#if skillMissing}
    <p class="notice" role="status">
      Skill <code>{skillStatus?.skillName || FLEET_WATCHER_SKILL}</code> is not installed.{#if skillStatus?.installHint} {skillStatus.installHint}{/if}
    </p>
  {/if}

  {#if error}
    <p class="error" role="alert">{error}</p>
  {/if}

  {#if grouped.counts.total > 0}
    <ul class="advisories" aria-label="Fleet advisories">
      {#each grouped.sorted as advisory (advisory.key)}
        <li class="advisory" data-severity={advisory.severity}>
          <div class="advisory-head">
            <span class="sev-tag" data-severity={advisory.severity}>{advisory.severity}</span>
            <strong class="condition">{advisoryConditionLabel(advisory.condition)}</strong>
            <span class="hosts">
              {advisory.hostName || advisory.hostId}{#if advisory.targetHostName || advisory.targetHostId}{' → '}{advisory.targetHostName || advisory.targetHostId}{/if}
            </span>
          </div>
          {#if advisory.summary}
            <p class="summary">{advisory.summary}</p>
          {/if}
          {#if advisory.recommendation}
            <p class="recommendation">{advisory.recommendation}</p>
          {/if}
          {#if advisory.evidence?.length}
            <div class="evidence">
              {#each advisory.evidence as item}
                <span class="evidence-pill">{item}</span>
              {/each}
            </div>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</div>

<style>
  .watcher-bar {
    display: grid;
    gap: 8px;
    padding: 10px 12px;
    background: var(--bg-subtle);
    border: 1px solid var(--border);
    border-radius: var(--radius-sm);
    font-size: 12px;
    color: var(--fg);
  }

  .header, .meta, .advisory-head, .evidence {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 6px 8px;
  }

  .header {
    justify-content: space-between;
  }

  .meta {
    min-width: 0;
  }

  .status-pill {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 11px;
    font-weight: 600;
    color: var(--fg-muted);
    background: var(--bg-active);
    padding: 2px 8px;
    border-radius: 999px;
  }

  .status-pill::before {
    content: '';
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: currentColor;
  }

  .status-pill[data-state='running'],
  .status-pill[data-state='idle'] {
    color: var(--ok);
  }

  .status-pill[data-state='starting'],
  .status-pill[data-state='waiting-permission'] {
    color: var(--warn);
  }

  .status-pill[data-state='error'] {
    color: var(--err);
  }

  .badge, .sev-tag, .evidence-pill {
    font-size: 11px;
    border-radius: 999px;
    padding: 2px 7px;
  }

  .badge, .sev-tag {
    font-weight: 600;
    background: var(--bg-active);
    color: var(--fg-muted);
  }

  .badge.ok {
    color: var(--ok);
    background: var(--ok-soft, var(--bg-active));
  }

  .badge.warn, .sev-tag[data-severity='warn'] {
    color: var(--warn);
    background: var(--warn-soft, var(--bg-active));
  }

  .badge.critical, .sev-tag[data-severity='critical'] {
    color: var(--err);
    background: var(--err-soft, var(--bg-active));
  }

  .badge.info, .sev-tag[data-severity='info'] {
    color: var(--accent);
    background: var(--accent-soft, var(--bg-active));
  }

  .action.primary {
    color: var(--accent);
    background: var(--accent-soft, var(--bg-active));
  }

  .notice, .error, .summary, .recommendation {
    margin: 0;
  }

  .notice {
    color: var(--warn);
    background: var(--bg-active);
    padding: 6px 8px;
    border-radius: var(--radius-sm);
  }

  .error {
    color: var(--err);
  }

  .advisories {
    list-style: none;
    margin: 0;
    padding: 0;
    display: grid;
    gap: 6px;
  }

  .advisory {
    display: grid;
    gap: 3px;
    padding: 8px;
    background: var(--bg-active);
    border-left: 3px solid var(--border);
    border-radius: var(--radius-sm);
  }

  .advisory[data-severity='critical'] {
    border-left-color: var(--err);
  }

  .advisory[data-severity='warn'] {
    border-left-color: var(--warn);
  }

  .advisory[data-severity='info'] {
    border-left-color: var(--accent);
  }

  .sev-tag {
    text-transform: uppercase;
    letter-spacing: 0.03em;
  }

  .hosts, .recommendation {
    color: var(--fg-muted);
  }

  .evidence-pill {
    background: var(--bg-subtle);
    color: var(--fg-muted);
    font-family: var(--font-mono);
    border-radius: 6px;
  }

  code {
    font-family: var(--font-mono);
  }
</style>
