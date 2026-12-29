<script lang="ts">
  import { onMount } from 'svelte';
  import type { BackendClient } from './backend';
  import {
    hostModeLabel,
    swarmLockState,
    swarmPowerLabel,
    validateSwarmHostInput,
  } from './swarm';
  import type {
    AddSwarmHostRequest,
    ApexSwarmSnapshot,
    LocalPairingInfo,
    SessionSnapshot,
    SwarmHostInfo,
    SwarmHostStatus,
  } from './types';

  interface Props {
    client: BackendClient;
    hosts: SwarmHostStatus[];
    onRefresh: () => Promise<void>;
    onClose: () => void;
    onAttached: (snapshot: SessionSnapshot) => void;
  }

  let { client, hosts, onRefresh, onClose, onAttached }: Props = $props();

  const sections = ['Connected Hosts', 'Add Networked Host', 'Host This Machine'] as const;
  type Section = (typeof sections)[number];
  let section = $state<Section>('Connected Hosts');
  let dialog: HTMLDialogElement;
  let clientId = $state('');
  let pending = $state('');
  let attaching = $state(false);
  let notice = $state('');
  let error = $state('');
  let local = $state<SwarmHostStatus>({
    profile: { id: 'local', name: 'Local', mode: 'local', url: '' },
    connected: false,
    swarmCount: 0,
  });
  let allHosts = $derived([
    hosts.find((h) => h.profile.id === 'local') ?? local,
    ...hosts.filter((h) => h.profile.id !== 'local'),
  ]);

  let expanded = $state('');
  let swarms = $state<ApexSwarmSnapshot[]>([]);
  let creating = $state(false);
  let title = $state('');
  let repoPath = $state('');
  let harness = $state('');
  let removing = $state('');
  let takeover = $state<ApexSwarmSnapshot | null>(null);

  function blankHost(): AddSwarmHostRequest {
    return { name: '', url: '', token: '', mode: 'lan', defaultRepoPath: '' };
  }

  let draft = $state(blankHost());
  let preview = $state<SwarmHostStatus | null>(null);
  let pairing = $state<LocalPairingInfo | null>(null);
  let revealed = $state(false);

  onMount(() => {
    const modal = dialog;
    modal.showModal();
    if (!hosts.some((h) => h.profile.id === 'local')) {
      void client.getHostInfo('local').then((info) => {
        local.hostInfo = info;
        local.swarmCount = info.swarmCount;
      }).catch(() => {});
    }
    void client.getSwarmDaemonStatus().then((status) => {
      clientId = status.clientId ?? '';
      local.connected = status.running;
    }).catch(() => {
      // A networked host may still be reachable when the local daemon is down.
    });
    return () => modal.close();
  });

  // Never surface raw connection errors. They can contain credentials or request bodies.
  async function run(label: string, failure: string, action: () => Promise<void>) {
    if (pending) return;
    pending = label;
    error = notice = '';
    try {
      await action();
    } catch {
      error = failure;
    } finally {
      pending = '';
    }
  }

  // App keeps the initiating pane's callback until attachment completes or the dialog closes.
  async function runAttachment(...args: Parameters<typeof run>) {
    if (pending) return;
    attaching = true;
    try {
      await run(...args);
    } finally {
      attaching = false;
    }
  }

  function requestClose(event: Event) {
    if (attaching) event.preventDefault();
    else onClose();
  }

  function selectSection(next: Section) {
    section = next;
    error = notice = expanded = removing = '';
    takeover = null;
    preview = null;
    pairing = null;
    draft = blankHost();
    revealed = creating = false;
    if (section === 'Host This Machine') {
      void run('Loading pairing details…', 'Could not load pairing details.', async () => {
        pairing = await client.getLocalPairingInfo();
      });
    }
  }

  async function loadSwarms(hostId: string) {
    takeover = null;
    swarms = (await client.listHostSwarms(hostId)).filter((sw) => sw.live);
  }

  function toggleHost(hostId: string) {
    removing = '';
    creating = false;
    expanded = expanded === hostId ? '' : hostId;
    swarms = [];
    if (expanded) {
      void run('Loading swarms…', 'Could not list swarms. Test the connection and try again.',
        () => loadSwarms(hostId));
    }
  }

  function refresh() {
    void run('Refreshing hosts…', 'Could not refresh hosts or swarms.', async () => {
      await onRefresh();
      if (expanded) await loadSwarms(expanded);
    });
  }

  function testSaved(hostId: string) {
    void run('Testing connection…', 'Could not reach the host or refresh the list.', async () => {
      const info = await client.getHostInfo(hostId);
      notice = `Connected to ${info.hostName || hostId} · ${info.version}`;
      if (hostId === 'local') local = { ...local, connected: true, hostInfo: info, swarmCount: info.swarmCount };
      await onRefresh();
    });
  }

  function remove(hostId: string) {
    if (hostId === 'local' || removing !== hostId) return;
    void run('Removing host…', 'Could not remove the host or refresh the list.', async () => {
      await client.removeHost(hostId);
      if (expanded === hostId) expanded = '';
      removing = '';
      await onRefresh();
    });
  }

  function submitHost(event: SubmitEvent) {
    event.preventDefault();
    const request = {
      ...draft,
      name: draft.name.trim(),
      url: draft.url.trim(),
      token: draft.token.trim(),
      defaultRepoPath: draft.defaultRepoPath?.trim() || undefined,
    };
    const invalid = validateSwarmHostInput(request);
    if (invalid) {
      error = invalid;
      return;
    }
    if (!preview?.connected) {
      preview = null;
      void run('Testing connection…', 'Connection failed. Check the URL and bearer token.', async () => {
        preview = await client.testHost(request);
        if (!preview.connected) error = 'Connection failed. Check the URL and bearer token.';
      });
      return;
    }
    void run('Saving host…', 'Could not save the host or refresh the list.', async () => {
      await client.addHost(request);
      selectSection('Connected Hosts');
      await onRefresh();
    });
  }

  function togglePower(hostId: string, sw: ApexSwarmSnapshot) {
    const wake = sw.powerState === 'sleeping';
    void run(wake ? 'Waking swarm…' : 'Putting swarm to sleep…', 'Could not change power. Refresh and check the lock.', async () => {
      const updated = wake
        ? await client.wakeSwarm(hostId, sw.swarmId)
        : await client.sleepSwarm(hostId, sw.swarmId);
      swarms = swarms.map((item) => item.swarmId === sw.swarmId ? updated : item);
    });
  }

  async function attach(hostId: string, swarmId: string, forceTakeover = false) {
    takeover = null;
    const session = await client.attachHostSession({ hostId, swarmId, forceTakeover });
    onAttached(session);
  }

  function attachExisting(hostId: string, sw: ApexSwarmSnapshot) {
    const force = swarmLockState(sw.lock, clientId).status === 'other';
    if (force && takeover !== sw) return;
    void runAttachment('Attaching…', 'Could not attach. Refresh the swarm list and check the lock.',
      () => attach(hostId, sw.swarmId, force));
  }

  function create(event: SubmitEvent, hostId: string) {
    event.preventDefault();
    if (!title.trim()) return;
    void runAttachment('Creating swarm…', 'Could not create the swarm. Check the repository path on this host.', async () => {
      const sw = await client.createSwarmOnHost(hostId, {
        title: title.trim(),
        repoPaths: repoPath.trim() ? [repoPath.trim()] : undefined,
        preferredHarness: harness || undefined,
      });
      swarms = [sw, ...swarms];
      creating = false;
      // Keep the new swarm available for a retry if attaching fails.
      try {
        await attach(hostId, sw.swarmId);
      } catch {
        error = 'Swarm created. Attachment failed. Refresh and choose Attach to retry.';
      }
    });
  }

  function copyToken() {
    const token = pairing?.token;
    if (!token) return;
    void run('Copying…', 'Clipboard unavailable. Reveal the token to copy it manually.', async () => {
      await navigator.clipboard.writeText(token);
      notice = 'Pairing token copied.';
    });
  }
</script>

{#snippet machine(info: SwarmHostInfo | null | undefined, count: number)}
  <div class="details">
    {#if info}
      <span>{[info.hostName, info.os, info.arch].filter(Boolean).join(' · ')}</span>
      {#if info.version}<span>{info.version}</span>{/if}
      {#if info.watchdog}
        {@const hw = info.watchdog}
        <span>CPU {Math.round(hw.cpuPercent)}% · RAM {Math.round(hw.ramUsedPercent)}% of {hw.ramTotalGb.toFixed(1)} GB</span>
      {/if}
    {/if}
    <span>{count} {count === 1 ? 'swarm' : 'swarms'}</span>
  </div>
{/snippet}

{#snippet revealButton()}
  <button type="button" aria-pressed={revealed} onclick={() => (revealed = !revealed)}>
    {revealed ? 'Hide' : 'Reveal'}
  </button>
{/snippet}

<dialog bind:this={dialog} aria-modal="true" aria-labelledby="hosts-title" oncancel={requestClose}>
  <header class="row">
    <h2 id="hosts-title">Swarm Hosts</h2>
    <button type="button" aria-label="Close swarm hosts" disabled={attaching} onclick={requestClose}>×</button>
  </header>
  <nav aria-label="Host management">
    {#each sections as item}
      <button type="button" aria-pressed={section === item} disabled={!!pending}
        onclick={() => selectSection(item)}>{item}</button>
    {/each}
  </nav>
  {#if error}<p class="error" role="alert">{error}</p>{/if}
  {#if pending || notice}<p role="status">{pending || notice}</p>{/if}

  <div class="content">
    {#if section === 'Connected Hosts'}
      <div class="row">
        <span class="muted grow">Choose a host to browse its swarms.</span>
        <button type="button" disabled={!!pending} onclick={refresh}>Refresh</button>
      </div>
      {#each allHosts as host (host.profile.id)}
        {@const profile = host.profile}
        {@const id = profile.id}
        {@const open = expanded === id}
        <section>
          <div class="row">
            <button type="button" class="host grow" aria-expanded={open} disabled={!!pending}
              onclick={() => toggleHost(id)}>
              <span aria-hidden="true">{open ? '▾' : '▸'}</span>
              <strong>{id === 'local' ? 'Local' : profile.name}</strong>
              {#if id !== 'local'}<span class="badge">{hostModeLabel(profile.mode)}</span>{/if}
              <span class="status" class:online={host.connected}>{host.connected ? 'Connected' : 'Offline'}</span>
            </button>
            <button type="button" disabled={!!pending} onclick={() => testSaved(id)}>Test Connection</button>
            {#if id !== 'local'}
              {#if removing === id}
                <button type="button" class="danger" disabled={!!pending} onclick={() => remove(id)}>Confirm Remove</button>
                <button type="button" disabled={!!pending} onclick={() => (removing = '')}>Cancel</button>
              {:else}
                <button type="button" disabled={!!pending} onclick={() => (removing = id)}>Remove</button>
              {/if}
            {/if}
          </div>
          {@render machine(host.hostInfo, host.swarmCount)}
          {#if open}
            <div class="swarms">
              {#each swarms as sw (sw.swarmId)}
                {@const lock = swarmLockState(sw.lock, clientId)}
                {@const sleeping = sw.powerState === 'sleeping'}
                <div class="row swarm">
                  <strong class="grow">{sw.title || sw.swarmId}</strong>
                  <span class="badge" class:warn={sleeping}>{swarmPowerLabel(sw.powerState)}</span>
                  <span class="badge" class:warn={lock.status === 'other'} class:ok={lock.status === 'owned'}>
                    {lock.label}
                  </span>
                  <button type="button" disabled={!!pending || sw.powerState === 'waking' || lock.status === 'other'}
                    onclick={() => togglePower(id, sw)}>{sleeping ? 'Wake' : 'Sleep'}</button>
                  {#if lock.status === 'other' && takeover !== sw}
                    <button type="button" disabled={!!pending} onclick={() => (takeover = sw)}>Take Over &amp; Attach</button>
                  {:else if lock.status === 'other'}
                    <div class="row confirm">
                      <span class="grow">Replace the current holder’s lock?</span>
                      <button type="button" class="danger" disabled={!!pending}
                        onclick={() => attachExisting(id, sw)}>Confirm Take Over &amp; Attach</button>
                      <button type="button" disabled={!!pending} onclick={() => (takeover = null)}>Cancel</button>
                    </div>
                  {:else}
                    <button type="button" class="primary" disabled={!!pending} onclick={() => attachExisting(id, sw)}>Attach</button>
                  {/if}
                </div>
              {:else}
                {#if !pending && !error}<span class="muted">No active swarms.</span>{/if}
              {/each}
              {#if creating}
                <form onsubmit={(event) => create(event, id)}>
                  <label>Title<input required bind:value={title} disabled={!!pending} /></label>
                  <label>Repo Path<input bind:value={repoPath} placeholder="Host default" disabled={!!pending} /></label>
                  <label>Preferred Harness
                    <select bind:value={harness} disabled={!!pending}>
                      <option value="">Host default</option>
                      <option value="codex">Codex</option>
                      <option value="claude">Claude</option>
                      <option value="agy">Antigravity</option>
                    </select>
                  </label>
                  <div class="row">
                    <button type="submit" class="primary" disabled={!!pending || !title.trim()}>Create &amp; Attach</button>
                    <button type="button" disabled={!!pending} onclick={() => (creating = false)}>Cancel</button>
                  </div>
                </form>
              {:else}
                <button type="button" disabled={!!pending} onclick={() => {
                  repoPath = profile.defaultRepoPath || host.hostInfo?.defaultRepoPath || '';
                  title = harness = '';
                  creating = true;
                }}>New Swarm on Host</button>
              {/if}
            </div>
          {/if}
        </section>
      {/each}
    {:else if section === 'Add Networked Host'}
      <form onsubmit={submitHost} oninput={() => (preview = null)} autocomplete="off">
        <div class="row">
          <label class="grow">Name<input required bind:value={draft.name} disabled={!!pending} /></label>
          <label>Mode
            <select bind:value={draft.mode} disabled={!!pending}>
              <option value="lan">LAN</option>
              <option value="tunnel">Tunnel</option>
            </select>
          </label>
        </div>
        <label>URL<input type="url" required placeholder="http://192.168.x.x:48910" bind:value={draft.url} disabled={!!pending} /></label>
        <div class="row">
          <label class="grow">Bearer Token
            <input type={revealed ? 'text' : 'password'} required autocomplete="new-password"
              spellcheck="false" bind:value={draft.token} disabled={!!pending} />
          </label>
          {@render revealButton()}
        </div>
        <label>Default Repo Path<input placeholder="Optional" bind:value={draft.defaultRepoPath} disabled={!!pending} /></label>
        {#if preview?.connected}
          <strong class="online">Connection successful</strong>
          {@render machine(preview.hostInfo, preview.swarmCount)}
        {/if}
        <div class="row">
          <button type="submit" class="primary" disabled={!!pending}>{preview?.connected ? 'Save Host' : 'Test Connection'}</button>
        </div>
      </form>
    {:else if pairing}
      <div class="row">
        <h3 class="grow">Pairing{pairing.hostName ? ` · ${pairing.hostName}` : ''}</h3>
        <span class="badge">{hostModeLabel(pairing.networkMode)}</span>
        <span class="status" class:online={pairing.running}>{pairing.running ? 'Running' : 'Stopped'}</span>
      </div>
      <dl>
        <dt>Current URL</dt><dd>{pairing.url || 'Unavailable'}</dd>
        <dt>LAN Advertise URL</dt><dd>{pairing.advertiseUrl || 'Not advertised'}</dd>
      </dl>
      {#if pairing.networkMode === 'local'}
        <p>For LAN pairing, start the daemon with <code translate="no">apex-swarmd --lan</code>.</p>
      {/if}
      {#if pairing.token}
        <div class="row">
          <label class="grow">Pairing token
            <input readonly value={revealed ? pairing.token : '••••••••••••••••'} spellcheck="false" />
          </label>
          {@render revealButton()}
          <button type="button" disabled={!!pending} onclick={copyToken}>Copy</button>
        </div>
        <p class="muted">Only share this token with trusted clients.</p>
      {:else}
        <p>Pairing token unavailable.</p>
      {/if}
    {/if}
  </div>
</dialog>

<style>
  dialog {
    width: min(740px, 94vw);
    max-height: 88vh;
    padding: 0;
    color: var(--fg);
    background: var(--bg-elevated);
    border: 1px solid var(--border-strong);
    border-radius: var(--radius-lg, 12px);
    box-shadow: var(--shadow-lg);
    font-size: 13px;
    overflow-wrap: anywhere;
  }

  dialog[open] { display: flex; flex-direction: column; }
  dialog::backdrop { background: var(--backdrop); }
  h2, h3, p, dl, dd { margin: 0; }
  h2 { flex: 1; font-size: 16px; }
  h3 { font-size: 14px; }
  header { padding: 16px 20px 10px; }
  dialog > p { padding: 8px 20px; background: var(--bg-subtle); }
  .row, nav, .details, .host {
    display: flex;
    gap: 8px;
    align-items: center;
    flex-wrap: wrap;
  }

  .grow { flex: 1 1 150px; min-width: 0; }
  nav { padding: 0 12px; border-bottom: 1px solid var(--border); gap: 2px; }
  nav button, .host {
    border: 0;
    background: transparent;
    padding: 8px;
    text-align: left;
    color: var(--fg-muted);
  }

  nav button[aria-pressed='true'] {
    color: var(--accent);
    box-shadow: inset 0 -2px var(--accent);
    border-radius: 0;
  }

  .content {
    overflow: auto;
    overscroll-behavior: contain;
    padding: 16px 20px 20px;
    display: flex;
    flex-direction: column;
    gap: 14px;
  }

  section { padding-top: 10px; border-top: 1px solid var(--border); }
  .host { color: var(--fg); margin-left: -8px; }
  .host strong { font-size: 14px; }
  .muted, dt, .details, .status { color: var(--fg-muted); font-size: 12px; }
  .details { gap: 3px 14px; }
  .status::before {
    content: '';
    display: inline-block;
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: currentColor;
    margin-right: 5px;
    vertical-align: middle;
  }

  .badge {
    font-size: 11px;
    font-weight: 600;
    color: var(--fg-muted);
    background: var(--bg-active);
    padding: 2px 8px;
    border-radius: 999px;
  }

  .online, .ok { color: var(--ok); }
  .ok { background: var(--ok-soft); }
  .warn { color: var(--warn); background: var(--warn-soft); }
  .error, .danger { color: var(--err); }
  .primary { color: var(--accent); background: var(--accent-soft); }
  .swarms {
    margin-top: 10px;
    padding: 12px;
    background: var(--bg-subtle);
    border-radius: var(--radius-sm);
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 12px;
  }

  .swarm, .confirm, form { width: 100%; }
  .swarm { padding-bottom: 10px; border-bottom: 1px solid var(--border); }
  form, label { display: grid; gap: 12px; min-width: 0; }
  form { max-width: 540px; }
  label { gap: 4px; color: var(--fg-muted); font-size: 12px; }
  input, select { color: var(--fg); min-width: 0; width: 100%; font-size: 13px; }
  .row:has(label) { align-items: flex-end; }
  dl { display: grid; grid-template-columns: auto 1fr; gap: 8px 16px; }
  dd, code { font-family: var(--font-mono); user-select: text; }
</style>
