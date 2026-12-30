<script lang="ts">
  import { onMount, setContext } from 'svelte';
  import { SvelteMap } from 'svelte/reactivity';
  import { backend, type BackendClient } from './lib/backend';
  import {
    applyLiveSwarmLock,
    createHostSwarmRelay,
    fetchLiveSwarm,
    isOlderSwarmLock,
    planSwarmLockRereads,
  } from './lib/swarm';
  import SwarmHostsModal from './lib/SwarmHostsModal.svelte';
  import type {
    SessionSnapshot, SwarmHostStatus, SwarmLock, SwarmQuotaHostContext, ThreadInfo, ThreadRoster,
  } from './lib/types';
  import DetachedShell from './lib/DetachedShell.svelte';
  import MainShell from './lib/MainShell.svelte';
  import { parseWindowRoute } from './lib/route';
  import SecondaryShell from './lib/SecondaryShell.svelte';
  import SettingsShell from './lib/SettingsShell.svelte';

  const route = parseWindowRoute(typeof window !== 'undefined' ? window.location.search : '');

  let swarmHosts = $state<SwarmHostStatus[]>([]);
  let hostsOpen = $state(false);
  let openAttachedThread: ((threadId: string) => void) | undefined;
  let hostRevision = 0;

  // applyThreadSnapshot rebuilds ThreadInfo without the optional host fields.
  // Keep them through hydration and share lock changes across panes in this window.
  const hostThreads = new SvelteMap<string, ThreadInfo>();
  // Every swarm snapshot the shells see is tagged with its host and linked to its local thread.
  const swarmRelay = createHostSwarmRelay(() => hostThreads.values());

  function setSwarmHosts(hosts: SwarmHostStatus[]): void {
    swarmHosts = hosts;
    swarmRelay.setHosts(hosts.map((h) => h.profile.id));
  }

  async function refreshHosts(): Promise<void> {
    const revision = ++hostRevision;
    const hosts = await backend.listHosts();
    if (revision === hostRevision) setSwarmHosts(hosts);
  }

  onMount(() => {
    if (route.kind === 'settings') return;
    const offHosts = backend.onSwarmHostsChanged((hosts) => {
      hostRevision++;
      setSwarmHosts(hosts);
    });
    const offSwarms = backend.onSwarmChanged((snap) => void swarmRelay.received(snap));
    void refreshHosts().catch(() => {}); // The modal surfaces errors on refresh.
    return () => {
      offHosts();
      offSwarms();
    };
  });

  setContext<Pick<SwarmQuotaHostContext, 'swarmHosts' | 'onOpenSwarmHosts' | 'onRefreshSwarmHosts'>>(
    'apexcode:swarm-hosts',
    {
      get swarmHosts() { return swarmHosts; },
      onOpenSwarmHosts(openThread?: (threadId: string) => void) {
        openAttachedThread = openThread;
        hostsOpen = true;
      },
      onRefreshSwarmHosts: refreshHosts,
    },
  );

  setContext('apexcode:host-threads', hostThreads);
  let rosterVersion = -1;
  let publishRoster: ((roster: ThreadRoster) => void) | undefined;

  function rememberRoster(roster: ThreadRoster): void {
    if (roster.version <= rosterVersion) return;
    rosterVersion = roster.version;
    const removed = new Set(hostThreads.keys());
    for (const info of roster.threads) {
      if (!info.remoteHostId && !info.remoteSwarmId) continue;
      hostThreads.set(info.threadId, info);
      removed.delete(info.threadId);
    }
    for (const id of removed) hostThreads.delete(id);
    swarmRelay.relink();
  }

  function rememberSnapshot(snapshot: SessionSnapshot): void {
    const {
      threadId, remoteHostId, remoteHostName, remoteSwarmId, remoteNetworkMode,
      swarmPowerState, swarmLock, lockOwned, lockHolderLabel,
    } = snapshot;
    // Attach and hydration responses have no roster version. They may seed
    // a new thread, but must never overwrite an observed lock change.
    if ((!remoteHostId && !remoteSwarmId) || hostThreads.has(threadId)) return;
    hostThreads.set(threadId, {
      threadId, title: snapshot.title, workspaceId: snapshot.workspaceId,
      harness: snapshot.harness, cwd: snapshot.cwd, branch: snapshot.branch,
      state: snapshot.state, sessionId: snapshot.sessionId, model: snapshot.model,
      error: snapshot.error, createdAt: '', parentThreadId: snapshot.parentThreadId,
      remoteHostId, remoteHostName, remoteSwarmId, remoteNetworkMode,
      swarmPowerState, swarmLock, lockOwned, lockHolderLabel,
    });
    swarmRelay.relink();
  }

  // Lock results can cross a re-read on the wire, so re-reads need to know about them.
  let lockEpoch = 0;
  let lockActions = 0;

  async function lockAction<Result>(action: () => Promise<Result>): Promise<Result> {
    lockEpoch++;
    lockActions++;
    try {
      return await action();
    } finally {
      lockActions--;
      lockEpoch++;
    }
  }

  // The host sends no event when another client's lease expires, so ask again.
  // One timer covers all panes and sidebar entries, including background threads.
  const lockAttempts = new Map<string, number>();
  let lockTick = $state(0);

  async function rereadLocks(hostId: string, targets: ThreadInfo[]): Promise<void> {
    const epoch = lockEpoch;
    function apply(target: ThreadInfo, live: SwarmLock | null | undefined): void {
      if (lockActions > 0 || epoch !== lockEpoch) return;
      if (hostThreads.get(target.threadId) !== target) return;
      if (isOlderSwarmLock(live, target.swarmLock)) return;
      hostThreads.set(target.threadId, applyLiveSwarmLock(target, live));
    }
    // A failed read keeps the last known lock until the next attempt.
    if (hostId === 'local') {
      await Promise.all([...new Set(targets.map((t) => t.remoteSwarmId!))].map(async (swarmId) => {
        try {
          const live = await fetchLiveSwarm(client, hostId, swarmId);
          for (const target of targets) {
            if (target.remoteSwarmId === swarmId) apply(target, live?.lock);
          }
        } catch {}
      }));
      return;
    }
    try {
      const swarms = await client.listHostSwarms(hostId);
      for (const target of targets) {
        apply(target, swarms.find((s) => s.swarmId === target.remoteSwarmId)?.lock);
      }
    } catch {}
  }

  $effect(() => {
    void lockTick; // A failed attempt changes no thread, but still needs a new timer.
    const { delay } = planSwarmLockRereads(hostThreads.values(), lockAttempts);
    if (delay === null) return;
    const timer = setTimeout(() => {
      const now = Date.now();
      for (const [hostId, targets] of planSwarmLockRereads(hostThreads.values(), lockAttempts, now).due) {
        lockAttempts.set(hostId, now);
        void rereadLocks(hostId, targets);
      }
      lockTick++;
    }, delay);
    return () => clearTimeout(timer);
  });

  function readOnlyHost(threadId: string): ThreadInfo | undefined {
    const host = hostThreads.get(threadId);
    return host && !host.lockOwned ? host : undefined;
  }

  // Shell shortcuts and initial prompts can bypass ChatCanvas.
  function withSwarmLock<Args extends unknown[], Result>(
    send: (threadId: string, ...args: Args) => Promise<Result>,
  ) {
    return async (threadId: string, ...args: Args): Promise<Result> => {
      if (readOnlyHost(threadId)) throw new Error('Acquire the swarm lock first.');
      return send(threadId, ...args);
    };
  }

  const client: BackendClient = {
    ...backend,
    async listThreads() {
      const roster = await backend.listThreads();
      rememberRoster(roster);
      return roster;
    },
    onThreadsChanged(handler) {
      publishRoster = handler;
      const unsubscribe = backend.onThreadsChanged((roster) => {
        rememberRoster(roster);
        handler(roster);
      });
      return () => {
        publishRoster = undefined;
        unsubscribe();
      };
    },
    async getThreadSnapshot(threadId) {
      const snapshot = await backend.getThreadSnapshot(threadId);
      rememberSnapshot(snapshot);
      return snapshot;
    },
    resumeThread: withSwarmLock(backend.resumeThread),
    async restartThread(threadId) {
      // Pane fires restart without a rejection handler. Preserve the current
      // thread and its view-only banner without making a restart RPC.
      return readOnlyHost(threadId) ?? backend.restartThread(threadId);
    },
    submitPrompt: withSwarmLock(backend.submitPrompt),
    sendPrompt: withSwarmLock(backend.sendPrompt),
    sendPromptWithFiles: withSwarmLock(backend.sendPromptWithFiles),
    resumePromptQueue: withSwarmLock(backend.resumePromptQueue),

    onSwarmChanged: (handler) => swarmRelay.subscribe(handler),
    async listHostSwarms(hostId) {
      const mark = swarmRelay.mark();
      return swarmRelay.listed(hostId, await backend.listHostSwarms(hostId), mark);
    },
    async createSwarmOnHost(hostId, req) {
      const snap = await backend.createSwarmOnHost(hostId, req);
      return swarmRelay.received(snap, snap.hostId || hostId);
    },
    async sleepSwarm(hostId, swarmId) {
      return swarmRelay.received(await backend.sleepSwarm(hostId, swarmId), hostId);
    },
    async wakeSwarm(hostId, swarmId) {
      return swarmRelay.received(await backend.wakeSwarm(hostId, swarmId), hostId);
    },
    async setAutoSleep(hostId, swarmId, seconds) {
      return swarmRelay.received(await backend.setAutoSleep(hostId, swarmId, seconds), hostId);
    },
    acquireSwarmLock: (hostId, swarmId, forceTakeover) => lockAction(async () => {
      const lock = await backend.acquireSwarmLock(hostId, swarmId, forceTakeover);
      swarmRelay.setLock(hostId, swarmId, { ...lock, lockId: '' });
      return lock;
    }),
    releaseSwarmLock: (hostId, swarmId) => lockAction(async () => {
      await backend.releaseSwarmLock(hostId, swarmId);
      swarmRelay.setLock(hostId, swarmId, null);
    }),
    attachHostSession: (req) => lockAction(async () => {
      const session = await backend.attachHostSession(req);
      if (session.swarmLock) {
        swarmRelay.setLock(req.hostId, req.swarmId, { ...session.swarmLock, lockId: '' });
      }
      return session;
    }),
    detachHostSession: (threadId) => lockAction(() => backend.detachHostSession(threadId)),
  };

  function closeHosts(): void {
    hostsOpen = false;
    openAttachedThread = undefined;
  }

  function handleFocusThread(threadId: string): void {
    const openThread = openAttachedThread;
    closeHosts();
    openThread?.(threadId);
    void client.listThreads().then((roster) => publishRoster?.(roster)).catch(() => {});
  }

  function handleAttached(snapshot: SessionSnapshot, dialogOpen: boolean): void {
    // An attach can outlive its dialog. Leave focus, and any reopened dialog, alone then.
    const openThread = dialogOpen ? openAttachedThread : undefined;
    if (dialogOpen) closeHosts();
    rememberSnapshot(snapshot);
    // Focus via the initiating shell even in popouts without a sidebar. MainShell
    // hydrates visible threads when their roster entry arrives in either order.
    openThread?.(snapshot.threadId);
    void client.listThreads().then((roster) => publishRoster?.(roster)).catch(() => {});
  }
</script>

{#if route.kind === 'settings'}
  <SettingsShell windowId={route.id} initialTab={route.tab} client={backend} />
{:else if route.kind === 'detached'}
  <DetachedShell windowId={route.id} threadId={route.threadId} {client} />
{:else if route.kind === 'secondary'}
  <SecondaryShell windowId={route.id} {client} />
{:else}
  <MainShell {client} />
{/if}

{#if hostsOpen}
  <SwarmHostsModal
    {client}
    hosts={swarmHosts}
    onRefresh={refreshHosts}
    onClose={closeHosts}
    onAttached={handleAttached}
    onFocusThread={handleFocusThread}
  />
{/if}
