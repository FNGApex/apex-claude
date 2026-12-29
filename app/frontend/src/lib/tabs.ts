import {
  closePane,
  closeTab,
  createInitialLayout,
  enforceSingleOwnerLayout,
  findPaneContainingTab,
  focusOrOpenTab,
  focusOrOpenThread,
  getActivePane,
  getLayoutOwner,
  getLayoutOwnerThreadId,
  hydrateLayout,
  listLeaves,
  openTabInPane,
  openThreadInPane,
  pruneThread,
  resolveTab,
  serializeLayout,
  type LayoutState,
  type ScreenOwner,
  type SubagentPaneTab,
} from './layout';

/**
 * Top-level Screen strip state.
 *
 * Terminology:
 * - **Screen** (`ScreenTab` / `WorkspaceTab`) = a top-level item in the window's top bar.
 *   Each Screen owns an independent split-pane `LayoutState`.
 * - **Pane** (`LeafNode`) = a split pane inside a Screen, anchored to its TUI thread tab
 *   plus any child **Subtabs** (`files`, `browser`, `swarm`, `subagent`, `ledger`, `worker-diff`).
 */
export interface WorkspaceTab {
  id: string;
  title?: string;
  ownerThreadId?: string;
  layout: LayoutState;
}

export type ScreenTab = WorkspaceTab;

export interface TabStripState {
  version: 2;
  tabs: WorkspaceTab[];
  activeTabId: string;
  nextTabId: number;
}

export type ScreenStripState = TabStripState;

export function createInitialTabStrip(initialLayout?: LayoutState): TabStripState {
  const layout = initialLayout ?? createInitialLayout();
  return {
    version: 2,
    tabs: [{ id: 'tab-1', layout }],
    activeTabId: 'tab-1',
    nextTabId: 2,
  };
}

export function getActiveWorkspaceTab(state: TabStripState): WorkspaceTab {
  return state.tabs.find((t) => t.id === state.activeTabId) ?? state.tabs[0];
}

export function addWorkspaceTab(state: TabStripState, initialLayout?: LayoutState): TabStripState {
  const id = `tab-${state.nextTabId}`;
  const tab: WorkspaceTab = {
    id,
    layout: initialLayout ?? createInitialLayout(),
  };
  return {
    ...state,
    tabs: [...state.tabs, tab],
    activeTabId: id,
    nextTabId: state.nextTabId + 1,
  };
}

export function selectWorkspaceTab(state: TabStripState, tabId: string): TabStripState {
  if (state.activeTabId === tabId || !state.tabs.some((t) => t.id === tabId)) {
    return state;
  }
  return { ...state, activeTabId: tabId };
}

export function cycleWorkspaceTab(state: TabStripState, delta: 1 | -1): TabStripState {
  if (state.tabs.length <= 1) return state;
  const idx = state.tabs.findIndex((t) => t.id === state.activeTabId);
  const cur = idx >= 0 ? idx : 0;
  const next = (cur + delta + state.tabs.length) % state.tabs.length;
  return { ...state, activeTabId: state.tabs[next].id };
}

export function closeWorkspaceTab(state: TabStripState, tabId: string): TabStripState {
  if (state.tabs.length <= 1) {
    // Closing the last tab resets it to a fresh empty launcher tab.
    return {
      ...state,
      tabs: [{ id: state.tabs[0].id, layout: createInitialLayout() }],
      activeTabId: state.tabs[0].id,
    };
  }
  const idx = state.tabs.findIndex((t) => t.id === tabId);
  if (idx < 0) return state;
  const nextTabs = state.tabs.filter((t) => t.id !== tabId);
  const nextActive =
    state.activeTabId === tabId
      ? nextTabs[Math.min(idx, nextTabs.length - 1)].id
      : state.activeTabId;
  return {
    ...state,
    tabs: nextTabs,
    activeTabId: nextActive,
  };
}

export function updateActiveTabLayout(
  state: TabStripState,
  updater: (layout: LayoutState) => LayoutState,
): TabStripState {
  const active = getActiveWorkspaceTab(state);
  const nextLayout = updater(active.layout);
  if (nextLayout === active.layout) {
    return state;
  }
  return {
    ...state,
    tabs: state.tabs.map((t) => (t.id === active.id ? { ...t, layout: nextLayout } : t)),
  };
}

export function updateAllTabLayouts(
  state: TabStripState,
  updater: (layout: LayoutState) => LayoutState,
): TabStripState {
  let changed = false;
  const nextTabs = state.tabs.map((t) => {
    const nextLayout = updater(t.layout);
    if (nextLayout !== t.layout) {
      changed = true;
      return { ...t, layout: nextLayout };
    }
    return t;
  });
  return changed ? { ...state, tabs: nextTabs } : state;
}

/** Returns the parent thread ID of `threadId`, or undefined when it is a root. */
export type ParentLookup = (threadId: string) => string | undefined;

/** Ancestors of `threadId`, nearest first, excluding itself; stops at self-references and cycles. */
export function threadAncestry(threadId: string, parentOf: ParentLookup): string[] {
  const ancestors: string[] = [];
  const seen = new Set([threadId]);
  let parent = parentOf(threadId);
  while (parent && !seen.has(parent)) {
    ancestors.push(parent);
    seen.add(parent);
    parent = parentOf(parent);
  }
  return ancestors;
}

function hasThreadTab(layout: LayoutState, threadId: string): boolean {
  return (
    findPaneContainingTab(layout.root, threadId) !== null &&
    resolveTab(layout, threadId).kind === 'thread'
  );
}

/**
 * A Screen keeps its recorded owner while that thread is still a tab in it, so activating a
 * child tab never hands the Screen over to the child.
 */
export function getScreenOwner(tab: WorkspaceTab): ScreenOwner | null {
  if (tab.ownerThreadId && hasThreadTab(tab.layout, tab.ownerThreadId)) {
    return { kind: 'thread', threadId: tab.ownerThreadId };
  }
  return getLayoutOwner(tab.layout);
}

export function getScreenOwnerThreadId(tab: WorkspaceTab): string | null {
  const owner = getScreenOwner(tab);
  return owner?.kind === 'thread' ? owner.threadId : null;
}

/** The owner `tab` should record once its layout becomes `nextLayout`. */
function nextOwnerThreadId(tab: WorkspaceTab, nextLayout: LayoutState): string | undefined {
  const previous = getScreenOwnerThreadId(tab);
  if (previous && hasThreadTab(nextLayout, previous)) {
    return previous;
  }
  return getLayoutOwnerThreadId(nextLayout) ?? undefined;
}

export function isScreenEmpty(tab: WorkspaceTab): boolean {
  return (
    getLayoutOwner(tab.layout) === null &&
    listLeaves(tab.layout.root).every((leaf) => leaf.tabs.length === 0)
  );
}

export function findScreenWithTab(state: TabStripState, tabId: string): WorkspaceTab | null {
  for (const tab of state.tabs) {
    if (listLeaves(tab.layout.root).some((leaf) => leaf.tabs.includes(tabId))) {
      return tab;
    }
  }
  return null;
}

export function focusOrOpenThreadScreen(state: TabStripState, threadId: string): TabStripState {
  const existing = findTabWithThread(state, threadId);
  if (existing) {
    const nextLayout = focusOrOpenThread(existing.layout, threadId);
    const ownerThreadId = nextOwnerThreadId(existing, nextLayout);
    if (
      state.activeTabId === existing.id &&
      nextLayout === existing.layout &&
      existing.ownerThreadId === ownerThreadId
    ) {
      return state;
    }
    return {
      ...state,
      activeTabId: existing.id,
      tabs: state.tabs.map((t) =>
        t.id === existing.id ? { ...t, ownerThreadId, layout: nextLayout } : t,
      ),
    };
  }

  const active = getActiveWorkspaceTab(state);
  if (isScreenEmpty(active)) {
    const nextLayout = openThreadInPane(active.layout, active.layout.activePaneId, threadId);
    return {
      ...state,
      tabs: state.tabs.map((t) =>
        t.id === active.id ? { ...t, ownerThreadId: threadId, layout: nextLayout } : t,
      ),
    };
  }

  const added = addWorkspaceTab(state, createInitialLayout(threadId));
  const addedId = added.activeTabId;
  return {
    ...added,
    tabs: added.tabs.map((t) => (t.id === addedId ? { ...t, ownerThreadId: threadId } : t)),
  };
}

/** Records `host`'s owner, preferring the one it has, else the topmost of `chain` it holds. */
function placeInHost(
  state: TabStripState,
  host: WorkspaceTab,
  chain: readonly string[],
  layout: LayoutState,
): TabStripState {
  const recorded =
    host.ownerThreadId && hasThreadTab(host.layout, host.ownerThreadId)
      ? host.ownerThreadId
      : undefined;
  const ownerThreadId =
    recorded ??
    [...chain].reverse().find((id) => hasThreadTab(host.layout, id)) ??
    nextOwnerThreadId(host, layout);
  if (
    state.activeTabId === host.id &&
    layout === host.layout &&
    ownerThreadId === host.ownerThreadId
  ) {
    return state;
  }
  return {
    ...state,
    activeTabId: host.id,
    tabs: state.tabs.map((t) => (t.id === host.id ? { ...t, ownerThreadId, layout } : t)),
  };
}

/** Opens a child thread as a tab inside its parent's Screen, creating that Screen if needed. */
export function focusOrOpenThreadInParentScreen(
  state: TabStripState,
  threadId: string,
  parentOf: ParentLookup,
): TabStripState {
  const ancestors = threadAncestry(threadId, parentOf);
  if (ancestors.length === 0) {
    return focusOrOpenThreadScreen(state, threadId);
  }

  let next = state;
  const existing = findTabWithThread(state, threadId);
  if (existing) {
    const withAncestor = ancestors.some((id) => hasThreadTab(existing.layout, id));
    const loneTab = listLeaves(existing.layout.root).flatMap((leaf) => leaf.tabs).length === 1;
    if (withAncestor || !loneTab) {
      return focusOrOpenThreadScreen(state, threadId);
    }
    next = closeWorkspaceTab(state, existing.id);
  }

  const root = ancestors[ancestors.length - 1];
  let host =
    findTabWithThread(next, root) ??
    ancestors.map((id) => findTabWithThread(next, id)).find((tab) => tab !== null);
  if (!host) {
    next = focusOrOpenThreadScreen(next, root);
    host = getActiveWorkspaceTab(next);
  }

  const hostLayout = host.layout;
  const ancestorPane = ancestors
    .map((id) => findPaneContainingTab(hostLayout.root, id))
    .find((pane) => pane !== null);
  const layout = openThreadInPane(hostLayout, ancestorPane?.id ?? hostLayout.activePaneId, threadId);
  return placeInHost(next, host, ancestors, layout);
}

/** Opens a native subagent as a tab inside its parent thread's Screen. */
export function openSubagentInParentScreen(
  state: TabStripState,
  tab: SubagentPaneTab,
  parentOf: ParentLookup,
): TabStripState {
  const parentId = tab.parentThreadId;
  let next = state;
  let host = findTabWithThread(next, parentId);
  if (!host) {
    next = focusOrOpenThreadInParentScreen(next, parentId, parentOf);
    host = findTabWithThread(next, parentId) ?? getActiveWorkspaceTab(next);
  }
  const pane =
    findPaneContainingTab(host.layout.root, tab.id) ??
    findPaneContainingTab(host.layout.root, parentId);
  const layout = openTabInPane(host.layout, pane?.id ?? host.layout.activePaneId, tab);
  return placeInHost(next, host, [parentId, ...threadAncestry(parentId, parentOf)], layout);
}

export function openSubagentAsOwnScreen(state: TabStripState, tab: SubagentPaneTab): TabStripState {
  const existing = state.tabs.find((screen) => {
    const owner = getLayoutOwner(screen.layout);
    return owner?.kind === 'subagent' && owner.tabId === tab.id;
  });
  if (existing) {
    const nextLayout = focusOrOpenTab(existing.layout, tab);
    if (state.activeTabId === existing.id && nextLayout === existing.layout) {
      return state;
    }
    return {
      ...state,
      activeTabId: existing.id,
      tabs: state.tabs.map((t) => (t.id === existing.id ? { ...t, layout: nextLayout } : t)),
    };
  }

  const active = getActiveWorkspaceTab(state);
  if (isScreenEmpty(active)) {
    const nextLayout = openTabInPane(active.layout, active.layout.activePaneId, tab);
    return {
      ...state,
      tabs: state.tabs.map((t) =>
        t.id === active.id ? { ...t, ownerThreadId: undefined, layout: nextLayout } : t,
      ),
    };
  }

  return addWorkspaceTab(state, openTabInPane(createInitialLayout(), 'p1', tab));
}

export function closeTabInScreen(
  state: TabStripState,
  screenId: string,
  paneId: string,
  tabId: string,
): TabStripState {
  const screen = state.tabs.find((t) => t.id === screenId);
  if (!screen) {
    return state;
  }
  const prevLayout = screen.layout;
  const hadOwner = getLayoutOwner(prevLayout) !== null;
  const nextLayout = closeTab(prevLayout, paneId, tabId);
  if (nextLayout === prevLayout) {
    return state;
  }
  if (hadOwner && getLayoutOwner(nextLayout) === null) {
    return closeWorkspaceTab(state, screenId);
  }
  const ownerThreadId = nextOwnerThreadId(screen, nextLayout);
  return {
    ...state,
    tabs: state.tabs.map((t) =>
      t.id === screenId ? { ...t, ownerThreadId, layout: nextLayout } : t,
    ),
  };
}

export function pruneThreadFromTabStrip(state: TabStripState, threadId: string): TabStripState {
  if (!threadId) {
    return state;
  }
  let changed = false;
  const surviving: WorkspaceTab[] = [];
  const activeIdx = state.tabs.findIndex((t) => t.id === state.activeTabId);
  let removedActive = false;

  for (let i = 0; i < state.tabs.length; i += 1) {
    const tab = state.tabs[i];
    const prevOwner = getLayoutOwner(tab.layout);
    const nextLayout = pruneThread(tab.layout, threadId);
    const nextOwner = getLayoutOwner(nextLayout);
    if (prevOwner !== null && nextOwner === null) {
      changed = true;
      if (tab.id === state.activeTabId) {
        removedActive = true;
      }
      continue;
    }
    const ownerThreadId = nextOwnerThreadId(tab, nextLayout);
    if (nextLayout !== tab.layout || ownerThreadId !== tab.ownerThreadId) {
      changed = true;
      surviving.push({ ...tab, ownerThreadId, layout: nextLayout });
    } else {
      surviving.push(tab);
    }
  }

  if (!changed) {
    return state;
  }
  if (surviving.length === 0) {
    return {
      ...state,
      tabs: [{ id: state.tabs[0].id, layout: createInitialLayout() }],
      activeTabId: state.tabs[0].id,
    };
  }
  const nextActiveId = removedActive
    ? surviving[Math.min(Math.max(activeIdx, 0), surviving.length - 1)].id
    : surviving.some((t) => t.id === state.activeTabId)
      ? state.activeTabId
      : surviving[0].id;
  return {
    ...state,
    tabs: surviving,
    activeTabId: nextActiveId,
  };
}

/**
 * Handles Cmd/Ctrl+W: closes the active subtab/tab inside the current Pane,
 * or closes the Pane if split, or closes the Screen itself when empty.
 */
export function closeActiveInTabStrip(state: TabStripState): TabStripState {
  const active = getActiveWorkspaceTab(state);
  const pane = getActivePane(active.layout);
  const panes = listLeaves(active.layout.root).length;

  if (pane.activeTabId) {
    return closeTabInScreen(state, active.id, pane.id, pane.activeTabId);
  }
  if (panes > 1) {
    return updateActiveTabLayout(state, (l) => closePane(l, pane.id));
  }
  if (state.tabs.length > 1) {
    return closeWorkspaceTab(state, active.id);
  }
  return state;
}

/**
 * Finds which top-level tab currently holds threadId, if any.
 */
export function findTabWithThread(state: TabStripState, threadId: string): WorkspaceTab | null {
  for (const tab of state.tabs) {
    if (listLeaves(tab.layout.root).some((leaf) => leaf.tabs.includes(threadId))) {
      return tab;
    }
  }
  return null;
}

export function serializeTabStrip(state: TabStripState): string {
  return JSON.stringify({
    version: 2,
    activeTabId: state.activeTabId,
    nextTabId: state.nextTabId,
    tabs: state.tabs.map((t) => ({
      id: t.id,
      title: t.title,
      ownerThreadId: t.ownerThreadId,
      layout: JSON.parse(serializeLayout(t.layout)),
    })),
  });
}

/**
 * Prunes a restored layout down to one owner. With `parentOf`, the owner is the persisted one
 * (else the topmost ancestor present) and the owner's descendants keep their tabs.
 */
function restoreSingleOwner(
  layout: LayoutState,
  persistedOwnerId: unknown,
  parentOf?: ParentLookup,
): { layout: LayoutState; ownerThreadId: string | undefined } {
  const current = getLayoutOwnerThreadId(layout);
  if (parentOf && current) {
    const primary =
      typeof persistedOwnerId === 'string' && hasThreadTab(layout, persistedOwnerId)
        ? persistedOwnerId
        : ([...threadAncestry(current, parentOf)]
            .reverse()
            .find((id) => hasThreadTab(layout, id)) ?? current);
    const children = new Set(
      listLeaves(layout.root)
        .flatMap((leaf) => leaf.tabs)
        .filter(
          (id) =>
            resolveTab(layout, id).kind === 'thread' &&
            threadAncestry(id, parentOf).includes(primary),
        ),
    );
    return {
      layout: enforceSingleOwnerLayout(layout, children, primary),
      ownerThreadId: primary,
    };
  }
  const enforced = enforceSingleOwnerLayout(layout);
  return { layout: enforced, ownerThreadId: getLayoutOwnerThreadId(enforced) ?? undefined };
}

export function deserializeTabStrip(
  raw: string,
  validThreadIds: ReadonlySet<string>,
  validWorkspaceRoots?: ReadonlySet<string>,
  parentOf?: ParentLookup,
): TabStripState | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    const parsed = JSON.parse(trimmed) as Record<string, unknown>;
    if (!parsed || typeof parsed !== 'object') return null;

    if (parsed.version === 2 && Array.isArray(parsed.tabs) && parsed.tabs.length > 0) {
      const tabs: WorkspaceTab[] = [];
      let maxNum = 1;
      for (const entry of parsed.tabs) {
        if (!entry || typeof entry !== 'object') continue;
        const rec = entry as Record<string, unknown>;
        const id = typeof rec.id === 'string' && rec.id.trim() ? rec.id.trim() : `tab-${tabs.length + 1}`;
        const m = /^tab-(\d+)$/.exec(id);
        if (m) maxNum = Math.max(maxNum, Number(m[1]));
        const hydrated = hydrateLayout(
          JSON.stringify(rec.layout ?? {}),
          validThreadIds,
          validWorkspaceRoots,
        );
        const { layout, ownerThreadId } = restoreSingleOwner(
          hydrated.layout,
          rec.ownerThreadId,
          parentOf,
        );
        const title = typeof rec.title === 'string' && rec.title.trim() ? rec.title.trim() : undefined;
        tabs.push({ id, title, ownerThreadId, layout });
      }
      if (tabs.length === 0) return null;
      const activeId =
        typeof parsed.activeTabId === 'string' && tabs.some((t) => t.id === parsed.activeTabId)
          ? parsed.activeTabId
          : tabs[0].id;
      const nextTabId =
        typeof parsed.nextTabId === 'number' && Number.isFinite(parsed.nextTabId)
          ? Math.max(maxNum + 1, Math.floor(parsed.nextTabId))
          : maxNum + 1;
      return { version: 2, tabs, activeTabId: activeId, nextTabId };
    }

    // Legacy v1 single LayoutState upgrade: wrap into Screen 1.
    const legacy = hydrateLayout(trimmed, validThreadIds, validWorkspaceRoots);
    if (legacy.restored) {
      const { layout, ownerThreadId } = restoreSingleOwner(legacy.layout, undefined, parentOf);
      return {
        version: 2,
        tabs: [{ id: 'tab-1', ownerThreadId, layout }],
        activeTabId: 'tab-1',
        nextTabId: 2,
      };
    }
    return null;
  } catch {
    return null;
  }
}

// Screen-oriented terminology aliases (backwards-compatible with WorkspaceTab/TabStrip names).
export const createInitialScreenStrip = createInitialTabStrip;
export const getActiveScreen = getActiveWorkspaceTab;
export const addScreen = addWorkspaceTab;
export const selectScreen = selectWorkspaceTab;
export const cycleScreen = cycleWorkspaceTab;
export const closeScreen = closeWorkspaceTab;
export const updateActiveScreenLayout = updateActiveTabLayout;
export const updateAllScreenLayouts = updateAllTabLayouts;
export const closeActiveInScreenStrip = closeActiveInTabStrip;
export const findScreenWithThread = findTabWithThread;
export const serializeScreenStrip = serializeTabStrip;
export const deserializeScreenStrip = deserializeTabStrip;
