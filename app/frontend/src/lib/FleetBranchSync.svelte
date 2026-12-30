<script lang="ts">
  import { formatSafeError, type BackendClient } from './backend';
  import type { FleetSyncBranchRequest, FleetSyncBranchResult } from './types';

  interface Props {
    client: Pick<BackendClient, 'syncFleetBranch'>;
    hostId: string;
    disabled?: boolean;
    mismatch?: FleetSyncBranchRequest;
    syncing?: boolean;
  }

  let { client, hostId, disabled = false, mismatch, syncing = $bindable(false) }: Props = $props();
  let repoPath = $state('');
  let branch = $state('');
  let error = $state('');
  let result = $state.raw<FleetSyncBranchResult | null>(null);
  let ready = $derived(!disabled && !syncing && !!hostId && hostId !== 'local' &&
    (mismatch ? !result : !!repoPath.trim() && !!branch.trim()));

  function clearFeedback() {
    result = null;
    error = '';
  }

  async function sync(direction: 'push' | 'fetch') {
    if (!ready) return;
    clearFeedback();
    syncing = true;
    try {
      const response = await client.syncFleetBranch(mismatch ?? {
        direction, hostId, repoPath: repoPath.trim(), branch: branch.trim(),
      });
      if (!response.ok) throw new Error(response.summary || 'The transfer was rejected.');
      result = response;
    } catch (err) {
      error = `Branch sync failed. ${formatSafeError(err)}`;
    } finally {
      syncing = false;
    }
  }
</script>

<div class="sync" role="group" aria-label="Fleet branch sync">
  {#if mismatch}
    <span>The swarm has already started. Sync leaves its starting commit unchanged.</span>
    <span>Push the original branch from <code>{mismatch.repoPath}</code> to the same paired repository only if the branch still points to
      <code>{mismatch.expectedCommit?.slice(0, 12)}</code>.</span>
  {:else}
    <strong>Sync a branch with the default repository on this host</strong>
    <div class="fields">
      <label>Local repo path
        <input bind:value={repoPath} oninput={clearFeedback} disabled={disabled || syncing} spellcheck="false" />
      </label>
      <label>Branch
        <input bind:value={branch} oninput={clearFeedback} disabled={disabled || syncing}
          placeholder="feature/example" spellcheck="false" />
      </label>
    </div>
  {/if}
  <span>If the host refuses access, restart apex-swarmd on the host with <code>--repo</code> followed by the repository’s absolute path.</span>
  <span>Sync copies commits to a quarantine ref without merging or changing either checkout.</span>
  <div class="actions">
    <button type="button" disabled={!ready} onclick={() => sync('push')}>
      {mismatch ? 'Sync Branch to Host' : 'Push Branch to Host'}
    </button>
    {#if !mismatch}
      <button type="button" disabled={!ready} onclick={() => sync('fetch')}>Fetch Branch from Host</button>
    {/if}
  </div>
  {#if error}
    <span class="error" role="alert">{error}</span>
  {:else if result}
    <div role="status">
      {result.direction === 'push' ? 'Host' : 'Local'} quarantine ref
      <code>{result.quarantineRef}</code> · <code>{result.commitSha}</code>
      {#if result.summary}<div>{formatSafeError(result.summary)}</div>{/if}
    </div>
  {/if}
</div>

<style>
  .sync, label { display: grid; gap: 6px; min-width: 0; }
  .sync { width: 100%; font-size: 12px; color: var(--fg-muted); overflow-wrap: anywhere; }
  strong, code, input { color: var(--fg); }
  code { font-family: var(--font-mono); user-select: text; }
  input { min-width: 0; width: 100%; font-size: 13px; }
  .fields { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(180px, 100%), 1fr)); gap: 10px; }
  .actions { display: flex; flex-wrap: wrap; gap: 8px; }
  .error { color: var(--err); }
</style>
