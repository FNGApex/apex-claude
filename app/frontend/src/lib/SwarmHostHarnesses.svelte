<script lang="ts">
  import { untrack } from 'svelte';
  import { formatSafeError, validInstallHarness, type BackendClient } from './backend';
  import HostHarnessAccountRow from './HostHarnessAccountRow.svelte';
  import HostSetup from './HostSetup.svelte';
  import { createHostSetup, pendingSetupCancellation, setupHarnesses, setupReady, type SetupState } from './hostSetup';
  import {
    emptyHostHarnessView,
    hostAccountLogin,
    hostInstallNote,
    hostLoginRunning,
    isUnencryptedHost,
    watchHostHarnesses,
    type HostHarnessWatch,
  } from './hostHarnesses';
  import type { HostHarness, HostHarnessLogin, SwarmHostProfile } from './types';

  interface Props {
    client: BackendClient;
    host: SwarmHostProfile;
    connected: boolean;
  }

  let { client, host, connected }: Props = $props();
  // Status updates replace the profile object even when this panel still owns the same host.
  let hostId = $derived(host.id);

  const accountPermissionsDetail = 'check the permissions of this account directory on the host';
  let view = $state.raw(emptyHostHarnessView());
  let watch: HostHarnessWatch | undefined;
  let controller = $state.raw<ReturnType<typeof createHostSetup>>();
  let setup = $state.raw<SetupState>({ running: false, steps: [] });
  let core = $derived(setupHarnesses(view));
  // The host only reports per-harness login support after installation.
  let canSetup = $derived(view.loaded && view.supported && view.installSupported &&
    core.some((h) => !h.installed || h.loginSupported));
  // A cancellation can outlive the modal. Its prompt must not resurface as a manual sign-in.
  let cancelling = $derived.by(() => {
    void setup; // The controller also notifies us when pending cancellations change.
    return new Set(view.logins.filter((l) => pendingSetupCancellation(client, host.id, l.loginId))
      .map((l) => l.loginId));
  });
  const experimental = (h: HostHarness) => h.id === 'vibe' || h.id === 'grok';
  let extras = $derived(view.harnesses.filter(experimental));
  let busy = $state(false);
  let error = $state('');
  let providerLogoutSkipped = $state(false);
  let adding = $state('');
  let label = $state('');

  $effect.pre(() => {
    const id = hostId;
    const backend = client;
    let online = untrack(() => connected);
    let flow: ReturnType<typeof createHostSetup> | undefined;
    setup = { running: false, steps: [] };
    error = adding = label = '';
    busy = providerLogoutSkipped = false;
    const started = watchHostHarnesses(backend, id, (next) => {
      view = next;
      flow?.update(next, untrack(() => connected));
    });
    watch = started;
    flow = createHostSetup(backend, id, started, (state) => {
      if (watch === started) setup = state;
    });
    controller = flow;
    $effect(() => {
      const current = connected;
      untrack(() => {
        flow?.update(view, current);
        if (current && !online) void started.reload();
        online = current;
      });
    });
    return () => {
      watch = undefined;
      flow?.stop();
      started.stop();
    };
  });

  // A pasted code never appears in an error.
  async function run(failure: string, action: () => Promise<HostHarnessLogin | void>, secret = '') {
    if (busy || setup.running || !watch) return;
    const current = watch;
    busy = true;
    error = '';
    try {
      const login = await action();
      if (login && watch === current) current.received(login);
    } catch (err) {
      if (watch === current) error = `${failure} ${formatSafeError(err, [secret])}`;
    } finally {
      if (watch === current) busy = false;
    }
  }

  // Not blocked by other actions: a sign-in can be cancelled at any time.
  async function cancel(loginId: string) {
    const current = watch;
    error = '';
    try {
      current?.received(await client.cancelHostHarnessLogin(host.id, loginId));
    } catch (err) {
      if (watch === current) error = `Could not cancel the sign-in. ${formatSafeError(err)}`;
    }
  }

  async function open(harness: string, page: string) {
    const current = watch;
    error = '';
    try {
      await client.openHostHarnessLogin(harness, page);
    } catch {
      if (watch === current) error = 'Could not open the sign-in page.';
    }
  }

  function add(event: SubmitEvent, harness: string) {
    event.preventDefault();
    const name = label.trim();
    if (!name) return;
    const current = watch;
    void run('Could not add the account.', async () => {
      await client.addHostHarnessAccount(host.id, harness, name);
      if (current !== watch) return;
      adding = label = '';
      await watch?.reload();
    });
  }
</script>

<div class="harnesses">
  {#if canSetup || setup.running || setup.steps.length || setup.error}
    {#key hostId}
      <HostSetup {client} {controller} {setup} {connected} unencrypted={isUnencryptedHost(host.url)}
        choices={core.map((h) => ({ id: h.id, installed: h.installed, ready: setupReady(h) }))}
        busy={busy || view.loading || !!view.error || !canSetup || cancelling.size > 0}
        signingIn={view.logins.some((l) => hostLoginRunning(l) && !cancelling.has(l.loginId))} />
    {/key}
  {/if}
  {#if !setup.running}{@render manual()}{/if}
</div>

{#snippet manual()}
  <div class="row">
    <h3 class="grow">Harnesses &amp; Accounts</h3>
    <button type="button" disabled={view.loading} onclick={() => { error = ''; void watch?.reload(); }}>Check Again</button>
  </div>
  {#if error}<p class="error" role="alert">{error}</p>{/if}
  {#if providerLogoutSkipped}
    <div class="row">
      <p class="grow" role="alert">
        Account removed from this host. You were not signed out at the provider because the Claude installation is incomplete.
        Sign out with Claude directly.
      </p>
      <button type="button" onclick={() => (providerLogoutSkipped = false)}>Dismiss</button>
    </div>
  {/if}
  {#if view.error}<p class="error" role="alert">Could not refresh harnesses. {view.error} Retrying automatically…</p>{/if}
  {#if !view.loaded}
    {#if view.loading}<p class="muted" role="status">Checking harness accounts…</p>{/if}
  {:else if !view.supported}
    <p>Update apex-swarmd on this host to install harnesses and manage accounts.</p>
  {:else}
    {#if !view.installSupported}
      <p>Update apex-swarmd on this host to install harnesses. You can still manage existing accounts.</p>
    {:else if view.harnesses.some((h) => !h.installed)}
      <p class="muted">Install a managed harness on {host.name}, then add an account and sign in.</p>
    {/if}
    {#snippet row(harness: HostHarness)}
      {@const canInstall = view.installSupported && validInstallHarness(harness.id)}
      {@const installing = canInstall && harness.installing}
      <div class="harness" data-harness={harness.id}>
        <div class="row">
          <strong>{harness.name}</strong>
          <span class="muted grow" title={harness.binPath}>
            {harness.installed ? (harness.version ?? 'Installed') : hostInstallNote(harness)}
          </span>
          {#if installing}
            <span class="progress" role="status">Installing…</span>
          {:else if !harness.installed && canInstall}
            <button type="button" class="primary" onclick={() => void watch?.install(harness.id)}
              aria-label={`${harness.installError ? 'Retry installing' : 'Install'} ${harness.name} on ${host.name}`}>
              {harness.installError ? 'Retry' : 'Install'}
            </button>
          {:else if harness.installed && adding !== harness.id}
            <button type="button" disabled={busy} onclick={() => { adding = harness.id; label = ''; }}>Add Account</button>
          {/if}
        </div>
        {#if canInstall && !harness.installed && !installing && harness.installError}
          <p class="error install-error" role="alert">{harness.installError}.</p>
        {/if}
        {#if harness.installed && harness.loginNote}<p class="muted">{harness.loginNote}</p>{/if}
        {#if harness.installed && !installing && adding === harness.id}
          <form class="row" onsubmit={(event) => add(event, harness.id)}>
            <label class="grow">Account Name<input required maxlength="100" bind:value={label} disabled={busy} /></label>
            <button type="submit" class="primary" disabled={busy || !label.trim()}>Add</button>
            <button type="button" disabled={busy} onclick={() => (adding = '')}>Cancel</button>
          </form>
        {/if}
        {#each harness.accounts as account (account.id)}
          {@const refused = account.authStatus !== 'ready' && account.authDetail === accountPermissionsDetail}
          {@const login = hostAccountLogin(view, harness.id, account.id)}
          {@const pending = login && cancelling.has(login.loginId)}
          <HostHarnessAccountRow {harness} {account} busy={busy || refused || !!pending || !connected}
            login={connected && !pending ? login : undefined}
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
              const current = watch;
              const result = await client.removeHostHarnessAccount(host.id, harness.id, account.id);
              if (current !== watch) return;
              if (result.providerLogoutSkipped) providerLogoutSkipped = true;
              await watch?.reload();
            })} />
          {#if refused}
            <p class="error" role="alert">
              For <bdi>{account.label || account.id}</bdi>, {accountPermissionsDetail}.
            </p>
          {/if}
        {/each}
      </div>
    {/snippet}
    {#each view.harnesses.filter((h) => !experimental(h)) as harness (harness.id)}
      {@render row(harness)}
    {/each}
    {#if extras.length}
      <details>
        <summary>Experimental / Untested Harnesses <span class="badge">{extras.length}</span></summary>
        {#each extras as harness (harness.id)}
          {@render row(harness)}
        {/each}
      </details>
    {/if}
  {/if}
{/snippet}

<style>
  .harnesses, .harness { display: grid; gap: 10px; width: 100%; min-width: 0; }
  .harness { padding-top: 10px; border-top: 1px solid var(--border); }
  summary { cursor: pointer; font-weight: 600; padding: 6px 0; }
  .badge { padding: 2px 8px; border-radius: 999px; background: var(--bg-active); font-size: 11px; }
  details .harness { margin-top: 10px; }
  .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .row:has(label) { align-items: flex-end; }
  .grow { flex: 1 1 120px; min-width: 0; }
  h3, p { margin: 0; }
  h3 { font-size: 13px; }
  .muted { color: var(--fg-muted); font-size: 12px; }
  .error { color: var(--err); }
  .install-error::first-letter { text-transform: uppercase; }
  .primary { color: var(--accent); background: var(--accent-soft); }
  .progress { display: inline-flex; align-items: center; gap: 6px; color: var(--accent); }
  .progress::before {
    content: '';
    width: 12px;
    height: 12px;
    border: 2px solid currentColor;
    border-right-color: transparent;
    border-radius: 50%;
  }
  @media (prefers-reduced-motion: no-preference) {
    .progress::before { animation: spin 0.8s linear infinite; }
  }
  @keyframes spin { to { transform: rotate(360deg); } }
  label { display: grid; gap: 4px; color: var(--fg-muted); font-size: 12px; }
  input { color: var(--fg); min-width: 0; width: 100%; font-size: 13px; }
</style>
