<script lang="ts">
  import { getContext, tick } from 'svelte';
  import ApexLogo from './ApexLogo.svelte';
  import ApexSelect, { type ApexSelectOption } from './ApexSelect.svelte';
  import { formatError, formatSafeError, type BackendClient } from './backend';
  import ChatMarkdown from './ChatMarkdown.svelte';
  import {
    SWARM_ZOOM_DEFAULT,
    SWARM_ZOOM_MAX,
    SWARM_ZOOM_MIN,
    SWARM_ZOOM_STEP,
    clampSwarmZoom,
    fetchLiveSwarm,
    filterSwarmPosts,
    formatAutoSleepLabel,
    hostModeLabel,
    isOlderSwarmLock,
    loadSwarmZoom,
    mergeApexSwarmSnapshot,
    normalizeApexSwarm,
    saveSwarmZoom,
    stepSwarmZoom,
    swarmHarnessBadge,
    swarmLockKey,
    swarmLockRecheckDelay,
    swarmLockState,
    swarmPowerLabel,
    swarmRoleGroupTitle,
    swarmRoleLabel,
    swarmRoleTone,
    type NormalizedSwarmMember,
    type NormalizedSwarmSnapshot,
  } from './swarm';
  import {
    buildSwarmRadialGraph,
    computeEdgeGeometry,
    computeGraphHighlight,
    detectCoreRole,
    layoutSwarmRadialGraph,
    type FeatureClusterInfo,
    type PositionedRadialNode,
    type RadialGraphEdge,
    type SwarmCoreRole,
    type SwarmEdgeKind,
    type SwarmRadialGraph,
  } from './swarmGraph';
  import { formatDisplayPath } from './paths';
  import type { ThreadsState } from './threads';
  import type {
    SwarmLogEntry,
    SwarmMemberState,
    ApexSwarmSnapshot,
    SwarmBoardPost,
    SwarmDaemonStatus,
    SwarmFeatureTask,
    SwarmHardwareSnapshot,
    SwarmHardwareToolRequest,
    SwarmHITLMessage,
    SwarmMergeRequest,
    SwarmQuotaHostContext,
    SwarmReflectionStats,
    UsageSnapshot,
  } from './types';

  type SwarmViewTab = 'overview' | 'board' | 'members' | 'graph';

  interface Props {
    paneId: string;
    client: BackendClient;
    threads: ThreadsState;
    apexSwarms?: Record<string, ApexSwarmSnapshot>;
    watchdog?: SwarmHardwareSnapshot | null;
    usageSnapshot?: UsageSnapshot | null;
    daemonStatus?: SwarmDaemonStatus | null;
    rootThreadId?: string;
    onOpenThreadInPane: (paneId: string, threadId: string) => void;
    onApexSwarmSnapshot?: (snap: ApexSwarmSnapshot) => void;
    onRunImproveCycle?: (repoPath?: string, swarmId?: string) => void;
  }

  let {
    paneId,
    client,
    threads,
    apexSwarms,
    watchdog,
    usageSnapshot,
    daemonStatus,
    rootThreadId = '',
    onOpenThreadInPane,
    onApexSwarmSnapshot,
    onRunImproveCycle,
  }: Props = $props();

  const hostCtx = getContext<SwarmQuotaHostContext | undefined>('apexcode:swarm-quota-context');

  let effectiveApexSwarms = $derived<Record<string, ApexSwarmSnapshot>>(
    apexSwarms ?? hostCtx?.apexSwarms ?? {},
  );
  let effectiveDaemonStatus = $derived<SwarmDaemonStatus | null>(
    daemonStatus !== undefined ? daemonStatus : (hostCtx?.daemonStatus ?? null),
  );
  let effectiveGlobalWatchdog = $derived<SwarmHardwareSnapshot | null>(
    watchdog !== undefined ? watchdog : (hostCtx?.watchdog ?? null),
  );
  let effectiveUsageSnapshot = $derived<UsageSnapshot | null>(
    usageSnapshot !== undefined ? usageSnapshot : (hostCtx?.usageSnapshot ?? null),
  );

  function notifyApexSnapshot(snap: ApexSwarmSnapshot): void {
    onApexSwarmSnapshot?.(snap);
    hostCtx?.onApexSwarmSnapshot(snap);
  }

  function triggerImproveCycle(repoPath?: string, swarmId?: string): void {
    if (boardReadOnly) return;
    if (onRunImproveCycle) {
      onRunImproveCycle(repoPath, swarmId);
      return;
    }
    hostCtx?.onRunImproveCycle(repoPath, swarmId);
  }

  // --- Available swarms (live only; scoped to the owning TUI's single swarm when rootThreadId is set) ---

  let availableSwarms = $derived.by((): NormalizedSwarmSnapshot[] => {
    const list: NormalizedSwarmSnapshot[] = [];
    for (const apex of Object.values(effectiveApexSwarms)) {
      if (!apex?.swarmId || !apex.live) continue;
      if (rootThreadId && apex.rootThreadId !== rootThreadId && apex.swarmId !== rootThreadId) {
        continue;
      }
      list.push(normalizeApexSwarm(apex));
    }
    list.sort((a, b) => {
      const aTime = a.createdAt ? Date.parse(a.createdAt) : 0;
      const bTime = b.createdAt ? Date.parse(b.createdAt) : 0;
      if (aTime !== bTime && Number.isFinite(aTime) && Number.isFinite(bTime)) {
        return bTime - aTime;
      }
      return b.postCount - a.postCount;
    });
    // Enforce 1 swarm per TUI when scoped to a thread.
    if (rootThreadId && list.length > 1) {
      return [list[0]];
    }
    return list;
  });

  let swarmByKey = $derived.by(() => {
    const map: Record<string, NormalizedSwarmSnapshot> = {};
    for (const s of availableSwarms) {
      map[s.key] = s;
    }
    return map;
  });

  function preferredKeyForRoot(root: string): string {
    if (!root) return '';
    if (effectiveApexSwarms[root]?.swarmId) {
      return `apex:${root}`;
    }
    const apexForThread = Object.values(effectiveApexSwarms).find(
      (s) => s.rootThreadId === root,
    );
    if (apexForThread) {
      return `apex:${apexForThread.swarmId}`;
    }
    return '';
  }

  let selectedSwarmKey = $state('');
  let lastRootProp = $state('');
  let activeView = $state<SwarmViewTab>('board');
  let initializedViewFor = $state('');
  let refreshing = $state(false);
  let reconnecting = $state(false);
  let concluding = $state(false);
  let archiving = $state(false);
  let archiveNotice = $state<string | null>(null);
  let confirmConclude = $state(false);
  let paneError = $state<string | null>(null);
  let paneZoom = $state(loadSwarmZoom());

  function setPaneZoom(next: number): void {
    const clamped = clampSwarmZoom(next);
    paneZoom = clamped;
    saveSwarmZoom(clamped);
  }

  // Per-apex-swarm auxiliary data (HITL inbox + reflections stats + tool requests)
  let hitlMessages = $state<SwarmHITLMessage[]>([]);
  let expandedHitlSeqs = $state<Record<number, boolean>>({});
  let hitlBusy = $state(false);
  let reflectionStats = $state<SwarmReflectionStats | null>(null);
  let localWatchdog = $state<SwarmHardwareSnapshot | null>(null);
  let toolRequests = $state<SwarmHardwareToolRequest[]>([]);

  $effect(() => {
    if (rootThreadId !== lastRootProp) {
      lastRootProp = rootThreadId;
      selectedSwarmKey = preferredKeyForRoot(rootThreadId);
    }
  });

  $effect(() => {
    if (selectedSwarmKey && swarmByKey[selectedSwarmKey]) {
      return;
    }
    const pref = preferredKeyForRoot(rootThreadId);
    if (pref && swarmByKey[pref]) {
      selectedSwarmKey = pref;
      return;
    }
    selectedSwarmKey = availableSwarms[0]?.key ?? '';
  });

  let activeSwarm = $derived<NormalizedSwarmSnapshot | null>(
    (selectedSwarmKey && swarmByKey[selectedSwarmKey]) || availableSwarms[0] || null,
  );

  let activeRawSwarm = $derived<ApexSwarmSnapshot | null>(
    activeSwarm ? (effectiveApexSwarms[activeSwarm.swarmId] ?? null) : null,
  );

  let primaryRepoPath = $derived(activeSwarm?.repoPaths[0] ?? '');
  let activeHostId = $derived(activeSwarm?.hostId || 'local');
  let isRemote = $derived(activeHostId !== 'local');

  let effectiveWatchdog = $derived<SwarmHardwareSnapshot | null>(
    activeSwarm?.watchdog ?? (isRemote ? null : localWatchdog ?? effectiveGlobalWatchdog ?? null),
  );

  const hostsCtx = getContext<
    Pick<SwarmQuotaHostContext, 'swarmHosts' | 'onOpenSwarmHosts' | 'onRefreshSwarmHosts'>
  >('apexcode:swarm-hosts');
  const sleepIntervals = [0, 900, 1800, 3600];
  let hostBusy = $state(false);
  let fallbackClientId = $state('');
  let activeProfile = $derived(hostsCtx?.swarmHosts?.find((h) => h.profile.id === activeHostId)?.profile);
  let hostLabel = $derived(activeHostId === 'local'
    ? 'Local'
    : `${activeProfile ? hostModeLabel(activeProfile.mode) : 'Host'}: ${activeSwarm?.hostName || activeProfile?.name || activeHostId}`);
  let autoSleep = $derived(activeSwarm?.autoSleepAfterSec ?? 0);
  let lock = $derived(activeSwarm?.lock);
  let localClientId = $derived(effectiveDaemonStatus?.clientId || fallbackClientId);
  let lockState = $derived(swarmLockState(lock, localClientId));
  // Legacy board and management RPCs only address swarms on the local daemon.
  let boardReadOnly = $derived(isRemote || lockState.status === 'other');
  let takeoverFor = $state('');

  $effect(() => {
    if (boardReadOnly) confirmConclude = false;
  });

  // lockId is redacted, so a lease is identified by its holder and fencing token.
  let lockKey = $derived(
    swarmLockKey(lock) ? JSON.stringify([activeHostId, activeSwarm?.key, swarmLockKey(lock)]) : '',
  );

  $effect(() => {
    if (!activeSwarm || localClientId) return;
    let cancelled = false;
    void client.getSwarmDaemonStatus().then((status) => {
      if (!cancelled) fallbackClientId = status.clientId ?? '';
    }).catch(() => {});
    return () => { cancelled = true; };
  });

  $effect(() => {
    if (takeoverFor && takeoverFor !== lockKey) takeoverFor = '';
  });

  let lockEpoch = 0; // Lock actions from this pane, so a re-read can tell one ran.
  let lockChecks = $state(0);
  const lockAttempts = new Map<string, number>();

  // Asks the host for the current lock; the cached one stays until it answers.
  async function rereadLock(hostId: string, id: string): Promise<void> {
    lockAttempts.set(JSON.stringify([hostId, id]), Date.now());
    const epoch = lockEpoch;
    const before = effectiveApexSwarms[id]?.lock;
    try {
      const live = await fetchLiveSwarm(client, hostId, id);
      const latest = effectiveApexSwarms[id];
      if (!live || !latest || (latest.hostId || 'local') !== hostId) return;
      if (hostBusy || epoch !== lockEpoch || latest.lock !== before) return;
      if (isOlderSwarmLock(live.lock, latest.lock)) return;
      notifyApexSnapshot(mergeApexSwarmSnapshot(latest, live));
    } catch {
      // Keep the last known lock and try again later.
    } finally {
      lockChecks++;
    }
  }

  // No event is sent when a lease held elsewhere expires, so ask once it looks stale.
  $effect(() => {
    void lockChecks;
    const sw = activeSwarm;
    if (!sw || hostBusy) return;
    const delay = swarmLockRecheckDelay(lock, { owned: lockState.status === 'owned' });
    if (delay === null) return;
    const hostId = activeHostId;
    const retry = (lockAttempts.get(JSON.stringify([hostId, sw.swarmId])) ?? -Infinity) + 15_000;
    const timer = window.setTimeout(
      () => void rereadLock(hostId, sw.swarmId),
      Math.max(delay, retry - Date.now()),
    );
    return () => window.clearTimeout(timer);
  });

  async function handleHostAction(action: 'power' | 'auto' | 'lock' | 'release' | 'takeover', seconds?: number) {
    const sw = activeSwarm;
    if (hostBusy || !sw) return;
    const hostId = activeHostId;
    const id = sw.swarmId;
    const force = action === 'takeover';
    const lockChange = action !== 'power' && action !== 'auto';
    const status = swarmLockState(sw.lock, localClientId).status;
    if (force && (!takeoverFor || takeoverFor !== lockKey || status !== 'other')) return;
    if (!force && status === 'other') return;
    if (action === 'release' && status !== 'owned') return;
    hostBusy = true;
    takeoverFor = '';
    paneError = null;
    if (lockChange) lockEpoch++;
    let lockFailed = false;
    // The latest board snapshot, so that posts received during the RPC survive.
    const latestEntry = () => {
      const latest = effectiveApexSwarms[id];
      return latest && (latest.hostId || 'local') === hostId ? latest : undefined;
    };
    try {
      if (!lockChange) {
        const updated = action === 'auto'
          ? await client.setAutoSleep(hostId, id, seconds ?? 0)
          : sw.powerState === 'sleeping'
            ? await client.wakeSwarm(hostId, id)
            : await client.sleepSwarm(hostId, id);
        const latest = latestEntry();
        // A bare response with nothing to merge into has no reliable `live` flag.
        if (latest || !updated.partial) {
          notifyApexSnapshot(mergeApexSwarmSnapshot(latest, {
            ...updated, hostId, hostName: updated.hostName || sw.hostName,
          }));
        }
      } else {
        const nextLock = action === 'release'
          ? await client.releaseSwarmLock(hostId, id).then(() => null)
          : { ...await client.acquireSwarmLock(hostId, id, force), lockId: '' };
        if (nextLock && !localClientId) fallbackClientId = nextLock.clientId;
        const latest = latestEntry();
        if (latest) notifyApexSnapshot({ ...latest, lock: nextLock });
      }
    } catch (err) {
      paneError = `Could not update the swarm. Refresh and check the host connection and lock. ${formatSafeError(err)}`;
      lockFailed = lockChange;
    } finally {
      if (lockChange) lockEpoch++;
      hostBusy = false;
    }
    // Show who holds the lock now, so that Take Over can be offered.
    if (lockFailed) await rereadLock(hostId, id);
  }

  function resolveApexOrchName(members: readonly NormalizedSwarmMember[]): string {
    return members.find((m) => !m.killed && m.role === 'swarm-orchestrator')?.name || 'swarm-orch';
  }

  let apexOrchName = $derived(resolveApexOrchName(activeSwarm?.members ?? []));

  // Choose default tab (Overview when plan exists or apex swarm, otherwise Board) once per swarm.
  $effect(() => {
    const snap = activeSwarm;
    if (!snap) {
      initializedViewFor = '';
      return;
    }
    if (snap.key !== initializedViewFor) {
      initializedViewFor = snap.key;
      activeView = 'overview';
      selectedPostSeq = null;
      inspectedMemberName = '';
      memberLogEntries = [];
      memberLogError = null;
      boardQuery = '';
      boardMember = '';
      boardChannel = '';
      boardMemberFilterMode = 'authored';
      expandedHitlSeqs = {};
      confirmConclude = false;
      graphLive = true;
      selectedGraphNode = '';
      hoveredGraphNode = '';
      graphZoom = 1;
      graphPanX = 0;
      graphPanY = 0;
      showFinishedGraph = false;
      steerTarget = resolveApexOrchName(snap.members);
      replaySeq = snap.posts.reduce((m, p) => (p.seq > m ? p.seq : m), 0);
    }
  });

  // Hydrate HITL inbox, reflection stats, watchdog telemetry, and tool requests for the active apex-swarmd swarm.
  $effect(() => {
    const sw = activeSwarm;
    if (!sw || isRemote) {
      hitlMessages = [];
      reflectionStats = null;
      toolRequests = [];
      return;
    }
    const sid = sw.swarmId;
    const repo = sw.repoPaths[0] ?? '';
    let cancelled = false;
    void Promise.all([
      client.listSwarmHITL(sid, false).catch(() => [] as SwarmHITLMessage[]),
      client.getReflectionStats(repo).catch(() => null),
      sw.watchdog ? Promise.resolve(sw.watchdog) : client.getWatchdogStatus(repo).catch(() => null),
      client.listSwarmToolRequests(sid).catch(() => [] as SwarmHardwareToolRequest[]),
    ]).then(([hitl, stats, wd, reqs]) => {
      if (cancelled) return;
      hitlMessages = hitl;
      reflectionStats = stats;
      if (wd) localWatchdog = wd;
      toolRequests = reqs;
    });
    return () => {
      cancelled = true;
    };
  });

  let swarmSelectOptions = $derived<ApexSelectOption[]>(
    availableSwarms.map((s) => ({
      value: s.key,
      label: s.title || s.swarmId || s.threadId,
      detail: `${s.live ? 'LIVE · ' : ''}${s.workingCount}w · #${s.postCount}`,
    })),
  );

  async function handleRefresh(): Promise<void> {
    const sw = activeSwarm;
    if (!sw || refreshing) return;
    refreshing = true;
    paneError = null;
    const epoch = lockEpoch;
    // A reply that crossed a lock action, or carries an older lock, is out of date.
    const late = (next: ApexSwarmSnapshot) =>
      epoch !== lockEpoch || isOlderSwarmLock(next.lock, effectiveApexSwarms[next.swarmId]?.lock);
    try {
      if (isRemote) {
        const hostId = activeHostId;
        const list = await client.listHostSwarms(hostId);
        const updated = list.find((item) => item.swarmId === sw.swarmId);
        if (!updated) {
          paneError = 'This swarm is no longer available on the selected host.';
          return;
        }
        if (!late(updated)) {
          notifyApexSnapshot({ ...updated, hostId, hostName: updated.hostName || sw.hostName });
        }
      } else {
        const repo = sw.repoPaths[0] ?? '';
        const [snap, hitl, stats, wd, reqs] = await Promise.all([
          client.getApexSwarm(sw.swarmId),
          client.listSwarmHITL(sw.swarmId, false).catch(() => [] as SwarmHITLMessage[]),
          client.getReflectionStats(repo).catch(() => null),
          client.getWatchdogStatus(repo).catch(() => null),
          client.listSwarmToolRequests(sw.swarmId).catch(() => [] as SwarmHardwareToolRequest[]),
        ]);
        if (!late(snap)) notifyApexSnapshot(snap);
        hitlMessages = hitl;
        if (stats) reflectionStats = stats;
        if (wd) localWatchdog = wd;
        toolRequests = reqs;
      }
    } catch (err) {
      paneError = formatError(err);
    } finally {
      refreshing = false;
    }
  }

  async function handleReconnectDaemon(): Promise<void> {
    if (isRemote || reconnecting) return;
    reconnecting = true;
    paneError = null;
    try {
      const st = await client.ensureSwarmDaemon();
      hostCtx?.onDaemonStatus(st);
      const list = await client.listApexSwarms().catch(() => [] as ApexSwarmSnapshot[]);
      for (const snap of list) {
        notifyApexSnapshot(snap);
      }
    } catch (err) {
      paneError = formatError(err);
    } finally {
      reconnecting = false;
    }
  }

  async function handleArchiveCheckpoint(): Promise<void> {
    const sw = activeSwarm;
    if (!sw || !sw.live || boardReadOnly || archiving) return;
    archiving = true;
    paneError = null;
    archiveNotice = null;
    try {
      const cp = await client.archiveSwarmCheckpoint(sw.swarmId);
      if (cp.id) {
        archiveNotice = `Archived ${cp.archivedPosts} posts / ${cp.archivedFeatures} features to ${cp.archivePath}`;
      } else {
        archiveNotice = 'No completed history to archive yet.';
      }
      const updated = await client.getApexSwarm(sw.swarmId).catch(() => null);
      if (updated) {
        notifyApexSnapshot(updated);
      }
    } catch (err) {
      paneError = formatError(err);
    } finally {
      archiving = false;
    }
  }

  async function handleConcludeSwarm(): Promise<void> {
    const sw = activeSwarm;
    if (!sw || boardReadOnly || concluding) return;
    concluding = true;
    paneError = null;
    try {
      const meta = await client.concludeSwarm(sw.swarmId, '');
      confirmConclude = false;
      const rawExisting = effectiveApexSwarms[sw.swarmId];
      notifyApexSnapshot({
        ...(rawExisting ?? {
          swarmId: sw.swarmId,
          title: sw.title,
          backend: sw.backend,
          rootThreadId: sw.threadId || undefined,
          repoPaths: sw.repoPaths,
          createdAt: sw.createdAt,
          elastic: sw.elastic,
          workingCount: 0,
          waitingCount: 0,
          stoppedCount: 0,
          killedCount: 0,
          postCount: sw.postCount,
          members: [],
          posts: [],
          features: [],
          mergeQueue: [],
          pendingHitlCount: 0,
          reflectionCount: sw.reflectionCount,
        }),
        live: false,
        concludedAt: meta.concludedAt,
        archivedAt: meta.archivedAt,
        archivePath: meta.archivePath,
      });
    } catch (err) {
      paneError = formatError(err);
    } finally {
      concluding = false;
    }
  }

  async function handleAckHITL(): Promise<void> {
    const sw = activeSwarm;
    if (!sw || boardReadOnly || hitlBusy || hitlMessages.length === 0) return;
    hitlBusy = true;
    paneError = null;
    try {
      const maxSeq = hitlMessages.reduce((m, item) => (item.seq > m ? item.seq : m), 0);
      await client.ackSwarmHITL(sw.swarmId, maxSeq);
      hitlMessages = [];
      expandedHitlSeqs = {};
      const updated = await client.getApexSwarm(sw.swarmId).catch(() => null);
      if (updated) notifyApexSnapshot(updated);
    } catch (err) {
      paneError = formatError(err);
    } finally {
      hitlBusy = false;
    }
  }

  // --- Shared member lookup helpers ---

  let membersByName = $derived.by(() => {
    const map: Record<string, NormalizedSwarmMember> = {};
    for (const m of activeSwarm?.members ?? []) {
      map[m.name] = m;
    }
    return map;
  });

  function memberTask(m: NormalizedSwarmMember): string {
    return m.task || activeSwarm?.plan?.tasks?.[m.name] || '';
  }

  function effectiveMemberState(m: NormalizedSwarmMember): SwarmMemberState {
    return m.killed ? 'killed' : m.state;
  }

  function formatShortTime(ts?: string): string {
    if (!ts) return '';
    const d = new Date(ts);
    if (Number.isNaN(d.getTime())) return '';
    return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  }

  function featureStatusTone(status: string): string {
    switch (status) {
      case 'completed':
      case 'merged':
      case 'approved':
        return 'ok';
      case 'implementing':
      case 'in_merge_review':
      case 'reviewing':
        return 'accent';
      case 'rejected':
      case 'failed':
        return 'err';
      default:
        return 'muted';
    }
  }

  function findMergeForFeature(feat: SwarmFeatureTask): SwarmMergeRequest | null {
    const queue = activeSwarm?.mergeQueue ?? [];
    if (feat.mergeRequestId) {
      const byId = queue.find((mr) => mr.id === feat.mergeRequestId);
      if (byId) return byId;
    }
    return queue.find((mr) => mr.featureId === feat.id) ?? null;
  }

  function shortRepoName(path: string): string {
    if (!path) return '';
    const clean = path.replace(/[\\/]+$/, '');
    const idx = Math.max(clean.lastIndexOf('/'), clean.lastIndexOf('\\'));
    return idx >= 0 ? clean.slice(idx + 1) : clean;
  }

  // --- Tab 1: Overview ---

  let overviewGroups = $derived.by(() => {
    const snap = activeSwarm;
    if (!snap) return [] as Array<{ id: string; title: string; goal: string; members: NormalizedSwarmMember[] }>;
    const planThreads = snap.plan?.threads;
    if (planThreads && planThreads.length > 0) {
      const assigned = new Set<string>();
      const groups = planThreads.map((pt) => {
        const groupMembers: NormalizedSwarmMember[] = [];
        for (const name of pt.tasks ?? []) {
          const m = membersByName[name];
          if (m) {
            groupMembers.push(m);
            assigned.add(m.name);
          }
        }
        return {
          id: pt.id || pt.title,
          title: pt.title || pt.id || 'Work Group',
          goal: pt.goal || '',
          members: groupMembers,
        };
      });
      const unassigned = snap.members.filter((m) => !assigned.has(m.name));
      if (unassigned.length > 0) {
        groups.push({
          id: '__unassigned',
          title: 'Other Members',
          goal: '',
          members: unassigned,
        });
      }
      return groups;
    }

    const byRole = new Map<string, NormalizedSwarmMember[]>();
    for (const m of snap.members) {
      const role = m.role || 'swarm-worker';
      let list = byRole.get(role);
      if (!list) {
        list = [];
        byRole.set(role, list);
      }
      list.push(m);
    }
    return [...byRole.entries()].map(([role, members]) => ({
      id: `role:${role}`,
      title: swarmRoleGroupTitle(role),
      goal: '',
      members,
    }));
  });

  let pendingReflectionCount = $derived(
    reflectionStats ? reflectionStats.pending : (activeSwarm?.reflectionCount ?? 0),
  );

  function toggleHitlRow(seq: number): void {
    expandedHitlSeqs = { ...expandedHitlSeqs, [seq]: !expandedHitlSeqs[seq] };
  }

  function hitlKindTone(kind: string): 'accent' | 'warn' | 'ok' {
    const k = kind.trim().toLowerCase();
    if (
      k.includes('block') ||
      k.includes('err') ||
      k.includes('fail') ||
      k.includes('escalat') ||
      k.includes('throttl') ||
      k.includes('conflict') ||
      k.includes('reject') ||
      k.includes('warn')
    ) {
      return 'warn';
    }
    if (
      k.includes('done') ||
      k.includes('complet') ||
      k.includes('resolv') ||
      k.includes('merg') ||
      k.includes('approv')
    ) {
      return 'ok';
    }
    return 'accent';
  }

  // --- Tab 2: Board (Per-Agent Directory + Structured Entry Cards) ---

  type BoardViewMode = 'by-agent' | 'timeline';
  type BoardMemberFilterMode = 'authored' | 'mentions';

  interface BoardAgentDirectoryEntry {
    name: string;
    role: string;
    state: SwarmMemberState;
    harness?: string;
    model: string;
    branch?: string;
    postCount: number;
    killed: boolean;
    inMembers: boolean;
  }

  let boardQuery = $state('');
  let boardMember = $state('');
  let boardChannel = $state('');
  let boardFollow = $state(true);
  let boardViewMode = $state<BoardViewMode>('by-agent');
  let boardMemberFilterMode = $state<BoardMemberFilterMode>('authored');
  let selectedPostSeq = $state<number | null>(null);
  let postsListEl = $state<HTMLDivElement | null>(null);

  let boardChannels = $derived.by(() => {
    const set = new Set<string>();
    for (const p of activeSwarm?.posts ?? []) {
      if (p.channel) set.add(p.channel);
    }
    return [...set].sort();
  });

  let channelSelectOptions = $derived<ApexSelectOption[]>([
    { value: '', label: 'All channels' },
    ...boardChannels.map((c) => ({ value: c, label: `#${c}` })),
  ]);

  function boardAgentSortRank(name: string, role: string): number {
    const core = detectCoreRole(name, role);
    switch (core) {
      case 'hitl':
        return 0;
      case 'swarm-orchestrator':
        return 1;
      case 'hardware-watchdog':
        return 2;
      case 'merge-resolver':
        return 3;
    }
    const lowerRole = (role || '').trim().toLowerCase();
    if (lowerRole === 'feature-orchestrator') return 4;
    if (lowerRole === 'swarm-worker' || lowerRole === 'worker') return 5;
    return 6;
  }

  // Filter by query + channel first (for directory counts).
  let searchChannelPosts = $derived(
    filterSwarmPosts(activeSwarm?.posts ?? [], {
      query: boardQuery,
      channel: boardChannel,
    }),
  );

  // Logical union of members and any post author not present in members.
  let boardAgentDirectory = $derived.by<BoardAgentDirectoryEntry[]>(() => {
    const sw = activeSwarm;
    if (!sw) return [];
    const counts = new Map<string, number>();
    for (const p of searchChannelPosts) {
      if (!p.agent) continue;
      counts.set(p.agent, (counts.get(p.agent) ?? 0) + 1);
    }

    const map = new Map<string, BoardAgentDirectoryEntry>();
    for (const m of sw.members) {
      if (!m.name) continue;
      map.set(m.name, {
        name: m.name,
        role: m.role || '',
        state: effectiveMemberState(m),
        harness: m.harness,
        model: m.model,
        branch: m.branch,
        postCount: counts.get(m.name) ?? 0,
        killed: Boolean(m.killed),
        inMembers: true,
      });
    }

    for (const p of sw.posts) {
      if (!p.agent || map.has(p.agent)) continue;
      const inferredRole = detectCoreRole(p.agent, undefined) ?? '';
      map.set(p.agent, {
        name: p.agent,
        role: inferredRole,
        state: inferredRole === 'hitl' ? 'waiting' : 'stopped',
        harness: undefined,
        model: '',
        branch: undefined,
        postCount: counts.get(p.agent) ?? 0,
        killed: false,
        inMembers: false,
      });
    }

    return [...map.values()].sort((a, b) => {
      const rankDiff = boardAgentSortRank(a.name, a.role) - boardAgentSortRank(b.name, b.role);
      if (rankDiff !== 0) return rankDiff;
      if (b.postCount !== a.postCount) return b.postCount - a.postCount;
      return a.name.localeCompare(b.name);
    });
  });

  let boardAgentByName = $derived.by(() => {
    const map: Record<string, BoardAgentDirectoryEntry> = {};
    for (const entry of boardAgentDirectory) {
      map[entry.name] = entry;
    }
    return map;
  });

  let selectedBoardAgent = $derived<BoardAgentDirectoryEntry | null>(
    boardMember ? (boardAgentByName[boardMember] ?? null) : null,
  );

  let filteredPosts = $derived.by<SwarmBoardPost[]>(() => {
    if (!boardMember) {
      return [...searchChannelPosts].sort((a, b) => a.seq - b.seq);
    }
    if (boardMemberFilterMode === 'authored') {
      const clean = boardMember.trim().replace(/^@+/, '');
      return searchChannelPosts
        .filter((p) => p.agent.trim().replace(/^@+/, '') === clean)
        .sort((a, b) => a.seq - b.seq);
    }
    return filterSwarmPosts(activeSwarm?.posts ?? [], {
      query: boardQuery,
      member: boardMember,
      channel: boardChannel,
    }).sort((a, b) => a.seq - b.seq);
  });

  let boardGroupsByAgent = $derived.by(() => {
    const groupsMap = new Map<string, SwarmBoardPost[]>();
    for (const post of filteredPosts) {
      const author = post.agent || 'unknown';
      let bucket = groupsMap.get(author);
      if (!bucket) {
        bucket = [];
        groupsMap.set(author, bucket);
      }
      bucket.push(post);
    }
    const entries: Array<{
      name: string;
      agent: BoardAgentDirectoryEntry;
      posts: SwarmBoardPost[];
    }> = [];
    for (const [name, posts] of groupsMap.entries()) {
      const agent = boardAgentByName[name] ?? {
        name,
        role: '',
        state: 'stopped' as SwarmMemberState,
        model: '',
        postCount: posts.length,
        killed: false,
        inMembers: false,
      };
      entries.push({ name, agent, posts });
    }
    entries.sort((a, b) => {
      const rankDiff =
        boardAgentSortRank(a.name, a.agent.role) - boardAgentSortRank(b.name, b.agent.role);
      if (rankDiff !== 0) return rankDiff;
      if (b.posts.length !== a.posts.length) return b.posts.length - a.posts.length;
      return a.name.localeCompare(b.name);
    });
    return entries;
  });

  let lastBoardPostCount = $state(0);
  let lastBoardView: SwarmViewTab = 'board';
  $effect(() => {
    const count = filteredPosts.length;
    const view = activeView;
    const mode = boardViewMode;
    const member = boardMember;
    const enteredBoard = view === 'board' && lastBoardView !== 'board';
    lastBoardView = view;
    if (
      boardFollow &&
      count > 0 &&
      view === 'board' &&
      (mode === 'timeline' || member !== '') &&
      (count !== lastBoardPostCount || enteredBoard)
    ) {
      lastBoardPostCount = count;
      selectedPostSeq = filteredPosts[count - 1].seq;
      void tick().then(() => {
        if (postsListEl) {
          postsListEl.scrollTop = postsListEl.scrollHeight;
        }
      });
    } else if (count !== lastBoardPostCount) {
      lastBoardPostCount = count;
    }
  });

  // Steer / Request Swarm bar
  let steerTarget = $state('');
  let steerText = $state('');
  let steering = $state(false);
  let steerError = $state<string | null>(null);
  let steerInputEl = $state<HTMLInputElement | null>(null);

  let steerTargetOptions = $derived.by<ApexSelectOption[]>(() => {
    const sw = activeSwarm;
    if (!sw) return [];
    const orchName = apexOrchName;
    const opts: ApexSelectOption[] = [
      { value: '__feature__', label: '+ Feature Request' },
      { value: orchName, label: `@${orchName}` },
      { value: 'all', label: '@all' },
    ];
    for (const m of sw.members) {
      if (!m.killed && m.name !== orchName) {
        opts.push({ value: m.name, label: `@${m.name}` });
      }
    }
    return opts;
  });

  async function handleSteer(event: Event): Promise<void> {
    event.preventDefault();
    const sw = activeSwarm;
    const trimmed = steerText.trim();
    if (!sw || boardReadOnly || !trimmed || steering) return;
    steering = true;
    steerError = null;
    try {
      if (steerTarget === '__feature__') {
        await client.submitSwarmRequest({
          swarmId: sw.swarmId,
          prompt: trimmed,
          repoPath: sw.repoPaths[0] ?? '',
        });
      } else {
        const hasMention = trimmed.startsWith('@');
        const body = hasMention ? trimmed : `@${steerTarget} ${trimmed}`;
        await client.postSwarmBoard(sw.swarmId, 'hitl', body, boardChannel || 'general');
      }
      steerText = '';
      const updated = await client.getApexSwarm(sw.swarmId).catch(() => null);
      if (updated) notifyApexSnapshot(updated);
    } catch (err) {
      steerError = formatError(err);
    } finally {
      steering = false;
    }
  }

  function focusSteerFor(target: string): void {
    if (boardReadOnly) return;
    activeView = 'board';
    steerTarget = target || apexOrchName;
    void tick().then(() => steerInputEl?.focus());
  }

  function filterBoardFor(memberName: string): void {
    const clean = memberName.trim().replace(/^@+/, '');
    boardMember = clean;
    boardMemberFilterMode = 'authored';
    activeView = 'board';
  }

  // --- Tab 3: Members + Log Inspector ---

  let memberQuery = $state('');
  let showKilledMembers = $state(false);
  let inspectedMemberName = $state('');
  let memberLogEntries = $state<SwarmLogEntry[]>([]);
  let memberLogLoading = $state(false);
  let memberLogError = $state<string | null>(null);

  let filteredMembers = $derived.by(() => {
    const q = memberQuery.trim().toLowerCase();
    const list = activeSwarm?.members ?? [];
    if (!q) return list;
    return list.filter((m) =>
      [
        m.name,
        m.role,
        m.harness ?? '',
        m.model,
        m.tier ?? '',
        m.branch ?? '',
        memberTask(m),
      ]
        .join(' ')
        .toLowerCase()
        .includes(q),
    );
  });

  let killedMembers = $derived(filteredMembers.filter((m) => m.killed));

  // Cross-ACP role grouping
  const APEX_ROLE_ORDER = [
    'swarm-orchestrator',
    'feature-orchestrator',
    'merge-resolver',
    'hardware-watchdog',
    'swarm-worker',
    'hitl',
  ] as const;

  let apexRoleGroups = $derived.by(() => {
    const active = filteredMembers.filter((m) => !m.killed);
    const map = new Map<string, NormalizedSwarmMember[]>();
    for (const m of active) {
      const roleKey = (m.role || 'swarm-worker').toLowerCase();
      let bucket = map.get(roleKey);
      if (!bucket) {
        bucket = [];
        map.set(roleKey, bucket);
      }
      bucket.push(m);
    }
    const groups: Array<{ role: string; title: string; members: NormalizedSwarmMember[] }> = [];
    for (const r of APEX_ROLE_ORDER) {
      const list = map.get(r);
      if (list && list.length > 0) {
        groups.push({ role: r, title: swarmRoleGroupTitle(r), members: list });
        map.delete(r);
      }
    }
    for (const [r, list] of map.entries()) {
      groups.push({ role: r, title: swarmRoleGroupTitle(r), members: list });
    }
    return groups;
  });

  async function inspectMemberLog(memberName: string): Promise<void> {
    const sw = activeSwarm;
    if (!sw || isRemote) return;
    if (inspectedMemberName === memberName && !memberLogError && memberLogEntries.length > 0) {
      inspectedMemberName = '';
      memberLogEntries = [];
      return;
    }
    inspectedMemberName = memberName;
    memberLogLoading = true;
    memberLogError = null;
    memberLogEntries = [];
    try {
      const entries = await client.getSwarmMemberLog(sw.swarmId, memberName);
      if (inspectedMemberName === memberName) {
        memberLogEntries = entries;
      }
    } catch (err) {
      if (inspectedMemberName === memberName) {
        memberLogError = formatError(err);
      }
    } finally {
      if (inspectedMemberName === memberName) {
        memberLogLoading = false;
      }
    }
  }

  // --- Tab 4: Expanding Radial Interaction-Tree Graph + Replay ---

  const EMPTY_RADIAL_GRAPH: SwarmRadialGraph = {
    nodes: [],
    edges: [],
    maxSeq: 0,
    hubNames: [],
    maxDepth: 0,
    hiddenKilledCount: 0,
    hiddenFinishedFeatureCount: 0,
  };

  const GRAPH_ZOOM_MIN = 0.5;
  const GRAPH_ZOOM_MAX = 2.5;

  let graphLive = $state(true);
  let replaySeq = $state(0);
  let showFinishedGraph = $state(false);
  let expandedFeaturesBySwarm = $state<Record<string, string[]>>({});
  let graphZoom = $state(1);
  let graphPanX = $state(0);
  let graphPanY = $state(0);
  let hoveredGraphNode = $state('');
  let selectedGraphNode = $state('');
  let graphCanvasEl = $state<HTMLDivElement | null>(null);
  let draggingGraph = $state(false);
  let pointerDownGraph = false;
  let activeGraphPointerId: number | null = null;
  let didDragGraph = false;
  let dragResetTimer: ReturnType<typeof setTimeout> | null = null;
  let dragStartX = 0;
  let dragStartY = 0;
  let dragStartPanX = 0;
  let dragStartPanY = 0;

  let activeSwarmKey = $derived(activeSwarm?.key ?? '');
  let activeExpandedFeatures = $derived<string[]>(
    activeSwarmKey ? (expandedFeaturesBySwarm[activeSwarmKey] ?? []) : [],
  );

  function setFeatureExpanded(clusterKey: string, nextExpanded: boolean): void {
    const key = activeSwarmKey;
    const target = clusterKey.trim();
    if (!key || !target) return;
    const current = expandedFeaturesBySwarm[key] ?? [];
    const exists = current.includes(target);
    if (nextExpanded === exists) return;
    const next = nextExpanded ? [...current, target] : current.filter((item) => item !== target);
    expandedFeaturesBySwarm = {
      ...expandedFeaturesBySwarm,
      [key]: next,
    };
  }

  function toggleFeatureCluster(node: PositionedRadialNode): void {
    if (!node.cluster || node.cluster.visibleWorkerCount <= 0) return;
    setFeatureExpanded(node.cluster.clusterKey, !node.cluster.expanded);
  }

  let graphMarkerPrefix = $derived(
    `swarm-arrow-${paneId.replace(/[^a-zA-Z0-9_-]/g, '') || 'default'}`,
  );

  let fullMaxSeq = $derived.by(() => {
    let max = 0;
    for (const p of activeSwarm?.posts ?? []) {
      if (p.seq > max) max = p.seq;
    }
    return max;
  });

  $effect(() => {
    if (graphLive) {
      replaySeq = fullMaxSeq;
    } else if (replaySeq > fullMaxSeq) {
      replaySeq = fullMaxSeq;
    }
  });

  let hasKilledNodes = $derived(
    (activeSwarm?.members ?? []).some((m) => m.killed),
  );

  let hasFinishedFeatures = $derived(
    (activeSwarm?.features ?? []).some((f) => f.status === 'completed'),
  );

  let graph = $derived.by<SwarmRadialGraph>(() => {
    if (!activeRawSwarm) {
      return EMPTY_RADIAL_GRAPH;
    }
    return buildSwarmRadialGraph(activeRawSwarm, {
      maxSeq: graphLive ? undefined : replaySeq,
      showFinished: showFinishedGraph,
      toolRequests,
      expandedFeatures: activeExpandedFeatures,
    });
  });

  let expandableClusters = $derived(
    graph.nodes.filter((n) => n.cluster && n.cluster.visibleWorkerCount > 0),
  );

  let allClustersExpanded = $derived(
    expandableClusters.length > 0 && expandableClusters.every((n) => Boolean(n.cluster?.expanded)),
  );

  function toggleExpandAllClusters(): void {
    const key = activeSwarmKey;
    if (!key || expandableClusters.length === 0) return;
    const next = allClustersExpanded
      ? []
      : expandableClusters.map((n) => n.cluster!.clusterKey);
    expandedFeaturesBySwarm = {
      ...expandedFeaturesBySwarm,
      [key]: next,
    };
  }

  function featureClusterSummary(cluster: FeatureClusterInfo): string {
    if (cluster.totalWorkerCount === 0) {
      return '0 workers';
    }
    const parts: string[] = [];
    if (cluster.workingWorkerCount > 0) {
      parts.push(`${cluster.workingWorkerCount} working`);
    }
    if (cluster.waitingWorkerCount > 0) {
      parts.push(`${cluster.waitingWorkerCount} waiting`);
    }
    if (cluster.stoppedWorkerCount > 0 && parts.length < 2) {
      parts.push(`${cluster.stoppedWorkerCount} stopped`);
    }
    if (cluster.retiredWorkerCount > 0 && parts.length < 2) {
      const label = showFinishedGraph || cluster.liveWorkerCount === 0 ? 'retired' : 'done';
      parts.push(`${cluster.retiredWorkerCount} ${label}`);
    }
    return parts.join(' · ') || `${cluster.totalWorkerCount} workers`;
  }

  let hiddenGraphCount = $derived(
    graph.hiddenFinishedFeatureCount + graph.hiddenKilledCount,
  );

  let finishedToggleTitle = $derived.by(() => {
    if (showFinishedGraph) {
      return 'Hide completed features and retired members';
    }
    const parts: string[] = [];
    if (graph.hiddenFinishedFeatureCount > 0) {
      parts.push(
        `${graph.hiddenFinishedFeatureCount} finished ${graph.hiddenFinishedFeatureCount === 1 ? 'feature' : 'features'}`,
      );
    }
    if (graph.hiddenKilledCount > 0) {
      parts.push(
        `${graph.hiddenKilledCount} retired ${graph.hiddenKilledCount === 1 ? 'member' : 'members'}`,
      );
    }
    if (parts.length > 0) {
      return `Showing active graph only — hidden: ${parts.join(', ')}`;
    }
    return 'Show completed features and retired members';
  });

  $effect(() => {
    if (selectedGraphNode && !graph.nodes.some((n) => n.name === selectedGraphNode)) {
      selectedGraphNode = '';
    }
    if (hoveredGraphNode && !graph.nodes.some((n) => n.name === hoveredGraphNode)) {
      hoveredGraphNode = '';
    }
  });

  let layout = $derived(layoutSwarmRadialGraph(graph));

  let activeFocus = $derived(hoveredGraphNode || selectedGraphNode);
  let highlight = $derived(computeGraphHighlight(graph, activeFocus));

  let selectedGraphNodeObj = $derived<PositionedRadialNode | null>(
    selectedGraphNode ? (layout.nodeMap[selectedGraphNode] ?? null) : null,
  );

  let edgePairSet = $derived.by(() => {
    const set = new Set<string>();
    for (const e of graph.edges) {
      set.add(`${e.from}\u0000${e.to}`);
    }
    return set;
  });

  function getGraphViewportMetrics(svg: SVGSVGElement) {
    const vb = layout.viewBox;
    const rect = svg.getBoundingClientRect();
    const scale = Math.min(rect.width / vb.width, rect.height / vb.height) || 1;
    const contentW = vb.width * scale;
    const contentH = vb.height * scale;
    const offsetX = rect.left + (rect.width - contentW) / 2;
    const offsetY = rect.top + (rect.height - contentH) / 2;
    return { scale, offsetX, offsetY, vb };
  }

  function adjustGraphZoom(delta: number): void {
    const oldZoom = graphZoom;
    const nextZoom = Math.min(
      GRAPH_ZOOM_MAX,
      Math.max(GRAPH_ZOOM_MIN, Number((oldZoom + delta).toFixed(2))),
    );
    if (nextZoom === oldZoom) return;
    const ratio = nextZoom / oldZoom;
    graphPanX = Number((graphPanX * ratio).toFixed(2));
    graphPanY = Number((graphPanY * ratio).toFixed(2));
    graphZoom = nextZoom;
  }

  function fitGraphView(): void {
    graphZoom = 1;
    graphPanX = 0;
    graphPanY = 0;
  }

  function graphWheelZoom(node: HTMLElement) {
    function onWheel(e: WheelEvent): void {
      const svg = node.querySelector('svg.swarm-graph-svg') as SVGSVGElement | null;
      if (!svg) return;
      e.preventDefault();

      const m = getGraphViewportMetrics(svg);
      const isPinchOrCtrl = e.ctrlKey || e.metaKey;

      // Two-finger trackpad horizontal/diagonal swipe pans smoothly.
      if (!isPinchOrCtrl && Math.abs(e.deltaX) > 0) {
        graphPanX -= e.deltaX / m.scale;
        graphPanY -= e.deltaY / m.scale;
        return;
      }

      const oldZoom = graphZoom;
      const sensitivity = isPinchOrCtrl ? 0.008 : e.deltaMode === 0 ? 0.0035 : 0.08;
      const maxDelta = e.deltaMode === 0 ? 60 : 3;
      const clampedDelta = Math.max(-maxDelta, Math.min(maxDelta, e.deltaY));
      const factor = Math.exp(-clampedDelta * sensitivity);
      const nextZoom = Math.min(
        GRAPH_ZOOM_MAX,
        Math.max(GRAPH_ZOOM_MIN, Math.round(oldZoom * factor * 100) / 100),
      );
      if (nextZoom === oldZoom) return;

      // Keep the SVG world point under the cursor anchored while zooming.
      const cursorSvgX = m.vb.x + (e.clientX - m.offsetX) / m.scale;
      const cursorSvgY = m.vb.y + (e.clientY - m.offsetY) / m.scale;
      const worldX = (cursorSvgX - graphPanX) / oldZoom;
      const worldY = (cursorSvgY - graphPanY) / oldZoom;

      graphZoom = nextZoom;
      graphPanX = cursorSvgX - worldX * nextZoom;
      graphPanY = cursorSvgY - worldY * nextZoom;
    }

    node.addEventListener('wheel', onWheel, { passive: false });
    return {
      destroy() {
        node.removeEventListener('wheel', onWheel);
      },
    };
  }

  function clearDragResetTimer(): void {
    if (dragResetTimer !== null) {
      clearTimeout(dragResetTimer);
      dragResetTimer = null;
    }
  }

  function handleGraphPointerDown(e: PointerEvent): void {
    const el = graphCanvasEl;
    if (!el || e.button !== 0) return;
    const target = e.target as Element | null;
    if (target?.closest('button, input, a, select, [role="listbox"]')) return;

    clearDragResetTimer();
    pointerDownGraph = true;
    activeGraphPointerId = e.pointerId;
    draggingGraph = false;
    didDragGraph = false;
    dragStartX = e.clientX;
    dragStartY = e.clientY;
    dragStartPanX = graphPanX;
    dragStartPanY = graphPanY;
  }

  function handleGraphPointerMove(e: PointerEvent): void {
    const el = graphCanvasEl;
    if (
      !pointerDownGraph ||
      !el ||
      (activeGraphPointerId !== null && e.pointerId !== activeGraphPointerId)
    ) {
      return;
    }
    const dx = e.clientX - dragStartX;
    const dy = e.clientY - dragStartY;
    if (!didDragGraph) {
      if (Math.hypot(dx, dy) <= 4) return;
      didDragGraph = true;
      draggingGraph = true;
      try {
        el.setPointerCapture(e.pointerId);
      } catch {
        // Ignore if pointer capture is unavailable.
      }
    }
    const svg = el.querySelector('svg.swarm-graph-svg') as SVGSVGElement | null;
    const scale = svg ? getGraphViewportMetrics(svg).scale : paneZoom || 1;
    graphPanX = dragStartPanX + dx / scale;
    graphPanY = dragStartPanY + dy / scale;
  }

  function handleGraphPointerUp(e: PointerEvent): void {
    const el = graphCanvasEl;
    if (activeGraphPointerId !== null && e.pointerId !== activeGraphPointerId) return;
    const wasDragging = didDragGraph;
    if (draggingGraph && el) {
      try {
        if (el.hasPointerCapture(e.pointerId)) {
          el.releasePointerCapture(e.pointerId);
        }
      } catch {
        // Ignore if pointer capture release fails.
      }
    }
    pointerDownGraph = false;
    activeGraphPointerId = null;
    draggingGraph = false;
    if (wasDragging) {
      clearDragResetTimer();
      dragResetTimer = setTimeout(() => {
        didDragGraph = false;
        dragResetTimer = null;
      }, 0);
    }
  }

  function handleGraphPointerCancel(e: PointerEvent): void {
    handleGraphPointerUp(e);
    clearDragResetTimer();
    didDragGraph = false;
  }

  function consumeGraphDragClick(): boolean {
    if (!didDragGraph) return false;
    clearDragResetTimer();
    didDragGraph = false;
    return true;
  }

  function coreRoleMonogram(role?: SwarmCoreRole): string {
    switch (role) {
      case 'hitl':
        return 'HITL';
      case 'swarm-orchestrator':
        return 'ORCH';
      case 'hardware-watchdog':
        return 'WD';
      case 'merge-resolver':
        return 'MRG';
      default:
        return 'HUB';
    }
  }

  function coreNodeStroke(node: PositionedRadialNode): string {
    switch (node.coreRole) {
      case 'hitl':
        return 'var(--ok)';
      case 'swarm-orchestrator':
        return 'var(--accent)';
      case 'hardware-watchdog':
        return 'var(--warn)';
      case 'merge-resolver':
        return 'var(--ok)';
      default:
        return stateDotColor(node.state);
    }
  }

  function edgeStrokeColor(kind: SwarmEdgeKind, highlighted: boolean): string {
    switch (kind) {
      case 'mention':
        return 'var(--accent)';
      case 'delegation':
        return highlighted ? 'var(--accent)' : 'var(--fg-dim)';
      case 'merge-submit':
      case 'merge-verdict':
        return 'var(--ok)';
      case 'watchdog':
        return 'var(--warn)';
    }
  }

  function edgeStrokeDash(kind: SwarmEdgeKind): string | undefined {
    switch (kind) {
      case 'mention':
      case 'merge-submit':
        return undefined;
      case 'delegation':
        return '5 4';
      case 'merge-verdict':
        return '2.5 3.5';
      case 'watchdog':
        return '6 3';
    }
  }

  function edgeMarkerUrl(kind: SwarmEdgeKind, highlighted: boolean): string {
    if (kind === 'delegation' && highlighted) {
      return `url(#${graphMarkerPrefix}-delegation-hi)`;
    }
    return `url(#${graphMarkerPrefix}-${kind})`;
  }

  function edgeStrokeWidth(edge: RadialGraphEdge, highlighted: boolean): number {
    if (edge.kind === 'mention') {
      const base = Math.min(4, 1.3 + Math.max(1, edge.mentionCount) * 0.55);
      return highlighted ? Math.min(4.6, base + 0.5) : base;
    }
    if (edge.kind === 'delegation') return highlighted ? 1.85 : 1.25;
    if (edge.kind === 'watchdog') return highlighted ? 2.2 : 1.5;
    return highlighted ? 2.4 : 1.6;
  }

  function edgeOpacity(edge: RadialGraphEdge, highlighted: boolean): number {
    if (activeFocus) {
      return highlighted ? 0.95 : 0.14;
    }
    switch (edge.kind) {
      case 'mention':
        return 0.68;
      case 'delegation':
        return 0.4;
      case 'merge-submit':
      case 'merge-verdict':
        return 0.72;
      case 'watchdog':
        return 0.68;
    }
  }

  function truncateSvgLabel(text: string, maxLen: number): string {
    const clean = text.trim();
    if (clean.length <= maxLen) return clean;
    return `${clean.slice(0, maxLen - 1)}…`;
  }

  function nodeSubLabel(node: PositionedRadialNode): string {
    const badge = swarmHarnessBadge(node.harness);
    const model = node.model.trim();
    if (badge && model) {
      return truncateSvgLabel(`${badge} ${model}`, 20);
    }
    if (model) return truncateSvgLabel(model, 18);
    if (badge) return badge;
    return '';
  }

  function nodeGeometryOpacity(node: PositionedRadialNode): number {
    if (activeFocus && !highlight.nodes.has(node.name)) {
      return 0.22;
    }
    if (node.killed) {
      return activeFocus && highlight.nodes.has(node.name) ? 0.88 : 0.52;
    }
    return 1;
  }

  function stateDotColor(state: SwarmMemberState): string {
    switch (state) {
      case 'working':
        return 'var(--ok)';
      case 'waiting':
        return 'var(--fg-muted)';
      case 'stopped':
        return 'var(--warn)';
      case 'killed':
        return 'var(--fg-dim)';
    }
  }

  let activeThreadTitle = $derived(
    activeSwarm?.threadId
      ? (threads.byId[activeSwarm.threadId]?.info.title ?? activeSwarm.threadId)
      : '',
  );

  let canOpenChatThread = $derived(
    Boolean(activeSwarm?.threadId && activeSwarm.threadId in threads.byId),
  );

  let constrainedProviderCount = $derived.by(() => {
    const accs = effectiveUsageSnapshot?.accounts ?? [];
    return accs.filter(
      (a) => a.status === 'constrained' || a.status === 'throttled' || a.status === 'cooldown',
    ).length;
  });
</script>

<div
  class="swarm-pane"
  data-slot="swarm-pane"
  aria-label="Apex Persistent Swarm Board"
>
  <header class="swarm-header" data-slot="swarm-header">
    <div class="header-row">
      <div class="header-left">
        <span class="brand-badge" aria-hidden="true">
          <ApexLogo variant="mark" accentCore={true} size={13} />
        </span>
        <span class="header-title truncate">
          {activeSwarm ? activeSwarm.title : 'Swarm Board'}
        </span>

        {#if activeSwarm}
          {#if isRemote}
            <span class="daemon-pill ok">Hosted</span>
          {:else if effectiveDaemonStatus === null || effectiveDaemonStatus.running}
            <span class="daemon-pill ok" title={effectiveDaemonStatus?.url || 'apex-swarmd connected'}>
              Persistent
            </span>
          {:else}
            <span class="daemon-pill err" title={effectiveDaemonStatus.error || 'apex-swarmd disconnected'}>
              Disconnected
            </span>
            <button
              type="button"
              class="hdr-btn"
              disabled={reconnecting}
              onclick={() => void handleReconnectDaemon()}
            >
              {reconnecting ? 'Reconnecting…' : 'Reconnect'}
            </button>
          {/if}

          {#if activeSwarm.live}
            <span class="live-pill">
              <span class="live-dot" aria-hidden="true"></span>
              {activeSwarm.elastic ? 'Elastic · Live' : 'Live'}
            </span>
          {:else}
            <span class="state-pill state-stopped">Concluded</span>
          {/if}
        {/if}

        {#if activeSwarm}
          <span class="counter-group">
            <span class="counter">{activeSwarm.postCount} posts</span>
            <span class="counter-sep" aria-hidden="true">·</span>
            <span class="counter">{activeSwarm.workingCount} working</span>
            <span class="counter-sep" aria-hidden="true">·</span>
            <span class="counter">{activeSwarm.waitingCount} waiting</span>
            {#if constrainedProviderCount > 0}
              <span class="counter-sep" aria-hidden="true">·</span>
              <span class="quota-warn-chip" title="Quota-constrained provider accounts active">
                {constrainedProviderCount} quota limit
              </span>
            {/if}
          </span>
        {/if}
      </div>

      <div class="header-actions">
        {#if availableSwarms.length > 1}
          <ApexSelect
            bind:value={selectedSwarmKey}
            ariaLabel="Active swarm"
            compact={true}
            options={swarmSelectOptions}
          />
        {/if}
        {#if activeSwarm && activeSwarm.live}
          <button
            type="button"
            class="hdr-btn"
            disabled={boardReadOnly || archiving || concluding}
            title="Archive completed waves and older board posts to prevent context leak"
            onclick={() => void handleArchiveCheckpoint()}
          >
            {archiving ? 'Archiving…' : 'Archive History'}
          </button>
          {#if confirmConclude}
            <button
              type="button"
              class="hdr-btn danger"
              disabled={boardReadOnly || concluding}
              onclick={() => void handleConcludeSwarm()}
            >
              {concluding ? 'Archiving & Closing…' : 'Confirm Conclude'}
            </button>
            <button
              type="button"
              class="hdr-btn"
              disabled={concluding}
              onclick={() => (confirmConclude = false)}
            >
              Cancel
            </button>
          {:else}
            <button
              type="button"
              class="hdr-btn"
              disabled={boardReadOnly}
              title="Conclude this swarm, archive its conversation, and remove it from the UI"
              onclick={() => (confirmConclude = true)}
            >
              Conclude Swarm
            </button>
          {/if}
        {/if}
        {#if activeSwarm && canOpenChatThread}
          <button
            type="button"
            class="hdr-btn"
            title={`Open parent thread: ${activeThreadTitle}`}
            onclick={() => onOpenThreadInPane(paneId, activeSwarm.threadId)}
          >
            Open Chat
          </button>
        {/if}
        {#if activeSwarm}
          <div class="swarm-zoom-controls" role="group" aria-label="Swarm view zoom">
            <button
              type="button"
              class="hdr-btn zoom-step-btn"
              disabled={paneZoom <= SWARM_ZOOM_MIN}
              aria-label="Zoom out swarm view"
              title="Zoom out swarm view"
              onclick={() => setPaneZoom(stepSwarmZoom(paneZoom, -SWARM_ZOOM_STEP))}
            >
              −
            </button>
            <button
              type="button"
              class="hdr-btn zoom-pct-btn"
              class:modified={paneZoom !== SWARM_ZOOM_DEFAULT}
              title="Reset swarm view zoom to 100%"
              aria-label="Reset swarm view zoom"
              onclick={() => setPaneZoom(SWARM_ZOOM_DEFAULT)}
            >
              {Math.round(paneZoom * 100)}%
            </button>
            <button
              type="button"
              class="hdr-btn zoom-step-btn"
              disabled={paneZoom >= SWARM_ZOOM_MAX}
              aria-label="Zoom in swarm view"
              title="Zoom in swarm view"
              onclick={() => setPaneZoom(stepSwarmZoom(paneZoom, SWARM_ZOOM_STEP))}
            >
              +
            </button>
          </div>
          <button
            type="button"
            class="hdr-btn icon-btn"
            disabled={refreshing}
            title="Refresh swarm snapshot"
            aria-label="Refresh swarm snapshot"
            onclick={() => void handleRefresh()}
          >
            <svg
              class="btn-icon"
              class:spinning={refreshing}
              viewBox="0 0 16 16"
              width="13"
              height="13"
              fill="none"
              stroke="currentColor"
              stroke-width="1.5"
              stroke-linecap="round"
              stroke-linejoin="round"
              aria-hidden="true"
            >
              <path d="M13.5 8a5.5 5.5 0 1 1-1.4-3.65" />
              <path d="M13.5 2.75v2.75h-2.75" />
            </svg>
          </button>
        {/if}
      </div>
    </div>

    {#if activeSwarm}
      {@const power = activeSwarm.powerState}
      {@const other = lockState.status === 'other'}
      <div class="host-bar">
        <div class="host-group">
          <span class="daemon-pill host-label" title={hostLabel}>{hostLabel}</span>
          {#if hostsCtx?.onOpenSwarmHosts}
            <button
              type="button"
              class="hdr-btn"
              onclick={() => hostsCtx.onOpenSwarmHosts?.((threadId) => onOpenThreadInPane(paneId, threadId))}
            >Hosts</button>
          {/if}
        </div>
        <div class="host-group">
          <span class="daemon-pill" class:host-warn={power === 'sleeping'} class:ok={power !== 'sleeping'}>
            {#if power === 'waking'}<span class="wake-spinner" aria-hidden="true"></span>{/if}
            {swarmPowerLabel(power)}
          </span>
          {#if power !== 'waking'}
            <button type="button" class="hdr-btn" disabled={hostBusy || other}
              onclick={() => void handleHostAction('power')}>{power === 'sleeping' ? 'Wake' : 'Sleep'}</button>
          {/if}
        </div>
        <label class="host-group">
          Auto-sleep
          <select disabled={hostBusy || other} value={autoSleep} onchange={(event) => {
            const seconds = Number(event.currentTarget.value);
            event.currentTarget.value = String(autoSleep);
            void handleHostAction('auto', seconds);
          }}>
            {#each sleepIntervals as seconds}
              <option value={seconds}>{formatAutoSleepLabel(seconds)}</option>
            {/each}
            {#if !sleepIntervals.includes(autoSleep)}
              <option value={autoSleep}>{formatAutoSleepLabel(autoSleep)}</option>
            {/if}
          </select>
        </label>
        <div class="host-group">
          <span class="daemon-pill" class:host-warn={other} class:host-ok={lockState.status === 'owned'}>
            {lockState.label}
          </span>
          {#if lockState.status === 'owned'}
            <button type="button" class="hdr-btn" disabled={hostBusy}
              onclick={() => void handleHostAction('release')}>Release</button>
          {:else if other}
            {#if takeoverFor && takeoverFor === lockKey}
              <button type="button" class="hdr-btn danger" disabled={hostBusy}
                onclick={() => void handleHostAction('takeover')}>Confirm Take Over</button>
              <button type="button" class="hdr-btn" onclick={() => (takeoverFor = '')}>Cancel</button>
            {:else}
              <button type="button" class="hdr-btn" disabled={hostBusy}
                onclick={() => (takeoverFor = lockKey)}>Take Over</button>
            {/if}
          {:else}
            <button type="button" class="hdr-btn" disabled={hostBusy}
              onclick={() => void handleHostAction('lock')}>Lock</button>
          {/if}
        </div>
      </div>
      {#if boardReadOnly}
        <div class="board-notice" role="status">
          {other
            ? `${lockState.label}. Take over the lock to control this swarm.`
            : 'Remote boards are view-only. Use the attached chat to send prompts.'}
        </div>
      {/if}
      {#if power === 'sleeping'}
        <div class="sleep-note" role="status">
          Hibernating agents use no CPU or tokens. Send a prompt or select Wake to resume.
        </div>
      {/if}
    {/if}

    {#if activeSwarm}
      <div class="view-tabs" role="tablist" aria-label="Swarm views">
        <button
          type="button"
          role="tab"
          aria-selected={activeView === 'overview'}
          class="view-tab"
          class:active={activeView === 'overview'}
          onclick={() => (activeView = 'overview')}
        >
          Overview
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeView === 'board'}
          class="view-tab"
          class:active={activeView === 'board'}
          onclick={() => (activeView = 'board')}
        >
          Board
          <span class="tab-count">{activeSwarm.postCount}</span>
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeView === 'members'}
          class="view-tab"
          class:active={activeView === 'members'}
          onclick={() => (activeView = 'members')}
        >
          Members
          <span class="tab-count">{activeSwarm.members.length}</span>
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeView === 'graph'}
          class="view-tab"
          class:active={activeView === 'graph'}
          onclick={() => (activeView = 'graph')}
        >
          Graph
        </button>
      </div>
    {/if}

    {#if archiveNotice}
      <div class="archive-notice" role="status">
        <span class="truncate">{archiveNotice}</span>
        <button
          type="button"
          class="hdr-btn"
          aria-label="Dismiss archive notice"
          onclick={() => (archiveNotice = null)}
        >
          ×
        </button>
      </div>
    {/if}

    {#if paneError}
      <div class="err-line" role="alert">{paneError}</div>
    {/if}
  </header>

  {#if !activeSwarm}
    <div class="empty-root">
      <div class="empty-card">
        <div class="empty-title">No swarm detected</div>
        <p class="empty-copy">
          Run <code translate="no">/swarm &lt;task&gt;</code> in any Claude, Codex, Antigravity, Grok Build or Mistral Vibe thread
          to start a persistent cross-ACP swarm.
        </p>
        {#if effectiveDaemonStatus && !effectiveDaemonStatus.running}
          <div class="empty-actions">
            <button
              type="button"
              class="hdr-btn"
              disabled={reconnecting}
              onclick={() => void handleReconnectDaemon()}
            >
              {reconnecting ? 'Starting apex-swarmd…' : 'Start Persistent Daemon'}
            </button>
          </div>
        {/if}
      </div>
    </div>
  {:else}
    <div class="swarm-zoom-body" style={`zoom: ${paneZoom};`}>
    {#if activeView === 'overview'}
    <div class="tab-scroll overview-view" role="tabpanel" aria-label="Swarm Overview">
      <section class="goal-card">
        <span class="goal-card-label">Persistent Cross-ACP Swarm</span>
        <h2 class="goal-card-title">
          {activeSwarm.plan?.goal?.title || activeSwarm.title || 'Swarm'}
        </h2>
        <p class="goal-card-line">
          {activeSwarm.plan?.goal?.line ||
            `${activeSwarm.members.length} members · ${activeSwarm.postCount} posts · ${activeSwarm.workingCount} working`}
        </p>
      </section>

      {#if effectiveWatchdog}
        <section class="watchdog-strip" class:throttled={effectiveWatchdog.throttled} aria-label="Hardware Watchdog telemetry">
          <div class="watchdog-left">
            <span class="role-pill tone-warn">Watchdog</span>
            <span class="wd-metric" title={`Load 1m/5m/15m: ${effectiveWatchdog.load1.toFixed(2)} / ${effectiveWatchdog.load5.toFixed(2)} / ${effectiveWatchdog.load15.toFixed(2)}`}>
              CPU {effectiveWatchdog.load1.toFixed(1)}/{effectiveWatchdog.cpuCount || '?'}c
            </span>
            <span class="counter-sep" aria-hidden="true">·</span>
            <span class="wd-metric" title={`${effectiveWatchdog.ramFreeGb.toFixed(1)} GB free of ${effectiveWatchdog.ramTotalGb.toFixed(1)} GB`}>
              RAM {Math.round(effectiveWatchdog.ramUsedPercent)}%
            </span>
            <span class="counter-sep" aria-hidden="true">·</span>
            <span class="wd-metric" title={effectiveWatchdog.diskPath || 'Host disk'}>
              Disk {effectiveWatchdog.diskFreeGb.toFixed(1)} GB free
            </span>
            <span class="counter-sep" aria-hidden="true">·</span>
            <span class="wd-metric">
              Leases {effectiveWatchdog.activeLeases}
            </span>
            <span class="counter-sep" aria-hidden="true">·</span>
            <span class="wd-metric">
              Checkouts {effectiveWatchdog.activeCheckouts}
            </span>
          </div>
          {#if effectiveWatchdog.throttled}
            <span
              class="throttle-pill"
              title={(effectiveWatchdog.reasons ?? []).join('; ') || 'Hardware backpressure active'}
            >
              Throttled{#if effectiveWatchdog.reasons?.length}: {effectiveWatchdog.reasons[0]}{/if}
            </span>
          {/if}
        </section>
      {/if}

      <section class="reflections-strip" aria-label="Sign-off reflections">
        <div class="reflections-left">
          <span class="section-title">Reflections</span>
          <span class="section-count">{pendingReflectionCount} pending</span>
          {#if reflectionStats && reflectionStats.consumed > 0}
            <span class="meta">{reflectionStats.consumed} consumed</span>
          {/if}
        </div>
        <button
          type="button"
          class="ctrl-btn"
          disabled={boardReadOnly}
          onclick={() => triggerImproveCycle(primaryRepoPath, activeSwarm.swarmId)}
        >
          Run Improvement Cycle
        </button>
      </section>

      {#if hitlMessages.length > 0 || activeSwarm.pendingHitlCount > 0}
        <section class="overview-section">
          <div class="section-head">
            <span class="section-title">HITL Inbox</span>
            <div class="section-head-actions">
              <span class="section-count">{hitlMessages.length || activeSwarm.pendingHitlCount}</span>
              {#if hitlMessages.length > 0}
                <button
                  type="button"
                  class="ctrl-btn"
                  disabled={boardReadOnly || hitlBusy}
                  onclick={() => void handleAckHITL()}
                >
                  {hitlBusy ? 'Acknowledging…' : 'Acknowledge All'}
                </button>
              {/if}
            </div>
          </div>
          <div class="hitl-list" role="list" aria-label="Pending HITL inbox messages">
            {#each hitlMessages as msg (msg.seq)}
              {@const isExpanded = Boolean(expandedHitlSeqs[msg.seq])}
              {@const previewText = msg.summary || msg.body || ''}
              {@const bodyText = msg.body || ''}
              {@const showSummaryInBody = Boolean(msg.summary && bodyText.trim() && msg.summary.trim() !== bodyText.trim())}
              <article class="hitl-row" class:expanded={isExpanded} role="listitem">
                <button
                  type="button"
                  class="hitl-row-head"
                  aria-expanded={isExpanded}
                  onclick={() => toggleHitlRow(msg.seq)}
                >
                  <span class="seq-badge" translate="no">#{msg.seq}</span>
                  <span class="role-pill tone-{hitlKindTone(msg.kind)}">{msg.kind.replace(/_/g, ' ')}</span>
                  <span class="member-name" translate="no">@{msg.from}</span>
                  {#if msg.featureId}
                    <span class="ws-pill" translate="no">{msg.featureId}</span>
                  {/if}
                  {#if msg.createdAt}
                    <span class="meta time-meta push-right">{formatShortTime(msg.createdAt)}</span>
                  {/if}
                  <span class="hitl-toggle-label" class:push-right={!msg.createdAt}>
                    {isExpanded ? 'Show less' : 'Show more'}
                    <svg
                      class="toggle-chevron"
                      class:expanded={isExpanded}
                      viewBox="0 0 16 16"
                      width="11"
                      height="11"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="1.6"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                    >
                      <path d="m6 4 4 4-4 4" />
                    </svg>
                  </span>
                </button>
                {#if !isExpanded && previewText}
                  <div class="hitl-row-preview">{previewText}</div>
                {/if}
                {#if isExpanded}
                  <div class="hitl-row-body">
                    {#if showSummaryInBody}
                      <div class="hitl-row-summary">{msg.summary}</div>
                    {/if}
                    <ChatMarkdown text={bodyText || msg.summary || ''} {client} />
                  </div>
                {/if}
              </article>
            {/each}
          </div>
        </section>
      {/if}

      <section class="overview-section">
        <div class="section-head">
          <span class="section-title">Feature Combs</span>
          <span class="section-count">{activeSwarm.features.length}</span>
        </div>
        {#if activeSwarm.features.length === 0}
          <div class="empty-inline">No feature requests submitted yet. Use the Board bar or /swarm to submit one.</div>
        {:else}
          <div class="compact-list">
            {#each activeSwarm.features as feat (feat.id)}
              {@const mr = findMergeForFeature(feat)}
              <article class="compact-row">
                <div class="compact-row-top">
                  <span class="status-badge tone-{featureStatusTone(feat.status)}">
                    {feat.status.replace(/_/g, ' ')}
                  </span>
                  <span class="group-title truncate">{feat.title || feat.id}</span>
                  {#if feat.branch}
                    <span class="branch-pill truncate" translate="no" title={feat.branch}>{feat.branch}</span>
                  {/if}
                  {#if feat.orchestratorName}
                    <button
                      type="button"
                      class="member-link"
                      translate="no"
                      onclick={() => filterBoardFor(feat.orchestratorName!)}
                    >
                      @{feat.orchestratorName}
                    </button>
                  {/if}
                  <span class="meta push-right">
                    {(feat.workerNames?.length ?? 0)} {(feat.workerNames?.length ?? 0) === 1 ? 'worker' : 'workers'}
                  </span>
                  {#if mr}
                    <span class="status-badge tone-{featureStatusTone(mr.status)}">
                      MR: {mr.status}
                    </span>
                  {/if}
                </div>
                {#if feat.summary || feat.prompt}
                  <div class="compact-row-summary truncate" title={feat.summary || feat.prompt}>
                    {feat.summary || feat.prompt}
                  </div>
                {/if}
              </article>
            {/each}
          </div>
        {/if}
      </section>

      <section class="overview-section">
        <div class="section-head">
          <span class="section-title">Merge Queue</span>
          <span class="section-count">{activeSwarm.mergeQueue.length}</span>
        </div>
        {#if activeSwarm.mergeQueue.length === 0}
          <div class="empty-inline">Merge queue is empty.</div>
        {:else}
          <div class="compact-list">
            {#each activeSwarm.mergeQueue as mr (mr.id)}
              <article class="compact-row">
                <div class="compact-row-top">
                  <span class="status-badge tone-{featureStatusTone(mr.status)}">{mr.status}</span>
                  <span class="branch-pill truncate" translate="no">{mr.branch} → {mr.baseBranch || 'main'}</span>
                  {#if mr.repoPath}
                    <span class="ws-pill" title={mr.repoPath} translate="no">{shortRepoName(mr.repoPath)}</span>
                  {/if}
                  {#if mr.resolverName}
                    <span class="meta" translate="no">@{mr.resolverName}</span>
                  {/if}
                  {#if mr.mergeCommit}
                    <span class="seq-badge push-right" translate="no">{mr.mergeCommit.slice(0, 7)}</span>
                  {/if}
                </div>
                {#if mr.verdictReason}
                  <div class="compact-row-summary">{mr.verdictReason}</div>
                {/if}
              </article>
            {/each}
          </div>
        {/if}
      </section>

      <section class="overview-section">
        <div class="section-head">
          <span class="section-title">Active Topology</span>
          <span class="section-count">{overviewGroups.length}</span>
        </div>
        <div class="groups-grid">
          {#each overviewGroups as group (group.id)}
            <article class="group-card">
              <div class="group-head">
                <span class="group-title truncate">{group.title}</span>
                <span class="section-count">{group.members.length}</span>
              </div>
              {#if group.goal}
                <p class="group-goal">{group.goal}</p>
              {/if}
              <div class="group-members">
                {#each group.members as m (m.name)}
                  {@const st = effectiveMemberState(m)}
                  {@const tsk = memberTask(m)}
                  {@const hBadge = swarmHarnessBadge(m.harness)}
                  <div class="group-member-item">
                    <div class="group-member-row">
                      <span class="member-dot state-{st}" aria-hidden="true"></span>
                      <button
                        type="button"
                        class="member-link"
                        translate="no"
                        onclick={() => filterBoardFor(m.name)}
                      >
                        @{m.name}
                      </button>
                      <span class="role-pill tone-{swarmRoleTone(m.role)}">{swarmRoleLabel(m.role)}</span>
                      {#if hBadge}
                        <span class="harness-badge" translate="no">{hBadge}</span>
                      {/if}
                      <span class="state-pill compact state-{st}">{st}</span>
                      {#if m.model}
                        <span class="meta model-meta truncate" title={m.model} translate="no">{m.model}</span>
                      {/if}
                      {#if m.tier}
                        <span class="ws-pill" translate="no">{m.tier}</span>
                      {/if}
                      {#if m.lastPostSeq}
                        <span class="seq-badge push-right" translate="no">#{m.lastPostSeq}</span>
                      {/if}
                    </div>
                    {#if tsk}
                      <div class="group-member-task truncate" title={tsk}>{tsk}</div>
                    {/if}
                  </div>
                {/each}
              </div>
            </article>
          {/each}
        </div>
      </section>

      {#if activeSwarm.screenshots && activeSwarm.screenshots.length > 0}
        <section class="overview-section">
          <div class="section-head">
            <span class="section-title">Screenshot Timeline</span>
            <span class="section-count">{activeSwarm.screenshots.length}</span>
          </div>
          <div class="shots-strip">
            {#each activeSwarm.screenshots as shot (`${shot.seq}:${shot.path}`)}
              <figure class="shot-card">
                <div class="shot-media">
                  {#if shot.dataUrl}
                    <img
                      src={shot.dataUrl}
                      alt={shot.caption || shot.path}
                      class="shot-img"
                      width="280"
                      height="175"
                      loading="lazy"
                    />
                  {:else}
                    <div class="shot-placeholder" translate="no">{shot.path}</div>
                  {/if}
                </div>
                <figcaption class="shot-cap">
                  <div class="shot-meta">
                    <span class="seq-badge" translate="no">#{shot.seq}</span>
                    <span class="member-name truncate" translate="no">@{shot.agent}</span>
                    {#if shot.time}
                      <span class="meta time-meta push-right">{formatShortTime(shot.time)}</span>
                    {/if}
                  </div>
                  {#if shot.caption}
                    <div class="shot-text">{shot.caption}</div>
                  {/if}
                </figcaption>
              </figure>
            {/each}
          </div>
        </section>
      {/if}
    </div>
  {:else if activeView === 'board'}
    <div class="board-view" role="tabpanel" aria-label="Swarm Message Board">
      <div class="board-controls">
        <div class="search-wrap">
          <svg class="search-icon" viewBox="0 0 16 16" width="13" height="13" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <circle cx="7" cy="7" r="4.5" />
            <path d="m10.5 10.5 3 3" />
          </svg>
          <input
            type="text"
            name="swarm-board-search"
            autocomplete="off"
            spellcheck="false"
            class="ctrl-input"
            bind:value={boardQuery}
            placeholder="Filter posts, @agent, #seq, kind…"
            aria-label="Search swarm posts"
          />
        </div>
        {#if boardChannels.length > 0}
          <ApexSelect
            bind:value={boardChannel}
            ariaLabel="Filter by channel"
            compact={true}
            options={channelSelectOptions}
          />
        {/if}
        <div class="segmented-toggle" role="group" aria-label="Board layout mode">
          <button
            type="button"
            class="seg-btn"
            class:active={boardViewMode === 'by-agent'}
            aria-pressed={boardViewMode === 'by-agent'}
            onclick={() => (boardViewMode = 'by-agent')}
          >
            By Agent
          </button>
          <button
            type="button"
            class="seg-btn"
            class:active={boardViewMode === 'timeline'}
            aria-pressed={boardViewMode === 'timeline'}
            onclick={() => (boardViewMode = 'timeline')}
          >
            Timeline
          </button>
        </div>
        <button
          type="button"
          class="ctrl-btn pill-toggle"
          class:selected={boardFollow}
          aria-pressed={boardFollow}
          onclick={() => (boardFollow = !boardFollow)}
        >
          <span class="follow-dot" class:on={boardFollow} aria-hidden="true"></span>
          Follow
        </button>
      </div>

      {#snippet boardEntryCard(post: SwarmBoardPost)}
        {@const isSel = selectedPostSeq === post.seq}
        {@const agentMeta = boardAgentByName[post.agent]}
        {@const memberRole = agentMeta?.role || membersByName[post.agent]?.role || ''}
        <article
          class="board-entry-card"
          class:selected={isSel}
          role="listitem"
        >
          <header class="entry-card-head">
            <span class="seq-badge" translate="no">#{post.seq}</span>
            <button
              type="button"
              class="member-link"
              translate="no"
              title={`Filter board to @${post.agent}`}
              onclick={() => {
                boardMember = post.agent;
                boardMemberFilterMode = 'authored';
              }}
            >
              @{post.agent}
            </button>
            {#if memberRole}
              <span class="role-pill tone-{swarmRoleTone(memberRole)}">{swarmRoleLabel(memberRole)}</span>
            {/if}
            {#if post.kind}
              <span class="kind-pill muted">{post.kind.replace(/_/g, ' ')}</span>
            {/if}
            {#if post.channel}
              <span class="ws-pill" translate="no">#{post.channel}</span>
            {/if}
            {#if post.time}
              <span class="meta time-meta push-right">{formatShortTime(post.time)}</span>
            {/if}
            <button
              type="button"
              class="reply-btn"
              class:push-right={!post.time}
              disabled={boardReadOnly}
              title={`Reply to @${post.agent}`}
              onclick={() => {
                selectedPostSeq = post.seq;
                focusSteerFor(post.agent);
              }}
            >
              Reply
            </button>
          </header>
          <div class="entry-card-body">
            <ChatMarkdown text={post.text} {client} />
          </div>
          {#if post.mentions && post.mentions.length > 0}
            <footer class="entry-card-foot">
              {#each post.mentions as rawMention (rawMention)}
                {@const cleanMention = rawMention.trim().replace(/^@+/, '')}
                {#if cleanMention}
                  <button
                    type="button"
                    class="mention-pill-btn"
                    translate="no"
                    onclick={() => filterBoardFor(cleanMention)}
                  >
                    @{cleanMention}
                  </button>
                {/if}
              {/each}
            </footer>
          {/if}
        </article>
      {/snippet}

      <div class="board-body">
        <aside class="board-agent-rail" aria-label="Participating agents">
          <button
            type="button"
            class="agent-rail-item"
            class:selected={boardMember === ''}
            onclick={() => (boardMember = '')}
          >
            <span class="agent-rail-left">
              <span class="agent-rail-name">All</span>
            </span>
            <span class="agent-rail-count">{searchChannelPosts.length}</span>
          </button>
          {#each boardAgentDirectory as entry (entry.name)}
            <button
              type="button"
              class="agent-rail-item"
              class:selected={boardMember === entry.name}
              title={`@${entry.name}${entry.role ? ` (${entry.role})` : ''} — ${entry.postCount} posts`}
              onclick={() => {
                if (boardMember === entry.name) {
                  boardMember = '';
                } else {
                  boardMember = entry.name;
                  boardMemberFilterMode = 'authored';
                }
              }}
            >
              <span class="agent-rail-left">
                <span class="agent-rail-top">
                  <span class="member-dot small state-{entry.state}" aria-hidden="true"></span>
                  <span class="agent-rail-name truncate" translate="no">@{entry.name}</span>
                </span>
                {#if entry.role}
                  <span class="agent-rail-role role-pill tone-{swarmRoleTone(entry.role)}">
                    {swarmRoleLabel(entry.role)}
                  </span>
                {/if}
              </span>
              <span class="agent-rail-count">{entry.postCount}</span>
            </button>
          {/each}
        </aside>

        <div class="board-entries" bind:this={postsListEl} role="list" aria-label="Board messages">
          {#if boardMember}
            {@const agentInfo = selectedBoardAgent}
            {@const hBadge = swarmHarnessBadge(agentInfo?.harness)}
            <section class="board-agent-summary" aria-label={`Selected agent @${boardMember}`}>
              <div class="agent-summary-top">
                <span class="member-dot state-{agentInfo?.state ?? 'stopped'}" aria-hidden="true"></span>
                <span class="member-name" translate="no">@{boardMember}</span>
                {#if agentInfo?.role}
                  <span class="role-pill tone-{swarmRoleTone(agentInfo.role)}">
                    {swarmRoleLabel(agentInfo.role)}
                  </span>
                {/if}
                {#if hBadge}
                  <span class="harness-badge" translate="no">{hBadge}</span>
                {/if}
                {#if agentInfo}
                  <span class="state-pill compact state-{agentInfo.state}">{agentInfo.state}</span>
                {/if}
                {#if agentInfo?.model}
                  <span class="meta model-meta truncate" title={agentInfo.model} translate="no">
                    {agentInfo.model}
                  </span>
                {/if}
                {#if agentInfo?.branch}
                  <span class="branch-pill truncate" title={agentInfo.branch} translate="no">
                    {agentInfo.branch}
                  </span>
                {/if}
                <span class="section-count push-right">{filteredPosts.length}</span>
              </div>
              <div class="agent-summary-actions">
                <div class="segmented-toggle" role="group" aria-label="Agent message filter">
                  <button
                    type="button"
                    class="seg-btn"
                    class:active={boardMemberFilterMode === 'authored'}
                    aria-pressed={boardMemberFilterMode === 'authored'}
                    onclick={() => (boardMemberFilterMode = 'authored')}
                  >
                    Authored
                  </button>
                  <button
                    type="button"
                    class="seg-btn"
                    class:active={boardMemberFilterMode === 'mentions'}
                    aria-pressed={boardMemberFilterMode === 'mentions'}
                    onclick={() => (boardMemberFilterMode = 'mentions')}
                  >
                    With @mentions
                  </button>
                </div>
                <div class="agent-summary-btns">
                  {#if !agentInfo?.killed}
                    <button
                      type="button"
                      class="ctrl-btn"
                      disabled={boardReadOnly}
                      onclick={() => focusSteerFor(boardMember)}
                    >
                      Reply
                    </button>
                  {/if}
                  <button
                    type="button"
                    class="ctrl-btn"
                    disabled={isRemote}
                    onclick={() => {
                      const target = boardMember;
                      activeView = 'members';
                      void inspectMemberLog(target);
                    }}
                  >
                    Inspect Log
                  </button>
                  <button
                    type="button"
                    class="ctrl-btn"
                    onclick={() => (boardMember = '')}
                  >
                    Show All
                  </button>
                </div>
              </div>
            </section>
          {/if}

          {#if filteredPosts.length === 0}
            <div class="empty-inline">No messages match the current filter.</div>
          {:else if !boardMember && boardViewMode === 'by-agent'}
            {#each boardGroupsByAgent as group (group.name)}
              {@const hBadge = swarmHarnessBadge(group.agent.harness)}
              <section class="board-agent-section" aria-label={`Messages from @${group.name}`}>
                <div class="board-agent-section-head">
                  <span class="member-dot small state-{group.agent.state}" aria-hidden="true"></span>
                  <span class="member-name" translate="no">@{group.name}</span>
                  {#if group.agent.role}
                    <span class="role-pill tone-{swarmRoleTone(group.agent.role)}">
                      {swarmRoleLabel(group.agent.role)}
                    </span>
                  {/if}
                  {#if hBadge}
                    <span class="harness-badge" translate="no">{hBadge}</span>
                  {/if}
                  <span class="section-count">{group.posts.length}</span>
                  <button
                    type="button"
                    class="ctrl-btn compact-ctrl push-right"
                    onclick={() => {
                      boardMember = group.name;
                      boardMemberFilterMode = 'authored';
                    }}
                  >
                    Focus
                  </button>
                </div>
                <div class="board-agent-section-cards">
                  {#each group.posts as post (post.seq)}
                    {@render boardEntryCard(post)}
                  {/each}
                </div>
              </section>
            {/each}
          {:else}
            {#each filteredPosts as post (post.seq)}
              {@render boardEntryCard(post)}
            {/each}
          {/if}
        </div>
      </div>

      <form class="steer-bar" onsubmit={handleSteer}>
        <ApexSelect
          bind:value={steerTarget}
          ariaLabel="Steer target"
          compact={true}
          disabled={boardReadOnly || steering}
          options={steerTargetOptions}
        />
        <input
          bind:this={steerInputEl}
          type="text"
          name="swarm-steer-message"
          autocomplete="off"
          class="steer-input"
          bind:value={steerText}
          disabled={boardReadOnly || steering}
          placeholder={steerTarget === '__feature__'
            ? 'Submit a new parallel feature request to apex-swarmd…'
            : `Post directly to board for @${steerTarget}…`}
          aria-label="Steer swarm message"
        />
        <button type="submit" class="launch-btn" disabled={boardReadOnly || steering || !steerText.trim()}>
          {steering ? 'Sending…' : steerTarget === '__feature__' ? 'Submit' : 'Send'}
        </button>
      </form>
      {#if steerError}
        <div class="err-line steer-err" role="alert">{steerError}</div>
      {/if}
    </div>
  {:else if activeView === 'members'}
    <div class="members-view" role="tabpanel" aria-label="Swarm Members">
      <div class="board-controls">
        <div class="search-wrap">
          <svg class="search-icon" viewBox="0 0 16 16" width="13" height="13" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <circle cx="7" cy="7" r="4.5" />
            <path d="m10.5 10.5 3 3" />
          </svg>
          <input
            type="text"
            name="swarm-member-search"
            autocomplete="off"
            spellcheck="false"
            class="ctrl-input"
            bind:value={memberQuery}
            placeholder="Search members, model, role, branch, task…"
            aria-label="Search swarm members"
          />
        </div>
      </div>

      <div class="members-split">
        <div class="members-list">
          {#snippet memberRow(m: NormalizedSwarmMember)}
            {@const st = effectiveMemberState(m)}
            {@const tsk = memberTask(m)}
            {@const hBadge = swarmHarnessBadge(m.harness)}
            <article class="member-card" class:selected={inspectedMemberName === m.name}>
              <div class="member-card-top">
                <span class="member-dot state-{st}" aria-hidden="true"></span>
                <span class="member-name" translate="no">@{m.name}</span>
                <span class="role-pill tone-{swarmRoleTone(m.role)}">{swarmRoleLabel(m.role)}</span>
                {#if hBadge}
                  <span class="harness-badge" translate="no">{hBadge}</span>
                {/if}
                <span class="state-pill state-{st}" data-state={st}>{st}</span>
                {#if m.model}
                  <span class="meta model-meta truncate" title={m.model} translate="no">{m.model}</span>
                {/if}
                {#if m.tier}
                  <span class="ws-pill" translate="no">{m.tier}</span>
                {/if}
                {#if m.branch}
                  <span class="branch-pill truncate" title={m.worktreePath || m.branch} translate="no">
                    {m.branch}
                  </span>
                {/if}
                <span class="meta seq-meta push-right" translate="no">
                  {#if m.lastReadSeq !== undefined}read #{m.lastReadSeq}{/if}
                  {#if m.lastPostSeq !== undefined}{' · '}last #{m.lastPostSeq}{/if}
                </span>
              </div>
              {#if tsk}
                <div class="member-task">{tsk}</div>
              {/if}
              {#if m.worktreePath}
                <div class="member-wt truncate" title={m.worktreePath} translate="no">{formatDisplayPath(m.worktreePath, { cwd: primaryRepoPath, workspaceRoots: activeSwarm?.repoPaths })}</div>
              {/if}
              <div class="member-actions">
                <button
                  type="button"
                  class="ctrl-btn"
                  disabled={isRemote}
                  class:selected={inspectedMemberName === m.name}
                  onclick={() => void inspectMemberLog(m.name)}
                >
                  Inspect Log
                </button>
                <button type="button" class="ctrl-btn" onclick={() => filterBoardFor(m.name)}>
                  Filter Board
                </button>
                {#if !m.killed}
                  <button type="button" class="ctrl-btn" disabled={boardReadOnly} onclick={() => focusSteerFor(m.name)}>
                    @Message
                  </button>
                {/if}
              </div>
            </article>
          {/snippet}

          {#each apexRoleGroups as group (group.role)}
            <section class="member-group">
              <div class="section-head">
                <span class="section-title">{group.title}</span>
                <span class="section-count">{group.members.length}</span>
              </div>
              {#each group.members as m (m.name)}{@render memberRow(m)}{/each}
            </section>
          {/each}

          {#if killedMembers.length > 0}
            <section class="member-group">
              <button
                type="button"
                class="section-toggle"
                aria-expanded={showKilledMembers}
                onclick={() => (showKilledMembers = !showKilledMembers)}
              >
                <span class="section-toggle-left">
                  <svg
                    class="toggle-chevron"
                    class:expanded={showKilledMembers}
                    viewBox="0 0 16 16"
                    width="11"
                    height="11"
                    fill="none"
                    stroke="currentColor"
                    stroke-width="1.6"
                    stroke-linecap="round"
                    stroke-linejoin="round"
                    aria-hidden="true"
                  >
                    <path d="m6 4 4 4-4 4" />
                  </svg>
                  <span class="section-title">Retired</span>
                </span>
                <span class="section-count">{killedMembers.length}</span>
              </button>
              {#if showKilledMembers}
                {#each killedMembers as m (m.name)}{@render memberRow(m)}{/each}
              {/if}
            </section>
          {/if}

          {#if filteredMembers.length === 0}
            <div class="empty-inline">No members match the search query.</div>
          {/if}
        </div>

        {#if inspectedMemberName}
          <aside class="log-drawer" aria-label={`Transcript for @${inspectedMemberName}`}>
            <div class="detail-head">
              <div class="detail-head-left">
                <span class="section-title">Transcript</span>
                <span class="member-name" translate="no">@{inspectedMemberName}</span>
              </div>
              <button
                type="button"
                class="ctrl-btn"
                onclick={() => {
                  inspectedMemberName = '';
                  memberLogEntries = [];
                  memberLogError = null;
                }}
              >
                Close
              </button>
            </div>
            <div class="log-entries">
              {#if memberLogLoading}
                <div class="empty-inline">Loading transcript…</div>
              {:else if memberLogError}
                <div class="err-line" role="alert">{memberLogError}</div>
              {:else if memberLogEntries.length === 0}
                <div class="empty-inline">No transcript steps recorded yet.</div>
              {:else}
                {#each memberLogEntries as entry (entry.stepIndex)}
                  <article class="log-step">
                    <div class="log-step-head">
                      <span class="seq-badge" translate="no">#{entry.stepIndex}</span>
                      <span class="log-type">{entry.type}</span>
                      {#if entry.status}
                        <span class="kind-pill muted">{entry.status}</span>
                      {/if}
                      {#if entry.model}
                        <span class="meta model-meta truncate" translate="no">{entry.model}</span>
                      {/if}
                      {#if entry.createdAt}
                        <span class="meta time-meta push-right">{formatShortTime(entry.createdAt)}</span>
                      {/if}
                    </div>
                    {#if entry.toolNames && entry.toolNames.length > 0}
                      <div class="mention-row">
                        {#each entry.toolNames as tool (tool)}
                          <span class="tool-tag" translate="no">{tool}</span>
                        {/each}
                      </div>
                    {/if}
                    {#if entry.content}
                      <pre class="log-content">{entry.content}</pre>
                    {/if}
                  </article>
                {/each}
              {/if}
            </div>
          </aside>
        {/if}
      </div>
    </div>
  {:else}
    <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
    <div
      class="graph-view"
      role="tabpanel"
      tabindex="-1"
      aria-label="Radial Interaction Tree Graph and Replay"
      onkeydown={(e) => {
        if (e.key === 'Escape' && selectedGraphNode) {
          selectedGraphNode = '';
        }
      }}
    >
      <div class="replay-bar">
        <button
          type="button"
          class="ctrl-btn pill-toggle"
          class:selected={graphLive}
          onclick={() => {
            graphLive = true;
            replaySeq = fullMaxSeq;
          }}
        >
          <span class="follow-dot" class:on={graphLive} aria-hidden="true"></span>
          Live
        </button>
        <button
          type="button"
          class="ctrl-btn step-btn"
          disabled={fullMaxSeq === 0 || replaySeq <= 1}
          aria-label="Step back"
          onclick={() => {
            graphLive = false;
            replaySeq = Math.max(1, replaySeq - 1);
          }}
        >
          <svg viewBox="0 0 16 16" width="12" height="12" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="M10 3.5 5.5 8 10 12.5" />
          </svg>
        </button>
        <input
          type="range"
          class="replay-slider"
          min={fullMaxSeq > 0 ? 1 : 0}
          max={fullMaxSeq}
          disabled={fullMaxSeq === 0}
          value={graphLive ? fullMaxSeq : replaySeq}
          aria-label="Replay sequence position"
          oninput={(e) => {
            graphLive = false;
            replaySeq = Number((e.currentTarget as HTMLInputElement).value);
          }}
        />
        <button
          type="button"
          class="ctrl-btn step-btn"
          disabled={fullMaxSeq === 0 || replaySeq >= fullMaxSeq}
          aria-label="Step forward"
          onclick={() => {
            const next = Math.min(fullMaxSeq, replaySeq + 1);
            replaySeq = next;
            if (next >= fullMaxSeq) graphLive = true;
          }}
        >
          <svg viewBox="0 0 16 16" width="12" height="12" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="M6 3.5 10.5 8 6 12.5" />
          </svg>
        </button>
        <span class="replay-readout" translate="no">
          {graphLive ? `Live (#${fullMaxSeq})` : `#${replaySeq} / #${fullMaxSeq}`}
        </span>
        {#if expandableClusters.length > 0}
          <button
            type="button"
            class="ctrl-btn"
            class:selected={allClustersExpanded}
            aria-pressed={allClustersExpanded}
            title={allClustersExpanded
              ? 'Collapse all expanded feature worker clusters'
              : `Expand workers for all ${expandableClusters.length} visible ${expandableClusters.length === 1 ? 'feature' : 'features'}`}
            onclick={toggleExpandAllClusters}
          >
            {allClustersExpanded ? 'Collapse all' : 'Expand all'}
          </button>
        {/if}
        {#if graph.hiddenFinishedFeatureCount > 0 || graph.hiddenKilledCount > 0 || hasFinishedFeatures || hasKilledNodes}
          <button
            type="button"
            class="ctrl-btn"
            class:selected={showFinishedGraph}
            aria-pressed={showFinishedGraph}
            title={finishedToggleTitle}
            onclick={() => (showFinishedGraph = !showFinishedGraph)}
          >
            {#if showFinishedGraph}
              Hide finished
            {:else}
              Show finished{hiddenGraphCount > 0 ? ` (${hiddenGraphCount})` : ''}
            {/if}
          </button>
        {/if}
        <div class="zoom-controls" role="group" aria-label="Graph zoom controls">
          <button
            type="button"
            class="ctrl-btn step-btn"
            disabled={graphZoom <= GRAPH_ZOOM_MIN}
            aria-label="Zoom out"
            title="Zoom out"
            onclick={() => adjustGraphZoom(-0.2)}
          >
            −
          </button>
          <button
            type="button"
            class="ctrl-btn zoom-fit-btn"
            class:selected={graphZoom === 1 && graphPanX === 0 && graphPanY === 0}
            title={`Reset zoom and pan to Fit (${Math.round(graphZoom * 100)}%)`}
            onclick={fitGraphView}
          >
            Fit
          </button>
          <button
            type="button"
            class="ctrl-btn step-btn"
            disabled={graphZoom >= GRAPH_ZOOM_MAX}
            aria-label="Zoom in"
            title="Zoom in"
            onclick={() => adjustGraphZoom(0.2)}
          >
            +
          </button>
          <span class="zoom-readout" translate="no">{Math.round(graphZoom * 100)}%</span>
        </div>
      </div>

      <!-- svelte-ignore a11y_click_events_have_key_events -->
      <!-- svelte-ignore a11y_no_static_element_interactions -->
      <div
        class="graph-canvas-wrap can-pan"
        class:dragging={draggingGraph}
        bind:this={graphCanvasEl}
        use:graphWheelZoom
        onpointerdown={handleGraphPointerDown}
        onpointermove={handleGraphPointerMove}
        onpointerup={handleGraphPointerUp}
        onpointercancel={handleGraphPointerCancel}
        onclick={(e) => {
          if (consumeGraphDragClick()) return;
          const t = e.target as Element | null;
          if (t === e.currentTarget || t?.classList?.contains('swarm-graph-svg')) {
            selectedGraphNode = '';
          }
        }}
      >
        {#if layout.nodes.length === 0}
          <div class="empty-inline">No members or posts to graph yet.</div>
        {:else}
          <svg
            class="swarm-graph-svg"
            viewBox={`${layout.viewBox.x} ${layout.viewBox.y} ${layout.viewBox.width} ${layout.viewBox.height}`}
            preserveAspectRatio="xMidYMid meet"
            role="img"
            aria-label="Expanding radial interaction-tree swarm graph"
          >
            <defs>
              <marker
                id={`${graphMarkerPrefix}-mention`}
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="6"
                markerHeight="6"
                orient="auto-start-reverse"
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="var(--accent)" />
              </marker>
              <marker
                id={`${graphMarkerPrefix}-delegation`}
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="5.5"
                markerHeight="5.5"
                orient="auto-start-reverse"
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="var(--fg-dim)" />
              </marker>
              <marker
                id={`${graphMarkerPrefix}-delegation-hi`}
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="5.5"
                markerHeight="5.5"
                orient="auto-start-reverse"
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="var(--accent)" />
              </marker>
              <marker
                id={`${graphMarkerPrefix}-merge-submit`}
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="6"
                markerHeight="6"
                orient="auto-start-reverse"
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="var(--ok)" />
              </marker>
              <marker
                id={`${graphMarkerPrefix}-merge-verdict`}
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="6"
                markerHeight="6"
                orient="auto-start-reverse"
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="var(--ok)" />
              </marker>
              <marker
                id={`${graphMarkerPrefix}-watchdog`}
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="6"
                markerHeight="6"
                orient="auto-start-reverse"
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="var(--warn)" />
              </marker>
            </defs>

            <!-- Concentric Ring Guides & Camera Transform -->
            <g
              class="graph-camera"
              transform={`translate(${graphPanX.toFixed(2)}, ${graphPanY.toFixed(2)}) scale(${graphZoom.toFixed(3)})`}
            >
            <g class="graph-rings" aria-hidden="true">
              {#each layout.rings as ring (ring.depth)}
                {#if ring.depth === 0}
                  <circle
                    cx="0"
                    cy="0"
                    r={ring.radius}
                    fill="var(--accent-subtle)"
                    fill-opacity="0.7"
                    stroke="var(--accent)"
                    stroke-opacity="0.34"
                    stroke-width="1.25"
                    stroke-dasharray="5 5"
                  />
                  <text
                    x="0"
                    y={-ring.radius - 7}
                    text-anchor="middle"
                    fill="var(--accent)"
                    fill-opacity="0.75"
                    font-size="9"
                    font-weight="700"
                    letter-spacing="0.08em"
                    font-family="var(--font-mono)"
                  >
                    {ring.label.toUpperCase()}
                  </text>
                {:else}
                  <circle
                    cx="0"
                    cy="0"
                    r={ring.radius}
                    fill="none"
                    stroke="var(--border)"
                    stroke-opacity="0.85"
                    stroke-width="1"
                    stroke-dasharray="3 6"
                  />
                  <text
                    x="0"
                    y={-ring.radius - 6}
                    text-anchor="middle"
                    fill="var(--fg-dim)"
                    font-size="9"
                    font-weight="600"
                    letter-spacing="0.08em"
                    font-family="var(--font-mono)"
                  >
                    {ring.label.toUpperCase()}
                  </text>
                {/if}
              {/each}
            </g>

            <!-- Directed Curved Edges -->
            <g class="graph-edges">
              {#each layout.edges as edge (`${edge.from}->${edge.to}`)}
                {@const fromNode = layout.nodeMap[edge.from]}
                {@const toNode = layout.nodeMap[edge.to]}
                {#if fromNode && toNode}
                  {@const edgeKey = `${edge.from}\u0000${edge.to}`}
                  {@const isHi = activeFocus !== '' && highlight.edges.has(edgeKey)}
                  {@const bidirectional = edgePairSet.has(`${edge.to}\u0000${edge.from}`)}
                  {@const geom = computeEdgeGeometry(fromNode, toNode, bidirectional)}
                  {@const dash = edgeStrokeDash(edge.kind)}
                  <g class="graph-edge" style={`opacity: ${edgeOpacity(edge, isHi)};`}>
                    <path
                      d={geom.d}
                      fill="none"
                      stroke={edgeStrokeColor(edge.kind, isHi)}
                      stroke-width={edgeStrokeWidth(edge, isHi)}
                      stroke-dasharray={dash}
                      marker-end={edgeMarkerUrl(edge.kind, isHi)}
                    />
                    {#if edge.mentionCount > 0}
                      <rect
                        x={geom.labelX - 10.5}
                        y={geom.labelY - 8}
                        width="21"
                        height="16"
                        rx="8"
                        fill="var(--bg-elevated)"
                        stroke={isHi ? 'var(--accent)' : 'var(--border)'}
                        stroke-width="1"
                      />
                      <text
                        x={geom.labelX}
                        y={geom.labelY + 3.2}
                        text-anchor="middle"
                        fill="var(--fg)"
                        font-size="9.5"
                        font-weight="600"
                        font-family="var(--font-mono)"
                      >
                        {edge.mentionCount}
                      </text>
                    {/if}
                  </g>
                {/if}
              {/each}
            </g>

            <!-- Radial Nodes -->
            <g class="graph-nodes">
              {#each layout.nodes as node (node.name)}
                {@const isSelected = selectedGraphNode === node.name}
                {@const isPathNode = activeFocus !== '' && highlight.pathNodes.has(node.name)}
                {@const subLabel = nodeSubLabel(node)}
                {@const cluster = node.cluster}
                {@const canToggleCluster = Boolean(cluster && cluster.visibleWorkerCount > 0)}
                {@const ringStroke = node.isCore ? coreNodeStroke(node) : stateDotColor(node.state)}
                {@const nodeAriaLabel = cluster
                  ? `@${node.name} (feature ${cluster.featureId || node.name}, ${node.state}, ${featureClusterSummary(cluster)}${canToggleCluster ? (cluster.expanded ? ', expanded' : ', collapsed') : ''})`
                  : `@${node.name} (${node.role}, ${node.state}, ${node.postCount} posts)`}
                <g
                  class="graph-node"
                  class:core={node.isCore}
                  class:feature-owner={Boolean(cluster)}
                  class:expanded={Boolean(cluster?.expanded)}
                  class:killed={node.killed}
                  class:selected={isSelected}
                  transform={`translate(${node.x.toFixed(1)}, ${node.y.toFixed(1)})`}
                  style={`opacity: ${nodeGeometryOpacity(node)};`}
                  tabindex="0"
                  role="button"
                  aria-expanded={canToggleCluster ? Boolean(cluster?.expanded) : undefined}
                  aria-label={nodeAriaLabel}
                  onmouseenter={() => (hoveredGraphNode = node.name)}
                  onmouseleave={() => {
                    if (hoveredGraphNode === node.name) hoveredGraphNode = '';
                  }}
                  onfocus={() => (hoveredGraphNode = node.name)}
                  onblur={() => {
                    if (hoveredGraphNode === node.name) hoveredGraphNode = '';
                  }}
                  onclick={(e) => {
                    e.stopPropagation();
                    if (consumeGraphDragClick()) return;
                    if (cluster && canToggleCluster) {
                      selectedGraphNode = node.name;
                      toggleFeatureCluster(node);
                    } else {
                      selectedGraphNode = selectedGraphNode === node.name ? '' : node.name;
                    }
                  }}
                  onkeydown={(e) => {
                    if (e.key === 'Enter' || e.key === ' ') {
                      e.preventDefault();
                      e.stopPropagation();
                      if (cluster && canToggleCluster) {
                        selectedGraphNode = node.name;
                        toggleFeatureCluster(node);
                      } else {
                        selectedGraphNode = selectedGraphNode === node.name ? '' : node.name;
                      }
                    } else if (e.key === 'ArrowRight' && cluster && canToggleCluster) {
                      e.preventDefault();
                      e.stopPropagation();
                      selectedGraphNode = node.name;
                      setFeatureExpanded(cluster.clusterKey, true);
                    } else if (e.key === 'ArrowLeft' && cluster && canToggleCluster) {
                      e.preventDefault();
                      e.stopPropagation();
                      selectedGraphNode = node.name;
                      setFeatureExpanded(cluster.clusterKey, false);
                    }
                  }}
                >
                  {#if isSelected || isPathNode}
                    <circle
                      r={node.isCore ? 34 : cluster ? 37 : 27}
                      fill="none"
                      stroke="var(--accent)"
                      stroke-opacity={isSelected ? '0.85' : '0.45'}
                      stroke-width={isSelected ? 2 : 1.3}
                    />
                  {/if}

                  {#if node.isCore}
                    <circle
                      r="30.5"
                      fill="none"
                      stroke={ringStroke}
                      stroke-opacity="0.35"
                      stroke-width="1.2"
                    />
                    <circle
                      r="26"
                      fill="var(--bg-surface)"
                      stroke={ringStroke}
                      stroke-width="2.25"
                    />
                    <circle cx="19" cy="-19" r="4.5" fill={stateDotColor(node.state)} stroke="var(--bg)" stroke-width="1.2" />
                    <text
                      y="3.5"
                      text-anchor="middle"
                      fill={ringStroke}
                      font-size="9.5"
                      font-weight="700"
                      letter-spacing="0.04em"
                      font-family="var(--font-mono)"
                    >
                      {coreRoleMonogram(node.coreRole)}
                    </text>
                    {#if node.postCount > 0}
                      {@const pBadgeW = Math.max(22, String(node.postCount).length * 6 + 14)}
                      <rect
                        x={21 - pBadgeW / 2}
                        y="11"
                        width={pBadgeW}
                        height="13.5"
                        rx="6.75"
                        fill="var(--bg-elevated)"
                        stroke="var(--border-strong)"
                        stroke-width="0.9"
                      />
                      <text
                        x="21"
                        y="20.5"
                        text-anchor="middle"
                        fill="var(--fg)"
                        font-size="8.5"
                        font-weight="600"
                        font-family="var(--font-mono)"
                      >
                        {node.postCount}p
                      </text>
                    {/if}
                    {#if node.coreRole === 'hardware-watchdog' && node.throttled}
                      <rect
                        x="-32"
                        y="-44"
                        width="64"
                        height="14.5"
                        rx="7.25"
                        fill="var(--warn-soft)"
                        stroke="var(--warn)"
                        stroke-width="1"
                      />
                      <text
                        y="-33.8"
                        text-anchor="middle"
                        fill="var(--warn)"
                        font-size="8"
                        font-weight="700"
                        letter-spacing="0.04em"
                        font-family="var(--font-mono)"
                      >
                        THROTTLED
                      </text>
                    {/if}
                    <text
                      class="graph-node-label"
                      y="41.5"
                      text-anchor="middle"
                      fill="var(--fg)"
                      font-size="11.5"
                      font-weight="600"
                    >
                      @{truncateSvgLabel(node.name, 20)}
                    </text>
                    {#if subLabel}
                      <text
                        class="graph-node-label"
                        y="53.5"
                        text-anchor="middle"
                        fill="var(--fg-dim)"
                        font-size="9"
                        font-family="var(--font-mono)"
                      >
                        {subLabel}
                      </text>
                    {/if}
                  {:else if cluster}
                    {@const shortFeatLabel = truncateSvgLabel(cluster.featureId || node.name, 9)}
                    {@const workerCountText = cluster.liveWorkerCount > 0
                      ? `${cluster.liveWorkerCount}w`
                      : cluster.totalWorkerCount > 0
                        ? `${cluster.totalWorkerCount}r`
                        : `${node.postCount}p`}
                    {@const summaryLine = featureClusterSummary(cluster)}
                    {#if (node.state === 'working' && !node.killed) || cluster.workingWorkerCount > 0}
                      <circle
                        class="node-pulse-ring"
                        r="32.5"
                        fill="none"
                        stroke="var(--ok)"
                        stroke-width="1.4"
                      />
                    {/if}
                    {#if cluster.expanded}
                      <circle
                        r="33"
                        fill="none"
                        stroke="var(--accent)"
                        stroke-opacity="0.7"
                        stroke-width="1.5"
                      />
                    {:else if canToggleCluster}
                      <circle
                        r="33"
                        fill="none"
                        stroke="var(--accent)"
                        stroke-opacity="0.48"
                        stroke-width="1.35"
                        stroke-dasharray="4 3"
                      />
                    {:else}
                      <circle
                        r="32"
                        fill="none"
                        stroke={ringStroke}
                        stroke-opacity="0.28"
                        stroke-width="1.1"
                      />
                    {/if}
                    <circle
                      r="28"
                      fill="var(--bg-surface)"
                      stroke={ringStroke}
                      stroke-width="2.15"
                      stroke-dasharray={node.killed || node.state === 'stopped' ? '4 3' : undefined}
                    />
                    <circle cx="20.5" cy="-20.5" r="4.2" fill={stateDotColor(node.state)} stroke="var(--bg)" stroke-width="1.2" />
                    <text
                      y="-1.5"
                      text-anchor="middle"
                      fill="var(--fg)"
                      font-size="9"
                      font-weight="700"
                      font-family="var(--font-mono)"
                    >
                      {shortFeatLabel}
                    </text>
                    <text
                      y="11"
                      text-anchor="middle"
                      fill={cluster.workingWorkerCount > 0 ? 'var(--ok)' : 'var(--fg-muted)'}
                      font-size="8.5"
                      font-weight="600"
                      font-family="var(--font-mono)"
                    >
                      {workerCountText}
                    </text>
                    {#if canToggleCluster}
                      {@const toggleText = cluster.expanded ? `−${cluster.visibleWorkerCount}` : `+${cluster.visibleWorkerCount}`}
                      {@const badgeW = Math.max(24, toggleText.length * 6.2 + 10)}
                      <rect
                        x={22 - badgeW / 2}
                        y="11.5"
                        width={badgeW}
                        height="15"
                        rx="7.5"
                        fill={cluster.expanded ? 'var(--accent)' : 'var(--bg-elevated)'}
                        stroke="var(--accent)"
                        stroke-width="1.1"
                      />
                      <text
                        x="22"
                        y="21.8"
                        text-anchor="middle"
                        fill={cluster.expanded ? 'var(--bg)' : 'var(--accent)'}
                        font-size="8.5"
                        font-weight="700"
                        font-family="var(--font-mono)"
                      >
                        {toggleText}
                      </text>
                    {/if}
                    <text
                      class="graph-node-label"
                      y="43"
                      text-anchor="middle"
                      fill="var(--fg)"
                      font-size="11"
                      font-weight="600"
                    >
                      @{truncateSvgLabel(node.name, 20)}
                    </text>
                    <text
                      class="graph-node-label"
                      y="55"
                      text-anchor="middle"
                      fill="var(--fg-dim)"
                      font-size="8.5"
                      font-family="var(--font-mono)"
                    >
                      {truncateSvgLabel(summaryLine, 24)}
                    </text>
                  {:else}
                    {#if node.state === 'working' && !node.killed}
                      <circle
                        class="node-pulse-ring"
                        r="24.5"
                        fill="none"
                        stroke="var(--ok)"
                        stroke-width="1.5"
                      />
                    {/if}
                    <circle
                      r="20"
                      fill="var(--bg-elevated)"
                      stroke={ringStroke}
                      stroke-width="1.8"
                      stroke-dasharray={node.killed || node.state === 'stopped' ? '4 3' : undefined}
                    />
                    <circle cx="14.5" cy="-14.5" r="3.8" fill={stateDotColor(node.state)} stroke="var(--bg)" stroke-width="1" />
                    <text
                      y="3.5"
                      text-anchor="middle"
                      fill="var(--fg)"
                      font-size="9.5"
                      font-weight="600"
                      font-family="var(--font-mono)"
                    >
                      {node.postCount}p
                    </text>
                    <text
                      class="graph-node-label"
                      y="34"
                      text-anchor="middle"
                      fill="var(--fg)"
                      font-size="11"
                      font-weight="500"
                    >
                      @{truncateSvgLabel(node.name, 18)}
                    </text>
                    {#if subLabel}
                      <text
                        class="graph-node-label"
                        y="45.5"
                        text-anchor="middle"
                        fill="var(--fg-dim)"
                        font-size="8.5"
                        font-family="var(--font-mono)"
                      >
                        {subLabel}
                      </text>
                    {/if}
                  {/if}
                </g>
              {/each}
            </g>
            </g>
          </svg>
        {/if}
      </div>

      {#if selectedGraphNodeObj}
        {@const node = selectedGraphNodeObj}
        {@const hBadge = swarmHarnessBadge(node.harness)}
        <aside class="graph-inspector" aria-label={`Node inspector for @${node.name}`}>
          <div class="inspector-top">
            <span class="member-dot state-{node.state}" aria-hidden="true"></span>
            <span class="member-name" translate="no">@{node.name}</span>
            <span class="role-pill tone-{swarmRoleTone(node.role)}">{swarmRoleLabel(node.role)}</span>
            {#if hBadge}
              <span class="harness-badge" translate="no">{hBadge}</span>
            {/if}
            <span class="state-pill compact state-{node.state}">{node.state}</span>
            {#if node.coreRole === 'hardware-watchdog' && node.throttled}
              <span class="throttle-pill">THROTTLED</span>
            {/if}
            <button
              type="button"
              class="ctrl-btn compact-ctrl push-right"
              onclick={() => (selectedGraphNode = '')}
            >
              Close
            </button>
          </div>

          <div class="inspector-meta">
            <span class="meta-chip" translate="no">depth {node.depth}</span>
            {#if node.parentName}
              <span class="meta-chip" translate="no">parent @{node.parentName}</span>
            {/if}
            {#if node.spawnedBy}
              <span class="meta-chip" translate="no">spawned by @{node.spawnedBy}</span>
            {/if}
            {#if node.cluster}
              {#if node.cluster.featureId}
                <span class="meta-chip" translate="no">{node.cluster.featureId}</span>
              {/if}
              {#if node.cluster.featureStatus}
                <span class="meta-chip">{node.cluster.featureStatus.replace(/_/g, ' ')}</span>
              {/if}
              <span class="meta-chip" translate="no">{node.cluster.liveWorkerCount} live</span>
              {#if node.cluster.workingWorkerCount > 0}
                <span class="meta-chip" translate="no">{node.cluster.workingWorkerCount} working</span>
              {/if}
              {#if node.cluster.waitingWorkerCount > 0}
                <span class="meta-chip" translate="no">{node.cluster.waitingWorkerCount} waiting</span>
              {/if}
              {#if node.cluster.stoppedWorkerCount > 0}
                <span class="meta-chip" translate="no">{node.cluster.stoppedWorkerCount} stopped</span>
              {/if}
              {#if node.cluster.retiredWorkerCount > 0}
                <span class="meta-chip" translate="no">{node.cluster.retiredWorkerCount} retired</span>
              {/if}
            {/if}
            {#if node.firstSeenSeq > 0}
              <span class="meta-chip" translate="no">first #{node.firstSeenSeq}</span>
            {/if}
            <span class="meta-chip" translate="no">{node.postCount} posts</span>
            <span class="meta-chip" translate="no">{node.mentionCount} mentions</span>
            {#if node.model}
              <span class="meta-chip" translate="no">{node.model}</span>
            {/if}
            {#if node.tier}
              <span class="meta-chip" translate="no">{node.tier}</span>
            {/if}
            {#if node.branch}
              <span class="branch-pill truncate" title={node.branch} translate="no">{node.branch}</span>
            {/if}
            {#if node.watchdogSummary}
              <span class="meta-chip warn-text" translate="no">{node.watchdogSummary}</span>
            {/if}
          </div>

          <div class="inspector-actions">
            {#if node.cluster}
              {#if node.cluster.visibleWorkerCount > 0}
                <button
                  type="button"
                  class="ctrl-btn"
                  class:selected={node.cluster.expanded}
                  aria-expanded={node.cluster.expanded}
                  onclick={() => toggleFeatureCluster(node)}
                >
                  {node.cluster.expanded
                    ? `Collapse workers (${node.cluster.visibleWorkerCount})`
                    : `Expand workers (${node.cluster.visibleWorkerCount})`}
                </button>
              {:else if node.cluster.retiredWorkerCount > 0 && !showFinishedGraph}
                <span class="meta">
                  All {node.cluster.retiredWorkerCount} {node.cluster.retiredWorkerCount === 1 ? 'worker is' : 'workers are'} retired — enable Show finished to expand
                </span>
              {/if}
            {/if}
            <button
              type="button"
              class="ctrl-btn"
              disabled={isRemote}
              onclick={() => {
                activeView = 'members';
                void inspectMemberLog(node.name);
              }}
            >
              Inspect Log
            </button>
            <button type="button" class="ctrl-btn" onclick={() => filterBoardFor(node.name)}>
              Filter Board
            </button>
            {#if !node.killed}
              <button type="button" class="ctrl-btn" disabled={boardReadOnly} onclick={() => focusSteerFor(node.name)}>
                @Message
              </button>
            {/if}
          </div>
        </aside>
      {/if}

      <footer class="graph-legend" aria-label="Graph legend">
        <div class="legend-group">
          <span class="legend-item"><span class="legend-line mention"></span>@mention</span>
          <span class="legend-item"><span class="legend-line delegation"></span>delegation</span>
          <span class="legend-item"><span class="legend-line merge"></span>merge</span>
          <span class="legend-item"><span class="legend-line watchdog"></span>watchdog</span>
        </div>
        <div class="legend-group">
          <span class="legend-item"><span class="member-dot small state-working"></span>working</span>
          <span class="legend-item"><span class="member-dot small state-waiting"></span>waiting</span>
          <span class="legend-item"><span class="member-dot small state-stopped"></span>stopped</span>
          <span class="legend-item"><span class="member-dot small state-killed"></span>retired</span>
        </div>
      </footer>
    </div>
    {/if}
    </div>
  {/if}
</div>

<style>
  .swarm-pane {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    flex-direction: column;
    background: var(--bg);
    color: var(--fg);
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', system-ui, sans-serif);
    font-size: 13px;
  }

  .swarm-header {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 9px 14px 0;
    background: var(--bg-elevated);
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    flex-shrink: 0;
    min-width: 0;
  }

  .header-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    flex-wrap: wrap;
    padding-bottom: 6px;
    min-width: 0;
  }

  .header-left,
  .header-actions {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .header-left {
    flex: 1 1 auto;
    overflow: hidden;
  }

  .header-actions {
    flex-shrink: 0;
    flex-wrap: wrap;
  }

  .brand-badge {
    width: 24px;
    height: 24px;
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
  }

  .header-title {
    font-size: 13.5px;
    font-weight: 600;
    color: var(--fg);
    min-width: 0;
  }

  .daemon-pill {
    display: inline-flex;
    align-items: center;
    font-size: 10.5px;
    font-weight: 600;
    padding: 2px 8px;
    border-radius: var(--radius-pill, 999px);
    flex-shrink: 0;
  }

  .daemon-pill.ok {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .daemon-pill.err {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .host-bar, .host-group {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 5px;
    min-width: 0;
    color: var(--fg-muted);
    font-size: 11px;
  }

  .host-bar { gap: 6px 14px; padding-bottom: 4px; }
  .host-group select, .host-group .hdr-btn { padding: 3px 7px; font-size: 11px; }
  .host-group .daemon-pill {
    max-width: 100%;
    overflow-wrap: anywhere;
    background: var(--bg-hover);
  }

  .host-group .host-label { color: var(--fg); }
  .host-group .host-ok { color: var(--ok); background: var(--ok-soft); }
  .host-group .host-warn, .sleep-note { color: var(--warn); background: var(--warn-soft); }
  .board-notice { color: var(--fg-muted); font-size: 12px; padding-bottom: 4px; }
  .sleep-note { padding: 6px 10px; border-radius: var(--radius-sm); font-size: 12px; }
  .wake-spinner {
    width: 10px;
    height: 10px;
    margin-right: 5px;
    border: 1.5px solid currentColor;
    border-top-color: transparent;
    border-radius: 50%;
    animation: swarm-spin 0.9s linear infinite;
  }

  .quota-warn-chip {
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-weight: 500;
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    flex-shrink: 0;
  }

  .live-pill {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 10.5px;
    font-weight: 600;
    padding: 2px 8px;
    border-radius: var(--radius-pill, 999px);
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
    flex-shrink: 0;
  }

  .live-dot {
    width: 6px;
    height: 6px;
    border-radius: var(--radius-pill, 999px);
    background: var(--ok);
    animation: swarm-pulse 1.8s var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)) infinite;
  }

  @keyframes swarm-pulse {
    0%,
    100% {
      opacity: 1;
    }
    50% {
      opacity: 0.4;
    }
  }

  .counter-group {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    flex-shrink: 0;
  }

  .counter {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-muted);
    font-variant-numeric: tabular-nums;
    flex-shrink: 0;
  }

  .counter-sep {
    color: var(--fg-dim);
    opacity: 0.65;
    flex-shrink: 0;
  }

  .hdr-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 5px;
    padding: 4px 10px;
    font-size: 12px;
    font-weight: 500;
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    color: var(--fg-muted);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .hdr-btn.danger {
    color: var(--err);
    border-color: color-mix(in srgb, var(--err) 35%, transparent);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .hdr-btn.icon-btn {
    width: 28px;
    height: 28px;
    padding: 0;
    background: transparent;
    border-color: transparent;
  }

  .swarm-zoom-body {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  .swarm-zoom-controls {
    display: inline-flex;
    align-items: center;
    gap: 2px;
    flex-shrink: 0;
  }

  .hdr-btn.zoom-step-btn {
    width: 24px;
    height: 24px;
    padding: 0;
    font-size: 13px;
    line-height: 1;
  }

  .hdr-btn.zoom-pct-btn {
    height: 24px;
    min-width: 40px;
    padding: 0 6px;
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-variant-numeric: tabular-nums;
  }

  .hdr-btn.zoom-pct-btn.modified {
    color: var(--accent);
    border-color: color-mix(in srgb, var(--accent) 35%, transparent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .hdr-btn.zoom-pct-btn.modified:hover:not(:disabled) {
    color: var(--accent);
    border-color: color-mix(in srgb, var(--accent) 55%, transparent);
    background: color-mix(in srgb, var(--accent) 18%, transparent);
  }

  .hdr-btn:hover:not(:disabled) {
    color: var(--fg);
    background: var(--bg-hover);
    border-color: var(--border);
  }

  .hdr-btn.danger:hover:not(:disabled) {
    color: var(--err);
    background: color-mix(in srgb, var(--err) 20%, transparent);
    border-color: var(--err);
  }

  .hdr-btn:disabled {
    opacity: 0.45;
    cursor: default;
  }

  .btn-icon {
    flex-shrink: 0;
  }

  .btn-icon.spinning {
    animation: swarm-spin 0.9s linear infinite;
  }

  @keyframes swarm-spin {
    from {
      transform: rotate(0deg);
    }
    to {
      transform: rotate(360deg);
    }
  }

  .view-tabs {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  .view-tab {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 6px 10px;
    font-size: 12px;
    font-weight: 500;
    background: transparent;
    color: var(--fg-muted);
    border: none;
    border-bottom: 2px solid transparent;
    border-radius: var(--radius-xs, 4px) var(--radius-xs, 4px) 0 0;
    cursor: pointer;
    touch-action: manipulation;
    transition:
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .view-tab:hover {
    color: var(--fg);
    background: var(--bg-hover);
  }

  .view-tab.active {
    color: var(--fg);
    border-bottom-color: var(--accent);
    font-weight: 600;
  }

  .tab-count {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-dim);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    padding: 0 6px;
    border-radius: var(--radius-pill, 999px);
    font-variant-numeric: tabular-nums;
  }

  .view-tab.active .tab-count {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .ctrl-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 5px;
    padding: 4px 10px;
    font-size: 11.5px;
    font-weight: 500;
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    color: var(--fg-muted);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .ctrl-btn.pill-toggle {
    border-radius: var(--radius-pill, 999px);
    padding: 4px 11px;
  }

  .ctrl-btn.step-btn {
    width: 28px;
    height: 28px;
    padding: 0;
  }

  .ctrl-btn.compact-ctrl {
    padding: 2px 8px;
    font-size: 11px;
  }

  .ctrl-btn:hover:not(:disabled) {
    color: var(--fg);
    background: var(--bg-hover);
    border-color: var(--border);
  }

  .ctrl-btn.selected {
    color: var(--accent);
    border-color: color-mix(in srgb, var(--accent) 35%, transparent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .ctrl-btn:disabled {
    opacity: 0.4;
    cursor: default;
  }

  .follow-dot {
    width: 6px;
    height: 6px;
    border-radius: var(--radius-pill, 999px);
    background: var(--fg-dim);
  }

  .follow-dot.on {
    background: var(--accent);
  }

  .search-wrap {
    flex: 1;
    min-width: 0;
    display: flex;
    align-items: center;
    gap: 7px;
    padding: 3px 9px;
    border-radius: var(--radius-sm, 6px);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg);
    transition:
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      box-shadow var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .search-wrap:focus-within {
    border-color: var(--accent);
    box-shadow: var(--ring, 0 0 0 2px color-mix(in srgb, var(--accent) 45%, transparent));
  }

  .search-icon {
    color: var(--fg-dim);
    flex-shrink: 0;
  }

  .ctrl-input {
    flex: 1;
    min-width: 0;
    padding: 2px 0;
    font: inherit;
    font-size: 12px;
    color: var(--fg);
    background: transparent;
    border: none;
  }

  .ctrl-input:focus,
  .ctrl-input:focus-visible {
    outline: 2px solid transparent;
    border-color: transparent;
    background: transparent;
    box-shadow: none;
  }

  .steer-input {
    flex: 1;
    min-width: 0;
    padding: 6px 10px;
    font: inherit;
    font-size: 12.5px;
    color: var(--fg);
    background: var(--bg);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    transition:
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      box-shadow var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .steer-input:focus-visible {
    outline: 2px solid transparent;
    border-color: var(--accent);
    box-shadow: var(--ring, 0 0 0 2px color-mix(in srgb, var(--accent) 45%, transparent));
  }

  .launch-btn {
    padding: 6px 14px;
    font-size: 12px;
    font-weight: 600;
    border-radius: var(--radius-sm, 6px);
    color: var(--accent-fg, #fff);
    background: var(--accent);
    border: 1px solid transparent;
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition: opacity var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .launch-btn:hover:not(:disabled) {
    opacity: 0.9;
  }

  .launch-btn:disabled {
    opacity: 0.4;
    cursor: default;
  }

  .hdr-btn:focus-visible,
  .view-tab:focus-visible,
  .ctrl-btn:focus-visible,
  .launch-btn:focus-visible,
  .seg-btn:focus-visible,
  .agent-rail-item:focus-visible,
  .mention-pill-btn:focus-visible,
  .hitl-row-head:focus-visible,
  .reply-btn:focus-visible,
  .member-link:focus-visible,
  .section-toggle:focus-visible,
  .replay-slider:focus-visible,
  .graph-node:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: -1px;
  }

  .err-line {
    font-size: 12px;
    color: var(--err);
    padding: 6px 10px;
    border-radius: var(--radius-sm, 6px);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
    margin-bottom: 6px;
  }

  .archive-notice {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    font-size: 12px;
    color: var(--ok);
    padding: 6px 10px;
    border-radius: var(--radius-sm, 6px);
    background: color-mix(in srgb, var(--ok) 12%, transparent);
    margin-bottom: 6px;
  }

  .steer-err {
    margin: 0 12px 8px;
  }

  .empty-root {
    flex: 1;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 28px;
  }

  .empty-card {
    max-width: 460px;
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-lg, 12px);
    background: var(--bg-elevated);
    padding: 24px 26px;
    text-align: center;
    box-shadow: var(--shadow-sm, 0 2px 8px rgba(0, 0, 0, 0.2));
  }

  .empty-title {
    font-size: 14.5px;
    font-weight: 600;
    margin-bottom: 8px;
    text-wrap: balance;
  }

  .empty-copy {
    margin: 0;
    font-size: 12.5px;
    color: var(--fg-muted);
    line-height: 1.55;
    text-wrap: pretty;
  }

  .empty-copy code {
    font-family: var(--font-mono);
    font-size: 11.5px;
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    padding: 1px 6px;
    border-radius: var(--radius-xs, 4px);
  }

  .empty-actions {
    margin-top: 14px;
    display: flex;
    justify-content: center;
  }

  .empty-inline {
    padding: 16px 14px;
    font-size: 12.5px;
    color: var(--fg-dim);
    text-align: center;
  }

  /* Overview Tab */
  .tab-scroll {
    flex: 1;
    min-height: 0;
    min-width: 0;
    overflow-y: auto;
    overscroll-behavior: contain;
    padding: 16px 18px;
    display: flex;
    flex-direction: column;
    gap: 16px;
  }

  .goal-card {
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-lg, 12px);
    background: var(--bg-elevated);
    padding: 14px 16px;
  }

  .goal-card-label {
    display: inline-block;
    font-size: 10.5px;
    font-weight: 600;
    letter-spacing: 0.03em;
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    padding: 2px 8px;
    border-radius: var(--radius-pill, 999px);
    margin-bottom: 6px;
  }

  .goal-card-title {
    margin: 0 0 4px;
    font-size: 15.5px;
    font-weight: 600;
    color: var(--fg);
    text-wrap: balance;
  }

  .goal-card-line {
    margin: 0;
    font-size: 12.5px;
    color: var(--fg-muted);
    line-height: 1.5;
    text-wrap: pretty;
  }

  /* Hardware Watchdog & Reflections Compact Hairline Strips */
  .watchdog-strip,
  .reflections-strip {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    flex-wrap: wrap;
    padding: 8px 12px;
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    background: var(--bg-elevated);
  }

  .watchdog-strip.throttled {
    border-color: color-mix(in srgb, var(--warn) 45%, transparent);
    background: color-mix(in srgb, var(--warn) 6%, var(--bg-elevated));
  }

  .watchdog-left,
  .reflections-left {
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
    min-width: 0;
  }

  .wd-metric {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-muted);
    font-variant-numeric: tabular-nums;
  }

  .throttle-pill {
    font-size: 11px;
    font-weight: 600;
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 14%, transparent));
    padding: 2px 8px;
    border-radius: var(--radius-pill, 999px);
  }

  .overview-section {
    display: flex;
    flex-direction: column;
    gap: 10px;
    min-width: 0;
  }

  .section-head,
  .section-toggle {
    display: flex;
    align-items: center;
    justify-content: space-between;
    border: none;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    padding: 0 0 6px;
    background: transparent;
    width: 100%;
    text-align: left;
  }

  .section-head-actions {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .section-toggle {
    cursor: pointer;
    touch-action: manipulation;
  }

  .section-toggle-left {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }

  .toggle-chevron {
    color: var(--fg-dim);
    transition: transform var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .toggle-chevron.expanded {
    transform: rotate(90deg);
  }

  .section-title {
    font-size: 12px;
    font-weight: 600;
    color: var(--fg-muted);
  }

  .section-count {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-dim);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    font-variant-numeric: tabular-nums;
  }

  .compact-list {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .hitl-list {
    display: flex;
    flex-direction: column;
    gap: 6px;
    min-width: 0;
  }

  .hitl-row {
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    background: var(--bg-elevated);
    overflow: hidden;
    min-width: 0;
    transition: border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .hitl-row.expanded {
    border-color: color-mix(in srgb, var(--accent) 38%, transparent);
  }

  .hitl-row-head {
    width: 100%;
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
    padding: 8px 11px;
    background: transparent;
    border: none;
    color: inherit;
    font: inherit;
    text-align: left;
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .hitl-row-head:hover {
    background: var(--bg-hover);
  }

  .hitl-toggle-label {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 11px;
    font-weight: 500;
    color: var(--fg-dim);
    flex-shrink: 0;
  }

  .hitl-row-head:hover .hitl-toggle-label,
  .hitl-row.expanded .hitl-toggle-label {
    color: var(--accent);
  }

  .hitl-row-preview {
    padding: 0 11px 9px;
    font-size: 12px;
    line-height: 1.45;
    color: var(--fg-muted);
    display: -webkit-box;
    -webkit-line-clamp: 2;
    line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
    word-break: break-word;
  }

  .hitl-row-body {
    margin: 0 10px 10px;
    padding: 9px 11px;
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    display: flex;
    flex-direction: column;
    gap: 6px;
    min-width: 0;
  }

  .hitl-row-summary {
    font-size: 12px;
    font-weight: 600;
    color: var(--fg);
    line-height: 1.45;
    padding-bottom: 5px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
  }

  .compact-row {
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    background: var(--bg-elevated);
    padding: 9px 12px;
    display: flex;
    flex-direction: column;
    gap: 4px;
    min-width: 0;
  }

  .compact-row-top {
    display: flex;
    align-items: center;
    gap: 7px;
    min-width: 0;
    flex-wrap: wrap;
  }

  .compact-row-summary {
    font-size: 12px;
    color: var(--fg-muted);
    line-height: 1.45;
  }

  .status-badge {
    font-family: var(--font-mono);
    font-size: 10px;
    font-weight: 600;
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    text-transform: lowercase;
    flex-shrink: 0;
  }

  .status-badge.tone-ok {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
  }

  .status-badge.tone-accent {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .status-badge.tone-err {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .status-badge.tone-muted {
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
  }

  .role-pill {
    font-size: 10px;
    font-weight: 600;
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    flex-shrink: 0;
  }

  .role-pill.tone-accent {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .role-pill.tone-ok {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
  }

  .role-pill.tone-warn {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .role-pill.tone-muted {
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
  }

  .harness-badge {
    font-family: var(--font-mono);
    font-size: 10px;
    font-weight: 600;
    color: var(--fg-muted);
    flex-shrink: 0;
  }

  .branch-pill {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-muted);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    padding: 0 6px;
    border-radius: var(--radius-xs, 4px);
    max-width: 200px;
  }

  .member-wt {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-dim);
  }

  .groups-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
    gap: 12px;
  }

  .group-card {
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-lg, 12px);
    background: var(--bg-elevated);
    padding: 14px;
    display: flex;
    flex-direction: column;
    gap: 10px;
    min-width: 0;
  }

  .group-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    min-width: 0;
  }

  .group-title {
    font-size: 13px;
    font-weight: 600;
    color: var(--fg);
    min-width: 0;
  }

  .group-goal {
    margin: 0;
    font-size: 12px;
    color: var(--fg-muted);
    line-height: 1.45;
  }

  .group-members {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .group-member-item {
    display: flex;
    flex-direction: column;
    gap: 2px;
    padding: 6px 8px;
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    min-width: 0;
  }

  .group-member-row {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    flex-wrap: wrap;
  }

  .group-member-task {
    font-size: 11.5px;
    color: var(--fg-muted);
    padding-left: 13px;
    line-height: 1.4;
  }

  .member-link {
    background: transparent;
    border: none;
    padding: 0;
    color: var(--accent);
    font-family: var(--font-mono);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
  }

  .member-link:hover {
    text-decoration: underline;
  }

  /* Refined Screenshot Timeline Strip */
  .shots-strip {
    display: flex;
    gap: 12px;
    overflow-x: auto;
    overscroll-behavior: contain;
    padding-bottom: 4px;
  }

  .shot-card {
    margin: 0;
    flex: 0 0 264px;
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-lg, 12px);
    background: var(--bg-elevated);
    padding: 8px;
    display: flex;
    flex-direction: column;
    gap: 8px;
    transition: border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .shot-card:hover {
    border-color: var(--border);
  }

  .shot-media {
    border-radius: var(--radius-md, 8px);
    overflow: hidden;
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-code);
  }

  .shot-img {
    display: block;
    width: 100%;
    height: 154px;
    object-fit: cover;
    background: var(--bg-code);
  }

  .shot-placeholder {
    height: 124px;
    padding: 10px;
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-dim);
    background: var(--bg-code);
    word-break: break-all;
  }

  .shot-cap {
    padding: 0 2px 2px;
    display: flex;
    flex-direction: column;
    gap: 4px;
    min-width: 0;
  }

  .shot-meta {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .shot-text {
    font-size: 12px;
    color: var(--fg-muted);
    line-height: 1.4;
  }

  /* Board View */
  .board-view,
  .members-view,
  .graph-view {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    flex-direction: column;
  }

  .board-controls {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    padding: 8px 14px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-elevated);
    flex-shrink: 0;
  }

  .segmented-toggle {
    display: inline-flex;
    align-items: center;
    padding: 2px;
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    flex-shrink: 0;
    gap: 1px;
  }

  .seg-btn {
    padding: 3px 9px;
    font-size: 11px;
    font-weight: 500;
    border: none;
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--fg-muted);
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .seg-btn:hover {
    color: var(--fg);
  }

  .seg-btn.active {
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    color: var(--accent);
    font-weight: 600;
  }

  .board-body {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    overflow: hidden;
  }

  .board-agent-rail {
    width: 214px;
    min-width: 176px;
    max-width: 240px;
    flex-shrink: 0;
    overflow-y: auto;
    overscroll-behavior: contain;
    display: flex;
    flex-direction: column;
    gap: 2px;
    padding: 8px;
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border-right: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
  }

  .agent-rail-item {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 6px;
    width: 100%;
    padding: 6px 8px;
    border: 1px solid transparent;
    border-radius: var(--radius-sm, 6px);
    background: transparent;
    color: var(--fg-muted);
    font: inherit;
    font-size: 12px;
    text-align: left;
    cursor: pointer;
    min-width: 0;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .agent-rail-item:hover {
    color: var(--fg);
    background: var(--bg-hover);
  }

  .agent-rail-item.selected {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    border-color: color-mix(in srgb, var(--accent) 32%, transparent);
    font-weight: 600;
  }

  .agent-rail-left {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 2px;
    min-width: 0;
    flex: 1 1 auto;
  }

  .agent-rail-top {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    width: 100%;
  }

  .agent-rail-name {
    font-family: var(--font-mono);
    font-size: 11.5px;
    min-width: 0;
  }

  .agent-rail-role {
    font-size: 9px;
    padding: 0 5px;
    margin-left: 12px;
  }

  .agent-rail-count {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--fg-dim);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    padding: 0 6px;
    border-radius: var(--radius-pill, 999px);
    font-variant-numeric: tabular-nums;
    flex-shrink: 0;
  }

  .agent-rail-item.selected .agent-rail-count {
    color: var(--accent);
    background: var(--accent-subtle);
  }

  .board-entries {
    flex: 1;
    min-height: 0;
    min-width: 0;
    overflow-y: auto;
    overflow-x: hidden;
    overscroll-behavior: contain;
    background: var(--bg);
    display: flex;
    flex-direction: column;
    padding: 12px 14px;
    gap: 10px;
  }

  .board-agent-summary {
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    background: var(--bg-elevated);
    padding: 10px 12px;
    display: flex;
    flex-direction: column;
    gap: 8px;
    flex-shrink: 0;
  }

  .agent-summary-top {
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
    min-width: 0;
  }

  .agent-summary-actions {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    flex-wrap: wrap;
  }

  .agent-summary-btns {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }

  .board-agent-section {
    display: flex;
    flex-direction: column;
    gap: 8px;
    min-width: 0;
  }

  .board-agent-section-head {
    position: sticky;
    top: -12px;
    z-index: 2;
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
    padding: 7px 10px;
    margin: 0 -2px;
    background: color-mix(in srgb, var(--bg-elevated) 92%, var(--bg));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-sm, 6px);
  }

  .board-agent-section-cards {
    display: flex;
    flex-direction: column;
    gap: 8px;
    padding-left: 8px;
    border-left: 2px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    min-width: 0;
  }

  .board-entry-card {
    width: 100%;
    min-width: 0;
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    background: var(--bg-elevated);
    padding: 10px 12px;
    display: flex;
    flex-direction: column;
    gap: 7px;
    transition: border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .board-entry-card:hover {
    border-color: var(--border);
  }

  .board-entry-card.selected {
    border-color: color-mix(in srgb, var(--accent) 42%, transparent);
    background: color-mix(in srgb, var(--accent) 4%, var(--bg-elevated));
  }

  .entry-card-head {
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
    min-width: 0;
    padding-bottom: 5px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
  }

  .entry-card-body {
    min-width: 0;
    font-size: 12.5px;
    line-height: 1.5;
    color: var(--fg);
  }

  .entry-card-foot {
    display: flex;
    align-items: center;
    gap: 5px;
    flex-wrap: wrap;
    padding-top: 2px;
  }

  .mention-pill-btn {
    font-family: var(--font-mono);
    font-size: 10.5px;
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    border: 1px solid transparent;
    cursor: pointer;
    touch-action: manipulation;
    transition: border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .mention-pill-btn:hover {
    border-color: color-mix(in srgb, var(--accent) 45%, transparent);
  }

  .reply-btn {
    padding: 1px 7px;
    font-size: 10.5px;
    font-weight: 500;
    line-height: 1.45;
    border-radius: var(--radius-pill, 999px);
    background: color-mix(in srgb, var(--bg-elevated) 70%, transparent);
    color: var(--fg-muted);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition:
      opacity var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .board-entry-card:not(.selected):not(:hover):not(:focus-within) .reply-btn {
    opacity: 0.65;
  }

  .reply-btn:hover {
    opacity: 1;
    color: var(--accent);
    border-color: color-mix(in srgb, var(--accent) 40%, transparent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .mention-row {
    display: flex;
    align-items: center;
    gap: 4px;
    flex-wrap: wrap;
    margin-top: 2px;
  }

  .tool-tag {
    font-family: var(--font-mono);
    font-size: 10.5px;
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
  }

  .detail-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 10px 14px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-elevated);
    flex-shrink: 0;
    min-width: 0;
  }

  .detail-head-left {
    display: flex;
    align-items: center;
    gap: 7px;
    min-width: 0;
    flex-wrap: wrap;
  }

  .steer-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 9px 14px;
    border-top: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-elevated);
    flex-shrink: 0;
  }

  /* Members View */
  .members-split {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    overflow: hidden;
  }

  .members-list {
    flex: 1;
    min-width: 0;
    overflow-y: auto;
    overscroll-behavior: contain;
    padding: 14px 16px;
    display: flex;
    flex-direction: column;
    gap: 18px;
  }

  .member-group {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .member-card {
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-lg, 12px);
    background: var(--bg-elevated);
    padding: 12px 14px;
    display: flex;
    flex-direction: column;
    gap: 8px;
    transition: border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .member-card.selected {
    border-color: color-mix(in srgb, var(--accent) 45%, transparent);
    box-shadow: var(--shadow-sm, 0 2px 8px rgba(0, 0, 0, 0.2));
  }

  .member-card-top {
    display: flex;
    align-items: center;
    gap: 7px;
    min-width: 0;
    flex-wrap: wrap;
  }

  .member-task {
    font-size: 12.5px;
    color: var(--fg-muted);
    line-height: 1.5;
  }

  .member-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }

  .log-drawer {
    width: min(44%, 460px);
    min-width: 280px;
    border-left: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    display: flex;
    flex-direction: column;
    background: var(--bg);
    min-height: 0;
  }

  .log-entries {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    overscroll-behavior: contain;
    padding: 10px 12px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .log-step {
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    background: var(--bg-elevated);
    padding: 9px 11px;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .log-step-head {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .log-type {
    font-size: 12px;
    font-weight: 600;
    color: var(--fg);
  }

  .log-content {
    margin: 0;
    font-family: var(--font-mono);
    font-size: 11.5px;
    line-height: 1.5;
    white-space: pre-wrap;
    word-break: break-word;
    color: var(--fg-muted);
    background: var(--bg-code);
    padding: 8px 10px;
    border-radius: var(--radius-sm, 6px);
    max-height: 220px;
    overflow-y: auto;
    overscroll-behavior: contain;
  }

  /* Radial Graph View */
  .replay-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    padding: 8px 14px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-elevated);
    flex-shrink: 0;
  }

  .replay-slider {
    flex: 1 1 140px;
    min-width: 110px;
    accent-color: var(--accent);
  }

  .replay-readout {
    font-family: var(--font-mono);
    font-size: 11.5px;
    color: var(--fg-muted);
    font-variant-numeric: tabular-nums;
    min-width: 78px;
    text-align: right;
    flex-shrink: 0;
  }

  .zoom-controls {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
  }

  .zoom-fit-btn {
    padding: 4px 8px;
    font-size: 11px;
  }

  .zoom-readout {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-dim);
    min-width: 36px;
    text-align: right;
    font-variant-numeric: tabular-nums;
  }

  .graph-canvas-wrap {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    overflow: hidden;
    overscroll-behavior: contain;
    touch-action: none;
    background-image: radial-gradient(
      color-mix(in srgb, var(--fg-dim) 22%, transparent) 1px,
      transparent 1px
    );
    background-size: 20px 20px;
  }

  .graph-canvas-wrap.can-pan {
    cursor: grab;
  }

  .graph-canvas-wrap.dragging {
    cursor: grabbing;
    user-select: none;
  }

  .graph-canvas-wrap.dragging .graph-node {
    cursor: grabbing;
  }

  .graph-canvas-wrap > .empty-inline {
    margin: auto;
  }

  .swarm-graph-svg {
    display: block;
    width: 100%;
    height: 100%;
    overflow: hidden;
  }

  .graph-edge {
    transition: opacity var(--dur-med, 180ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .graph-node {
    cursor: pointer;
    transition:
      transform var(--dur-med, 180ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      opacity var(--dur-med, 180ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .graph-node:focus-visible {
    outline: none;
  }

  .graph-node-label {
    paint-order: stroke;
    stroke: var(--bg);
    stroke-width: 3px;
    stroke-linejoin: round;
  }

  .node-pulse-ring {
    transform-origin: 0 0;
    animation: swarm-node-pulse 2.1s var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)) infinite;
  }

  @keyframes swarm-node-pulse {
    0% {
      opacity: 0.72;
      stroke-width: 1.8;
    }
    70% {
      opacity: 0.14;
      stroke-width: 3.4;
    }
    100% {
      opacity: 0.72;
      stroke-width: 1.8;
    }
  }

  .graph-inspector {
    border-top: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-elevated);
    padding: 10px 14px;
    display: flex;
    flex-direction: column;
    gap: 8px;
    flex-shrink: 0;
  }

  .inspector-top {
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
    min-width: 0;
  }

  .inspector-meta {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
    min-width: 0;
  }

  .meta-chip {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-muted);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    padding: 1px 7px;
    border-radius: var(--radius-xs, 4px);
    font-variant-numeric: tabular-nums;
  }

  .meta-chip.warn-text {
    color: var(--warn);
    border-color: color-mix(in srgb, var(--warn) 35%, transparent);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .inspector-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }

  .graph-legend {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    flex-wrap: wrap;
    padding: 6px 14px;
    border-top: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    flex-shrink: 0;
  }

  .legend-group {
    display: inline-flex;
    align-items: center;
    gap: 12px;
    flex-wrap: wrap;
  }

  .legend-item {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 10.5px;
    color: var(--fg-dim);
  }

  .legend-line {
    display: inline-block;
    width: 16px;
    height: 0;
    border-top: 2px solid var(--accent);
  }

  .legend-line.mention {
    border-top-color: var(--accent);
  }

  .legend-line.delegation {
    border-top-style: dashed;
    border-top-color: var(--fg-dim);
  }

  .legend-line.merge {
    border-top-color: var(--ok);
  }

  .legend-line.watchdog {
    border-top-style: dashed;
    border-top-color: var(--warn);
  }

  /* Shared Micro-Elements */
  .seq-badge {
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-weight: 600;
    color: var(--accent);
    font-variant-numeric: tabular-nums;
    flex-shrink: 0;
  }

  .member-name {
    font-family: var(--font-mono);
    font-size: 12px;
    font-weight: 600;
    color: var(--fg);
    min-width: 0;
    flex-shrink: 0;
  }

  .kind-pill,
  .ws-pill,
  .state-pill {
    font-size: 10.5px;
    font-weight: 500;
    padding: 1px 8px;
    border-radius: var(--radius-pill, 999px);
    flex-shrink: 0;
  }

  .state-pill.compact {
    font-size: 10px;
    padding: 0 6px;
  }

  .kind-pill {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .kind-pill.muted,
  .ws-pill {
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
  }

  .state-pill.state-working {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
  }

  .state-pill.state-waiting {
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
  }

  .state-pill.state-stopped {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .state-pill.state-killed {
    color: var(--fg-dim);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
  }

  .member-dot {
    width: 7px;
    height: 7px;
    border-radius: var(--radius-pill, 999px);
    flex-shrink: 0;
    background: var(--fg-dim);
  }

  .member-dot.small {
    width: 6px;
    height: 6px;
  }

  .member-dot.state-working {
    background: var(--ok);
  }

  .member-dot.state-waiting {
    background: var(--fg-muted);
  }

  .member-dot.state-stopped {
    background: var(--warn);
  }

  .member-dot.state-killed {
    background: var(--fg-dim);
  }

  .meta {
    color: var(--fg-dim);
    font-size: 11px;
    flex-shrink: 0;
  }

  .model-meta {
    font-family: var(--font-mono);
    font-size: 10.5px;
    min-width: 0;
    flex-shrink: 1;
  }

  .time-meta,
  .seq-meta {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    font-size: 10.5px;
  }

  .push-right {
    margin-left: auto;
  }

  .truncate {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  @media (max-width: 760px) {
    .board-body {
      flex-direction: column;
    }
    .board-agent-rail {
      width: 100%;
      max-width: none;
      min-width: 0;
      flex-direction: row;
      overflow-x: auto;
      overflow-y: hidden;
      border-right: none;
      border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
      padding: 6px 10px;
      gap: 6px;
    }
    .agent-rail-item {
      width: auto;
      flex-shrink: 0;
      padding: 4px 8px;
    }
    .agent-rail-left {
      flex-direction: row;
      align-items: center;
    }
    .agent-rail-role {
      display: none;
    }
    .board-agent-section-head {
      top: -12px;
    }
    .members-split {
      flex-direction: column;
    }
    .log-drawer {
      width: 100%;
      max-height: 45%;
      border-left: none;
      border-top: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .live-dot,
    .btn-icon.spinning,
    .node-pulse-ring {
      animation: none;
    }

    .hdr-btn,
    .view-tab,
    .ctrl-btn,
    .search-wrap,
    .steer-input,
    .launch-btn,
    .toggle-chevron,
    .shot-card,
    .seg-btn,
    .agent-rail-item,
    .board-entry-card,
    .mention-pill-btn,
    .hitl-row,
    .hitl-row-head,
    .reply-btn,
    .member-card,
    .graph-edge,
    .graph-node {
      transition: none;
    }
  }
</style>
