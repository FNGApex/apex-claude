<script lang="ts">
  import { getContext, tick } from 'svelte';
  import antigravityIcon from '../assets/icons/antigravity.svg';
  import ApexLogo from './ApexLogo.svelte';
  import ApexSelect, { type ApexSelectOption } from './ApexSelect.svelte';
  import { formatError, type BackendClient } from './backend';
  import {
    buildSwarmGraph,
    filterSwarmPosts,
    normalizeApexSwarm,
    normalizeUnifiedSwarm,
    swarmHarnessBadge,
    swarmRoleGroupTitle,
    swarmRoleLabel,
    swarmRoleTone,
    type NormalizedSwarmMember,
    type NormalizedSwarmSnapshot,
    type UnifiedSwarmSnapshot,
  } from './swarm';
  import type { ThreadsState } from './threads';
  import type {
    AgySwarmLogEntry,
    AgySwarmMemberState,
    AgySwarmSnapshot,
    ApexSwarmSnapshot,
    SwarmBoardPost,
    SwarmDaemonStatus,
    SwarmFeatureTask,
    SwarmHardwareSnapshot,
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
    agySwarms?: Record<string, AgySwarmSnapshot>;
    apexSwarms?: Record<string, ApexSwarmSnapshot>;
    watchdog?: SwarmHardwareSnapshot | null;
    usageSnapshot?: UsageSnapshot | null;
    daemonStatus?: SwarmDaemonStatus | null;
    rootThreadId?: string;
    onOpenThreadInPane: (paneId: string, threadId: string) => void;
    onSwarmSnapshot?: (snap: AgySwarmSnapshot) => void;
    onApexSwarmSnapshot?: (snap: ApexSwarmSnapshot) => void;
    onRunImproveCycle?: (repoPath?: string, swarmId?: string) => void;
  }

  let {
    paneId,
    client,
    threads,
    agySwarms = {},
    apexSwarms,
    watchdog,
    usageSnapshot,
    daemonStatus,
    rootThreadId = '',
    onOpenThreadInPane,
    onSwarmSnapshot,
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
    if (onRunImproveCycle) {
      onRunImproveCycle(repoPath, swarmId);
      return;
    }
    hostCtx?.onRunImproveCycle(repoPath, swarmId);
  }

  // --- Available swarms (unified: persistent apex-swarmd + native agy) ---

  let availableSwarms = $derived.by((): NormalizedSwarmSnapshot[] => {
    const list: NormalizedSwarmSnapshot[] = [];
    for (const apex of Object.values(effectiveApexSwarms)) {
      if (apex?.swarmId) {
        list.push(normalizeApexSwarm(apex));
      }
    }
    for (const agy of Object.values(agySwarms)) {
      if (agy?.exists) {
        list.push(normalizeUnifiedSwarm(agy));
      }
    }
    list.sort((a, b) => {
      if (a.live !== b.live) return a.live ? -1 : 1;
      const aTime = a.createdAt ? Date.parse(a.createdAt) : 0;
      const bTime = b.createdAt ? Date.parse(b.createdAt) : 0;
      if (aTime !== bTime && Number.isFinite(aTime) && Number.isFinite(bTime)) {
        return bTime - aTime;
      }
      if (a.kind !== b.kind) return a.kind === 'apex' ? -1 : 1;
      return b.postCount - a.postCount;
    });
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
    if (agySwarms[root]?.exists) {
      return `agy:${root}`;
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
  let confirmConclude = $state(false);
  let paneError = $state<string | null>(null);

  // Per-apex-swarm auxiliary data (HITL inbox + reflections stats)
  let hitlMessages = $state<SwarmHITLMessage[]>([]);
  let hitlBusy = $state(false);
  let reflectionStats = $state<SwarmReflectionStats | null>(null);
  let localWatchdog = $state<SwarmHardwareSnapshot | null>(null);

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

  let activeRawSwarm = $derived.by((): UnifiedSwarmSnapshot | null => {
    const sw = activeSwarm;
    if (!sw) return null;
    if (sw.kind === 'apex') {
      return effectiveApexSwarms[sw.swarmId] ?? null;
    }
    return agySwarms[sw.threadId] ?? null;
  });

  let isApex = $derived(activeSwarm?.kind === 'apex');
  let primaryRepoPath = $derived(activeSwarm?.repoPaths[0] ?? '');

  let effectiveWatchdog = $derived<SwarmHardwareSnapshot | null>(
    activeSwarm?.watchdog ?? localWatchdog ?? effectiveGlobalWatchdog ?? null,
  );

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
      const hasOverviewContent =
        snap.kind === 'apex' ||
        Boolean(snap.plan?.goal || (snap.plan?.threads && snap.plan.threads.length > 0));
      activeView = hasOverviewContent ? 'overview' : 'board';
      selectedPostSeq = null;
      inspectedMemberName = '';
      memberLogEntries = [];
      memberLogError = null;
      boardQuery = '';
      boardMember = '';
      boardChannel = '';
      confirmConclude = false;
      graphLive = true;
      steerTarget = snap.kind === 'apex' ? resolveApexOrchName(snap.members) : 'coordinator';
      replaySeq = snap.posts.reduce((m, p) => (p.seq > m ? p.seq : m), 0);
    }
  });

  // Hydrate HITL inbox, reflection stats, and watchdog telemetry for the active apex-swarmd swarm.
  $effect(() => {
    const sw = activeSwarm;
    if (!sw || sw.kind !== 'apex') {
      hitlMessages = [];
      reflectionStats = null;
      return;
    }
    const sid = sw.swarmId;
    const repo = sw.repoPaths[0] ?? '';
    let cancelled = false;
    void Promise.all([
      client.listSwarmHITL(sid, false).catch(() => [] as SwarmHITLMessage[]),
      client.getReflectionStats(repo).catch(() => null),
      sw.watchdog ? Promise.resolve(sw.watchdog) : client.getWatchdogStatus(repo).catch(() => null),
    ]).then(([hitl, stats, wd]) => {
      if (cancelled) return;
      hitlMessages = hitl;
      reflectionStats = stats;
      if (wd) localWatchdog = wd;
    });
    return () => {
      cancelled = true;
    };
  });

  let swarmSelectOptions = $derived<ApexSelectOption[]>(
    availableSwarms.map((s) => ({
      value: s.key,
      label: s.title || s.swarmId || s.threadId,
      detail: `${s.kind === 'apex' ? 'Cross-ACP' : 'AGY'} · ${s.live ? 'LIVE · ' : ''}${s.workingCount}w · #${s.postCount}`,
    })),
  );

  async function handleRefresh(): Promise<void> {
    const sw = activeSwarm;
    if (!sw || refreshing) return;
    refreshing = true;
    paneError = null;
    try {
      if (sw.kind === 'apex') {
        const repo = sw.repoPaths[0] ?? '';
        const [snap, hitl, stats, wd] = await Promise.all([
          client.getApexSwarm(sw.swarmId),
          client.listSwarmHITL(sw.swarmId, false).catch(() => [] as SwarmHITLMessage[]),
          client.getReflectionStats(repo).catch(() => null),
          client.getWatchdogStatus(repo).catch(() => null),
        ]);
        notifyApexSnapshot(snap);
        hitlMessages = hitl;
        if (stats) reflectionStats = stats;
        if (wd) localWatchdog = wd;
      } else {
        const snap = await client.getAgySwarm(sw.threadId);
        onSwarmSnapshot?.(snap);
      }
    } catch (err) {
      paneError = formatError(err);
    } finally {
      refreshing = false;
    }
  }

  async function handleReconnectDaemon(): Promise<void> {
    if (reconnecting) return;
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

  async function handleConcludeSwarm(): Promise<void> {
    const sw = activeSwarm;
    if (!sw || sw.kind !== 'apex' || concluding) return;
    concluding = true;
    paneError = null;
    try {
      await client.concludeSwarm(sw.swarmId, '');
      confirmConclude = false;
      const updated = await client.getApexSwarm(sw.swarmId).catch(() => null);
      if (updated) {
        notifyApexSnapshot(updated);
      }
    } catch (err) {
      paneError = formatError(err);
    } finally {
      concluding = false;
    }
  }

  async function handleAckHITL(): Promise<void> {
    const sw = activeSwarm;
    if (!sw || sw.kind !== 'apex' || hitlBusy || hitlMessages.length === 0) return;
    hitlBusy = true;
    paneError = null;
    try {
      const maxSeq = hitlMessages.reduce((m, item) => (item.seq > m ? item.seq : m), 0);
      await client.ackSwarmHITL(sw.swarmId, maxSeq);
      hitlMessages = [];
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

  function effectiveMemberState(m: NormalizedSwarmMember): AgySwarmMemberState {
    return m.killed ? 'killed' : m.state;
  }

  function formatShortTime(ts?: string): string {
    if (!ts) return '';
    const d = new Date(ts);
    if (Number.isNaN(d.getTime())) return '';
    return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  }

  function firstLinePreview(text: string): string {
    const line = text.replace(/\s+/g, ' ').trim();
    return line.length > 110 ? `${line.slice(0, 109)}…` : line;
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
      const role = m.role || (m.name === 'coordinator' ? 'coordinator' : 'worker');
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

  // --- Tab 2: Board ---

  let boardQuery = $state('');
  let boardMember = $state('');
  let boardChannel = $state('');
  let boardFollow = $state(true);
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

  let filteredPosts = $derived(
    filterSwarmPosts(activeSwarm?.posts ?? [], {
      query: boardQuery,
      member: boardMember,
      channel: boardChannel,
    }),
  );

  let selectedPost = $derived.by((): SwarmBoardPost | null => {
    if (filteredPosts.length === 0) return null;
    if (selectedPostSeq !== null) {
      const found = filteredPosts.find((p) => p.seq === selectedPostSeq);
      if (found) return found;
    }
    return filteredPosts[filteredPosts.length - 1];
  });

  let lastBoardPostCount = $state(0);
  $effect(() => {
    const count = filteredPosts.length;
    if (boardFollow && count > 0 && count !== lastBoardPostCount && activeView === 'board') {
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
  let steerTarget = $state('coordinator');
  let steerText = $state('');
  let steering = $state(false);
  let steerError = $state<string | null>(null);
  let steerInputEl = $state<HTMLInputElement | null>(null);

  let steerTargetOptions = $derived.by<ApexSelectOption[]>(() => {
    const sw = activeSwarm;
    if (!sw) return [];
    if (sw.kind === 'apex') {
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
    }
    const opts: ApexSelectOption[] = [{ value: 'coordinator', label: 'Coordinator' }];
    for (const m of sw.members) {
      if (!m.killed && m.name !== 'coordinator') {
        opts.push({ value: m.name, label: `@${m.name}` });
      }
    }
    return opts;
  });

  async function handleSteer(event: Event): Promise<void> {
    event.preventDefault();
    const sw = activeSwarm;
    const trimmed = steerText.trim();
    if (!sw || !trimmed || steering) return;
    steering = true;
    steerError = null;
    try {
      if (sw.kind === 'apex') {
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
      } else {
        const payload = steerTarget === 'coordinator' ? trimmed : `@${steerTarget} ${trimmed}`;
        await client.sendPrompt(sw.threadId, payload);
        steerText = '';
      }
    } catch (err) {
      steerError = formatError(err);
    } finally {
      steering = false;
    }
  }

  function focusSteerFor(target: string): void {
    activeView = 'board';
    if (isApex) {
      steerTarget = target || apexOrchName;
    } else {
      steerTarget = target && target !== 'coordinator' ? target : 'coordinator';
    }
    void tick().then(() => steerInputEl?.focus());
  }

  function filterBoardFor(memberName: string): void {
    boardMember = memberName;
    activeView = 'board';
  }

  // --- Tab 3: Members + Log Inspector ---

  let memberQuery = $state('');
  let showKilledMembers = $state(false);
  let inspectedMemberName = $state('');
  let memberLogEntries = $state<AgySwarmLogEntry[]>([]);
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
        m.workspaceMode ?? '',
      ]
        .join(' ')
        .toLowerCase()
        .includes(q),
    );
  });

  // AGY grouping (preserved 100%)
  let coordinatorMembers = $derived(
    filteredMembers.filter((m) => !m.killed && (m.role === 'coordinator' || m.name === 'coordinator')),
  );
  let workingMembers = $derived(
    filteredMembers.filter(
      (m) =>
        !m.killed &&
        m.role !== 'coordinator' &&
        m.name !== 'coordinator' &&
        m.state === 'working',
    ),
  );
  let standingByMembers = $derived(
    filteredMembers.filter(
      (m) =>
        !m.killed &&
        m.role !== 'coordinator' &&
        m.name !== 'coordinator' &&
        m.state !== 'working',
    ),
  );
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
    if (!sw) return;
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
      const entries =
        sw.kind === 'apex'
          ? await client.getSwarmMemberLog(sw.swarmId, memberName)
          : await client.getAgySwarmMemberLog(sw.threadId, memberName);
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

  // --- Tab 4: @mention Graph + Replay ---

  let graphLive = $state(true);
  let replaySeq = $state(0);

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

  let graph = $derived.by(() => {
    if (!activeRawSwarm) {
      return { nodes: [], edges: [], maxSeq: 0 };
    }
    return buildSwarmGraph(activeRawSwarm, graphLive ? undefined : replaySeq);
  });

  interface PositionedNode {
    name: string;
    role: string;
    state: AgySwarmMemberState;
    model: string;
    harness?: string;
    postCount: number;
    mentionCount: number;
    x: number;
    y: number;
  }

  const GRAPH_W = 760;
  const GRAPH_H = 440;
  const CENTER_X = GRAPH_W / 2;
  const CENTER_Y = GRAPH_H / 2;

  function isHubNode(name: string, role: string): boolean {
    return (
      name === 'coordinator' ||
      role === 'coordinator' ||
      role === 'swarm-orchestrator' ||
      name === 'swarm-orchestrator' ||
      name === 'swarm-orch'
    );
  }

  let positionedNodes = $derived.by<PositionedNode[]>(() => {
    const nodes = graph.nodes;
    if (nodes.length === 0) return [];
    if (nodes.length === 1) {
      return [{ ...nodes[0], x: CENTER_X, y: CENTER_Y }];
    }
    const coord = nodes.find((n) => isHubNode(n.name, n.role));
    const others = nodes.filter((n) => n !== coord);
    const out: PositionedNode[] = [];
    if (coord) {
      out.push({ ...coord, x: CENTER_X, y: CENTER_Y });
    }
    const rx = Math.min(275, Math.max(170, others.length * 42));
    const ry = Math.min(155, Math.max(115, others.length * 24));
    others.forEach((n, idx) => {
      const angle = (2 * Math.PI * idx) / others.length - Math.PI / 2;
      out.push({
        ...n,
        x: CENTER_X + rx * Math.cos(angle),
        y: CENTER_Y + ry * Math.sin(angle),
      });
    });
    return out;
  });

  let nodePosMap = $derived.by(() => {
    const map: Record<string, PositionedNode> = {};
    for (const n of positionedNodes) {
      map[n.name] = n;
    }
    return map;
  });

  function edgePath(from: PositionedNode, to: PositionedNode): {
    d: string;
    labelX: number;
    labelY: number;
  } {
    const dx = to.x - from.x;
    const dy = to.y - from.y;
    const dist = Math.hypot(dx, dy) || 1;
    const ux = dx / dist;
    const uy = dy / dist;
    const pad = 26;
    const x1 = from.x + ux * pad;
    const y1 = from.y + uy * pad;
    const x2 = to.x - ux * pad;
    const y2 = to.y - uy * pad;
    // Slight perpendicular offset so bidirectional arrows stay separated.
    const curve = Math.min(28, dist * 0.14);
    const cx = (x1 + x2) / 2 - uy * curve;
    const cy = (y1 + y2) / 2 + ux * curve;
    const labelX = 0.25 * x1 + 0.5 * cx + 0.25 * x2;
    const labelY = 0.25 * y1 + 0.5 * cy + 0.25 * y2;
    return {
      d: `M ${x1.toFixed(1)} ${y1.toFixed(1)} Q ${cx.toFixed(1)} ${cy.toFixed(1)} ${x2.toFixed(1)} ${y2.toFixed(1)}`,
      labelX,
      labelY,
    };
  }

  function stateDotColor(state: AgySwarmMemberState): string {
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
  aria-label={isApex ? 'Apex Persistent Swarm Board' : 'Antigravity Swarm Board'}
>
  <header class="swarm-header" data-slot="swarm-header">
    <div class="header-row">
      <div class="header-left">
        <span class="brand-badge" aria-hidden="true">
          {#if isApex}
            <ApexLogo variant="mark" accentCore={true} size={13} />
          {:else}
            <img
              src={antigravityIcon}
              alt=""
              class="brand-icon"
              width="14"
              height="14"
              draggable="false"
            />
          {/if}
        </span>
        <span class="header-title truncate">
          {activeSwarm ? activeSwarm.title : 'Swarm Board'}
        </span>

        {#if activeSwarm && isApex}
          {#if effectiveDaemonStatus === null || effectiveDaemonStatus.running}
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
        {:else if activeSwarm?.live}
          <span class="live-pill">
            <span class="live-dot" aria-hidden="true"></span>
            Live
          </span>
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
        {#if activeSwarm && isApex && activeSwarm.live}
          {#if confirmConclude}
            <button
              type="button"
              class="hdr-btn danger"
              disabled={concluding}
              onclick={() => void handleConcludeSwarm()}
            >
              {concluding ? 'Concluding…' : 'Confirm Conclude'}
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
              title="Explicitly conclude this elastic persistent swarm"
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

    {#if paneError}
      <div class="err-line" role="alert">{paneError}</div>
    {/if}
  </header>

  {#if !activeSwarm}
    <div class="empty-root">
      <div class="empty-card">
        <div class="empty-title">No swarm detected</div>
        <p class="empty-copy">
          Run <code translate="no">/swarm &lt;task&gt;</code> in any Claude, Codex, or Antigravity thread
          (or <code translate="no">/swarm --apex &lt;task&gt;</code> for a persistent cross-ACP swarm) to start one.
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
  {:else if activeView === 'overview'}
    <div class="tab-scroll overview-view" role="tabpanel" aria-label="Swarm Overview">
      <section class="goal-card">
        <span class="goal-card-label">{isApex ? 'Persistent Cross-ACP Swarm' : 'Goal'}</span>
        <h2 class="goal-card-title">
          {activeSwarm.plan?.goal?.title || activeSwarm.title || 'Swarm'}
        </h2>
        <p class="goal-card-line">
          {activeSwarm.plan?.goal?.line ||
            `${activeSwarm.members.length} members · ${activeSwarm.postCount} posts · ${activeSwarm.workingCount} working`}
        </p>
      </section>

      {#if isApex}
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
                    disabled={hitlBusy}
                    onclick={() => void handleAckHITL()}
                  >
                    {hitlBusy ? 'Acknowledging…' : 'Acknowledge All'}
                  </button>
                {/if}
              </div>
            </div>
            <div class="compact-list">
              {#each hitlMessages as msg (msg.seq)}
                <article class="compact-row">
                  <div class="compact-row-top">
                    <span class="seq-badge" translate="no">#{msg.seq}</span>
                    <span class="kind-pill" class:muted={msg.kind === 'update'}>{msg.kind.replace(/_/g, ' ')}</span>
                    <span class="member-name" translate="no">@{msg.from}</span>
                    {#if msg.featureId}
                      <span class="ws-pill" translate="no">{msg.featureId}</span>
                    {/if}
                    <span class="meta time-meta push-right">{formatShortTime(msg.createdAt)}</span>
                  </div>
                  <div class="compact-row-summary">{msg.summary}</div>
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
      {/if}

      <section class="overview-section">
        <div class="section-head">
          <span class="section-title">{isApex ? 'Active Topology' : 'Work Groups'}</span>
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
                      {#if isApex}
                        <span class="role-pill tone-{swarmRoleTone(m.role)}">{swarmRoleLabel(m.role)}</span>
                        {#if hBadge}
                          <span class="harness-badge" translate="no">{hBadge}</span>
                        {/if}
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

      <div class="member-chips" role="group" aria-label="Filter posts by member">
        <button
          type="button"
          class="chip"
          class:selected={boardMember === ''}
          onclick={() => (boardMember = '')}
        >
          All
        </button>
        {#each activeSwarm.members as m (m.name)}
          <button
            type="button"
            class="chip"
            class:selected={boardMember === m.name}
            onclick={() => (boardMember = boardMember === m.name ? '' : m.name)}
          >
            <span class="member-dot small state-{effectiveMemberState(m)}" aria-hidden="true"></span>
            <span translate="no">@{m.name}</span>
            {#if isApex && m.harness}
              <span class="chip-harness" translate="no">{swarmHarnessBadge(m.harness)}</span>
            {/if}
          </button>
        {/each}
      </div>

      <div class="board-split">
        <div class="posts-list" bind:this={postsListEl} role="list" aria-label="Board posts">
          {#if filteredPosts.length === 0}
            <div class="empty-inline">No posts match the current filter.</div>
          {:else}
            {#each filteredPosts as post (post.seq)}
              {@const isSel = selectedPost?.seq === post.seq}
              <button
                type="button"
                class="post-row"
                class:selected={isSel}
                data-state={isSel ? 'selected' : 'idle'}
                onclick={() => {
                  selectedPostSeq = post.seq;
                  boardFollow = false;
                }}
              >
                <div class="post-row-top">
                  <span class="seq-badge" translate="no">#{post.seq}</span>
                  <span class="member-name truncate" translate="no">@{post.agent}</span>
                  {#if post.kind === 'brief'}
                    <span class="kind-pill">brief</span>
                  {:else if post.kind}
                    <span class="kind-pill muted">{post.kind}</span>
                  {/if}
                  {#if post.channel}
                    <span class="meta" translate="no">#{post.channel}</span>
                  {/if}
                  {#if post.time}
                    <span class="meta time-meta push-right">{formatShortTime(post.time)}</span>
                  {/if}
                </div>
                <div class="post-row-preview truncate">{firstLinePreview(post.text)}</div>
                {#if post.mentions && post.mentions.length > 0}
                  <div class="mention-row">
                    {#each post.mentions as mention (mention)}
                      <span class="mention-tag" translate="no">@{mention.replace(/^@+/, '')}</span>
                    {/each}
                  </div>
                {/if}
              </button>
            {/each}
          {/if}
        </div>

        <div class="post-detail" aria-label="Selected message">
          {#if selectedPost}
            <div class="detail-head">
              <div class="detail-head-left">
                <span class="seq-badge" translate="no">#{selectedPost.seq}</span>
                <span class="member-name" translate="no">@{selectedPost.agent}</span>
                {#if selectedPost.kind}
                  <span class="kind-pill" class:muted={selectedPost.kind !== 'brief'}>
                    {selectedPost.kind}
                  </span>
                {/if}
                {#if selectedPost.channel}
                  <span class="meta" translate="no">#{selectedPost.channel}</span>
                {/if}
                {#if selectedPost.time}
                  <span class="meta time-meta">{formatShortTime(selectedPost.time)}</span>
                {/if}
              </div>
              <button
                type="button"
                class="ctrl-btn"
                onclick={() => focusSteerFor(selectedPost.agent)}
              >
                Reply to @{selectedPost.agent}
              </button>
            </div>
            {#if selectedPost.mentions && selectedPost.mentions.length > 0}
              <div class="detail-mentions">
                <span class="meta">Mentions</span>
                {#each selectedPost.mentions as mention (mention)}
                  <span class="mention-tag" translate="no">@{mention.replace(/^@+/, '')}</span>
                {/each}
              </div>
            {/if}
            <pre class="detail-body">{selectedPost.text}</pre>
          {:else}
            <div class="empty-inline">Select a post to inspect the full message.</div>
          {/if}
        </div>
      </div>

      <form class="steer-bar" onsubmit={handleSteer}>
        <ApexSelect
          bind:value={steerTarget}
          ariaLabel="Steer target"
          compact={true}
          disabled={steering}
          options={steerTargetOptions}
        />
        <input
          bind:this={steerInputEl}
          type="text"
          name="swarm-steer-message"
          autocomplete="off"
          class="steer-input"
          bind:value={steerText}
          disabled={steering}
          placeholder={isApex
            ? steerTarget === '__feature__'
              ? 'Submit a new parallel feature request to apex-swarmd…'
              : `Post directly to board for @${steerTarget}…`
            : steerTarget === 'coordinator'
              ? 'Send guidance to swarm coordinator…'
              : `Message @${steerTarget} via coordinator…`}
          aria-label="Steer swarm message"
        />
        <button type="submit" class="launch-btn" disabled={steering || !steerText.trim()}>
          {steering ? 'Sending…' : isApex && steerTarget === '__feature__' ? 'Submit' : 'Send'}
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
                {#if isApex}
                  <span class="role-pill tone-{swarmRoleTone(m.role)}">{swarmRoleLabel(m.role)}</span>
                  {#if hBadge}
                    <span class="harness-badge" translate="no">{hBadge}</span>
                  {/if}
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
                {:else if m.workspaceMode}
                  <span class="ws-pill">{m.workspaceMode}</span>
                {/if}
                <span class="meta seq-meta push-right" translate="no">
                  {#if m.lastReadSeq !== undefined}read #{m.lastReadSeq}{/if}
                  {#if m.lastPostSeq !== undefined}{' · '}last #{m.lastPostSeq}{/if}
                </span>
              </div>
              {#if tsk}
                <div class="member-task">{tsk}</div>
              {/if}
              {#if isApex && m.worktreePath}
                <div class="member-wt truncate" title={m.worktreePath} translate="no">{m.worktreePath}</div>
              {/if}
              <div class="member-actions">
                <button
                  type="button"
                  class="ctrl-btn"
                  class:selected={inspectedMemberName === m.name}
                  onclick={() => void inspectMemberLog(m.name)}
                >
                  Inspect Log
                </button>
                <button type="button" class="ctrl-btn" onclick={() => filterBoardFor(m.name)}>
                  Filter Board
                </button>
                {#if !m.killed}
                  <button type="button" class="ctrl-btn" onclick={() => focusSteerFor(m.name)}>
                    @Message
                  </button>
                {/if}
              </div>
            </article>
          {/snippet}

          {#if isApex}
            {#each apexRoleGroups as group (group.role)}
              <section class="member-group">
                <div class="section-head">
                  <span class="section-title">{group.title}</span>
                  <span class="section-count">{group.members.length}</span>
                </div>
                {#each group.members as m (m.name)}{@render memberRow(m)}{/each}
              </section>
            {/each}
          {:else}
            {#if coordinatorMembers.length > 0}
              <section class="member-group">
                <div class="section-head">
                  <span class="section-title">Coordinator</span>
                  <span class="section-count">{coordinatorMembers.length}</span>
                </div>
                {#each coordinatorMembers as m (m.name)}{@render memberRow(m)}{/each}
              </section>
            {/if}

            {#if workingMembers.length > 0}
              <section class="member-group">
                <div class="section-head">
                  <span class="section-title">Active</span>
                  <span class="section-count">{workingMembers.length}</span>
                </div>
                {#each workingMembers as m (m.name)}{@render memberRow(m)}{/each}
              </section>
            {/if}

            {#if standingByMembers.length > 0}
              <section class="member-group">
                <div class="section-head">
                  <span class="section-title">Standing By</span>
                  <span class="section-count">{standingByMembers.length}</span>
                </div>
                {#each standingByMembers as m (m.name)}{@render memberRow(m)}{/each}
              </section>
            {/if}
          {/if}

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
    <div class="graph-view" role="tabpanel" aria-label="Mention Graph and Replay">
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
      </div>

      <div class="graph-canvas-wrap">
        {#if positionedNodes.length === 0}
          <div class="empty-inline">No members or posts to graph yet.</div>
        {:else}
          <svg
            class="swarm-graph-svg"
            viewBox={`0 0 ${GRAPH_W} ${GRAPH_H}`}
            role="img"
            aria-label="Directed mention communication graph"
          >
            <defs>
              <marker
                id="swarm-arrow"
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="6"
                markerHeight="6"
                orient="auto-start-reverse"
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="var(--accent)" />
              </marker>
            </defs>

            {#each graph.edges as edge (`${edge.from}->${edge.to}`)}
              {@const fromNode = nodePosMap[edge.from]}
              {@const toNode = nodePosMap[edge.to]}
              {#if fromNode && toNode}
                {@const geom = edgePath(fromNode, toNode)}
                <g class="graph-edge">
                  <path
                    d={geom.d}
                    fill="none"
                    stroke="var(--accent)"
                    stroke-opacity="0.55"
                    stroke-width={Math.min(4, 1.2 + edge.count * 0.7)}
                    marker-end="url(#swarm-arrow)"
                  />
                  <rect
                    x={geom.labelX - 11}
                    y={geom.labelY - 8.5}
                    width="22"
                    height="17"
                    rx="8.5"
                    fill="var(--bg-elevated)"
                    stroke="var(--border)"
                    stroke-width="1"
                  />
                  <text
                    x={geom.labelX}
                    y={geom.labelY + 3.5}
                    text-anchor="middle"
                    fill="var(--fg)"
                    font-size="10"
                    font-family="var(--font-mono)"
                  >
                    {edge.count}
                  </text>
                </g>
              {/if}
            {/each}

            {#each positionedNodes as node (node.name)}
              {@const isHub = isHubNode(node.name, node.role)}
              <g class="graph-node" transform={`translate(${node.x.toFixed(1)}, ${node.y.toFixed(1)})`}>
                <circle
                  r={isHub ? 25 : 20}
                  fill="var(--bg-elevated)"
                  stroke={stateDotColor(node.state)}
                  stroke-width={isHub ? 2.25 : 1.75}
                />
                <circle
                  cx={isHub ? 17 : 14}
                  cy={isHub ? -17 : -14}
                  r="4"
                  fill={stateDotColor(node.state)}
                />
                <text
                  y="3.5"
                  text-anchor="middle"
                  fill="var(--fg)"
                  font-size="10"
                  font-weight="600"
                  font-family="var(--font-mono)"
                >
                  {node.postCount}p
                </text>
                <text
                  y={isHub ? 40 : 35}
                  text-anchor="middle"
                  fill="var(--fg)"
                  font-size="11.5"
                  font-weight={isHub ? '600' : '500'}
                >
                  @{node.name}
                </text>
              </g>
            {/each}
          </svg>
        {/if}
      </div>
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

  .brand-icon {
    display: block;
    object-fit: contain;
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
  .chip:focus-visible,
  .post-row:focus-visible,
  .member-link:focus-visible,
  .section-toggle:focus-visible,
  .replay-slider:focus-visible {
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

  .chip-harness {
    font-family: var(--font-mono);
    font-size: 9.5px;
    color: var(--fg-dim);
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
    padding: 8px 14px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-elevated);
    flex-shrink: 0;
  }

  .member-chips {
    display: flex;
    align-items: center;
    gap: 5px;
    padding: 7px 14px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    overflow-x: auto;
    overscroll-behavior: contain;
    flex-shrink: 0;
  }

  .chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 3px 10px;
    font-size: 11.5px;
    font-weight: 500;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg-elevated);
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

  .chip:hover {
    color: var(--fg);
    background: var(--bg-hover);
  }

  .chip.selected {
    color: var(--accent);
    border-color: color-mix(in srgb, var(--accent) 35%, transparent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .board-split {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: grid;
    grid-template-columns: minmax(250px, 40%) minmax(0, 1fr);
    overflow: hidden;
  }

  .posts-list {
    overflow-y: auto;
    overscroll-behavior: contain;
    border-right: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    display: flex;
    flex-direction: column;
    padding: 6px;
    gap: 4px;
    min-width: 0;
  }

  .post-row {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 9px 11px;
    border-radius: var(--radius-md, 8px);
    border: 1px solid transparent;
    background: transparent;
    color: var(--fg);
    text-align: left;
    cursor: pointer;
    min-width: 0;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .post-row:hover {
    background: var(--bg-hover);
  }

  .post-row.selected {
    background: var(--bg-surface, var(--bg-elevated));
    border-color: color-mix(in srgb, var(--accent) 32%, var(--border-subtle, var(--border)));
    box-shadow: var(--shadow-sm, 0 2px 8px rgba(0, 0, 0, 0.2));
  }

  .post-row-top {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .post-row-preview {
    font-size: 12.5px;
    color: var(--fg-muted);
    line-height: 1.4;
  }

  .mention-row {
    display: flex;
    align-items: center;
    gap: 4px;
    flex-wrap: wrap;
    margin-top: 2px;
  }

  .mention-tag,
  .tool-tag {
    font-family: var(--font-mono);
    font-size: 10.5px;
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .tool-tag {
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
  }

  .post-detail {
    display: flex;
    flex-direction: column;
    min-height: 0;
    min-width: 0;
    overflow: hidden;
    background: var(--bg);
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

  .detail-mentions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
    padding: 7px 14px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    flex-shrink: 0;
  }

  .detail-body {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    overscroll-behavior: contain;
    margin: 0;
    padding: 16px 18px;
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', system-ui, sans-serif);
    font-size: 13px;
    line-height: 1.62;
    white-space: pre-wrap;
    word-break: break-word;
    color: var(--fg);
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

  /* Graph View */
  .replay-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 8px 14px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-elevated);
    flex-shrink: 0;
  }

  .replay-slider {
    flex: 1;
    min-width: 120px;
    accent-color: var(--accent);
  }

  .replay-readout {
    font-family: var(--font-mono);
    font-size: 11.5px;
    color: var(--fg-muted);
    font-variant-numeric: tabular-nums;
    min-width: 88px;
    text-align: right;
    flex-shrink: 0;
  }

  .graph-canvas-wrap {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 16px;
    overflow: auto;
    overscroll-behavior: contain;
    background-image: radial-gradient(
      color-mix(in srgb, var(--fg-dim) 22%, transparent) 1px,
      transparent 1px
    );
    background-size: 20px 20px;
  }

  .swarm-graph-svg {
    width: 100%;
    height: 100%;
    max-width: 860px;
    max-height: 520px;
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
    .board-split {
      grid-template-columns: 1fr;
      grid-template-rows: 45% 55%;
    }
    .posts-list {
      border-right: none;
      border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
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
    .btn-icon.spinning {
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
    .chip,
    .post-row,
    .member-card {
      transition: none;
    }
  }
</style>
