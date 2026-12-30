<script lang="ts">
  import { formatSafeError, type BackendClient } from './backend';
  import {
    FLEET_HARNESS_OPTIONS,
    FLEET_PREVIEW_DISCLAIMER,
    FLEET_WORKLOAD_OPTIONS,
    createAutoFleetSwarm,
    createPlacementPreviewLoader,
    workloadClassLabel,
  } from './swarmLaunch';
  import type { ApexSwarmSnapshot, PlacementDecision, WorkloadClass } from './types';

  interface Props {
    client: BackendClient;
    revision: number;
    disabled?: boolean;
    onCreated: (hostId: string, swarm: ApexSwarmSnapshot) => Promise<void> | void;
    initialDecision?: PlacementDecision | null;
    initialError?: string;
    initialCreated?: ApexSwarmSnapshot | null;
  }

  let {
    client,
    revision,
    disabled = false,
    onCreated,
    initialDecision = null,
    initialError = '',
    initialCreated = null,
  }: Props = $props();

  let workloadClass = $state<WorkloadClass | ''>('');
  let harness = $state('');
  let title = $state('');
  let repoPath = $state('');

  let previewLoading = $state(false);
  let previewLoaded = $state(false);
  let liveDecision = $state<PlacementDecision | null>(null);
  let liveError = $state('');

  let submitting = $state(false);
  let createError = $state('');
  let createdOverride = $state<ApexSwarmSnapshot | null>(null);

  let decision = $derived(previewLoaded ? liveDecision : initialDecision);
  let previewError = $derived(previewLoaded ? liveError : initialError);
  let createdSwarm = $derived(createdOverride ?? initialCreated);

  function formatScore(value: number): string {
    return Number.isFinite(value) ? String(Math.round(value * 10) / 10) : '0';
  }

  $effect(() => {
    const cls = workloadClass;
    const reqHarness = harness;
    void revision;
    const loader = createPlacementPreviewLoader(client, (state) => {
      previewLoading = state.loading;
      if (!state.loading) {
        previewLoaded = true;
        liveDecision = state.decision;
        liveError = state.error;
      }
    });
    void loader.query(cls, reqHarness);
    return () => loader.stop();
  });

  async function handleSubmit(event: SubmitEvent) {
    event.preventDefault();
    if (disabled || submitting || !title.trim()) return;
    submitting = true;
    createError = '';
    try {
      const sw = await createAutoFleetSwarm(
        client,
        { title, repoPath, workloadClass, harness },
        onCreated,
      );
      createdOverride = sw;
      title = '';
    } catch (err) {
      createError = `Could not create swarm with Auto (Fleet) placement. ${formatSafeError(err)}`;
    } finally {
      submitting = false;
    }
  }
</script>

<section class="panel" aria-labelledby="fleet-placement-title">
  <div class="header">
    <h3 id="fleet-placement-title">Auto (Fleet) Placement</h3>
    {#if previewLoading}
      <span class="muted" role="status">Updating preview…</span>
    {/if}
  </div>

  <div class="selectors">
    <label>
      Workload Class
      <select bind:value={workloadClass} disabled={disabled || submitting}>
        {#each FLEET_WORKLOAD_OPTIONS as opt (opt.value)}
          <option value={opt.value}>{opt.label}</option>
        {/each}
      </select>
    </label>
    <label>
      Preferred Harness
      <select bind:value={harness} disabled={disabled || submitting}>
        {#each FLEET_HARNESS_OPTIONS as opt (opt.value)}
          <option value={opt.value}>{opt.label}</option>
        {/each}
      </select>
    </label>
  </div>

  <div class="preview" aria-live="polite">
    {#if previewError}
      <p class="error" role="alert">{previewError}</p>
    {:else if decision}
      <div class="decision-row">
        {#if decision.selectedHostId}
          <strong>{decision.selectedHostName || decision.selectedHostId}</strong>
          <span class="badge ok">Score {formatScore(decision.score)}</span>
        {:else}
          <strong class="error">No eligible host</strong>
        {/if}
        <span class="badge">{workloadClassLabel(decision.workloadClass)}</span>
        {#if decision.fallbackUsed}
          <span class="badge warn">Fallback</span>
        {/if}
      </div>
      {#if decision.reason}
        <p class="reason">{decision.reason}</p>
      {/if}
      {#if decision.candidates.length > 0}
        <details class="candidates">
          <summary>Candidates ({decision.candidates.length})</summary>
          <ul>
            {#each decision.candidates as cand (cand.hostId)}
              <li class="candidate-row">
                <span class="candidate-name">{cand.name}</span>
                {#if cand.eligible}
                  <span class="badge ok">Eligible</span>
                  <span class="muted">
                    Score {formatScore(cand.score)} · {cand.availableSlots}
                    {cand.availableSlots === 1 ? 'slot' : 'slots'}
                  </span>
                {:else}
                  <span class="badge warn">Rejected</span>
                  <span class="muted">{cand.rejectReason || 'Ineligible'}</span>
                {/if}
              </li>
            {/each}
          </ul>
        </details>
      {/if}
    {:else if previewLoading}
      <p class="muted">Checking fleet placement…</p>
    {:else}
      <p class="muted">Placement preview unavailable.</p>
    {/if}
    <p class="disclaimer">{FLEET_PREVIEW_DISCLAIMER}</p>
  </div>

  {#if createError}
    <p class="error" role="alert">{createError}</p>
  {/if}

  {#if createdSwarm}
    {@const placed = createdSwarm.placement}
    <div class="created-summary" role="status">
      <div class="decision-row">
        <span class="badge ok">Created</span>
        <strong>
          {placed?.selectedHostName || createdSwarm.hostName || createdSwarm.hostId || 'local'}
        </strong>
        {#if placed?.workloadClass}
          <span class="badge">{workloadClassLabel(placed.workloadClass)}</span>
        {/if}
      </div>
      {#if placed?.reason}
        <p class="reason">{placed.reason}</p>
      {/if}
      {#if placed?.repoSyncNote}
        <p class="sync-note">{placed.repoSyncNote}</p>
      {/if}
    </div>
  {/if}

  <form class="create-form" onsubmit={handleSubmit}>
    <div class="form-fields">
      <label>
        Title
        <input
          required
          placeholder="Swarm title"
          bind:value={title}
          disabled={disabled || submitting}
        />
      </label>
      <label>
        Repo Path
        <input
          placeholder="Host default (optional)"
          bind:value={repoPath}
          disabled={disabled || submitting}
        />
      </label>
    </div>
    <div class="actions">
      <button
        type="submit"
        class="primary"
        disabled={disabled || submitting || !title.trim()}
      >
        {submitting ? 'Creating…' : 'Create & Attach (Auto Fleet)'}
      </button>
    </div>
  </form>
</section>

<style>
  .panel {
    display: grid;
    gap: 10px;
    padding: 12px;
    background: var(--bg-subtle);
    border: 1px solid var(--border);
    border-radius: var(--radius-sm, 6px);
    font-size: 12.5px;
  }

  .header,
  .decision-row,
  .candidate-row,
  .actions {
    display: flex;
    gap: 8px;
    align-items: center;
    flex-wrap: wrap;
  }

  .header {
    justify-content: space-between;
  }

  h3,
  p {
    margin: 0;
  }

  h3 {
    font-size: 13.5px;
    color: var(--fg);
  }

  .selectors,
  .form-fields {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(180px, 100%), 1fr));
    gap: 10px;
  }

  label {
    display: grid;
    gap: 4px;
    color: var(--fg-muted);
    font-size: 12px;
    min-width: 0;
  }

  input,
  select {
    color: var(--fg);
    min-width: 0;
    width: 100%;
    font-size: 13px;
  }

  .preview,
  .created-summary {
    display: grid;
    gap: 6px;
    padding: 8px 10px;
    background: var(--bg-elevated);
    border: 1px solid var(--border);
    border-radius: var(--radius-sm, 6px);
  }

  .reason {
    color: var(--fg-muted);
    font-size: 12px;
  }

  .sync-note {
    color: var(--warn);
    font-size: 12px;
  }

  .disclaimer {
    color: var(--fg-muted);
    font-size: 11.5px;
  }

  .muted {
    color: var(--fg-muted);
    font-size: 12px;
  }

  .error {
    color: var(--err);
    font-size: 12px;
  }

  .badge {
    font-size: 11px;
    font-weight: 600;
    color: var(--fg-muted);
    background: var(--bg-active);
    padding: 2px 8px;
    border-radius: 999px;
    font-variant-numeric: tabular-nums;
  }

  .ok {
    color: var(--ok);
    background: var(--ok-soft);
  }

  .warn {
    color: var(--warn);
    background: var(--warn-soft);
  }

  .candidates summary {
    cursor: pointer;
    color: var(--accent);
    font-size: 12px;
    width: fit-content;
  }

  .candidates ul {
    list-style: none;
    margin: 6px 0 0;
    padding: 0;
    display: grid;
    gap: 4px;
  }

  .candidate-name {
    font-weight: 500;
    color: var(--fg);
  }

  .create-form {
    display: grid;
    gap: 10px;
  }

  .primary {
    color: var(--accent);
    background: var(--accent-soft);
  }
</style>
