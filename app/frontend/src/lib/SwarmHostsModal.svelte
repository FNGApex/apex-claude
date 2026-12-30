<script lang="ts">
  import { onMount } from 'svelte';
  import { formatSafeError, type BackendClient } from './backend';
  import { fleetLaunchRepo } from './swarmLaunch';
  import FleetBranchSync from './FleetBranchSync.svelte';
  import SwarmFleetPlacementPanel from './SwarmFleetPlacementPanel.svelte';
  import SwarmHostHardwareCard from './SwarmHostHardwareCard.svelte';
  import SwarmHostHarnesses from './SwarmHostHarnesses.svelte';
  import FleetWatcherBar from './FleetWatcherBar.svelte';
  import {
    pollFleetTelemetry,
    hostModeLabel,
    mergeApexSwarmSnapshot,
    refreshListedSwarms,
    swarmListRecheckDelay,
    swarmLockKey,
    swarmLockState,
    swarmPowerLabel,
    validateSwarmHostInput,
  } from './swarm';
  import type {
    FleetPreferences,
    FleetTelemetrySnapshot,
    HostHardwarePrefs,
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
    onAttached: (snapshot: SessionSnapshot, dialogOpen: boolean) => void;
    onFocusThread?: (threadId: string) => void;
  }

  let { client, hosts, onRefresh, onClose, onAttached, onFocusThread }: Props = $props();

  const sections = ['Connected Hosts', 'Add Networked Host', 'Host This Machine'] as const;
  type Section = (typeof sections)[number];
  let section = $state<Section>('Connected Hosts');
  let dialog: HTMLDialogElement;
  // False once unmounted: a late attach or `close` event must not act on a newer dialog.
  let alive = false;
  let localInfoError = $state('');
  let daemonError = $state('');
  let clientId = $state('');
  let actionPending = $state('');
  let syncing = $state(false);
  let autoCreating = $state(false);
  let pending = $derived(syncing ? 'Syncing branch…' : actionPending);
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

  let telemetry = $state.raw<FleetTelemetrySnapshot>();
  let stale = $state(false);
  let revision = $state(0);
  let preferences = $state.raw<FleetPreferences>();
  let prefError = $state('');
  let saving = $state(false);

  $effect(() => {
    if (section !== 'Connected Hosts') return;
    // Refresh and successful writes invalidate any pending read.
    void revision;
    return pollFleetTelemetry(client, snapshot => {
      telemetry = snapshot;
      stale = false;
    }, () => { stale = true; });
  });

  async function loadPreferences() {
    prefError = '';
    try {
      const result = await client.getFleetPreferences();
      if (alive) preferences = result;
    } catch {
      if (alive) prefError = 'Could not load fleet preferences.';
    }
  }

  async function savePreferences(change: boolean | { id: string; prefs: HostHardwarePrefs }) {
    if (!preferences || saving) return;
    saving = true;
    prefError = '';
    try {
      // The global setter replaces the map. Include the latest host overrides.
      const result = typeof change === 'boolean'
        ? await client.setFleetPreferences({ ...await client.getFleetPreferences(), preferLinux: change })
        : await client.updateSwarmHostHardwarePrefs(change.id, change.prefs);
      if (alive) {
        preferences = result;
        revision++;
      }
    } catch {
      if (alive) prefError = 'Could not save fleet preferences. Try again.';
    } finally {
      saving = false;
    }
  }

  let expanded = $state('');
  let swarms = $state<ApexSwarmSnapshot[]>([]);
  let creating = $state(false);
  let title = $state('');
  let repoPath = $state('');
  let syncBranch = $state(false);
  let localRepoPath = $state('');
  let harness = $state('');
  let removing = $state('');
  // Keyed by lease, so a confirmation survives a re-read of the same lock.
  let takeover = $state<{ swarmId: string; lockKey: string } | null>(null);
  let actionCount = 0;
  let lastListed = 0;
  let listChecks = $state(0);

  function blankHost(): AddSwarmHostRequest {
    return { name: '', url: '', token: '', mode: 'lan', defaultRepoPath: '' };
  }

  let draft = $state(blankHost());
  let preview = $state<SwarmHostStatus | null>(null);
  let pairing = $state<LocalPairingInfo | null>(null);
  let revealed = $state(false);

  onMount(() => {
    const modal = dialog;
    alive = true;
    modal.showModal();
    void loadPreferences();
    void run('Refreshing hosts…', 'Could not refresh hosts.', onRefresh);
    // Problems with this machine stay on the Local row; other hosts remain usable.
    if (!hosts.some((h) => h.profile.id === 'local')) {
      void client.getHostInfo('local').then((info) => {
        local.hostInfo = info;
        local.swarmCount = info.swarmCount;
      }).catch((err) => {
        localInfoError = `Could not read this machine’s details. ${formatSafeError(err)}`;
      });
    }
    void client.getSwarmDaemonStatus().then((status) => {
      clientId = status.clientId ?? '';
      local.connected = status.running;
      if (status.error) daemonError = formatSafeError(status.error);
    }).catch((err) => {
      daemonError = `Could not reach the local swarm daemon. ${formatSafeError(err)}`;
    });
    return () => {
      alive = false;
      modal.close();
    };
  });

  function secrets(): string[] {
    return [draft.token.trim(), pairing?.token ?? ''];
  }

  // Connection errors can echo credentials, so they only ever pass through formatSafeError.
  async function run(label: string, failure: string, action: () => Promise<void>) {
    if (pending) return;
    actionPending = label;
    actionCount++;
    error = notice = '';
    const before = secrets(); // The action may reset the form.
    try {
      await action();
    } catch (err) {
      error = `${failure} ${formatSafeError(err, [...before, ...secrets()])}`;
    } finally {
      actionPending = '';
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
    lastListed = Date.now();
    swarms = (await client.listHostSwarms(hostId)).filter((sw) => sw.live);
  }

  // A background re-read: no status text and no cleared list, so nothing flickers.
  async function rereadSwarms(hostId: string) {
    lastListed = Date.now();
    const before = swarms;
    const actions = actionCount;
    try {
      const list = await client.listHostSwarms(hostId);
      if (actions !== actionCount || expanded !== hostId || swarms !== before) return;
      swarms = refreshListedSwarms(before, list.filter((sw) => sw.live));
    } catch {
      // Keep the last known locks.
    } finally {
      listChecks++;
    }
  }

  $effect(() => {
    void listChecks; // A failed or ignored re-read still needs a new timer.
    const hostId = expanded;
    if (!hostId || pending) return;
    const delay = swarmListRecheckDelay(swarms, clientId, lastListed);
    if (delay === null) return;
    const timer = setTimeout(() => void rereadSwarms(hostId), delay);
    return () => clearTimeout(timer);
  });

  function toggleHost(hostId: string) {
    takeover = null;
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
    revision++;
    if (!preferences && prefError) void loadPreferences();
    takeover = null;
    void run('Refreshing hosts…', 'Could not refresh hosts or swarms.', async () => {
      await onRefresh();
      if (expanded) await loadSwarms(expanded);
    });
  }

  function testSaved(hostId: string) {
    void run('Testing connection…', 'Could not reach the host or refresh the list.', async () => {
      const info = await client.getHostInfo(hostId);
      notice = `Connected to ${info.hostName || hostId} · ${info.version}`;
      if (hostId === 'local') {
        local = { ...local, connected: true, hostInfo: info, swarmCount: info.swarmCount };
        localInfoError = daemonError = '';
      }
      await onRefresh();
    });
  }

  function remove(hostId: string) {
    if (hostId === 'local' || removing !== hostId) return;
    void run('Removing host…', 'Could not remove the host or refresh the list.', async () => {
      await client.removeHost(hostId);
      revision++;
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
        if (!preview.connected) {
          const detail = preview.error ? formatSafeError(preview.error, [request.token]) : '';
          error = `Connection failed. Check the URL and bearer token. ${detail}`;
        }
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
      swarms = swarms.map((item) =>
        item.swarmId === sw.swarmId ? mergeApexSwarmSnapshot(item, updated) : item);
    });
  }

  async function attach(hostId: string, swarmId: string, forceTakeover = false) {
    takeover = null;
    const session = await client.attachHostSession({ hostId, swarmId, forceTakeover });
    onAttached(session, alive);
  }

  function confirmingTakeover(sw: ApexSwarmSnapshot): boolean {
    return takeover?.swarmId === sw.swarmId && takeover.lockKey === swarmLockKey(sw.lock);
  }

  function chooseTakeover(sw: ApexSwarmSnapshot) {
    takeover = { swarmId: sw.swarmId, lockKey: swarmLockKey(sw.lock) };
  }

  // Another client may hold the lock by now. Offer the takeover; the user still confirms it.
  async function recoverAttach(hostId: string, swarmId: string, failure: string, err: unknown) {
    let holder = '';
    try {
      await loadSwarms(hostId);
      const target = swarms.find((sw) => sw.swarmId === swarmId);
      const lock = swarmLockState(target?.lock, clientId);
      if (target && lock.status === 'other') {
        chooseTakeover(target);
        holder = `${lock.label}. Confirm the takeover to attach.`;
      }
    } catch {
      // The attach failure is the one to report.
    }
    error = [failure, holder, formatSafeError(err, secrets())].filter(Boolean).join(' ');
  }

  function attachExisting(hostId: string, sw: ApexSwarmSnapshot) {
    const force = swarmLockState(sw.lock, clientId).status === 'other';
    if (force && !confirmingTakeover(sw)) return;
    const failure = 'Could not attach. Refresh the swarm list and check the lock.';
    void runAttachment('Attaching…', failure, async () => {
      try {
        await attach(hostId, sw.swarmId, force);
      } catch (err) {
        if (force) throw err;
        await recoverAttach(hostId, sw.swarmId, failure, err);
      }
    });
  }

  function create(event: SubmitEvent, hostId: string) {
    event.preventDefault();
    if (!title.trim()) return;
    const sync = hostId !== 'local' && syncBranch;
    void runAttachment('Creating swarm…', 'Could not create the swarm. Check the repository path.', async () => {
      const sw = await client.createSwarmOnHost(hostId, {
        title: title.trim(),
        ...fleetLaunchRepo(sync ? localRepoPath : repoPath, sync),
        preferredHarness: harness || undefined,
      });
      swarms = [sw, ...swarms];
      creating = false;
      // Keep the new swarm available for a retry if attaching fails.
      try {
        await attach(hostId, sw.swarmId);
      } catch (err) {
        await recoverAttach(hostId, sw.swarmId,
          'Swarm created. Attachment failed. Refresh and choose Attach to retry.', err);
      }
    });
  }

  async function attachCreatedAutoSwarm(hostId: string, sw: ApexSwarmSnapshot) {
    await runAttachment('Attaching…', 'Swarm created. Attachment failed. Refresh and choose Attach to retry.', async () => {
      if (expanded === hostId && !swarms.some(item => item.swarmId === sw.swarmId)) {
        swarms = [sw, ...swarms];
      }
      try {
        await attach(hostId, sw.swarmId);
      } catch (err) {
        await recoverAttach(hostId, sw.swarmId,
          'Swarm created. Attachment failed. Refresh and choose Attach to retry.', err);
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

{#snippet machine(info: SwarmHostInfo | null | undefined, count: number, previewOnly = false)}
  <div class="details">
    {#if info}
      <span>{[info.hostName, info.os, info.arch].filter(Boolean).join(' · ')}</span>
      {#if info.version}<span>{info.version}</span>{/if}
      {#if previewOnly && info.watchdog}
        {@const hw = info.watchdog}
        <span>CPU {hw.cpuUnknown ? '—' : Math.round(hw.cpuPercent) + '%'} · RAM {hw.ramTotalGb > 0 ? Math.round(hw.ramUsedPercent) + '% of ' + hw.ramTotalGb.toFixed(1) + ' GB' : '—'}</span>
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

<!-- Chromium closes on a second Esc even when `cancel` was prevented. -->
<dialog bind:this={dialog} aria-modal="true" aria-labelledby="hosts-title" oncancel={requestClose}
  onclose={() => { if (alive) onClose(); }}>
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
        <span class="muted grow">Choose a host to browse swarms. On paired hosts you can also sync branches, install harnesses and manage accounts.</span>
        <button type="button" disabled={!!pending} onclick={refresh}>Refresh</button>
      </div>
      <label class="row fleet">
        <input type="checkbox" checked={preferences?.preferLinux ?? false}
          disabled={!preferences || saving || !!pending}
          onchange={(event) => {
            const next = event.currentTarget.checked;
            event.currentTarget.checked = !next;
            void savePreferences(next);
          }} />
        Prefer Linux hosts for dev &amp; agent work
      </label>
      {#if prefError}<p class="error" role="alert">{prefError}</p>{/if}
      {#if stale}<p class="error" role="status">Fleet refresh failed. Displayed readings may be stale.</p>{/if}
      <FleetWatcherBar {client} {telemetry} onFocusThread={onFocusThread ? (id) => { onFocusThread(id); onClose(); } : undefined} />
      <SwarmFleetPlacementPanel
        {client}
        {revision}
        disabled={!!pending}
        bind:syncing
        bind:submitting={autoCreating}
        onCreated={attachCreatedAutoSwarm}
      />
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
          <SwarmHostHardwareCard
            name={profile.name}
            host={telemetry?.hosts.find(h => h.hostId === id)}
            loading={!telemetry && !stale}
            prefs={preferences?.hosts[id]}
            disabled={!preferences || saving || !!pending}
            save={(prefs) => savePreferences({ id, prefs })}
          />
          {#if host.error}<p class="error">{formatSafeError(host.error)}</p>{/if}
          {#if id === 'local'}
            {#if localInfoError}<p class="error">{localInfoError}</p>{/if}
            {#if daemonError && daemonError !== host.error}<p class="error">{daemonError}</p>{/if}
          {/if}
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
                  {#if lock.status === 'other' && !confirmingTakeover(sw)}
                    <button type="button" disabled={!!pending} onclick={() => chooseTakeover(sw)}>Take Over &amp; Attach</button>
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
                  {#if id !== 'local'}
                    <label class="row fleet">
                      <input type="checkbox" bind:checked={syncBranch} disabled={!!pending} />
                      Push the current branch to quarantine before launch
                    </label>
                  {/if}
                  {#if syncBranch}
                    <label>Local repo path<input required bind:value={localRepoPath} disabled={!!pending} /></label>
                    <span class="muted">Uses the host default repository. Its checkout and HEAD stay unchanged.</span>
                  {:else}
                    <label>Repo Path<input bind:value={repoPath} placeholder="Host default" disabled={!!pending} /></label>
                  {/if}
                  <label>Preferred Harness
                    <select bind:value={harness} disabled={!!pending}>
                      <option value="">Host default</option>
                      <option value="codex">Codex</option>
                      <option value="claude">Claude</option>
                      <option value="agy">Antigravity</option>
                      <option value="grok">Grok Build</option>
                      <option value="vibe">Mistral Vibe</option>
                    </select>
                  </label>
                  <div class="row">
                    <button type="submit" class="primary"
                      disabled={!!pending || autoCreating || !title.trim() || (syncBranch && !localRepoPath.trim())}>
                      Create &amp; Attach
                    </button>
                    <button type="button" disabled={!!pending} onclick={() => (creating = false)}>Cancel</button>
                  </div>
                </form>
              {:else}
                <button type="button" disabled={!!pending} onclick={() => {
                  repoPath = profile.defaultRepoPath || host.hostInfo?.defaultRepoPath || '';
                  syncBranch = false;
                  title = harness = localRepoPath = '';
                  creating = true;
                }}>New Swarm on Host</button>
              {/if}
              {#if id !== 'local'}
                <FleetBranchSync {client} hostId={id} disabled={!!pending || autoCreating || !host.connected} bind:syncing />
                <SwarmHostHarnesses {client} host={profile} connected={host.connected} />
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
          {@render machine(preview.hostInfo, preview.swarmCount, true)}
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

  .fleet input { width: auto; }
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
