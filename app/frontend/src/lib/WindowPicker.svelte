<script lang="ts">
  import { getContext, tick } from 'svelte';
  import { formatLedgerId } from './apex';
  import { harnessBadge } from './backend';
  import type { PaneTab, ScreenOwner } from './layout';
  import { extractNativeSubagents, nativeSubagentBadge } from './subagents';
  import { resolveWorkerRepoRoot, type ThreadsState } from './threads';
  import type {
    AgentInfo,
    AgySwarmSnapshot,
    SwarmQuotaHostContext,
    Workspace,
  } from './types';

  interface Props {
    paneId: string;
    screenOwner: ScreenOwner;
    screenTabs: Array<{ paneId: string; tab: PaneTab }>;
    focused?: boolean;
    threads: ThreadsState;
    agySwarms?: Record<string, AgySwarmSnapshot>;
    workspaces: Workspace[];
    activeWorkspaceId: string;
    agents: AgentInfo[];
    onOpenSwarm?: (paneId?: string, rootThreadId?: string) => void;
    onOpenFilesInPane?: (paneId: string, rootPath: string) => void;
    onOpenBrowser?: (paneId?: string, url?: string) => void;
    onOpenNativeSubagentInPane?: (
      paneId: string,
      parentThreadId: string,
      subagentId: string,
      label?: string,
    ) => void;
    onOpenChildThreadInPane?: (paneId: string, threadId: string) => void;
    onOpenWorkerDiff?: (
      repoRoot: string,
      workerId: string,
      mode: 'active' | 'split',
      label?: string,
    ) => void;
    onMoveTabToPane?: (sourcePaneId: string, tabId: string, targetPaneId: string) => void;
    onClosePane?: (paneId: string) => void;
  }

  type PickerBadgeTone = 'swarm' | 'files' | 'browser' | 'diff' | 'subagent' | 'ledger' | 'thread';

  interface PickerItem {
    id: string;
    badge: string;
    tone: PickerBadgeTone;
    title: string;
    subtitle: string;
    tooltip?: string;
    live?: boolean;
    running?: boolean;
    failed?: boolean;
    execute: () => void;
  }

  interface PickerGroup {
    id: string;
    label: string;
    items: PickerItem[];
  }

  let {
    paneId,
    screenOwner,
    screenTabs,
    focused = false,
    threads,
    agySwarms = {},
    workspaces,
    activeWorkspaceId,
    agents,
    onOpenSwarm,
    onOpenFilesInPane,
    onOpenBrowser,
    onOpenNativeSubagentInPane,
    onOpenChildThreadInPane,
    onOpenWorkerDiff,
    onMoveTabToPane,
    onClosePane,
  }: Props = $props();

  const swarmQuotaCtx = getContext<SwarmQuotaHostContext | undefined>('apexcode:swarm-quota-context');

  let rootEl = $state<HTMLDivElement | null>(null);
  let activeIndex = $state(0);

  let ownerThreadId = $derived(
    screenOwner.kind === 'thread' ? screenOwner.threadId : screenOwner.parentThreadId,
  );
  let ownerThread = $derived(threads.byId[ownerThreadId] ?? null);
  let ownerTitle = $derived(
    screenOwner.kind === 'subagent'
      ? (screenOwner.label ?? 'Subagent')
      : (ownerThread?.info.title || ownerThreadId),
  );
  let ownerRootPath = $derived(
    ownerThread?.session.cwd ||
      ownerThread?.info.cwd ||
      workspaces.find((w) => w.id === ownerThread?.info.workspaceId)?.roots[0] ||
      workspaces.find((w) => w.id === activeWorkspaceId)?.roots[0] ||
      workspaces[0]?.roots[0] ||
      '',
  );

  function shortPath(path: string): string {
    if (!path) return '';
    const cleaned = path.replace(/[\\/]+$/, '');
    const parts = cleaned.split(/[\\/]/).filter(Boolean);
    if (parts.length <= 2) return cleaned;
    return `…/${parts.slice(-2).join('/')}`;
  }

  let agySwarmSnap = $derived(agySwarms[ownerThreadId] ?? null);
  let apexSwarmSnap = $derived.by(() => {
    const all = Object.values(swarmQuotaCtx?.apexSwarms ?? {});
    const matching = all.filter((s) => s.rootThreadId === ownerThreadId);
    return matching.find((s) => s.live) ?? matching[0] ?? null;
  });

  let swarmLiveInfo = $derived.by(() => {
    if (apexSwarmSnap?.live) {
      return {
        live: true,
        workingCount: apexSwarmSnap.workingCount,
        memberCount: apexSwarmSnap.members.length,
      };
    }
    if (agySwarmSnap?.exists && agySwarmSnap.live) {
      return {
        live: true,
        workingCount: agySwarmSnap.workingCount,
        memberCount: agySwarmSnap.members.length,
      };
    }
    return null;
  });

  let ownerWorkerId = $derived(ownerThread?.info.workerId ?? '');
  let ownerWorkerRepoRoot = $derived(
    ownerThread && ownerWorkerId ? resolveWorkerRepoRoot(ownerThread.info, workspaces) : null,
  );

  let mcpChildThreads = $derived.by(() => {
    if (screenOwner.kind !== 'thread') return [];
    const out: Array<NonNullable<(typeof threads.byId)[string]>> = [];
    for (const id of threads.order) {
      const rec = threads.byId[id];
      if (!rec || rec.info.archived) continue;
      if (rec.info.parentThreadId === ownerThreadId) {
        out.push(rec);
      }
    }
    return out;
  });

  let nativeSubagents = $derived(
    screenOwner.kind === 'thread' ? extractNativeSubagents(ownerThread, agySwarmSnap) : [],
  );

  let movableSiblingTabs = $derived.by(() => {
    if (!onMoveTabToPane) return [];
    const counts = new Map<string, number>();
    for (const entry of screenTabs) {
      counts.set(entry.paneId, (counts.get(entry.paneId) ?? 0) + 1);
    }
    return screenTabs.filter(
      (entry) => entry.paneId !== paneId && (counts.get(entry.paneId) ?? 0) > 1,
    );
  });

  function tabBadgeAndTitle(tab: PaneTab): { badge: string; tone: PickerBadgeTone; title: string } {
    switch (tab.kind) {
      case 'thread': {
        const rec = threads.byId[tab.threadId];
        return {
          badge: harnessBadge(rec?.info.harness ?? 'agy', agents),
          tone: 'thread',
          title: rec?.info.title ?? tab.threadId,
        };
      }
      case 'swarm':
        return { badge: 'SWARM', tone: 'swarm', title: tab.label ?? 'Swarm' };
      case 'files':
        return { badge: 'FILES', tone: 'files', title: tab.label ?? 'Files' };
      case 'browser':
        return { badge: 'WEB', tone: 'browser', title: tab.label ?? 'Browser' };
      case 'subagent':
        return { badge: 'SUB', tone: 'subagent', title: tab.label ?? 'Subagent' };
      case 'ledger':
        return {
          badge: 'LEDGER',
          tone: 'ledger',
          title: tab.label ?? `#${formatLedgerId(tab.itemId)} (${tab.agent})`,
        };
      case 'worker-diff':
        return { badge: 'DIFF', tone: 'diff', title: tab.label ?? `w${tab.workerId}` };
      case 'board':
        return { badge: 'BOARD', tone: 'ledger', title: tab.label ?? 'Coordinator Board' };
      case 'leases':
        return { badge: 'LEASES', tone: 'ledger', title: tab.label ?? 'Leases & Reaper' };
      case 'html-preview':
        return { badge: 'HTML', tone: 'browser', title: tab.label ?? 'HTML Preview' };
    }
  }

  let groups = $derived.by((): PickerGroup[] => {
    const result: PickerGroup[] = [];

    const childItems: PickerItem[] = [];
    if (screenOwner.kind === 'thread' && onOpenSwarm) {
      const liveText = swarmLiveInfo
        ? swarmLiveInfo.workingCount > 0
          ? `${swarmLiveInfo.workingCount} working · ${swarmLiveInfo.memberCount} ${swarmLiveInfo.memberCount === 1 ? 'member' : 'members'}`
          : `${swarmLiveInfo.memberCount} ${swarmLiveInfo.memberCount === 1 ? 'member' : 'members'} · Live swarm`
        : 'Monitor & coordinate swarm for this thread';
      childItems.push({
        id: 'child:swarm',
        badge: 'SWARM',
        tone: 'swarm',
        title: 'Swarm UI',
        subtitle: liveText,
        live: Boolean(swarmLiveInfo),
        running: Boolean(swarmLiveInfo && swarmLiveInfo.workingCount > 0),
        execute: () => onOpenSwarm(paneId, ownerThreadId),
      });
    }
    if (onOpenFilesInPane) {
      const displayRoot = shortPath(ownerRootPath);
      childItems.push({
        id: 'child:files',
        badge: 'FILES',
        tone: 'files',
        title: 'File Browser',
        subtitle: `${displayRoot || 'Browse files in workspace'} · New window`,
        tooltip: ownerRootPath || undefined,
        execute: () => onOpenFilesInPane(paneId, ownerRootPath),
      });
    }
    if (onOpenBrowser) {
      childItems.push({
        id: 'child:browser',
        badge: 'WEB',
        tone: 'browser',
        title: 'Agentic Browser',
        subtitle: 'Open a new browser window',
        execute: () => onOpenBrowser(paneId),
      });
    }
    if (ownerThread && ownerWorkerId && ownerWorkerRepoRoot && onOpenWorkerDiff) {
      const repoRoot = ownerWorkerRepoRoot;
      const workerId = ownerWorkerId;
      const label = `w${workerId} ${ownerThread.info.title}`;
      childItems.push({
        id: 'child:worker-diff',
        badge: 'DIFF',
        tone: 'diff',
        title: 'Worker Diff',
        subtitle: `w${workerId} · View branch changes`,
        execute: () => onOpenWorkerDiff(repoRoot, workerId, 'active', label),
      });
    }
    if (childItems.length > 0) {
      result.push({ id: 'children', label: 'Child Windows', items: childItems });
    }

    if (screenOwner.kind === 'thread' && (mcpChildThreads.length > 0 || nativeSubagents.length > 0)) {
      const subItems: PickerItem[] = [];
      for (const rec of mcpChildThreads) {
        const runState = rec.session.runState ?? rec.info.state ?? 'stopped';
        const recovering = Boolean(rec.session.recovering || rec.info.recovering);
        const running = !recovering && (runState === 'running' || runState === 'starting');
        const failed = runState === 'error';
        const roleLabel = rec.info.workerId
          ? `Worker ${rec.info.workerId}`
          : rec.info.role || 'Child thread';
        subItems.push({
          id: `mcp:${rec.info.threadId}`,
          badge: harnessBadge(rec.info.harness ?? 'agy', agents),
          tone: 'subagent',
          title: rec.info.title || rec.info.threadId,
          subtitle: `${roleLabel} · ${recovering ? 'recovering' : runState}`,
          running,
          failed,
          execute: () => onOpenChildThreadInPane?.(paneId, rec.info.threadId),
        });
      }
      for (const item of nativeSubagents) {
        subItems.push({
          id: `native:${item.id}`,
          badge: nativeSubagentBadge(item.source),
          tone: 'subagent',
          title: item.title,
          subtitle: `${item.role} · ${item.status}`,
          running: item.status === 'running',
          failed: item.status === 'failed',
          execute: () => onOpenNativeSubagentInPane?.(paneId, ownerThreadId, item.id, item.title),
        });
      }
      result.push({ id: 'subagents', label: 'Subagents', items: subItems });
    }

    if (onMoveTabToPane && movableSiblingTabs.length > 0) {
      const moveItems: PickerItem[] = movableSiblingTabs.map((entry) => {
        const info = tabBadgeAndTitle(entry.tab);
        return {
          id: `move:${entry.paneId}:${entry.tab.id}`,
          badge: info.badge,
          tone: info.tone,
          title: info.title,
          subtitle: 'Move from sibling pane',
          execute: () => onMoveTabToPane(entry.paneId, entry.tab.id, paneId),
        };
      });
      result.push({ id: 'move', label: 'Move Open Window Here', items: moveItems });
    }

    return result;
  });

  let flatItems = $derived(groups.flatMap((g) => g.items));

  let groupOffsets = $derived.by(() => {
    const offsets: number[] = [];
    let acc = 0;
    for (const g of groups) {
      offsets.push(acc);
      acc += g.items.length;
    }
    return offsets;
  });

  $effect(() => {
    const len = flatItems.length;
    if (len === 0) {
      activeIndex = 0;
    } else if (activeIndex >= len) {
      activeIndex = len - 1;
    }
  });

  let wasFocused = false;
  $effect(() => {
    const nowFocused = focused;
    if (nowFocused && rootEl) {
      const active = document.activeElement;
      const focusLost = !active || active === document.body || active === document.documentElement;
      const justActivated = !wasFocused && !rootEl.contains(active);
      if (focusLost || justActivated) {
        rootEl.focus();
      }
    }
    wasFocused = nowFocused;
  });

  function scrollActiveIntoView(): void {
    void tick().then(() => {
      if (!rootEl) return;
      const target = rootEl.querySelector<HTMLElement>('[data-picker-active="true"]');
      target?.scrollIntoView({ block: 'nearest' });
    });
  }

  function handleKeydown(event: KeyboardEvent): void {
    if (event.key === 'Escape') {
      if (onClosePane) {
        event.preventDefault();
        event.stopPropagation();
        onClosePane(paneId);
      }
      return;
    }
    if (flatItems.length === 0) return;

    if (event.key === 'ArrowDown') {
      event.preventDefault();
      event.stopPropagation();
      activeIndex = (activeIndex + 1) % flatItems.length;
      scrollActiveIntoView();
    } else if (event.key === 'ArrowUp') {
      event.preventDefault();
      event.stopPropagation();
      activeIndex = (activeIndex - 1 + flatItems.length) % flatItems.length;
      scrollActiveIntoView();
    } else if (event.key === 'Home') {
      event.preventDefault();
      event.stopPropagation();
      activeIndex = 0;
      scrollActiveIntoView();
    } else if (event.key === 'End') {
      event.preventDefault();
      event.stopPropagation();
      activeIndex = flatItems.length - 1;
      scrollActiveIntoView();
    } else if (event.key === 'Enter') {
      event.preventDefault();
      event.stopPropagation();
      const item = flatItems[activeIndex];
      item?.execute();
    }
  }
</script>

<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
<div
  class="window-picker"
  bind:this={rootEl}
  data-slot="window-picker"
  tabindex="0"
  role="listbox"
  aria-label={`Open a window in ${ownerTitle}`}
  aria-activedescendant={flatItems[activeIndex] ? `${paneId}-wp-${flatItems[activeIndex].id}` : undefined}
  onkeydown={handleKeydown}
>
  <div class="picker-inner">
    <header class="picker-header">
      <div class="picker-owner">
        <span class="owner-pill" class:subagent={screenOwner.kind === 'subagent'}>
          {screenOwner.kind === 'subagent' ? 'SUBAGENT' : 'TUI'}
        </span>
        <span class="owner-title" title={ownerTitle}>{ownerTitle}</span>
      </div>
      {#if onClosePane}
        <button
          type="button"
          class="picker-close-hint"
          title="Close empty split pane (Esc)"
          onclick={(e) => {
            e.stopPropagation();
            onClosePane(paneId);
          }}
        >
          Esc
        </button>
      {/if}
    </header>

    {#if groups.length === 0}
      <div class="picker-empty">No child windows available for this screen.</div>
    {:else}
      <div class="picker-groups">
        {#each groups as group, gIdx (group.id)}
          {@const baseOffset = groupOffsets[gIdx]}
          <section class="picker-group" aria-label={group.label}>
            <div class="group-label">{group.label}</div>
            <div class="group-list">
              {#each group.items as item, iIdx (item.id)}
                {@const flatIdx = baseOffset + iIdx}
                {@const isSelected = flatIdx === activeIndex}
                <button
                  type="button"
                  id={`${paneId}-wp-${item.id}`}
                  class="picker-item"
                  class:selected={isSelected}
                  data-picker-active={isSelected ? 'true' : undefined}
                  role="option"
                  aria-selected={isSelected}
                  title={item.tooltip ?? item.title}
                  onpointerenter={() => {
                    activeIndex = flatIdx;
                  }}
                  onclick={(e) => {
                    e.stopPropagation();
                    item.execute();
                  }}
                >
                  <span class="item-badge tone-{item.tone}">{item.badge}</span>
                  <span class="item-text">
                    <span class="item-title-row">
                      {#if item.running}
                        <span class="item-spinner" aria-hidden="true"></span>
                      {:else if item.live}
                        <span class="item-dot live" aria-hidden="true"></span>
                      {:else if item.failed}
                        <span class="item-dot failed" aria-hidden="true"></span>
                      {/if}
                      <span class="item-title">{item.title}</span>
                    </span>
                    <span class="item-subtitle">{item.subtitle}</span>
                  </span>
                  <span class="item-arrow" aria-hidden="true">↵</span>
                </button>
              {/each}
            </div>
          </section>
        {/each}
      </div>
    {/if}

    <footer class="picker-footer" aria-hidden="true">
      <span><kbd>↑</kbd><kbd>↓</kbd> navigate</span>
      <span><kbd>↵</kbd> open</span>
      {#if onClosePane}
        <span><kbd>Esc</kbd> close pane</span>
      {/if}
    </footer>
  </div>
</div>

<style>
  .window-picker {
    flex: 1 1 0;
    min-height: 0;
    min-width: 0;
    width: 100%;
    height: 100%;
    overflow-y: auto;
    overflow-x: hidden;
    display: flex;
    flex-direction: column;
    align-items: center;
    background: var(--bg);
    color: var(--fg);
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', system-ui, sans-serif);
    padding: 20px 14px 16px;
    box-sizing: border-box;
    outline: none;
  }

  .picker-inner {
    width: 100%;
    max-width: 440px;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 14px;
    margin: auto 0;
  }

  .picker-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 0 2px 8px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    min-width: 0;
  }

  .picker-owner {
    display: flex;
    align-items: center;
    gap: 7px;
    min-width: 0;
  }

  .owner-pill {
    font-family: var(--font-mono);
    font-size: 9.5px;
    font-weight: 600;
    letter-spacing: 0.04em;
    padding: 1px 5px;
    border-radius: 4px;
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    flex-shrink: 0;
  }

  .owner-pill.subagent {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
  }

  .owner-title {
    font-size: 12.5px;
    font-weight: 550;
    color: var(--fg);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    min-width: 0;
  }

  .picker-close-hint {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--fg-dim);
    background: var(--bg-surface, var(--bg-hover));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: 4px;
    padding: 1px 6px;
    cursor: pointer;
    flex-shrink: 0;
    transition: background-color 120ms ease, color 120ms ease;
  }

  .picker-close-hint:hover {
    background: var(--bg-hover);
    color: var(--fg);
  }

  .picker-groups {
    display: flex;
    flex-direction: column;
    gap: 14px;
    min-width: 0;
  }

  .picker-group {
    display: flex;
    flex-direction: column;
    gap: 5px;
    min-width: 0;
  }

  .group-label {
    font-size: 10.5px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--fg-dim);
    padding: 0 6px;
  }

  .group-list {
    display: flex;
    flex-direction: column;
    gap: 3px;
    min-width: 0;
  }

  .picker-item {
    display: flex;
    align-items: center;
    gap: 10px;
    width: 100%;
    min-width: 0;
    text-align: left;
    padding: 8px 10px;
    border-radius: var(--radius-md, 8px);
    border: 1px solid transparent;
    background: var(--bg-surface, transparent);
    color: var(--fg);
    cursor: pointer;
    transition:
      background-color 100ms ease,
      border-color 100ms ease,
      color 100ms ease;
  }

  .picker-item:hover,
  .picker-item.selected {
    background: var(--bg-hover);
    border-color: var(--border-subtle, color-mix(in srgb, var(--border) 65%, transparent));
  }

  .picker-item:active {
    background: var(--bg-active, var(--bg-hover));
  }

  .window-picker:focus-visible .picker-item.selected {
    border-color: color-mix(in srgb, var(--accent) 55%, transparent);
    background: var(--accent-soft, var(--bg-hover));
  }

  .item-badge {
    font-family: var(--font-mono);
    font-size: 9px;
    font-weight: 600;
    letter-spacing: 0.03em;
    padding: 2px 5px;
    border-radius: 4px;
    min-width: 44px;
    text-align: center;
    flex-shrink: 0;
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .item-badge.tone-files {
    color: var(--fg-muted);
    background: color-mix(in srgb, var(--fg) 8%, transparent);
  }

  .item-badge.tone-browser,
  .item-badge.tone-ledger {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
  }

  .item-badge.tone-diff {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .item-badge.tone-swarm,
  .item-badge.tone-subagent,
  .item-badge.tone-thread {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .item-text {
    display: flex;
    flex-direction: column;
    gap: 1px;
    min-width: 0;
    flex: 1 1 auto;
  }

  .item-title-row {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .item-title {
    font-size: 12.5px;
    font-weight: 500;
    color: var(--fg);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .item-subtitle {
    font-size: 11px;
    color: var(--fg-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .item-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    flex-shrink: 0;
  }

  .item-dot.live {
    background: var(--ok);
  }

  .item-dot.failed {
    background: var(--err, var(--warn));
  }

  .item-spinner {
    width: 9px;
    height: 9px;
    border-radius: 50%;
    border: 1.5px solid color-mix(in srgb, var(--accent) 26%, transparent);
    border-top-color: var(--accent);
    flex-shrink: 0;
    animation: wp-spin 0.8s linear infinite;
  }

  @keyframes wp-spin {
    to {
      transform: rotate(360deg);
    }
  }

  .item-arrow {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-dim);
    opacity: 0;
    flex-shrink: 0;
    transition: opacity 100ms ease;
  }

  .picker-item.selected .item-arrow,
  .picker-item:hover .item-arrow {
    opacity: 0.85;
  }

  .picker-empty {
    font-size: 12px;
    color: var(--fg-dim);
    text-align: center;
    padding: 24px 8px;
  }

  .picker-footer {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: center;
    gap: 10px;
    padding-top: 6px;
    font-size: 10.5px;
    color: var(--fg-dim);
    user-select: none;
  }

  .picker-footer kbd {
    font-family: var(--font-mono);
    font-size: 9.5px;
    padding: 0 4px;
    margin-right: 3px;
    border-radius: 3px;
    background: var(--bg-surface, var(--bg-hover));
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    color: var(--fg-muted);
  }

  @media (prefers-reduced-motion: reduce) {
    .picker-item,
    .picker-close-hint,
    .item-arrow {
      transition: none;
    }

    .item-spinner {
      animation: none;
    }
  }
</style>
