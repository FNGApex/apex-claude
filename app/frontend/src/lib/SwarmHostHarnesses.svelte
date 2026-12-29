<script lang="ts">
  import { onMount } from 'svelte';
  import { formatSafeError, type BackendClient } from './backend';
  import HostHarnessAccountRow from './HostHarnessAccountRow.svelte';
  import {
    emptyHostHarnessView,
    hostAccountLogin,
    isUnencryptedHost,
    watchHostHarnesses,
    type HostHarnessWatch,
  } from './hostHarnesses';
  import type { HostHarnessLogin, SwarmHostProfile } from './types';

  interface Props {
    client: BackendClient;
    host: SwarmHostProfile;
  }

  let { client, host }: Props = $props();

  let view = $state.raw(emptyHostHarnessView());
  let watch: HostHarnessWatch | undefined;
  let busy = $state(false);
  let error = $state('');
  let adding = $state('');
  let label = $state('');

  onMount(() => {
    const started = watchHostHarnesses(client, host.id, (next) => (view = next));
    watch = started;
    return () => started.stop();
  });

  // A pasted code never appears in an error.
  async function run(failure: string, action: () => Promise<HostHarnessLogin | void>, secret = '') {
    if (busy) return;
    busy = true;
    error = '';
    try {
      const login = await action();
      if (login) watch?.received(login);
    } catch (err) {
      error = `${failure} ${formatSafeError(err, [secret])}`;
    } finally {
      busy = false;
    }
  }

  // Not blocked by other actions: a sign-in can be cancelled at any time.
  async function cancel(loginId: string) {
    error = '';
    try {
      watch?.received(await client.cancelHostHarnessLogin(host.id, loginId));
    } catch (err) {
      error = `Could not cancel the sign-in. ${formatSafeError(err)}`;
    }
  }

  async function open(harness: string, page: string) {
    error = '';
    try {
      await client.openHostHarnessLogin(harness, page);
    } catch (err) {
      error = `Could not open the sign-in page. ${formatSafeError(err)}`;
    }
  }

  function add(event: SubmitEvent, harness: string) {
    event.preventDefault();
    const name = label.trim();
    if (!name) return;
    void run('Could not add the account.', async () => {
      await client.addHostHarnessAccount(host.id, harness, name);
      adding = label = '';
      await watch?.reload();
    });
  }
</script>

<div class="harnesses">
  <div class="row">
    <h3 class="grow">Harness Accounts</h3>
    <button type="button" disabled={view.loading} onclick={() => { error = ''; void watch?.reload(); }}>Check Again</button>
  </div>
  {#if error}<p class="error" role="alert">{error}</p>{/if}
  {#if view.error}<p class="error" role="alert">Could not read the harness accounts. {view.error}</p>{/if}
  {#if !view.loaded}
    {#if view.loading}<p class="muted" role="status">Checking harness accounts…</p>{/if}
  {:else if !view.supported}
    <p>This host runs an older apex-swarmd. Update it on the host to manage and sign in harness accounts from here.</p>
  {:else}
    {#each view.harnesses as harness (harness.id)}
      <div class="harness" data-harness={harness.id}>
        <div class="row">
          <strong>{harness.name}</strong>
          <span class="muted grow" title={harness.binPath}>{harness.installed ? (harness.version ?? 'Installed') : ''}</span>
          {#if harness.installed && adding !== harness.id}
            <button type="button" disabled={busy} onclick={() => { adding = harness.id; label = ''; }}>Add Account</button>
          {/if}
        </div>
        {#if harness.loginNote}<p class="muted">{harness.loginNote}</p>{/if}
        {#if adding === harness.id}
          <form class="row" onsubmit={(event) => add(event, harness.id)}>
            <label class="grow">Account Name<input required maxlength="100" bind:value={label} disabled={busy} /></label>
            <button type="submit" class="primary" disabled={busy || !label.trim()}>Add</button>
            <button type="button" disabled={busy} onclick={() => (adding = '')}>Cancel</button>
          </form>
        {/if}
        {#each harness.accounts as account (account.id)}
          <HostHarnessAccountRow {harness} {account} {busy}
            login={hostAccountLogin(view, harness.id, account.id)}
            hostName={host.name}
            unencrypted={isUnencryptedHost(host.url)}
            onSignIn={() => void run('Could not start the sign-in.',
              () => client.startHostHarnessLogin(host.id, harness.id, account.id))}
            onOpen={(page) => void open(harness.id, page)}
            onSubmit={(loginId, input) => void run('Could not send the code.',
              () => client.submitHostHarnessLogin(host.id, loginId, input), input)}
            onCancel={(loginId) => void cancel(loginId)}
            onActivate={() => void run('Could not change the default account.',
              () => client.setActiveHostHarnessAccount(host.id, harness.id, account.id))}
            onRemove={() => void run('Could not remove the account.', async () => {
              await client.removeHostHarnessAccount(host.id, harness.id, account.id);
              await watch?.reload();
            })} />
        {/each}
      </div>
    {/each}
  {/if}
</div>

<style>
  .harnesses, .harness { display: grid; gap: 10px; width: 100%; }
  .harness { padding-top: 10px; border-top: 1px solid var(--border); }
  .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .row:has(label) { align-items: flex-end; }
  .grow { flex: 1 1 120px; min-width: 0; }
  h3, p { margin: 0; }
  h3 { font-size: 13px; }
  .muted { color: var(--fg-muted); font-size: 12px; }
  .error { color: var(--err); }
  .primary { color: var(--accent); background: var(--accent-soft); }
  label { display: grid; gap: 4px; color: var(--fg-muted); font-size: 12px; }
  input { color: var(--fg); min-width: 0; width: 100%; font-size: 13px; }
</style>
