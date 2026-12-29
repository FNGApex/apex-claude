import { describe, expect, it } from 'vitest';
import {
  DEFAULT_SPLIT_RATIO,
  MAX_SPLIT_RATIO,
  MIN_SPLIT_RATIO,
  PANE_TAB_DRAG_MIME,
  activateTab,
  browserTab,
  browserTabId,
  clampRatio,
  closePane,
  closeTab,
  pruneSwarmTabs,
  computeLeafRects,
  createInitialLayout,
  cycleTab,
  dropThreadOnPane,
  enforceSingleOwnerLayout,
  findLeaf,
  focusDirection,
  filesTab,
  SWARM_TAB_ID,
  swarmTab,
  swarmTabId,
  focusOrOpenTab,
  focusOrOpenThread,
  getActivePane,
  getActiveTab,
  getActiveTabDrag,
  getActiveThreadId,
  getLayoutOwner,
  getLayoutOwnerThreadId,
  getVisibleThreadIds,
  hydrateLayout,
  isChildWindowKind,
  isDetachableTab,
  isStandaloneChildOnlyKind,
  ledgerTab,
  ledgerTabId,
  listLayoutTabs,
  listLeaves,
  moveTabToPane,
  openFileInRightPane,
  openTabInPane,
  openTabInPaneBackground,
  openThreadInPane,
  parseTabDragPayload,
  pruneTab,
  pruneTabsMatching,
  pruneThread,
  resolveTab,
  sanitizeLayout,
  serializeLayout,
  serializeTabDragPayload,
  setActivePane,
  setActiveTabDrag,
  setSplitRatio,
  splitPane,
  splitTabFromPane,
  subagentTab,
  swapActiveWithNext,
  swapPanes,
  toggleZoom,
  uniqueBrowserTab,
  workerDiffTab,
  workerDiffTabId,
  type LayoutNode,
  type LayoutState,
} from './layout';

function assertTreeInvariants(state: LayoutState): void {
  const walk = (node: LayoutNode): void => {
    if (node.kind === 'leaf') {
      expect(node.id.length).toBeGreaterThan(0);
      expect(new Set(node.tabs).size).toBe(node.tabs.length);
      if (node.tabs.length === 0) {
        expect(node.activeTabId).toBeNull();
      } else {
        expect(node.activeTabId).not.toBeNull();
        expect(node.tabs).toContain(node.activeTabId);
      }
      return;
    }
    expect(node.ratio).toBeGreaterThanOrEqual(MIN_SPLIT_RATIO);
    expect(node.ratio).toBeLessThanOrEqual(MAX_SPLIT_RATIO);
    expect(node.first).toBeTruthy();
    expect(node.second).toBeTruthy();
    walk(node.first);
    walk(node.second);
  };

  walk(state.root);
  expect(findLeaf(state.root, state.activePaneId)).not.toBeNull();
  if (state.zoomedPaneId !== null) {
    expect(findLeaf(state.root, state.zoomedPaneId)).not.toBeNull();
    expect(listLeaves(state.root).length).toBeGreaterThan(1);
  }
}

describe('layout binary split-pane tree', () => {
  it('initializes with a single leaf pane and supports splitting H/V with clamped ratios', () => {
    let state = createInitialLayout('t1');
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(1);
    expect(getActiveThreadId(state)).toBe('t1');

    // Split horizontal (left/right)
    state = splitPane(state, 'p1', 'horizontal', { threadId: 't2', ratio: 0.6 });
    assertTreeInvariants(state);
    expect(state.root.kind).toBe('split');
    expect(listLeaves(state.root).map((l) => l.id)).toEqual(['p1', 'p2']);
    expect(state.activePaneId).toBe('p2');
    expect(getActiveThreadId(state)).toBe('t2');

    // Resize split with clamping
    const splitId = state.root.kind === 'split' ? state.root.id : '';
    state = setSplitRatio(state, splitId, 0.02);
    expect(state.root.kind === 'split' && state.root.ratio).toBe(MIN_SPLIT_RATIO);
    state = setSplitRatio(state, splitId, 0.99);
    expect(state.root.kind === 'split' && state.root.ratio).toBe(MAX_SPLIT_RATIO);
    expect(clampRatio(Number.NaN)).toBe(DEFAULT_SPLIT_RATIO);

    // Split vertical with place:'first'
    state = splitPane(state, 'p2', 'vertical', { threadId: 't3', place: 'first' });
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(3);
    expect(getActiveThreadId(state)).toBe('t3');
  });

  it('manages tabs per pane, cycles tabs, and collapses non-root panes when last tab closes', () => {
    let state = createInitialLayout('t1');
    state = openThreadInPane(state, 'p1', 't2');
    state = openThreadInPane(state, 'p1', 't3');
    assertTreeInvariants(state);
    expect(getActivePane(state).tabs).toEqual(['t1', 't2', 't3']);
    expect(getActiveThreadId(state)).toBe('t3');

    // Cycle forward wraps to t1
    state = cycleTab(state, 'p1', 1);
    expect(getActiveThreadId(state)).toBe('t1');
    // Cycle backward wraps to t3
    state = cycleTab(state, 'p1', -1);
    expect(getActiveThreadId(state)).toBe('t3');

    // Activate specific tab
    state = activateTab(state, 'p1', 't2');
    expect(getActiveThreadId(state)).toBe('t2');

    // Split into second pane with t4, then close t4 tab -> collapses p2 cleanly
    state = splitPane(state, 'p1', 'horizontal', { threadId: 't4' });
    expect(listLeaves(state.root)).toHaveLength(2);
    state = closeTab(state, state.activePaneId, 't4');
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(1);
    expect(state.root.kind).toBe('leaf');
    expect(state.activePaneId).toBe('p1');

    // Closing all tabs on the sole root leaf leaves an empty root leaf (never null)
    state = closeTab(state, 'p1', 't1');
    state = closeTab(state, 'p1', 't2');
    state = closeTab(state, 'p1', 't3');
    assertTreeInvariants(state);
    expect(state.root.kind).toBe('leaf');
    expect(getActivePane(state).tabs).toEqual([]);
    expect(getActiveThreadId(state)).toBeNull();
  });

  it('focusOrOpenThread focuses existing pane/tab without duplicating and unzooms if needed', () => {
    let state = createInitialLayout('t1');
    state = openThreadInPane(state, 'p1', 't2');
    state = splitPane(state, 'p1', 'horizontal', { threadId: 't3' });
    const p2 = state.activePaneId;

    // Zoom p2 while t1 is inactive in p1
    state = toggleZoom(state, p2);
    expect(state.zoomedPaneId).toBe(p2);

    // focusOrOpenThread('t1') should focus p1, activate t1, clear zoom, and not duplicate t1
    state = focusOrOpenThread(state, 't1');
    assertTreeInvariants(state);
    expect(state.activePaneId).toBe('p1');
    expect(getActiveThreadId(state)).toBe('t1');
    expect(state.zoomedPaneId).toBeNull();
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t1', 't2']);
    expect(findLeaf(state.root, p2)?.tabs).toEqual(['t3']);

    // focusOrOpenThread for an unopened thread opens in active pane (p1)
    state = focusOrOpenThread(state, 't4');
    assertTreeInvariants(state);
    expect(state.activePaneId).toBe('p1');
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t1', 't2', 't4']);
    expect(getActiveThreadId(state)).toBe('t4');
  });

  it('closePane on the active pane and on the zoomed pane preserves tree invariants', () => {
    let state = createInitialLayout('t1');
    state = splitPane(state, 'p1', 'horizontal', { threadId: 't2' });
    const p2 = state.activePaneId;
    state = splitPane(state, p2, 'vertical', { threadId: 't3' });
    const p3 = state.activePaneId;
    assertTreeInvariants(state);

    // Close currently active pane (p3) -> sibling p2 promoted, focus moves to surviving sibling
    state = closePane(state, p3);
    assertTreeInvariants(state);
    expect(listLeaves(state.root).map((l) => l.id)).toEqual(['p1', p2]);
    expect(state.activePaneId).toBe(p2);

    // Zoom p2, then close the zoomed pane (p2) -> p1 promoted to root, zoom cleared, focus moves to p1
    state = toggleZoom(state, p2);
    expect(state.zoomedPaneId).toBe(p2);
    state = closePane(state, p2);
    assertTreeInvariants(state);
    expect(state.root.kind).toBe('leaf');
    expect(state.activePaneId).toBe('p1');
    expect(state.zoomedPaneId).toBeNull();

    // Closing the sole remaining leaf clears its tabs
    state = closePane(state, 'p1');
    assertTreeInvariants(state);
    expect(getActivePane(state).tabs).toEqual([]);
  });

  it('swapPanes swaps contents cleanly including when zoom is active', () => {
    let state = createInitialLayout('t1');
    state = openThreadInPane(state, 'p1', 't1b');
    state = splitPane(state, 'p1', 'horizontal', { threadId: 't2', ratio: 0.35 });
    const p2 = state.activePaneId;

    // Activate zoom on p2, then swap p1 and p2
    state = toggleZoom(state, p2);
    expect(state.zoomedPaneId).toBe(p2);

    state = swapPanes(state, 'p1', p2);
    assertTreeInvariants(state);
    // Zoom clears so swapped panes are visible
    expect(state.zoomedPaneId).toBeNull();
    // Geometry & ratio stay intact
    expect(state.root.kind === 'split' && state.root.ratio).toBe(0.35);
    // Contents swapped
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t2']);
    expect(findLeaf(state.root, 'p1')?.activeTabId).toBe('t2');
    expect(findLeaf(state.root, p2)?.tabs).toEqual(['t1', 't1b']);
    expect(findLeaf(state.root, p2)?.activeTabId).toBe('t1b');
    // Active focus followed t2 into p1
    expect(state.activePaneId).toBe('p1');

    // swapActiveWithNext swaps them back
    state = swapActiveWithNext(state);
    assertTreeInvariants(state);
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t1', 't1b']);
    expect(findLeaf(state.root, p2)?.tabs).toEqual(['t2']);
    expect(state.activePaneId).toBe(p2);
  });

  it('focusDirection navigates 2x2 and L-shaped grids and is a no-op at edges', () => {
    // Build a 2x2 grid:
    //   p1 (top-left)    | p2 (top-right)
    //   p3 (bottom-left) | p4 (bottom-right)
    let state = createInitialLayout('t1');
    state = splitPane(state, 'p1', 'horizontal', { threadId: 't2' });
    const p2 = state.activePaneId;
    state = splitPane(state, 'p1', 'vertical', { threadId: 't3' });
    const p3 = state.activePaneId;
    state = splitPane(state, p2, 'vertical', { threadId: 't4' });
    const p4 = state.activePaneId;
    assertTreeInvariants(state);

    const rects = computeLeafRects(state.root);
    expect(rects.size).toBe(4);

    // Start at top-left (p1)
    state = setActivePane(state, 'p1');
    // No leaf left or up -> exact no-op
    expect(focusDirection(state, 'left')).toBe(state);
    expect(focusDirection(state, 'up')).toBe(state);

    // Right -> p2
    state = focusDirection(state, 'right');
    expect(state.activePaneId).toBe(p2);
    // No leaf right of p2 -> no-op
    expect(focusDirection(state, 'right')).toBe(state);

    // Down -> p4
    state = focusDirection(state, 'down');
    expect(state.activePaneId).toBe(p4);
    expect(focusDirection(state, 'down')).toBe(state);

    // Left -> p3
    state = focusDirection(state, 'left');
    expect(state.activePaneId).toBe(p3);

    // Up -> p1
    state = focusDirection(state, 'up');
    expect(state.activePaneId).toBe('p1');

    // Focusing away while zoomed unzooms automatically
    state = toggleZoom(state, 'p1');
    expect(state.zoomedPaneId).toBe('p1');
    state = focusDirection(state, 'right');
    expect(state.activePaneId).toBe(p2);
    expect(state.zoomedPaneId).toBeNull();
  });

  it('supports drag-and-drop zones, visible thread sets, and thread pruning', () => {
    let state = createInitialLayout('t1');
    state = dropThreadOnPane(state, 'p1', 't2', 'right');
    const p2 = state.activePaneId;
    state = dropThreadOnPane(state, p2, 't3', 'bottom');
    const p3 = state.activePaneId;
    state = dropThreadOnPane(state, 'p1', 't4', 'center');
    assertTreeInvariants(state);

    // Visible threads unzoomed: active tab of each leaf (p1:t4, p2:t2, p3:t3)
    expect(getVisibleThreadIds(state)).toEqual(new Set(['t4', 't2', 't3']));

    // Visible threads when zoomed on p2: only t2
    state = toggleZoom(state, p2);
    expect(getVisibleThreadIds(state)).toEqual(new Set(['t2']));

    // Prune t2 (the zoomed pane's sole tab) -> p2 collapses, zoom clears, t4 & t3 remain
    state = pruneThread(state, 't2');
    assertTreeInvariants(state);
    expect(state.zoomedPaneId).toBeNull();
    expect(listLeaves(state.root).map((l) => l.id)).toEqual(['p1', p3]);
    expect(getVisibleThreadIds(state)).toEqual(new Set(['t4', 't3']));

    // Drop left & top edge splits
    state = dropThreadOnPane(state, 'p1', 't5', 'left');
    state = dropThreadOnPane(state, p3, 't6', 'top');
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(4);
  });

  it('supports multi-kind inspectable tabs while preserving thread and detach invariants', () => {
    let state = createInitialLayout('t1');
    const ldg = ledgerTab('/repo', 'main', 5, '#005 CP4');
    const diff = workerDiffTab('/repo', '001', 'w001 auth-fix');

    expect(ldg.id).toBe(ledgerTabId('/repo', 'main', 5));
    expect(diff.id).toBe(workerDiffTabId('/repo', '001'));

    // Open ledger tab in active pane alongside thread t1
    state = focusOrOpenTab(state, ldg);
    assertTreeInvariants(state);
    expect(getActivePane(state).tabs).toEqual(['t1', ldg.id]);
    expect(getActiveTab(state)).toEqual(ldg);
    expect(isDetachableTab(getActiveTab(state))).toBe(false);
    // Active tab is ledger -> active thread ID is null and visible threads exclude it
    expect(getActiveThreadId(state)).toBeNull();
    expect(getVisibleThreadIds(state)).toEqual(new Set());

    // Open worker-diff tab in a split pane
    state = splitPane(state, 'p1', 'horizontal', { tab: diff });
    assertTreeInvariants(state);
    const p2 = state.activePaneId;
    expect(getActiveTab(state)).toEqual(diff);
    expect(isDetachableTab(getActiveTab(state))).toBe(false);
    expect(getActiveThreadId(state)).toBeNull();
    expect(getVisibleThreadIds(state)).toEqual(new Set());

    // Re-opening an already open ledger tab focuses p1 without duplicating
    state = focusOrOpenTab(state, ldg);
    expect(state.activePaneId).toBe('p1');
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t1', ldg.id]);
    expect(findLeaf(state.root, p2)?.tabs).toEqual([diff.id]);

    // Switching back to t1 restores thread visibility and detachability
    state = activateTab(state, 'p1', 't1');
    expect(getActiveThreadId(state)).toBe('t1');
    expect(isDetachableTab(getActiveTab(state))).toBe(true);
    expect(getVisibleThreadIds(state)).toEqual(new Set(['t1']));

    // pruneThread ignores non-thread tabs (ledger & worker-diff survive untouched)
    state = pruneThread(state, 't1');
    state = pruneThread(state, ldg.id);
    state = pruneThread(state, diff.id);
    assertTreeInvariants(state);
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual([ldg.id]);
    expect(findLeaf(state.root, p2)?.tabs).toEqual([diff.id]);

    // pruneTab removes an inspectable tab and GCs tabsById
    state = pruneTab(state, diff.id);
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(1);
    expect(state.tabsById?.[diff.id]).toBeUndefined();
    expect(state.tabsById?.[ldg.id]).toEqual(ldg);

    // pruneTabsMatching cleans remaining ledger tabs for a repo
    state = pruneTabsMatching(state, (t) => t.kind === 'ledger' && t.repoPath === '/repo');
    assertTreeInvariants(state);
    expect(getActivePane(state).tabs).toEqual([]);
    expect(state.tabsById).toEqual({});
  });

  it('loads legacy/persisted layouts without tabsById cleanly', () => {
    const legacy: LayoutState = {
      root: {
        kind: 'leaf',
        id: 'p1',
        tabs: ['t1', 't2'],
        activeTabId: 't2',
      },
      activePaneId: 'p1',
      zoomedPaneId: null,
      nextId: 2,
    };

    expect(resolveTab(legacy, 't1')).toEqual({ kind: 'thread', id: 't1', threadId: 't1' });
    expect(getActiveTab(legacy)).toEqual({ kind: 'thread', id: 't2', threadId: 't2' });
    expect(getActiveThreadId(legacy)).toBe('t2');
    expect(isDetachableTab(getActiveTab(legacy))).toBe(true);
    expect(getVisibleThreadIds(legacy)).toEqual(new Set(['t2']));

    // Opening a ledger tab on a legacy layout initializes tabsById seamlessly
    const ldg = ledgerTab('/repo', 'main', 1);
    let next = openTabInPane(legacy, 'p1', ldg);
    assertTreeInvariants(next);
    expect(next.tabsById?.[ldg.id]).toEqual(ldg);
    expect(getActiveThreadId(next)).toBeNull();

    // Closing t2 and pruning t1 leaves ledger tab intact
    next = closeTab(next, 'p1', 't2');
    next = pruneThread(next, 't1');
    assertTreeInvariants(next);
    expect(getActivePane(next).tabs).toEqual([ldg.id]);
  });

  it('CP6 sanitizeLayout & hydrateLayout tolerate empty, corrupt, and stale layouts safely', () => {
    const validThreads = new Set(['t1', 't2']);
    const validRoots = new Set(['/work/repo']);

    // Empty / whitespace / malformed JSON returns null from sanitizeLayout and fresh initial from hydrateLayout.
    expect(sanitizeLayout('', validThreads, validRoots)).toBeNull();
    expect(sanitizeLayout('   ', validThreads, validRoots)).toBeNull();
    expect(sanitizeLayout(null, validThreads, validRoots)).toBeNull();
    expect(sanitizeLayout('{not-json', validThreads, validRoots)).toBeNull();
    expect(sanitizeLayout('{"root": null}', validThreads, validRoots)).toBeNull();

    const emptyHydrated = hydrateLayout('', validThreads, validRoots);
    expect(emptyHydrated.restored).toBe(false);
    assertTreeInvariants(emptyHydrated.layout);

    // Build a 3-pane layout with valid threads, stale thread, valid ledger, and stale workspace diff.
    const validLdg = ledgerTab('/work/repo', 'main', 7, '#007 CP6');
    const staleDiff = workerDiffTab('/removed/repo', '001', 'w001');
    let saved = createInitialLayout('t1');
    saved = openTabInPane(saved, 'p1', validLdg);
    saved = splitPane(saved, 'p1', 'horizontal', { threadId: 't-stale' });
    const stalePaneId = saved.activePaneId;
    saved = splitPane(saved, stalePaneId, 'vertical', { tab: staleDiff });
    saved = openThreadInPane(saved, saved.activePaneId, 't2');
    const serialized = serializeLayout(saved);

    const restored = sanitizeLayout(serialized, validThreads, validRoots);
    expect(restored).not.toBeNull();
    assertTreeInvariants(restored!);

    // Stale thread t-stale and stale repo diff were pruned; empty split collapsed; valid t1, validLdg, t2 survive.
    const leaves = listLeaves(restored!.root);
    expect(leaves).toHaveLength(2);
    expect(leaves[0].tabs).toEqual(['t1', validLdg.id]);
    expect(leaves[1].tabs).toEqual(['t2']);
    expect(restored!.tabsById?.[validLdg.id]).toEqual(validLdg);
    expect(restored!.tabsById?.[staleDiff.id]).toBeUndefined();
    expect(restored!.nextId).toBeGreaterThan(5);

    // If every tab in a split tree is stale, collapses cleanly to a single empty leaf (never broken splits).
    const allStale = sanitizeLayout(serialized, new Set(), new Set(['/other']));
    expect(allStale).not.toBeNull();
    assertTreeInvariants(allStale!);
    expect(listLeaves(allStale!.root)).toHaveLength(1);
    expect(listLeaves(allStale!.root)[0].tabs).toEqual([]);
    expect(allStale!.zoomedPaneId).toBeNull();
  });

  it('CP6 sanitizeLayout clamps split ratios, deduplicates threads across panes, and repairs activePaneId/nextId', () => {
    const raw = JSON.stringify({
      root: {
        kind: 'split',
        id: 's10',
        direction: 'horizontal',
        ratio: 0.99,
        first: { kind: 'leaf', id: 'p3', tabs: ['t1', 't1'], activeTabId: 'missing' },
        second: { kind: 'leaf', id: 'p9', tabs: ['t1', 't2'], activeTabId: 't2' },
      },
      activePaneId: 'p-nonexistent',
      zoomedPaneId: 'p-nonexistent',
      nextId: 1,
    });

    const sanitized = sanitizeLayout(raw, new Set(['t1', 't2']));
    expect(sanitized).not.toBeNull();
    assertTreeInvariants(sanitized!);
    expect(sanitized!.root.kind).toBe('split');
    if (sanitized!.root.kind === 'split') {
      expect(sanitized!.root.ratio).toBe(0.85);
    }
    const leaves = listLeaves(sanitized!.root);
    expect(leaves[0].tabs).toEqual(['t1']);
    expect(leaves[0].activeTabId).toBe('t1');
    // Duplicate thread t1 stripped from second leaf, keeping t2 intact.
    expect(leaves[1].tabs).toEqual(['t2']);
    expect(sanitized!.activePaneId).toBe('p3');
    expect(sanitized!.zoomedPaneId).toBeNull();
    expect(sanitized!.nextId).toBeGreaterThan(10);
  });

  it('gracefully drops legacy persisted settings tabs on sanitizeLayout & hydrateLayout', () => {
    const legacyWithThread = JSON.stringify({
      root: {
        kind: 'leaf',
        id: 'p1',
        tabs: ['t1', 'settings'],
        activeTabId: 'settings',
      },
      activePaneId: 'p1',
      zoomedPaneId: null,
      nextId: 2,
      tabsById: {
        settings: {
          kind: 'settings',
          id: 'settings',
          label: 'Settings',
        },
      },
    });
    const restoredWithThread = hydrateLayout(legacyWithThread, new Set(['t1']), new Set());
    expect(restoredWithThread.restored).toBe(true);
    assertTreeInvariants(restoredWithThread.layout);
    expect(listLeaves(restoredWithThread.layout.root)[0].tabs).toEqual(['t1']);
    expect(listLeaves(restoredWithThread.layout.root)[0].activeTabId).toBe('t1');
    expect(restoredWithThread.layout.tabsById?.settings).toBeUndefined();

    const legacySettingsSplit = JSON.stringify({
      root: {
        kind: 'split',
        id: 's2',
        direction: 'horizontal',
        ratio: 0.5,
        first: { kind: 'leaf', id: 'p1', tabs: ['t1'], activeTabId: 't1' },
        second: { kind: 'leaf', id: 'p2', tabs: ['settings'], activeTabId: 'settings' },
      },
      activePaneId: 'p2',
      zoomedPaneId: null,
      nextId: 3,
      tabsById: {
        settings: { kind: 'settings', id: 'settings', label: 'Settings' },
      },
    });
    const collapsed = sanitizeLayout(legacySettingsSplit, new Set(['t1']), new Set());
    expect(collapsed).not.toBeNull();
    assertTreeInvariants(collapsed!);
    expect(listLeaves(collapsed!.root)).toHaveLength(1);
    expect(listLeaves(collapsed!.root)[0].tabs).toEqual(['t1']);
    expect(collapsed!.tabsById?.settings).toBeUndefined();
  });

  it('persists and restores files tab with line range in layout', () => {
    let state = createInitialLayout();
    const tab = filesTab('/tmp/repo', 'README.md', '/tmp/repo/README.md', 12, 24);
    expect(tab.lineStart).toBe(12);
    expect(tab.lineEnd).toBe(24);
    state = focusOrOpenTab(state, tab);
    const serialized = serializeLayout(state);
    const restored = sanitizeLayout(serialized, new Set(), new Set());
    expect(restored).not.toBeNull();
    const leaves = listLeaves(restored!.root);
    expect(leaves[0].tabs).toEqual([tab.id]);
    expect(restored!.tabsById?.[tab.id]).toEqual(tab);
  });

  it('openFileInRightPane opens file in a right-hand split and tabs subsequent files cleanly on the right', () => {
    let state = createInitialLayout('t1');
    const fileA = filesTab('/repo/src', 'a.ts', '/repo/src/a.ts', 10, 20);

    // 1. First click from TUI pane splits horizontally with files pane on the right.
    state = openFileInRightPane(state, 'p1', fileA);
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(2);
    const [leftLeaf, rightLeaf] = listLeaves(state.root);
    expect(leftLeaf.id).toBe('p1');
    expect(leftLeaf.tabs).toEqual(['t1']);
    expect(rightLeaf.tabs).toEqual([fileA.id]);
    expect(state.activePaneId).toBe(rightLeaf.id);

    // 2. Second click from p1 adds fileB as a tab in the existing right-side files pane (no new split).
    const fileB = filesTab('/repo/src', 'b.ts', '/repo/src/b.ts', 5);
    state = openFileInRightPane(state, 'p1', fileB);
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(2);
    const rightAfterB = findLeaf(state.root, rightLeaf.id)!;
    expect(rightAfterB.tabs).toEqual([fileA.id, fileB.id]);
    expect(rightAfterB.activeTabId).toBe(fileB.id);

    // 3. Clicking a new line range on already-open a.ts reuses its tab and updates lineStart/lineEnd.
    const fileAUpdated = filesTab('/repo/src', 'a.ts', '/repo/src/a.ts', 42, 50);
    state = openFileInRightPane(state, 'p1', fileAUpdated);
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(2);
    const rightAfterUpdate = findLeaf(state.root, rightLeaf.id)!;
    expect(rightAfterUpdate.tabs).toEqual([fileA.id, fileB.id]);
    expect(rightAfterUpdate.activeTabId).toBe(fileA.id);
    expect(state.tabsById?.[fileA.id]).toMatchObject({
      kind: 'files',
      filePath: '/repo/src/a.ts',
      lineStart: 42,
      lineEnd: 50,
    });

    // 4. Does not hijack an adjacent chat pane that has no files tabs.
    let twoChats = createInitialLayout('t1');
    twoChats = splitPane(twoChats, 'p1', 'horizontal', { threadId: 't2' });
    const chatRightId = twoChats.activePaneId;
    const fileC = filesTab('/repo/src', 'c.ts', '/repo/src/c.ts');
    twoChats = openFileInRightPane(twoChats, 'p1', fileC);
    assertTreeInvariants(twoChats);
    expect(listLeaves(twoChats.root)).toHaveLength(3);
    expect(findLeaf(twoChats.root, chatRightId)?.tabs).toEqual(['t2']);
  });

  it('generates per-thread swarm tab IDs with backwards-compatible fallback', () => {
    expect(SWARM_TAB_ID).toBe('swarm');
    expect(swarmTabId('')).toBe(SWARM_TAB_ID);
    expect(swarmTabId('t-root')).toBe('swarm:t-root');
    expect(swarmTab()).toEqual({ kind: 'swarm', id: 'swarm', label: 'Swarm' });
    expect(swarmTab('t-root', 'My Swarm')).toEqual({
      kind: 'swarm',
      id: 'swarm:t-root',
      label: 'My Swarm',
      rootThreadId: 't-root',
    });
  });

  it('openTabInPaneBackground inserts swarm right after its host thread without stealing focus and updates label', () => {
    let state = createInitialLayout('t1');
    state = openThreadInPane(state, 'p1', 't2');
    state = splitPane(state, 'p1', 'horizontal', { threadId: 't3' });
    const p2 = state.activePaneId;
    state = activateTab(state, 'p1', 't1');
    state = setActivePane(state, p2);

    const swarm = swarmTab('t1', 'Swarm');
    state = openTabInPaneBackground(state, 'p1', swarm);
    assertTreeInvariants(state);

    // Inserted immediately after t1 inside p1, leaving p1 activeTabId and global activePaneId intact.
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t1', 'swarm:t1', 't2']);
    expect(findLeaf(state.root, 'p1')?.activeTabId).toBe('t1');
    expect(state.activePaneId).toBe(p2);
    expect(state.tabsById?.['swarm:t1']).toEqual({
      kind: 'swarm',
      id: 'swarm:t1',
      label: 'Swarm',
      rootThreadId: 't1',
    });

    // Re-opening in background with an updated title refreshes label without reordering or stealing focus.
    state = openTabInPaneBackground(state, 'p1', swarmTab('t1', 'Build Pipeline'));
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t1', 'swarm:t1', 't2']);
    expect(findLeaf(state.root, 'p1')?.activeTabId).toBe('t1');
    expect(state.activePaneId).toBe(p2);
    expect(state.tabsById?.['swarm:t1']).toEqual({
      kind: 'swarm',
      id: 'swarm:t1',
      label: 'Build Pipeline',
      rootThreadId: 't1',
    });

    // Host thread absent -> appends to end without changing active tab.
    const orphanSwarm = swarmTab('t-other', 'Other');
    state = openTabInPaneBackground(state, p2, orphanSwarm);
    expect(findLeaf(state.root, p2)?.tabs).toEqual(['t3', 'swarm:t-other']);
    expect(findLeaf(state.root, p2)?.activeTabId).toBe('t3');

    // Empty leaf -> sets activeTabId so the pane displays the new tab.
    let empty = createInitialLayout();
    empty = openTabInPaneBackground(empty, 'p1', swarmTab('t1', 'Empty Host'));
    assertTreeInvariants(empty);
    expect(findLeaf(empty.root, 'p1')?.tabs).toEqual(['swarm:t1']);
    expect(findLeaf(empty.root, 'p1')?.activeTabId).toBe('swarm:t1');
  });

  it('pruneThread cleans up associated per-thread swarm tab without affecting other swarms', () => {
    let state = createInitialLayout('t1');
    state = openTabInPaneBackground(state, 'p1', swarmTab('t1', 'Swarm 1'));
    state = openThreadInPane(state, 'p1', 't2');
    state = openTabInPaneBackground(state, 'p1', swarmTab('t2', 'Swarm 2'));
    assertTreeInvariants(state);

    state = pruneThread(state, 't1');
    assertTreeInvariants(state);
    expect(findLeaf(state.root, 'p1')?.tabs).toEqual(['t2', 'swarm:t2']);
    expect(state.tabsById?.['swarm:t1']).toBeUndefined();
    expect(state.tabsById?.['swarm:t2']).toEqual(swarmTab('t2', 'Swarm 2'));
  });

  it('persists and restores swarm tab in layout', () => {
    let state = createInitialLayout('t-root');
    const tab = swarmTab('t-root', 'Swarm');
    state = focusOrOpenTab(state, tab);
    const staleTab = swarmTab('t-missing', 'Stale Swarm');
    state = openTabInPaneBackground(state, 'p1', staleTab);
    const serialized = serializeLayout(state);
    const restored = sanitizeLayout(serialized, new Set(['t-root']), new Set());
    expect(restored).not.toBeNull();
    const leaves = listLeaves(restored!.root);
    expect(leaves[0].tabs).toEqual(['t-root', 'swarm:t-root']);
    expect(restored!.tabsById?.['swarm:t-root']).toEqual({
      kind: 'swarm',
      id: 'swarm:t-root',
      label: 'Swarm',
      rootThreadId: 't-root',
    });
    expect(restored!.tabsById?.['swarm:t-missing']).toBeUndefined();
  });

  it('strips legacy persisted vault tabs on sanitizeLayout', () => {
    const legacyWithThread = JSON.stringify({
      root: {
        kind: 'leaf',
        id: 'p1',
        tabs: ['t1', 'vault'],
        activeTabId: 'vault',
      },
      activePaneId: 'p1',
      zoomedPaneId: null,
      nextId: 2,
      tabsById: {
        vault: {
          kind: 'vault',
          id: 'vault',
          label: 'Vault',
        },
      },
    });
    const restoredWithThread = sanitizeLayout(legacyWithThread, new Set(['t1']), new Set());
    expect(restoredWithThread).not.toBeNull();
    assertTreeInvariants(restoredWithThread!);
    expect(listLeaves(restoredWithThread!.root)[0].tabs).toEqual(['t1']);
    expect(listLeaves(restoredWithThread!.root)[0].activeTabId).toBe('t1');
    expect(restoredWithThread!.tabsById?.vault).toBeUndefined();

    const legacyVaultOnly = JSON.stringify({
      root: {
        kind: 'leaf',
        id: 'p1',
        tabs: ['vault'],
        activeTabId: 'vault',
      },
      activePaneId: 'p1',
      zoomedPaneId: null,
      nextId: 2,
      tabsById: {
        vault: {
          kind: 'vault',
          id: 'vault',
          label: 'Vault',
        },
      },
    });
    const restoredEmpty = sanitizeLayout(legacyVaultOnly, new Set(), new Set());
    expect(restoredEmpty).not.toBeNull();
    assertTreeInvariants(restoredEmpty!);
    expect(listLeaves(restoredEmpty!.root)[0].tabs).toEqual([]);
    expect(listLeaves(restoredEmpty!.root)[0].activeTabId).toBeNull();
    expect(restoredEmpty!.tabsById?.vault).toBeUndefined();
  });

  it('persists and restores browser tabs cleanly in layout', () => {
    expect(browserTabId('bt-1')).toBe('browser:bt-1');
    const tab = browserTab('bt-1', 'GitHub');
    expect(tab).toEqual({
      kind: 'browser',
      id: 'browser:bt-1',
      tabId: 'bt-1',
      label: 'GitHub',
    });

    let state = createInitialLayout('t1');
    state = focusOrOpenTab(state, tab);
    assertTreeInvariants(state);
    expect(getActiveTab(state)).toEqual(tab);
    expect(isDetachableTab(getActiveTab(state))).toBe(false);
    expect(getActiveThreadId(state)).toBeNull();

    // Re-focusing focuses existing pane without duplicating.
    state = focusOrOpenTab(state, browserTab('bt-1', 'GitHub Dashboard'));
    expect(getActivePane(state).tabs).toEqual(['t1', 'browser:bt-1']);
    expect(state.tabsById?.['browser:bt-1']?.kind).toBe('browser');

    const serialized = serializeLayout(state);
    const restored = sanitizeLayout(serialized, new Set(['t1']), new Set());
    expect(restored).not.toBeNull();
    assertTreeInvariants(restored!);
    const leaves = listLeaves(restored!.root);
    expect(leaves[0].tabs).toEqual(['t1', 'browser:bt-1']);
    expect(restored!.tabsById?.['browser:bt-1']).toEqual({
      kind: 'browser',
      id: 'browser:bt-1',
      tabId: 'bt-1',
      label: 'GitHub Dashboard',
    });

    // Invalid persisted browser tab with empty tabId is dropped safely.
    const invalidJson = JSON.stringify({
      root: { kind: 'leaf', id: 'p1', tabs: ['browser:bad'], activeTabId: 'browser:bad' },
      activePaneId: 'p1',
      zoomedPaneId: null,
      nextId: 2,
      tabsById: { 'browser:bad': { kind: 'browser', id: 'browser:bad', tabId: '' } },
    });
    const cleaned = sanitizeLayout(invalidJson, new Set(), new Set());
    expect(cleaned).not.toBeNull();
    expect(listLeaves(cleaned!.root)[0].tabs).toEqual([]);
  });

  it('supports infinite recursive child-window splits inside a single TUI Screen', () => {
    const sw = swarmTab('t1', 'Swarm');
    const f1 = filesTab('/repo', 'Files 1');
    const f2 = filesTab('/repo', 'Files 2');
    const b1 = uniqueBrowserTab('bt-shared', 'Docs');
    const b2 = uniqueBrowserTab('bt-shared', 'App Preview');

    // Multiple simultaneous files & browser instances always have distinct IDs.
    expect(f1.id).not.toBe(f2.id);
    expect(b1.id).not.toBe(b2.id);
    expect(b1.tabId).toBe('bt-shared');
    expect(b2.tabId).toBe('bt-shared');
    expect(browserTab('bt-x', 'A', 'inst-1').id).toBe('browser:bt-x#inst-1');
    expect(browserTab('bt-x', 'B', 'inst-2').id).toBe('browser:bt-x#inst-2');
    expect(browserTab('bt-x', 'Plain').id).toBe('browser:bt-x');

    // Chat + Swarm
    let chatSwarm = createInitialLayout('t1');
    chatSwarm = splitPane(chatSwarm, 'p1', 'horizontal', { tab: sw });
    assertTreeInvariants(chatSwarm);
    expect(listLeaves(chatSwarm.root)).toHaveLength(2);
    expect(getLayoutOwner(chatSwarm)).toEqual({ kind: 'thread', threadId: 't1' });

    // Chat + Files
    let chatFiles = createInitialLayout('t1');
    chatFiles = splitPane(chatFiles, 'p1', 'horizontal', { tab: f1 });
    assertTreeInvariants(chatFiles);
    expect(listLeaves(chatFiles.root)).toHaveLength(2);
    expect(chatFiles.tabsById?.[f1.id]).toEqual(f1);

    // Chat + Swarm + Browser + Browser + Files (5 nested H/V splits)
    let state = createInitialLayout('t1');
    state = splitPane(state, 'p1', 'horizontal', { tab: sw });
    const swarmPaneId = state.activePaneId;
    state = splitPane(state, swarmPaneId, 'vertical', { tab: b1 });
    const b1PaneId = state.activePaneId;
    state = splitPane(state, b1PaneId, 'horizontal', { tab: b2 });
    const b2PaneId = state.activePaneId;
    state = splitPane(state, 'p1', 'vertical', { tab: f2 });
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(5);
    expect(state.tabsById?.[sw.id]).toEqual(sw);
    expect(state.tabsById?.[b1.id]).toEqual(b1);
    expect(state.tabsById?.[b2.id]).toEqual(b2);
    expect(state.tabsById?.[f2.id]).toEqual(f2);
    expect(findLeaf(state.root, b1PaneId)?.tabs).toEqual([b1.id]);
    expect(findLeaf(state.root, b2PaneId)?.tabs).toEqual([b2.id]);
    expect(listLayoutTabs(state)).toHaveLength(5);

    // Serialize + sanitize roundtrip preserves every independent browser & files instance.
    const restored = sanitizeLayout(serializeLayout(state), new Set(['t1']), new Set());
    expect(restored).not.toBeNull();
    assertTreeInvariants(restored!);
    expect(listLeaves(restored!.root)).toHaveLength(5);
    expect(restored!.tabsById?.[b1.id]).toEqual(b1);
    expect(restored!.tabsById?.[b2.id]).toEqual(b2);
    expect(restored!.tabsById?.[f2.id]).toEqual(f2);
    expect(restored!.tabsById?.[sw.id]).toEqual(sw);
  });

  it('moveTabToPane and splitTabFromPane move/split tabs while preserving tabsById and collapsing emptied panes', () => {
    const sw = swarmTab('t1', 'Swarm');
    const fl = filesTab('/repo', 'Explorer');
    const br = uniqueBrowserTab('bt-1', 'Preview');
    const sa = subagentTab('t1', 'sa-1', 'Researcher');
    const ldg = ledgerTab('/repo', 'main', 3, '#003');
    const diff = workerDiffTab('/repo', '002', 'w002');

    let state = createInitialLayout('t1');
    for (const tab of [sw, fl, br, sa, ldg, diff]) {
      state = openTabInPane(state, 'p1', tab);
    }
    assertTreeInvariants(state);

    // Splitting a lone tab onto itself is a no-op.
    const single = createInitialLayout('t1');
    expect(moveTabToPane(single, 'p1', 't1', 'p1', 'right')).toBe(single);
    expect(moveTabToPane(single, 'p1', 't1', 'p1', 'left')).toBe(single);
    expect(moveTabToPane(single, 'p1', 't1', 'p1', 'top')).toBe(single);
    expect(moveTabToPane(single, 'p1', 't1', 'p1', 'bottom')).toBe(single);

    // Center drop onto same pane just activates tab.
    state = moveTabToPane(state, 'p1', sw.id, 'p1', 'center');
    expect(getActiveTab(state)).toEqual(sw);

    // Pop child tabs out into left/right/top/bottom splits.
    state = moveTabToPane(state, 'p1', fl.id, 'p1', 'right');
    const flPaneId = state.activePaneId;
    assertTreeInvariants(state);
    expect(findLeaf(state.root, 'p1')?.tabs).not.toContain(fl.id);
    expect(findLeaf(state.root, flPaneId)?.tabs).toEqual([fl.id]);
    expect(state.tabsById?.[fl.id]).toEqual(fl);

    state = moveTabToPane(state, 'p1', br.id, flPaneId, 'bottom');
    const brPaneId = state.activePaneId;
    state = moveTabToPane(state, 'p1', sa.id, 'p1', 'left');
    const saPaneId = state.activePaneId;
    state = moveTabToPane(state, 'p1', ldg.id, brPaneId, 'top');
    const ldgPaneId = state.activePaneId;
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(5);

    // All metadata preserved in tabsById across moves/splits.
    expect(state.tabsById?.[sw.id]).toEqual(sw);
    expect(state.tabsById?.[fl.id]).toEqual(fl);
    expect(state.tabsById?.[br.id]).toEqual(br);
    expect(state.tabsById?.[sa.id]).toEqual(sa);
    expect(state.tabsById?.[ldg.id]).toEqual(ldg);
    expect(state.tabsById?.[diff.id]).toEqual(diff);

    // Center move of lone tab collapses source pane cleanly.
    state = moveTabToPane(state, ldgPaneId, ldg.id, saPaneId, 'center');
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(4);
    expect(findLeaf(state.root, ldgPaneId)).toBeNull();
    expect(findLeaf(state.root, saPaneId)?.tabs).toEqual([sa.id, ldg.id]);
    expect(findLeaf(state.root, saPaneId)?.activeTabId).toBe(ldg.id);
    expect(state.activePaneId).toBe(saPaneId);

    // Edge move of lone tab collapses source pane and creates new split at target.
    state = moveTabToPane(state, brPaneId, br.id, flPaneId, 'right');
    assertTreeInvariants(state);
    expect(listLeaves(state.root)).toHaveLength(4);
    expect(findLeaf(state.root, brPaneId)).toBeNull();
    expect(getActiveTab(state)).toEqual(br);
    expect(state.tabsById?.[br.id]).toEqual(br);

    // Invalid source/target/tab returns state unchanged.
    expect(moveTabToPane(state, 'missing', br.id, flPaneId, 'center')).toBe(state);
    expect(moveTabToPane(state, flPaneId, 'missing', saPaneId, 'right')).toBe(state);

    // splitTabFromPane pops tab right/down when pane.tabs.length > 1.
    let splitTest = createInitialLayout('t1');
    splitTest = openTabInPane(splitTest, 'p1', sw);
    splitTest = openTabInPane(splitTest, 'p1', diff);
    splitTest = splitTabFromPane(splitTest, 'p1', diff.id, 'horizontal');
    assertTreeInvariants(splitTest);
    expect(listLeaves(splitTest.root)).toHaveLength(2);
    expect(findLeaf(splitTest.root, 'p1')?.tabs).toEqual(['t1', sw.id]);
    expect(getActiveTab(splitTest)).toEqual(diff);

    // Vertical split pops tab down.
    splitTest = splitTabFromPane(splitTest, 'p1', sw.id, 'vertical');
    assertTreeInvariants(splitTest);
    expect(listLeaves(splitTest.root)).toHaveLength(3);
    expect(findLeaf(splitTest.root, 'p1')?.tabs).toEqual(['t1']);
    expect(getActiveTab(splitTest)).toEqual(sw);

    // When pane has only 1 tab, splitTabFromPane opens a fresh empty split pane.
    splitTest = splitTabFromPane(splitTest, 'p1', 't1', 'horizontal');
    assertTreeInvariants(splitTest);
    expect(listLeaves(splitTest.root)).toHaveLength(4);
    expect(getActivePane(splitTest).tabs).toEqual([]);
    expect(findLeaf(splitTest.root, 'p1')?.tabs).toEqual(['t1']);
  });

  it('serializes, parses, and tracks in-memory pane-tab drag payloads', () => {
    expect(PANE_TAB_DRAG_MIME).toBe('application/x-apex-pane-tab');
    expect(getActiveTabDrag()).toBeNull();

    const payload = { screenId: 'tab-2', sourcePaneId: 'p3', tabId: 'browser:b1#1' };
    setActiveTabDrag(payload);
    expect(getActiveTabDrag()).toEqual(payload);
    expect(getActiveTabDrag()).not.toBe(payload);
    setActiveTabDrag(null);
    expect(getActiveTabDrag()).toBeNull();

    const raw = serializeTabDragPayload(payload);
    expect(parseTabDragPayload(raw)).toEqual(payload);
    expect(parseTabDragPayload('')).toBeNull();
    expect(parseTabDragPayload('{bad json')).toBeNull();
    expect(parseTabDragPayload(JSON.stringify({ screenId: '', sourcePaneId: 'p1', tabId: 't1' }))).toBeNull();
    expect(parseTabDragPayload(JSON.stringify({ screenId: 'tab-1', sourcePaneId: '  ', tabId: 't1' }))).toBeNull();
    expect(parseTabDragPayload(JSON.stringify({ screenId: 'tab-1', sourcePaneId: 'p1', tabId: 42 }))).toBeNull();
  });

  it('classifies child window kinds, resolves layout owners, and enforces single-owner layouts', () => {
    expect(isChildWindowKind('thread')).toBe(false);
    expect(isStandaloneChildOnlyKind('thread')).toBe(false);
    for (const kind of ['files', 'browser', 'swarm', 'ledger', 'worker-diff'] as const) {
      expect(isChildWindowKind(kind)).toBe(true);
      expect(isStandaloneChildOnlyKind(kind)).toBe(true);
    }
    expect(isChildWindowKind('subagent')).toBe(true);
    expect(isStandaloneChildOnlyKind('subagent')).toBe(false);

    // 1. Multiple unrelated threads -> keeps primary (active) thread + its children + allowed child threads.
    const sw1 = swarmTab('t1', 'Swarm 1');
    const sw2 = swarmTab('t2', 'Swarm 2');
    const sa1 = subagentTab('t1', 'sa-1', 'Sub 1');
    const sa2 = subagentTab('t2', 'sa-2', 'Sub 2');
    const fl = filesTab('/repo', 'Files');
    const br = uniqueBrowserTab('bt-1', 'Browser');

    let multi = createInitialLayout('t1');
    multi = openTabInPane(multi, 'p1', sw1);
    multi = openTabInPane(multi, 'p1', sa1);
    multi = openTabInPane(multi, 'p1', fl);
    multi = openTabInPane(multi, 'p1', br);
    multi = splitPane(multi, 'p1', 'horizontal', { threadId: 't2' });
    const p2 = multi.activePaneId;
    multi = openTabInPane(multi, p2, sw2);
    multi = openTabInPane(multi, p2, sa2);
    multi = openThreadInPane(multi, p2, 't-child');
    multi = activateTab(multi, 'p1', 't1');

    expect(getLayoutOwner(multi)).toEqual({ kind: 'thread', threadId: 't1' });
    expect(getLayoutOwnerThreadId(multi)).toBe('t1');

    const enforced = enforceSingleOwnerLayout(multi, new Set(['t-child']));
    assertTreeInvariants(enforced);
    const allIds = listLayoutTabs(enforced).map((entry) => entry.tab.id);
    expect(allIds).toContain('t1');
    expect(allIds).toContain('t-child');
    expect(allIds).toContain(sw1.id);
    expect(allIds).toContain(sa1.id);
    expect(allIds).toContain(fl.id);
    expect(allIds).toContain(br.id);
    expect(allIds).not.toContain('t2');
    expect(allIds).not.toContain(sw2.id);
    expect(allIds).not.toContain(sa2.id);

    // 2. Standalone child-only layout resets to an empty single leaf.
    let childOnly = createInitialLayout();
    childOnly = openTabInPane(childOnly, 'p1', fl);
    childOnly = splitPane(childOnly, 'p1', 'horizontal', { tab: br });
    expect(getLayoutOwner(childOnly)).toBeNull();
    expect(getLayoutOwnerThreadId(childOnly)).toBeNull();

    const reset = enforceSingleOwnerLayout(childOnly);
    assertTreeInvariants(reset);
    expect(reset.root.kind).toBe('leaf');
    expect(listLeaves(reset.root)[0].tabs).toEqual([]);
    expect(reset.tabsById).toEqual({});
    expect(enforceSingleOwnerLayout(reset)).toBe(reset);

    // 3. Standalone subagent Screen keeps its own files/browser windows, drops unrelated subagents & swarms.
    let saScreen = createInitialLayout();
    saScreen = openTabInPane(saScreen, 'p1', sa1);
    saScreen = splitPane(saScreen, 'p1', 'horizontal', { tab: fl });
    saScreen = splitPane(saScreen, 'p1', 'vertical', { tab: br });
    saScreen = openTabInPane(saScreen, 'p1', sa2);
    saScreen = openTabInPane(saScreen, 'p1', sw1);
    saScreen = activateTab(saScreen, 'p1', sa1.id);

    expect(getLayoutOwner(saScreen)).toEqual({
      kind: 'subagent',
      parentThreadId: 't1',
      subagentId: 'sa-1',
      tabId: sa1.id,
      label: 'Sub 1',
    });
    expect(getLayoutOwnerThreadId(saScreen)).toBeNull();

    const enforcedSa = enforceSingleOwnerLayout(saScreen);
    assertTreeInvariants(enforcedSa);
    const saIds = listLayoutTabs(enforcedSa).map((entry) => entry.tab.id);
    expect(saIds).toContain(sa1.id);
    expect(saIds).toContain(fl.id);
    expect(saIds).toContain(br.id);
    expect(saIds).not.toContain(sa2.id);
    expect(saIds).not.toContain(sw1.id);
  });

  it('prunes concluded swarm tabs and collapses empty split panes cleanly', () => {
    const sw1 = swarmTab('t1', 'Swarm 1');
    const sw2 = swarmTab('t2', 'Swarm 2');

    // Side-by-side split: Chat | Swarm -> pruning sw1 collapses the split back to Chat alone.
    let split = createInitialLayout('t1');
    split = splitPane(split, 'p1', 'horizontal', { tab: sw1 });
    expect(listLeaves(split.root)).toHaveLength(2);

    const collapsed = pruneSwarmTabs(split, (tab) => tab.rootThreadId === 't1');
    assertTreeInvariants(collapsed);
    expect(listLeaves(collapsed.root)).toHaveLength(1);
    expect(listLeaves(collapsed.root)[0].tabs).toEqual(['t1']);
    expect(collapsed.tabsById?.[sw1.id]).toBeUndefined();

    // Shared pane with other tabs: pruning sw1 leaves t1 and unrelated sw2 intact.
    let stacked = createInitialLayout('t1');
    stacked = openTabInPane(stacked, 'p1', sw1);
    stacked = openTabInPane(stacked, 'p1', sw2);
    const pruned = pruneSwarmTabs(stacked, (tab) => tab.rootThreadId === 't1');
    assertTreeInvariants(pruned);
    expect(listLeaves(pruned.root)[0].tabs).toEqual(['t1', sw2.id]);
  });
});
