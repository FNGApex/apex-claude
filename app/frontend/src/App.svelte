<script lang="ts">
  import { onMount, setContext } from 'svelte';
  import { SvelteMap } from 'svelte/reactivity';
  import { backend, type BackendClient } from './lib/backend';
  import { swarmLockState } from './lib/swarm';
  import SwarmHostsModal from './lib/SwarmHostsModal.svelte';
  import type {
    SessionSnapshot, SwarmHostStatus, SwarmQuotaHostContext, ThreadInfo, ThreadRoster,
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

  async function refreshHosts(): Promise<void> {
    const revision = ++hostRevision;
    const hosts = await backend.listHosts();
    if (revision === hostRevision) swarmHosts = hosts;
  }

  onMount(() => {
    if (route.kind === 'settings') return;
    const unsubscribe = backend.onSwarmHostsChanged((hosts) => {
      hostRevision++;
      swarmHosts = hosts;
    });
    void refreshHosts().catch(() => {}); // The modal surfaces errors on refresh.
    return unsubscribe;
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

  // applyThreadSnapshot rebuilds ThreadInfo without the optional host fields.
  // Keep them through hydration and share lock changes across panes in this window.
  const hostThreads = new SvelteMap<string, ThreadInfo>();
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
  }

  // One timer covers all panes and sidebar entries. Roster renewals replace
  // the entries and reschedule it, even for threads in the background.
  $effect(() => {
    let nextExpiry = Infinity;
    for (const host of hostThreads.values()) {
      if (!host.swarmLock) continue;
      const expires = Date.parse(host.swarmLock.expiresAt);
      if (Number.isFinite(expires)) nextExpiry = Math.min(nextExpiry, expires);
    }
    if (!Number.isFinite(nextExpiry)) return;

    let timer: ReturnType<typeof setTimeout>;
    function scheduleExpiry(): void {
      const delay = Math.max(0, Math.min(nextExpiry - Date.now(), 2_147_483_647));
      timer = setTimeout(() => {
        if (Date.now() < nextExpiry) return scheduleExpiry();
        for (const [id, host] of hostThreads) {
          if (swarmLockState(host.swarmLock).expired) {
            hostThreads.set(id, { ...host, lockOwned: false, swarmLock: null, lockHolderLabel: undefined });
          }
        }
      }, delay);
    }
    scheduleExpiry();
    return () => clearTimeout(timer);
  });

  // Background windows can throttle timers. Always check the clock at dispatch.
  function readOnlyHost(threadId: string): ThreadInfo | undefined {
    const host = hostThreads.get(threadId);
    return host && (!host.lockOwned || swarmLockState(host.swarmLock).expired) ? host : undefined;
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
  };

  function closeHosts(): void {
    hostsOpen = false;
    openAttachedThread = undefined;
  }

  function handleAttached(snapshot: SessionSnapshot): void {
    const openThread = openAttachedThread;
    closeHosts();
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
  />
{/if}
