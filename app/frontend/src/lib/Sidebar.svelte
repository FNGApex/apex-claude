<script lang="ts">
  import { harnessBadge } from './backend';
  import { copyText, openContextMenu, type ContextMenuItem } from './contextMenu';
  import { isActiveSandboxMode, sandboxModeLabel } from './env';
  import { subagentTabId, THREAD_DRAG_MIME } from './layout';
  import { formatEnvBadge } from './onboarding';
  import {
    clampLeftSidebarWidth,
    DEFAULT_LEFT_SIDEBAR_WIDTH,
    MAX_LEFT_SIDEBAR_WIDTH,
    MIN_LEFT_SIDEBAR_WIDTH,
  } from './prefs';
  import {
    extractNativeSubagents,
    nativeSubagentBadge,
    type NativeSubagentItem,
  } from './subagents';
  import {
    buildThreadTree,
    resolveWorkerRepoRoot,
    type ThreadsState,
    type ThreadTreeRow,
  } from './threads';
  import type { AgentInfo, AgySwarmSnapshot, WindowInfo, Workspace } from './types';

  interface Props {
    width?: number;
    onResizeWidth: (width: number) => void;
    onResizeWidthCommit?: (width: number) => void;
    onOpenSettings: () => void;
    workspaces: Workspace[];
    activeWorkspaceId: string;
    threads: ThreadsState;
    visibleThreadIds: ReadonlySet<string>;
    detachedWindows: ReadonlyMap<string, WindowInfo>;
    activeThreadId: string | null;
    activeTabId?: string | null;
    agySwarms?: Record<string, AgySwarmSnapshot>;
    agents: AgentInfo[];
    onFocusThread: (threadId: string) => void;
    onOpenNativeSubagent?: (parentThreadId: string, subagentId: string, label?: string) => void;
    onSplitOpenThread: (threadId: string) => void;
    onDetachThread: (threadId: string) => Promise<void>;
    onRedockThread: (threadId: string) => Promise<void>;
    onFocusDetachedThread: (threadId: string) => Promise<void>;
    onArchiveThread: (threadId: string) => Promise<void>;
    onUnarchiveThread: (threadId: string) => Promise<void>;
    onCloseThread: (threadId: string) => Promise<void>;
    onOpenWorkerDiff: (
      repoRoot: string,
      workerId: string,
      mode: 'active' | 'split',
      label?: string,
    ) => void;
  }

  let {
    width = DEFAULT_LEFT_SIDEBAR_WIDTH,
    onResizeWidth,
    onResizeWidthCommit,
    onOpenSettings,
    workspaces,
    activeWorkspaceId,
    threads,
    visibleThreadIds,
    detachedWindows,
    activeThreadId,
    activeTabId = null,
    agySwarms = {},
    agents,
    onFocusThread,
    onOpenNativeSubagent,
    onSplitOpenThread,
    onDetachThread,
    onRedockThread,
    onFocusDetachedThread,
    onArchiveThread,
    onUnarchiveThread,
    onCloseThread,
    onOpenWorkerDiff,
  }: Props = $props();

  const KEYBOARD_RESIZE_STEP = 12;

  let resizing = $state(false);
  let activeResizeCleanup: (() => void) | null = null;
  let clampedWidth = $derived(clampLeftSidebarWidth(width));

  $effect(() => {
    return () => {
      activeResizeCleanup?.();
      activeResizeCleanup = null;
    };
  });

  function handleResizerPointerDown(event: PointerEvent): void {
    if (event.button !== 0) return;
    event.preventDefault();
    activeResizeCleanup?.();

    const target = event.currentTarget as HTMLElement | null;
    const pointerId = event.pointerId;
    try {
      target?.setPointerCapture?.(pointerId);
    } catch {
      // Ignore environments without pointer capture support.
    }

    const startX = event.clientX;
    const startWidth = clampedWidth;
    let lastWidth = startWidth;
    resizing = true;

    const cleanup = (): void => {
      resizing = false;
      window.removeEventListener('pointermove', onPointerMove);
      window.removeEventListener('pointerup', onPointerEnd);
      window.removeEventListener('pointercancel', onPointerEnd);
      try {
        if (target?.hasPointerCapture?.(pointerId)) {
          target.releasePointerCapture(pointerId);
        }
      } catch {
        // Ignore release errors.
      }
      if (activeResizeCleanup === cleanup) {
        activeResizeCleanup = null;
      }
    };

    const onPointerMove = (moveEvent: PointerEvent): void => {
      const nextWidth = clampLeftSidebarWidth(startWidth + (moveEvent.clientX - startX));
      if (nextWidth !== lastWidth) {
        lastWidth = nextWidth;
        onResizeWidth(nextWidth);
      }
    };

    const onPointerEnd = (): void => {
      cleanup();
      if (lastWidth !== startWidth) {
        onResizeWidthCommit?.(lastWidth);
      }
    };

    activeResizeCleanup = cleanup;
    window.addEventListener('pointermove', onPointerMove);
    window.addEventListener('pointerup', onPointerEnd);
    window.addEventListener('pointercancel', onPointerEnd);
  }

  function handleResizerDblClick(): void {
    onResizeWidth(DEFAULT_LEFT_SIDEBAR_WIDTH);
    onResizeWidthCommit?.(DEFAULT_LEFT_SIDEBAR_WIDTH);
  }

  function handleResizerKeydown(event: KeyboardEvent): void {
    let nextWidth: number | null = null;
    if (event.key === 'ArrowLeft') {
      nextWidth = clampLeftSidebarWidth(clampedWidth - KEYBOARD_RESIZE_STEP);
    } else if (event.key === 'ArrowRight') {
      nextWidth = clampLeftSidebarWidth(clampedWidth + KEYBOARD_RESIZE_STEP);
    } else if (event.key === 'Home') {
      nextWidth = MIN_LEFT_SIDEBAR_WIDTH;
    } else if (event.key === 'End') {
      nextWidth = MAX_LEFT_SIDEBAR_WIDTH;
    }
    if (nextWidth === null) return;
    event.preventDefault();
    onResizeWidth(nextWidth);
    onResizeWidthCommit?.(nextWidth);
  }

  let workspaceById = $derived.by(() => {
    const map = new Map<string, Workspace>();
    for (const ws of workspaces) {
      map.set(ws.id, ws);
    }
    return map;
  });

  let showArchived = $state(false);

  let rosterThreads = $derived.by(() =>
    threads.order
      .map((id) => threads.byId[id])
      .filter((rec): rec is NonNullable<typeof rec> => Boolean(rec) && !rec.info.archived),
  );

  let archivedThreads = $derived.by(() =>
    threads.order
      .map((id) => threads.byId[id])
      .filter((rec): rec is NonNullable<typeof rec> => Boolean(rec) && Boolean(rec.info.archived)),
  );

  // Per-project collapsible thread groups (expanded by default).
  let collapsedThreadGroups = $state<Record<string, boolean>>({});

  function toggleThreadGroup(groupKey: string): void {
    collapsedThreadGroups = {
      ...collapsedThreadGroups,
      [groupKey]: !collapsedThreadGroups[groupKey],
    };
  }

  // Group child MCP subagents/workers under their root conversation so they appear as a single
  // clickable collapsed subagents row alongside harness-native subagents.
  let expandedSubagentGroups = $state<Record<string, boolean>>({});

  function toggleSubagentGroup(parentThreadId: string): void {
    expandedSubagentGroups = {
      ...expandedSubagentGroups,
      [parentThreadId]: !expandedSubagentGroups[parentThreadId],
    };
  }

  const SCRATCH_GROUP_KEY = '__scratch__';

  interface ProjectThreadGroup {
    key: string;
    label: string;
    workspaceId: string | null;
    isScratch: boolean;
    roots: ThreadTreeRow[];
    childrenByParent: Record<string, ThreadTreeRow[]>;
    nativeByParent: Record<string, NativeSubagentItem[]>;
  }

  function buildGroupedTree(records: typeof rosterThreads): {
    roots: ThreadTreeRow[];
    childrenByParent: Record<string, ThreadTreeRow[]>;
    nativeByParent: Record<string, NativeSubagentItem[]>;
  } {
    const rows = buildThreadTree(records);
    const roots: ThreadTreeRow[] = [];
    const childrenByParent: Record<string, ThreadTreeRow[]> = {};
    let currentRootId = '';
    for (const row of rows) {
      if (row.depth === 0) {
        currentRootId = row.record.info.threadId;
        roots.push(row);
      } else if (currentRootId) {
        if (!childrenByParent[currentRootId]) {
          childrenByParent[currentRootId] = [];
        }
        childrenByParent[currentRootId].push(row);
      }
    }
    const nativeByParent: Record<string, NativeSubagentItem[]> = {};
    for (const root of roots) {
      const tid = root.record.info.threadId;
      const native = extractNativeSubagents(root.record, agySwarms[tid] ?? null);
      if (native.length > 0) {
        nativeByParent[tid] = native;
      }
    }
    return { roots, childrenByParent, nativeByParent };
  }

  let projectThreadGroups = $derived.by((): ProjectThreadGroup[] => {
    if (rosterThreads.length === 0) return [];

    const byTid = new Map<string, (typeof rosterThreads)[number]>();
    for (const rec of rosterThreads) {
      byTid.set(rec.info.threadId, rec);
    }

    const resolveGroupKey = (rec: (typeof rosterThreads)[number]): string => {
      let cur: (typeof rosterThreads)[number] | undefined = rec;
      const seen = new Set<string>();
      while (cur) {
        if (cur.info.scratch) return SCRATCH_GROUP_KEY;
        if (cur.info.workspaceId) return cur.info.workspaceId;
        const pid = cur.info.parentThreadId;
        if (!pid || seen.has(pid)) break;
        seen.add(pid);
        cur = byTid.get(pid);
      }
      return SCRATCH_GROUP_KEY;
    };

    const buckets = new Map<string, typeof rosterThreads>();
    for (const rec of rosterThreads) {
      const key = resolveGroupKey(rec);
      const list = buckets.get(key);
      if (list) {
        list.push(rec);
      } else {
        buckets.set(key, [rec]);
      }
    }

    const groups: ProjectThreadGroup[] = [];
    const consumed = new Set<string>();

    // 1. Known workspaces in user-defined order.
    for (const ws of workspaces) {
      const recs = buckets.get(ws.id);
      if (!recs || recs.length === 0) continue;
      consumed.add(ws.id);
      const tree = buildGroupedTree(recs);
      groups.push({
        key: ws.id,
        label: ws.name,
        workspaceId: ws.id,
        isScratch: false,
        ...tree,
      });
    }

    // 2. Any remaining non-scratch workspaceIds not currently in `workspaces`.
    for (const [key, recs] of buckets.entries()) {
      if (key === SCRATCH_GROUP_KEY || consumed.has(key) || recs.length === 0) continue;
      consumed.add(key);
      const tree = buildGroupedTree(recs);
      groups.push({
        key,
        label: key,
        workspaceId: key,
        isScratch: false,
        ...tree,
      });
    }

    // 3. Projectless / unbound threads at the bottom.
    const scratchRecs = buckets.get(SCRATCH_GROUP_KEY);
    if (scratchRecs && scratchRecs.length > 0) {
      const tree = buildGroupedTree(scratchRecs);
      groups.push({
        key: SCRATCH_GROUP_KEY,
        label: 'Projectless',
        workspaceId: null,
        isScratch: true,
        ...tree,
      });
    }

    return groups;
  });

  let totalRootThreads = $derived(
    projectThreadGroups.reduce((sum, g) => sum + g.roots.length, 0),
  );

  function handleThreadDragStart(event: DragEvent, threadId: string): void {
    if (!event.dataTransfer) return;
    event.dataTransfer.setData(THREAD_DRAG_MIME, threadId);
    event.dataTransfer.setData('text/plain', threadId);
    event.dataTransfer.effectAllowed = 'move';
  }

  function handleThreadContextMenu(
    event: MouseEvent,
    tid: string,
    title: string,
    isDetached: boolean,
    workerId: string | undefined,
    workerRepoRoot: string | null,
    cwd?: string,
  ): void {
    const items: ContextMenuItem[] = [
      {
        label: isDetached ? 'Focus Floating Window' : 'Open in Active Pane',
        action: () => {
          if (isDetached) {
            void onFocusDetachedThread(tid);
          } else {
            onFocusThread(tid);
          }
        },
      },
    ];
    if (!isDetached) {
      items.push(
        {
          label: 'Open in Split Pane',
          action: () => onSplitOpenThread(tid),
        },
        {
          label: 'Pop Out to External Window',
          action: () => void onDetachThread(tid),
        },
      );
    } else {
      items.push({
        label: 'Re-dock to Main Window',
        action: () => void onRedockThread(tid),
      });
    }
    if (workerId && workerRepoRoot) {
      items.push({
        label: `Open Worker ${workerId} Diff`,
        action: () => onOpenWorkerDiff(workerRepoRoot, workerId, 'split', `w${workerId} ${title}`),
      });
    }
    items.push(
      { kind: 'separator' },
      ...(cwd
        ? [
            {
              label: 'Copy Folder Path',
              action: () => copyText(cwd),
            },
          ]
        : []),
      {
        label: 'Copy Thread ID',
        action: () => copyText(tid),
      },
      { kind: 'separator' },
      {
        label: 'Archive Thread',
        action: () => void onArchiveThread(tid),
      },
      {
        label: 'Delete Thread',
        danger: true,
        action: () => void onCloseThread(tid),
      },
    );
    openContextMenu(event, items);
  }

  function handleArchivedThreadContextMenu(event: MouseEvent, tid: string): void {
    openContextMenu(event, [
      {
        label: 'Restore Thread',
        action: () => void onUnarchiveThread(tid),
      },
      {
        label: 'Copy Thread ID',
        action: () => copyText(tid),
      },
      { kind: 'separator' },
      {
        label: 'Delete Thread',
        danger: true,
        action: () => void onCloseThread(tid),
      },
    ]);
  }
</script>

<div
  class="sidebar-shell"
  class:resizing
  style:width={`${clampedWidth}px`}
  data-slot="sidebar-shell"
  data-side="left"
  data-state={resizing ? 'resizing' : 'open'}
>
  <aside class="sidebar" data-slot="sidebar" aria-label="Threads sidebar">
    <div class="sidebar-top" data-slot="sidebar-header">
      <button
        type="button"
        class="sidebar-top-btn"
        title="Settings (Cmd/Ctrl+,)"
        onclick={onOpenSettings}
      >
        <svg viewBox="0 0 16 16" width="13" height="13" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <circle cx="8" cy="8" r="2.2" />
          <path d="M13.2 8a5.2 5.2 0 0 0-.08-.9l1.38-1.08-1.3-2.25-1.64.54a5.2 5.2 0 0 0-1.56-.9L9.65 1.7h-2.6l-.35 1.71a5.2 5.2 0 0 0-1.56.9l-1.64-.54-1.3 2.25L3.58 7.1a5.2 5.2 0 0 0 0 1.8L2.2 9.98l1.3 2.25 1.64-.54c.47.38 1 .69 1.56.9l.35 1.71h2.6l.35-1.71c.56-.21 1.09-.52 1.56-.9l1.64.54 1.3-2.25-1.38-1.08c.05-.3.08-.6.08-.9Z" />
        </svg>
        <span>Settings</span>
      </button>
    </div>

    <!-- LIVE THREAD ROSTER -->
    <section class="panel threads-panel" data-slot="sidebar-section">
      <div class="section-head">
        <span class="section-title">Threads</span>
        {#if totalRootThreads > 0}
          <span class="section-count">{totalRootThreads}</span>
        {/if}
      </div>

      {#if projectThreadGroups.length === 0}
        <div class="muted empty-hint">No threads yet — open a new pane or screen to start one</div>
      {:else}
        <div class="thread-groups">
          {#each projectThreadGroups as group (group.key)}
            {@const groupExpanded = !collapsedThreadGroups[group.key]}
            {@const isActiveProject = group.workspaceId !== null && group.workspaceId === activeWorkspaceId}
            <div
              class="thread-group"
              class:active-project={isActiveProject}
              data-slot="thread-project-group"
              data-state={groupExpanded ? 'open' : 'closed'}
            >
              <button
                type="button"
                class="thread-group-head"
                aria-expanded={groupExpanded}
                title={groupExpanded ? `Collapse ${group.label} threads` : `Expand ${group.label} threads`}
                onclick={() => toggleThreadGroup(group.key)}
              >
                <span class="tg-caret" aria-hidden="true">{groupExpanded ? '▾' : '▸'}</span>
                {#if isActiveProject}
                  <span class="tg-active-dot" aria-hidden="true"></span>
                {/if}
                <span class="tg-name truncate">{group.label}</span>
                <span class="tg-count">{group.roots.length}</span>
              </button>

              {#if groupExpanded}
                <ul class="list thread-list">
                  {#each group.roots as row (row.record.info.threadId)}
                    {@const rec = row.record}
                    {@const tid = rec.info.threadId}
                    {@const mcpKids = group.childrenByParent[tid] ?? []}
                    {@const nativeKids = group.nativeByParent[tid] ?? []}
                    {@const totalSubagents = mcpKids.length + nativeKids.length}
                    {@const runningSubagents =
                      mcpKids.filter((c) => {
                        const st = c.record.session.runState;
                        return st === 'running' || st === 'starting' || st === 'waiting-permission';
                      }).length + nativeKids.filter((n) => n.status === 'running').length}
                    {@const hasActiveSubagent =
                      mcpKids.some((c) => c.record.info.threadId === activeThreadId) ||
                      nativeKids.some((n) => activeTabId === subagentTabId(tid, n.id))}
                    {@const hasUnreadSubagent = mcpKids.some(
                      (c) => (c.record.unreadA2A || c.record.unread) && !detachedWindows.has(c.record.info.threadId),
                    )}
                    {@const subagentsOpen = Boolean(expandedSubagentGroups[tid])}
                    {@const runState = rec.session.runState}
                    {@const isRecovering = Boolean(rec.session.recovering || rec.info.recovering)}
                    {@const crashCount = rec.session.crashCount || rec.info.crashCount || 0}
                    {@const dotState = isRecovering ? 'recovering' : runState}
                    {@const isVisible = visibleThreadIds.has(tid)}
                    {@const isActive = activeThreadId === tid}
                    {@const detachedWin = detachedWindows.get(tid) ?? null}
                    {@const isDetached = detachedWin !== null}
                    {@const wsObj = workspaceById.get(rec.info.workspaceId)}
                    {@const threadEnvBadge = formatEnvBadge(
                      rec.info.envTarget || (rec.info.scratch ? '' : wsObj?.envTarget),
                    )}
                    {@const threadSandboxMode = rec.info.sandboxMode || ''}
                    {@const threadSandboxBackend = rec.info.sandboxBackend || ''}
                    {@const threadSandboxActive = isActiveSandboxMode(threadSandboxMode)}
                    {@const workerId = rec.info.workerId}
                    {@const branch = rec.session.branch || rec.info.branch}
                    {@const workerRepoRoot = workerId ? resolveWorkerRepoRoot(rec.info, workspaces) : null}
                    {@const hasUnreadA2A = rec.unreadA2A && !isDetached}
                    {@const stateHint = isRecovering ? `recovering${crashCount > 0 ? ` #${crashCount}` : ''}` : runState}
                    <li
                      class="thread-item"
                      class:active={isActive}
                      class:visible={isVisible && !isActive}
                      class:detached={isDetached}
                      class:recovering={isRecovering}
                      class:child-row={row.depth > 0}
                      class:orphan-row={row.isOrphan}
                      class:unread-a2a={hasUnreadA2A}
                      data-slot="sidebar-row"
                      data-state={isActive ? 'active' : 'inactive'}
                      draggable={!isDetached}
                      ondragstart={(e) => {
                        if (!isDetached) handleThreadDragStart(e, tid);
                      }}
                      oncontextmenu={(e) =>
                        handleThreadContextMenu(
                          e,
                          tid,
                          rec.info.title,
                          isDetached,
                          workerId,
                          workerRepoRoot,
                          rec.session.cwd || rec.info.cwd,
                        )}
                    >
                      <button
                        type="button"
                        class="thread-main"
                        onclick={() => {
                          if (isDetached) {
                            void onFocusDetachedThread(tid);
                          } else {
                            onFocusThread(tid);
                          }
                        }}
                        title={isDetached
                          ? `${rec.info.title} [${rec.info.harness}] (${stateHint}) — detached in ${detachedWin.id}; click to focus floating window`
                          : `${rec.info.title} [${rec.info.harness}] (${stateHint})${workerId ? ` · worker ${workerId}` : ''}${branch ? ` (${branch})` : ''} — click to focus, drag onto pane to open/split`}
                      >
                        {#if row.depth > 0}
                          <span class="tree-prefix" aria-hidden="true">
                            {#each row.guides as guide, idx (idx)}<span class="tree-guide">{guide}</span>{/each}{row.connector}
                          </span>
                        {/if}
                        <span class="dot state-{dotState}" aria-hidden="true"></span>
                        <span class="thread-badge">{harnessBadge(rec.info.harness, agents)}</span>
                        <span class="thread-meta">
                          <span class="thread-title truncate">{rec.info.title}</span>
                          {#if workerId || row.isOrphan || threadEnvBadge || threadSandboxActive}
                            <span class="thread-sub-row">
                              {#if threadEnvBadge}
                                <span
                                  class="thread-env-chip"
                                  title={`Environment: ${rec.info.envSummary || wsObj?.envSummary || threadEnvBadge}`}
                                >
                                  {threadEnvBadge}
                                </span>
                              {/if}
                              {#if threadSandboxActive}
                                <span
                                  class="thread-sbx-chip"
                                  class:strict={threadSandboxMode === 'strict'}
                                  title={`OS Sandbox: ${sandboxModeLabel(threadSandboxMode)}${threadSandboxBackend ? ` (${threadSandboxBackend})` : ''}`}
                                >
                                  sbx
                                </span>
                              {/if}
                              {#if workerId}
                                <span class="worker-chip" title={`Worker ${workerId}`}>w{workerId}</span>
                              {/if}
                              {#if row.isOrphan}
                                <span class="orphan-chip" title="Parent thread closed or hidden">orphan</span>
                              {/if}
                              {#if workerId && branch}
                                <span class="thread-sub thread-sub-mono truncate" title={branch}>{branch}</span>
                              {/if}
                            </span>
                          {/if}
                        </span>
                        {#if isDetached}
                          <span
                            class="detached-badge"
                            title={`Detached in ${detachedWin.id} — click to focus`}
                            aria-label="Detached window"
                          >
                            ↗
                          </span>
                        {/if}
                        {#if hasUnreadA2A}
                          <span
                            class="a2a-pulse"
                            title={`${rec.unreadA2ACount || 1} unread A2A message${(rec.unreadA2ACount || 1) === 1 ? '' : 's'}`}
                            aria-label="Unread A2A message"
                          >
                            a2a{#if rec.unreadA2ACount > 1}·{rec.unreadA2ACount}{/if}
                          </span>
                        {/if}
                        {#if isRecovering}
                          <span
                            class="recovery-badge"
                            title={crashCount > 0
                              ? `Auto-recovering crashed agent (attempt ${crashCount})`
                              : 'Auto-recovering crashed agent'}
                            aria-label="Recovering"
                          >
                            ↻ rec{#if crashCount > 0}·{crashCount}{/if}
                          </span>
                        {/if}
                        {#if runState === 'waiting-permission'}
                          <span class="perm-flag" title="Waiting for permission" aria-label="Waiting for permission">!</span>
                        {/if}
                        {#if rec.unread && !isDetached && !hasUnreadA2A}
                          <span class="unread-dot" title="Unread activity" aria-label="Unread"></span>
                        {/if}
                      </button>

                      <div class="row-actions">
                        {#if workerId && workerRepoRoot}
                          <button
                            type="button"
                            class="icon-btn diff-btn"
                            title={`Open worker ${workerId} diff`}
                            aria-label={`Open diff for worker ${workerId}`}
                            onclick={() =>
                              onOpenWorkerDiff(
                                workerRepoRoot,
                                workerId,
                                'split',
                                `w${workerId} ${rec.info.title}`,
                              )}
                          >
                            ±
                          </button>
                        {/if}
                        {#if isDetached}
                          <button
                            type="button"
                            class="icon-btn redock"
                            title="Re-dock into active main pane"
                            aria-label={`Re-dock ${rec.info.title}`}
                            onclick={() => void onRedockThread(tid)}
                          >
                            ↙
                          </button>
                        {:else}
                          <button
                            type="button"
                            class="icon-btn"
                            title="Pop out / Detach into floating window"
                            aria-label={`Detach ${rec.info.title}`}
                            onclick={() => void onDetachThread(tid)}
                          >
                            ↗
                          </button>
                          <button
                            type="button"
                            class="icon-btn"
                            title="Open in split pane"
                            aria-label={`Split open ${rec.info.title}`}
                            onclick={() => onSplitOpenThread(tid)}
                          >
                            ◫
                          </button>
                        {/if}
                        <button
                          type="button"
                          class="icon-btn"
                          title="Archive thread (keep history)"
                          aria-label={`Archive ${rec.info.title}`}
                          onclick={() => void onArchiveThread(tid)}
                        >
                          ⊟
                        </button>
                        <button
                          type="button"
                          class="icon-btn danger"
                          title="Delete thread permanently"
                          aria-label={`Delete ${rec.info.title}`}
                          onclick={() => void onCloseThread(tid)}
                        >
                          ×
                        </button>
                      </div>
                    </li>

                    {#if totalSubagents > 0}
                      <li
                        class="subagent-group-row"
                        class:expanded={subagentsOpen}
                        class:has-active={hasActiveSubagent}
                      >
                        <button
                          type="button"
                          class="subagent-group-toggle"
                          aria-expanded={subagentsOpen}
                          title={`Toggle ${totalSubagents} ${totalSubagents === 1 ? 'subagent' : 'subagents'} under ${rec.info.title}`}
                          onclick={() => toggleSubagentGroup(tid)}
                        >
                          <span class="sa-caret" aria-hidden="true">{subagentsOpen ? '▾' : '▸'}</span>
                          {#if runningSubagents > 0}
                            <span class="dot state-running" aria-hidden="true"></span>
                          {/if}
                          <span class="sa-group-label">
                            Subagents <span class="sa-count">({totalSubagents})</span>
                          </span>
                          {#if runningSubagents > 0}
                            <span class="sa-group-running">{runningSubagents} running</span>
                          {/if}
                          {#if hasUnreadSubagent && !subagentsOpen}
                            <span class="unread-dot" title="Unread subagent activity" aria-label="Unread"></span>
                          {/if}
                        </button>
                      </li>

                      {#if subagentsOpen}
                        {#each mcpKids as childRow (childRow.record.info.threadId)}
                          {@const cRec = childRow.record}
                          {@const cTid = cRec.info.threadId}
                          {@const cRunState = cRec.session.runState}
                          {@const cRecovering = Boolean(cRec.session.recovering || cRec.info.recovering)}
                          {@const cDotState = cRecovering ? 'recovering' : cRunState}
                          {@const cVisible = visibleThreadIds.has(cTid)}
                          {@const cActive = activeThreadId === cTid}
                          {@const cDetachedWin = detachedWindows.get(cTid) ?? null}
                          {@const cDetached = cDetachedWin !== null}
                          {@const cWorkerId = cRec.info.workerId}
                          {@const cWorkerRepoRoot = cWorkerId ? resolveWorkerRepoRoot(cRec.info, workspaces) : null}
                          {@const cUnreadA2A = cRec.unreadA2A && !cDetached}
                          <li
                            class="thread-item child-row subagent-child-row"
                            class:active={cActive}
                            class:visible={cVisible && !cActive}
                            class:detached={cDetached}
                            class:recovering={cRecovering}
                            class:unread-a2a={cUnreadA2A}
                            data-slot="sidebar-row"
                            data-state={cActive ? 'active' : 'inactive'}
                            draggable={!cDetached}
                            ondragstart={(e) => {
                              if (!cDetached) handleThreadDragStart(e, cTid);
                            }}
                            oncontextmenu={(e) =>
                              handleThreadContextMenu(
                                e,
                                cTid,
                                cRec.info.title,
                                cDetached,
                                cWorkerId,
                                cWorkerRepoRoot,
                                cRec.session.cwd || cRec.info.cwd,
                              )}
                          >
                            <button
                              type="button"
                              class="thread-main"
                              onclick={() => {
                                if (cDetached) {
                                  void onFocusDetachedThread(cTid);
                                } else {
                                  onFocusThread(cTid);
                                }
                              }}
                              title={`${cRec.info.title} [${cRec.info.harness}] (${cRunState}) — click to open subagent thread`}
                            >
                              <span class="dot state-{cDotState}" aria-hidden="true"></span>
                              <span class="thread-badge">{harnessBadge(cRec.info.harness, agents)}</span>
                              <span class="thread-meta">
                                <span class="thread-title truncate">{cRec.info.title}</span>
                                <span class="thread-sub-row">
                                  {#if cWorkerId}
                                    <span class="worker-chip">w{cWorkerId}</span>
                                  {:else}
                                    <span class="subagent-chip">mcp</span>
                                  {/if}
                                </span>
                              </span>
                              {#if cUnreadA2A}
                                <span class="a2a-pulse" aria-label="Unread A2A">a2a</span>
                              {/if}
                              {#if cRec.unread && !cDetached && !cUnreadA2A}
                                <span class="unread-dot" aria-label="Unread"></span>
                              {/if}
                            </button>
                            <div class="row-actions">
                              {#if cWorkerId && cWorkerRepoRoot}
                                <button
                                  type="button"
                                  class="icon-btn diff-btn"
                                  title={`Open worker ${cWorkerId} diff`}
                                  aria-label={`Open diff for worker ${cWorkerId}`}
                                  onclick={() =>
                                    onOpenWorkerDiff(
                                      cWorkerRepoRoot,
                                      cWorkerId,
                                      'split',
                                      `w${cWorkerId} ${cRec.info.title}`,
                                    )}
                                >
                                  ±
                                </button>
                              {/if}
                              <button
                                type="button"
                                class="icon-btn"
                                title="Open in split pane"
                                aria-label={`Split open ${cRec.info.title}`}
                                onclick={() => onSplitOpenThread(cTid)}
                              >
                                ◫
                              </button>
                              <button
                                type="button"
                                class="icon-btn danger"
                                title="Close subagent thread"
                                aria-label={`Close ${cRec.info.title}`}
                                onclick={() => void onCloseThread(cTid)}
                              >
                                ×
                              </button>
                            </div>
                          </li>
                        {/each}

                        {#each nativeKids as native (native.id)}
                          {@const nTabId = subagentTabId(tid, native.id)}
                          {@const nActive = activeTabId === nTabId}
                          <li
                            class="thread-item child-row subagent-child-row native-subagent-row"
                            class:active={nActive}
                            data-slot="sidebar-row"
                            data-state={nActive ? 'active' : 'inactive'}
                          >
                            <button
                              type="button"
                              class="thread-main"
                              onclick={() => onOpenNativeSubagent?.(tid, native.id, native.title)}
                              title={`${native.title} [${nativeSubagentBadge(native.source)}] (${native.status}) — click to view live native subagent tab`}
                            >
                              <span
                                class="dot state-{native.status === 'running'
                                  ? 'running'
                                  : native.status === 'failed'
                                    ? 'error'
                                    : 'idle'}"
                                aria-hidden="true"
                              ></span>
                              <span class="thread-badge native-badge">{nativeSubagentBadge(native.source)}</span>
                              <span class="thread-meta">
                                <span class="thread-title truncate">{native.title}</span>
                                <span class="thread-sub-row">
                                  <span class="subagent-chip native-chip">{native.status}</span>
                                  {#if native.model}
                                    <span class="thread-sub thread-sub-mono truncate">{native.model}</span>
                                  {/if}
                                </span>
                              </span>
                            </button>
                          </li>
                        {/each}
                      {/if}
                    {/if}
                  {/each}
                </ul>
              {/if}
            </div>
          {/each}
        </div>
      {/if}

      {#if archivedThreads.length > 0}
        <div class="archived-group">
          <button
            type="button"
            class="archived-toggle"
            aria-expanded={showArchived}
            title="Archived threads are stored compressed for 6 months and self-pruned automatically"
            onclick={() => (showArchived = !showArchived)}
          >
            <span>{showArchived ? '▾' : '▸'} Archived <span class="sa-count">({archivedThreads.length} · 6 mo)</span></span>
          </button>
          {#if showArchived}
            <ul class="archived-list">
              {#each archivedThreads as rec (rec.info.threadId)}
                {@const tid = rec.info.threadId}
                {@const archivedWsName = rec.info.workspaceId
                  ? workspaceById.get(rec.info.workspaceId)?.name ?? rec.info.workspaceId
                  : ''}
                <li
                  class="archived-row"
                  oncontextmenu={(e) => handleArchivedThreadContextMenu(e, tid)}
                >
                  <button
                    type="button"
                    class="thread-main"
                    title={`Restore archived thread ${rec.info.title}`}
                    onclick={() => void onUnarchiveThread(tid)}
                  >
                    <span class="dot state-stopped" aria-hidden="true"></span>
                    <span class="thread-badge">{harnessBadge(rec.info.harness, agents)}</span>
                    <span class="thread-meta">
                      <span class="thread-title truncate">{rec.info.title}</span>
                      {#if rec.info.scratch || archivedWsName}
                        <span class="thread-sub-row">
                          {#if rec.info.scratch}
                            <span class="scratch-chip">projectless</span>
                          {:else if archivedWsName}
                            <span class="thread-sub truncate">{archivedWsName}</span>
                          {/if}
                        </span>
                      {/if}
                    </span>
                  </button>
                  <div class="row-actions">
                    <button
                      type="button"
                      class="icon-btn"
                      title="Restore thread to active list"
                      aria-label={`Restore ${rec.info.title}`}
                      onclick={() => void onUnarchiveThread(tid)}
                    >
                      ↺
                    </button>
                    <button
                      type="button"
                      class="icon-btn danger"
                      title="Delete thread permanently"
                      aria-label={`Delete ${rec.info.title}`}
                      onclick={() => void onCloseThread(tid)}
                    >
                      ×
                    </button>
                  </div>
                </li>
              {/each}
            </ul>
          {/if}
        </div>
      {/if}
    </section>
  </aside>

  <!-- svelte-ignore a11y_no_noninteractive_element_interactions, a11y_no_noninteractive_tabindex -->
  <div
    class="sidebar-resizer"
    class:active={resizing}
    role="separator"
    aria-orientation="vertical"
    aria-label="Resize sidebar"
    aria-valuemin={MIN_LEFT_SIDEBAR_WIDTH}
    aria-valuemax={MAX_LEFT_SIDEBAR_WIDTH}
    aria-valuenow={clampedWidth}
    tabindex="0"
    title="Drag to resize sidebar · Double-click to reset"
    onpointerdown={handleResizerPointerDown}
    ondblclick={handleResizerDblClick}
    onkeydown={handleResizerKeydown}
  ></div>
</div>

<style>
  .sidebar-shell {
    position: relative;
    flex: 0 0 auto;
    height: 100%;
    min-height: 0;
    overflow: visible;
    z-index: 20;
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', system-ui, sans-serif);
    transition: width 140ms var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .sidebar-shell.resizing {
    transition: none;
    user-select: none;
  }

  .sidebar {
    width: 100%;
    height: 100%;
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border-right: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    overflow-y: auto;
    overflow-x: hidden;
    overscroll-behavior: contain;
    padding: 10px 8px;
    display: flex;
    flex-direction: column;
    gap: 10px;
    min-height: 0;
  }

  .sidebar-resizer {
    position: absolute;
    top: 0;
    bottom: 0;
    right: -3px;
    width: 6px;
    cursor: col-resize;
    z-index: 25;
    touch-action: none;
    background: transparent;
  }

  .sidebar-resizer::after {
    content: '';
    position: absolute;
    top: 0;
    bottom: 0;
    left: 50%;
    width: 2px;
    transform: translateX(-50%);
    background: transparent;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .sidebar-resizer:hover::after,
  .sidebar-resizer:focus-visible::after,
  .sidebar-resizer.active::after {
    background: var(--accent);
  }

  .sidebar-resizer:focus-visible {
    outline: none;
  }

  .sidebar-top {
    display: flex;
    align-items: center;
    justify-content: flex-start;
    gap: 6px;
    padding: 0 2px 8px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    flex-shrink: 0;
  }

  .sidebar-top-btn {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    font-weight: 500;
    padding: 4px 8px;
    border-radius: var(--radius-sm, 6px);
    color: var(--fg-muted);
    background: transparent;
    border: 1px solid transparent;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .sidebar-top-btn:hover {
    color: var(--fg);
    border-color: transparent;
    background: var(--bg-hover);
  }

  .panel {
    display: flex;
    flex-direction: column;
    gap: 6px;
    min-width: 0;
  }

  .threads-panel {
    flex: 1 1 auto;
    min-height: 0;
  }

  .section-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 6px;
    padding: 2px 6px;
    min-height: 24px;
    color: var(--fg-muted);
    font-size: 11.5px;
    font-weight: 500;
    letter-spacing: 0.01em;
    flex-shrink: 0;
  }

  .section-title {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .section-count {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    font-size: 10.5px;
    color: var(--fg-dim);
    padding: 0 4px;
    flex-shrink: 0;
  }

  .thread-groups {
    display: flex;
    flex-direction: column;
    gap: 8px;
    overflow-y: auto;
    min-height: 0;
    flex: 1 1 auto;
  }

  .thread-group {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }

  .thread-group-head {
    display: flex;
    align-items: center;
    gap: 5px;
    width: 100%;
    padding: 3px 6px;
    border: none;
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--fg-muted);
    font-size: 11px;
    font-weight: 500;
    text-align: left;
    min-width: 0;
    cursor: pointer;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .thread-group-head:hover {
    background: var(--bg-hover);
    color: var(--fg);
  }

  .thread-group.active-project .thread-group-head {
    color: var(--fg);
  }

  .tg-caret {
    color: var(--fg-dim);
    width: 9px;
    text-align: center;
    flex-shrink: 0;
  }

  .tg-active-dot {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    background: var(--accent);
    flex-shrink: 0;
  }

  .tg-name {
    flex: 1 1 auto;
    min-width: 0;
  }

  .tg-count {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    font-size: 10px;
    font-weight: 400;
    color: var(--fg-dim);
    padding: 0 2px;
    flex-shrink: 0;
  }

  .list,
  .archived-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .archived-list {
    margin-top: 4px;
  }

  .thread-list {
    min-height: 0;
  }

  .thread-item,
  .archived-row {
    position: relative;
    display: flex;
    align-items: center;
    gap: 6px;
    border: 1px solid transparent;
    border-radius: var(--radius-sm, 6px);
    background: transparent;
    padding: 6px 8px;
    min-width: 0;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      border-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .thread-item:hover,
  .archived-row:hover {
    background: var(--bg-hover);
  }

  .thread-item.active {
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    border-color: transparent;
  }

  .thread-item.active::before {
    content: '';
    position: absolute;
    left: 0;
    top: 6px;
    bottom: 6px;
    width: 2px;
    border-radius: var(--radius-pill, 999px);
    background: var(--accent);
    pointer-events: none;
  }

  .thread-item.visible {
    background: color-mix(in srgb, var(--fg) 3.5%, transparent);
  }

  .thread-item.detached {
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    border-color: color-mix(in srgb, var(--accent) 28%, transparent);
    border-style: dashed;
  }

  .thread-item.child-row {
    padding-left: 10px;
  }

  .thread-item.subagent-child-row {
    margin-left: 14px;
    padding: 5px 8px;
    border-left: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-top-left-radius: 0;
    border-bottom-left-radius: 0;
  }

  .thread-item.subagent-child-row.active::before {
    left: -1px;
  }

  .thread-item.unread-a2a {
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
    border-color: color-mix(in srgb, var(--ok) 30%, transparent);
  }

  .thread-main {
    display: flex;
    align-items: center;
    gap: 7px;
    flex: 1 1 auto;
    min-width: 0;
    border: 0;
    background: transparent;
    padding: 0;
    color: var(--fg-muted);
    text-align: left;
    cursor: pointer;
    font: inherit;
    touch-action: manipulation;
    transition: color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .thread-item:hover .thread-main,
  .thread-item.active .thread-main,
  .archived-row:hover .thread-main {
    color: var(--fg);
    background: transparent;
  }

  .thread-item.active .thread-title {
    font-weight: 500;
    color: var(--fg);
  }

  .tree-prefix {
    font-family: var(--font-mono);
    color: var(--fg-dim);
    font-size: 10.5px;
    line-height: 1;
    flex-shrink: 0;
    white-space: pre;
    user-select: none;
    opacity: 0.65;
  }

  .tree-guide {
    display: inline-block;
    width: 10px;
  }

  .thread-sub-row {
    display: flex;
    align-items: center;
    gap: 4px;
    min-width: 0;
    margin-top: 2px;
  }

  .thread-badge,
  .worker-chip,
  .orphan-chip,
  .scratch-chip,
  .thread-env-chip,
  .thread-sbx-chip,
  .subagent-chip {
    font-family: var(--font-mono);
    font-size: 9.5px;
    font-weight: 500;
    line-height: 1.25;
    padding: 1px 5px;
    border-radius: var(--radius-xs, 4px);
    border: 1px solid transparent;
    flex-shrink: 0;
  }

  .thread-badge {
    color: var(--fg-muted);
    background: color-mix(in srgb, var(--fg) 6%, transparent);
  }

  .thread-item.active .thread-badge {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .thread-badge.native-badge {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .worker-chip {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .orphan-chip,
  .scratch-chip,
  .subagent-chip {
    color: var(--fg-dim);
    background: color-mix(in srgb, var(--fg) 6%, transparent);
    text-transform: lowercase;
  }

  .subagent-chip.native-chip {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .thread-env-chip {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    text-transform: lowercase;
  }

  .thread-sbx-chip {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
    text-transform: lowercase;
  }

  .thread-sbx-chip.strict {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .a2a-pulse {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    font-size: 9.5px;
    font-weight: 600;
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
    border-radius: var(--radius-pill, 999px);
    padding: 1px 6px;
    line-height: 1.3;
    flex-shrink: 0;
    animation: a2a-pulse-glow 1.6s ease-in-out infinite;
  }

  @keyframes a2a-pulse-glow {
    0%,
    100% {
      opacity: 1;
    }
    50% {
      opacity: 0.45;
    }
  }

  .empty-hint {
    padding: 4px 6px;
    line-height: 1.45;
  }

  .thread-meta {
    display: flex;
    flex-direction: column;
    min-width: 0;
    flex: 1 1 auto;
  }

  .thread-title {
    font-size: 12.5px;
    line-height: 1.3;
  }

  .thread-sub {
    font-size: 11px;
    color: var(--fg-dim);
    line-height: 1.25;
    min-width: 0;
  }

  .thread-sub-mono {
    font-family: var(--font-mono);
    font-size: 10px;
  }

  .perm-flag {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 15px;
    height: 15px;
    border-radius: var(--radius-pill, 999px);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
    color: var(--warn);
    font-weight: 700;
    font-size: 10px;
    flex-shrink: 0;
  }

  .detached-badge {
    color: var(--accent);
    font-size: 10.5px;
    font-weight: 600;
    padding: 1px 5px;
    border-radius: var(--radius-xs, 4px);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    line-height: 1.2;
    flex-shrink: 0;
  }

  .recovery-badge {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    color: var(--warn);
    font-size: 9.5px;
    font-weight: 600;
    padding: 1px 5px;
    border-radius: var(--radius-pill, 999px);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
    line-height: 1.3;
    flex-shrink: 0;
  }

  .unread-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--accent);
    flex-shrink: 0;
  }

  .row-actions {
    position: absolute;
    right: 4px;
    top: 50%;
    transform: translateY(-50%);
    display: flex;
    align-items: center;
    gap: 2px;
    padding: 2px;
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-surface, var(--bg-elevated));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    box-shadow: var(--shadow-sm, 0 2px 8px rgba(0, 0, 0, 0.2));
    opacity: 0;
    z-index: 2;
    transition: opacity var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .thread-item:hover > .row-actions,
  .thread-item:focus-within > .row-actions,
  .archived-row:hover > .row-actions,
  .archived-row:focus-within > .row-actions {
    opacity: 1;
  }

  .icon-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 20px;
    height: 20px;
    border: 0;
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--fg-muted);
    padding: 0 4px;
    font-size: 11px;
    line-height: 1;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .icon-btn:hover {
    background: var(--bg-hover);
    color: var(--fg);
  }

  .icon-btn.diff-btn {
    color: var(--warn);
  }

  .icon-btn.diff-btn:hover {
    color: var(--fg);
  }

  .icon-btn.redock {
    color: var(--accent);
  }

  .icon-btn.redock:hover {
    color: var(--fg);
  }

  .icon-btn.danger:hover {
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
    color: var(--err);
  }

  .dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    flex-shrink: 0;
    background: var(--fg-dim);
  }

  .dot.state-idle {
    background: var(--ok);
  }

  .dot.state-running,
  .dot.state-starting {
    background: var(--accent);
  }

  .dot.state-waiting-permission,
  .dot.state-recovering {
    background: var(--warn);
  }

  .dot.state-recovering {
    animation: sidebar-recovery-pulse 1.4s ease-in-out infinite;
  }

  @keyframes sidebar-recovery-pulse {
    0%,
    100% {
      opacity: 1;
    }
    50% {
      opacity: 0.35;
    }
  }

  .dot.state-error {
    background: var(--err);
  }

  .truncate {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .archived-group {
    margin-top: 8px;
    border-top: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    padding-top: 6px;
    flex-shrink: 0;
  }

  .archived-toggle {
    width: 100%;
    text-align: left;
    background: transparent;
    border: none;
    border-radius: var(--radius-sm, 6px);
    color: var(--fg-dim);
    font-size: 11.5px;
    font-weight: 500;
    padding: 5px 8px;
    cursor: pointer;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .archived-toggle:hover {
    background: var(--bg-hover);
    color: var(--fg);
  }

  .archived-row {
    opacity: 0.72;
  }

  .archived-row:hover {
    opacity: 1;
  }

  .subagent-group-row {
    list-style: none;
    margin: 0;
    padding: 0 0 0 12px;
  }

  .subagent-group-toggle {
    width: 100%;
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 5px 8px;
    border: 0;
    border-radius: var(--radius-sm, 6px);
    background: transparent;
    color: var(--fg-muted);
    font-size: 11.5px;
    text-align: left;
    min-width: 0;
    touch-action: manipulation;
    transition:
      background-color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1)),
      color var(--dur-fast, 120ms) var(--ease-out, cubic-bezier(0.22, 1, 0.36, 1));
  }

  .subagent-group-toggle:hover {
    background: var(--bg-hover);
    color: var(--fg);
  }

  .subagent-group-row.has-active .subagent-group-toggle {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .sa-caret {
    color: var(--fg-dim);
    width: 10px;
    text-align: center;
    flex-shrink: 0;
  }

  .sa-group-label {
    font-weight: 500;
    flex-shrink: 0;
  }

  .sa-count {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    color: var(--fg-dim);
    font-weight: 400;
  }

  .sa-group-running {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    color: var(--accent);
    font-size: 10px;
    flex-shrink: 0;
  }

  .muted {
    color: var(--fg-dim);
    font-size: 12px;
  }

  @media (prefers-reduced-motion: reduce) {
    .sidebar-shell,
    .sidebar-resizer::after,
    .sidebar-top-btn,
    .thread-group-head,
    .thread-item,
    .archived-row,
    .thread-main,
    .row-actions,
    .icon-btn,
    .archived-toggle,
    .subagent-group-toggle {
      transition: none;
    }

    .a2a-pulse,
    .dot.state-recovering {
      animation: none;
    }
  }
</style>
