import { describe, expect, it } from 'vitest';
import {
  filesTab,
  getActiveThreadId,
  type LayoutState,
  listLeaves,
  listLayoutTabs,
  openTabInPane,
  openThreadInPane,
  splitPane,
  subagentTab,
  swarmTab,
  uniqueBrowserTab,
} from './layout';
import {
  addScreen,
  addWorkspaceTab,
  closeActiveInScreenStrip,
  closeActiveInTabStrip,
  closeScreen,
  closeTabInScreen,
  createInitialScreenStrip,
  createInitialTabStrip,
  cycleScreen,
  cycleWorkspaceTab,
  deserializeTabStrip,
  findScreenWithTab,
  focusOrOpenThreadInParentScreen,
  focusOrOpenThreadScreen,
  getActiveScreen,
  getActiveWorkspaceTab,
  getScreenOwner,
  getScreenOwnerThreadId,
  isScreenEmpty,
  openSubagentAsOwnScreen,
  openSubagentInParentScreen,
  threadAncestry,
  pruneThreadFromTabStrip,
  selectScreen,
  selectWorkspaceTab,
  serializeTabStrip,
  updateActiveTabLayout,
} from './tabs';

describe('per-tab pane layouts (TabStripState)', () => {
  it('isolates pane splits per tab (Tab 1 = 1 pane, Tab 2 = TUI + Swarm + Browser triple split, Tab 3 = 1 pane)', () => {
    const sw = swarmTab('t2', 'Swarm');
    const br = uniqueBrowserTab('bt-1', 'Preview');

    let strip = createInitialTabStrip();
    strip = updateActiveTabLayout(strip, (l) => openThreadInPane(l, l.activePaneId, 't1'));

    // Tab 2: single TUI + Swarm + Browser triple split
    strip = addWorkspaceTab(strip);
    const tab2Id = strip.activeTabId;
    strip = updateActiveTabLayout(strip, (l) => {
      let next = openThreadInPane(l, l.activePaneId, 't2');
      next = splitPane(next, next.activePaneId, 'horizontal', { tab: sw });
      next = splitPane(next, next.activePaneId, 'vertical', { tab: br });
      return next;
    });

    // Tab 3: single pane
    strip = addWorkspaceTab(strip);
    const tab3Id = strip.activeTabId;

    expect(strip.tabs).toHaveLength(3);
    expect(listLeaves(strip.tabs[0].layout.root)).toHaveLength(1);
    expect(listLeaves(strip.tabs[1].layout.root)).toHaveLength(3);
    expect(listLeaves(strip.tabs[2].layout.root)).toHaveLength(1);

    // Cycling tabs preserves each tab's layout
    strip = selectWorkspaceTab(strip, tab2Id);
    expect(listLeaves(getActiveWorkspaceTab(strip).layout.root)).toHaveLength(3);
    strip = cycleWorkspaceTab(strip, 1);
    expect(strip.activeTabId).toBe(tab3Id);
    expect(listLeaves(getActiveWorkspaceTab(strip).layout.root)).toHaveLength(1);

    // Serialize + deserialize roundtrip
    const json = serializeTabStrip(strip);
    const restored = deserializeTabStrip(json, new Set(['t1', 't2']));
    expect(restored).not.toBeNull();
    expect(restored!.tabs).toHaveLength(3);
    expect(listLeaves(restored!.tabs[0].layout.root)).toHaveLength(1);
    expect(listLeaves(restored!.tabs[1].layout.root)).toHaveLength(3);
    expect(listLeaves(restored!.tabs[2].layout.root)).toHaveLength(1);
    expect(restored!.tabs[1].ownerThreadId).toBe('t2');
    expect(getScreenOwner(restored!.tabs[1])).toEqual({ kind: 'thread', threadId: 't2' });
    expect(getScreenOwnerThreadId(restored!.tabs[1])).toBe('t2');
    expect(findScreenWithTab(restored!, br.id)?.id).toBe(tab2Id);
    expect(restored!.tabs[1].layout.tabsById?.[sw.id]).toEqual(sw);
    expect(restored!.tabs[1].layout.tabsById?.[br.id]).toEqual(br);
  });

  it('enforces 1-TUI-per-Screen via focusOrOpenThreadScreen', () => {
    let strip = createInitialTabStrip();
    expect(isScreenEmpty(getActiveScreen(strip))).toBe(true);

    // Opening thread t1 in an empty Screen populates that Screen.
    strip = focusOrOpenThreadScreen(strip, 't1');
    expect(strip.tabs).toHaveLength(1);
    expect(getActiveScreen(strip).ownerThreadId).toBe('t1');
    expect(isScreenEmpty(getActiveScreen(strip))).toBe(false);

    // Opening thread t2 while t1 Screen is active creates a new top-level Screen.
    strip = focusOrOpenThreadScreen(strip, 't2');
    expect(strip.tabs).toHaveLength(2);
    expect(strip.activeTabId).toBe(strip.tabs[1].id);
    expect(getActiveScreen(strip).ownerThreadId).toBe('t2');
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('t1');

    // Selecting t1 again focuses its existing Screen without duplicating.
    strip = focusOrOpenThreadScreen(strip, 't1');
    expect(strip.tabs).toHaveLength(2);
    expect(strip.activeTabId).toBe(strip.tabs[0].id);
  });

  it('migrates legacy persisted tabStrips safely under single-owner rules', () => {
    // 1. Multiple unrelated threads split across panes -> keeps active pane's thread t2.
    const splitThreads = JSON.stringify({
      version: 2,
      activeTabId: 'tab-1',
      nextTabId: 2,
      tabs: [
        {
          id: 'tab-1',
          layout: {
            root: {
              kind: 'split',
              id: 's2',
              direction: 'horizontal',
              ratio: 0.5,
              first: { kind: 'leaf', id: 'p1', tabs: ['t1'], activeTabId: 't1' },
              second: { kind: 'leaf', id: 'p2', tabs: ['t2'], activeTabId: 't2' },
            },
            activePaneId: 'p2',
            zoomedPaneId: null,
            nextId: 3,
            tabsById: {},
          },
        },
      ],
    });
    const restoredSplit = deserializeTabStrip(splitThreads, new Set(['t1', 't2']));
    expect(restoredSplit).not.toBeNull();
    expect(restoredSplit!.tabs[0].ownerThreadId).toBe('t2');
    expect(listLayoutTabs(restoredSplit!.tabs[0].layout).map((e) => e.tab.id)).toEqual(['t2']);

    // 2. Multiple unrelated threads in same pane -> keeps active t1 + its children, drops t2 + swarm:t2.
    const fl = filesTab('/repo', 'Files');
    const br = uniqueBrowserTab('bt-1', 'Docs');
    const samePaneThreads = JSON.stringify({
      version: 2,
      activeTabId: 'tab-1',
      nextTabId: 2,
      tabs: [
        {
          id: 'tab-1',
          layout: {
            root: {
              kind: 'leaf',
              id: 'p1',
              tabs: ['t1', 'swarm:t1', fl.id, br.id, 't2', 'swarm:t2'],
              activeTabId: 't1',
            },
            activePaneId: 'p1',
            zoomedPaneId: null,
            nextId: 2,
            tabsById: {
              'swarm:t1': swarmTab('t1', 'Swarm 1'),
              'swarm:t2': swarmTab('t2', 'Swarm 2'),
              [fl.id]: fl,
              [br.id]: br,
            },
          },
        },
      ],
    });
    const restoredSamePane = deserializeTabStrip(samePaneThreads, new Set(['t1', 't2']));
    expect(restoredSamePane).not.toBeNull();
    expect(restoredSamePane!.tabs[0].ownerThreadId).toBe('t1');
    expect(listLeaves(restoredSamePane!.tabs[0].layout.root)[0].tabs).toEqual([
      't1',
      'swarm:t1',
      fl.id,
      br.id,
    ]);

    // 3. Standalone disconnected files/browser/swarm Screen -> empty Launcher Screen.
    const standaloneChildren = JSON.stringify({
      version: 2,
      activeTabId: 'tab-1',
      nextTabId: 2,
      tabs: [
        {
          id: 'tab-1',
          layout: {
            root: {
              kind: 'leaf',
              id: 'p1',
              tabs: [fl.id, br.id, 'swarm:t1'],
              activeTabId: fl.id,
            },
            activePaneId: 'p1',
            zoomedPaneId: null,
            nextId: 2,
            tabsById: {
              [fl.id]: fl,
              [br.id]: br,
              'swarm:t1': swarmTab('t1', 'Swarm 1'),
            },
          },
        },
      ],
    });
    const restoredEmpty = deserializeTabStrip(standaloneChildren, new Set(['t1']));
    expect(restoredEmpty).not.toBeNull();
    expect(isScreenEmpty(restoredEmpty!.tabs[0])).toBe(true);
    expect(restoredEmpty!.tabs[0].ownerThreadId).toBeUndefined();

    // 4. Standalone subagent Screen with child files + browser survives intact.
    const sa = subagentTab('t1', 'sa-1', 'Analyst');
    const standaloneSubagent = JSON.stringify({
      version: 2,
      activeTabId: 'tab-1',
      nextTabId: 2,
      tabs: [
        {
          id: 'tab-1',
          layout: {
            root: {
              kind: 'split',
              id: 's2',
              direction: 'horizontal',
              ratio: 0.5,
              first: { kind: 'leaf', id: 'p1', tabs: [sa.id], activeTabId: sa.id },
              second: { kind: 'leaf', id: 'p2', tabs: [fl.id, br.id], activeTabId: fl.id },
            },
            activePaneId: 'p1',
            zoomedPaneId: null,
            nextId: 3,
            tabsById: {
              [sa.id]: sa,
              [fl.id]: fl,
              [br.id]: br,
            },
          },
        },
      ],
    });
    const restoredSa = deserializeTabStrip(standaloneSubagent, new Set(['t1']));
    expect(restoredSa).not.toBeNull();
    expect(getScreenOwner(restoredSa!.tabs[0])).toEqual({
      kind: 'subagent',
      parentThreadId: 't1',
      subagentId: 'sa-1',
      tabId: sa.id,
      label: 'Analyst',
    });
    expect(listLeaves(restoredSa!.tabs[0].layout.root)).toHaveLength(2);
    expect(restoredSa!.tabs[0].ownerThreadId).toBeUndefined();
  });

  it('opens subagents as their own Screen that can split child windows', () => {
    const sa = subagentTab('t1', 'sa-9', 'Verifier');
    const fl = filesTab('/repo', 'Diff Files');
    const br = uniqueBrowserTab('bt-sa', 'Report');

    let strip = createInitialTabStrip();
    strip = focusOrOpenThreadScreen(strip, 't1');
    strip = openSubagentAsOwnScreen(strip, sa);
    expect(strip.tabs).toHaveLength(2);
    const saScreenId = strip.activeTabId;
    expect(getScreenOwner(getActiveScreen(strip))).toEqual({
      kind: 'subagent',
      parentThreadId: 't1',
      subagentId: 'sa-9',
      tabId: sa.id,
      label: 'Verifier',
    });

    // Re-opening focuses the existing subagent Screen without duplicating.
    strip = selectScreen(strip, strip.tabs[0].id);
    strip = openSubagentAsOwnScreen(strip, sa);
    expect(strip.tabs).toHaveLength(2);
    expect(strip.activeTabId).toBe(saScreenId);

    // Split child files and browser windows inside the subagent Screen.
    strip = updateActiveTabLayout(strip, (l) => {
      let next = splitPane(l, l.activePaneId, 'horizontal', { tab: fl });
      next = splitPane(next, next.activePaneId, 'vertical', { tab: br });
      return next;
    });
    expect(listLeaves(getActiveScreen(strip).layout.root)).toHaveLength(3);
  });

  it('closeTabInScreen, closeActiveInTabStrip, and pruneThreadFromTabStrip never leave orphan child Screens', () => {
    const fl = filesTab('/repo', 'Files');
    const br = uniqueBrowserTab('bt-1', 'Browser');

    let strip = createInitialTabStrip();
    strip = focusOrOpenThreadScreen(strip, 't1');
    strip = updateActiveTabLayout(strip, (l) => {
      let next = splitPane(l, l.activePaneId, 'horizontal', { tab: fl });
      next = openTabInPane(next, next.activePaneId, br);
      return next;
    });
    const screen1Id = strip.activeTabId;
    const childPaneId = getActiveScreen(strip).layout.activePaneId;

    // Closing a child window leaves parent TUI Screen intact.
    strip = closeTabInScreen(strip, screen1Id, childPaneId, br.id);
    expect(strip.tabs).toHaveLength(1);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('t1');

    // Open a second TUI Screen with a child window, then Cmd+W on the parent TUI closes the whole Screen.
    strip = focusOrOpenThreadScreen(strip, 't2');
    strip = updateActiveTabLayout(strip, (l) => splitPane(l, l.activePaneId, 'horizontal', { tab: fl }));
    strip = updateActiveTabLayout(strip, (l) => ({ ...l, activePaneId: 'p1' }));
    expect(strip.tabs).toHaveLength(2);
    strip = closeActiveInTabStrip(strip);
    expect(strip.tabs).toHaveLength(1);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('t1');

    // Closing the last Screen's parent TUI resets it to an empty Launcher Screen.
    strip = closeTabInScreen(strip, screen1Id, 'p1', 't1');
    expect(strip.tabs).toHaveLength(1);
    expect(isScreenEmpty(strip.tabs[0])).toBe(true);

    // pruneThreadFromTabStrip removes Screens owned by the pruned thread without orphan children.
    strip = focusOrOpenThreadScreen(strip, 't1');
    strip = updateActiveTabLayout(strip, (l) => splitPane(l, l.activePaneId, 'horizontal', { tab: fl }));
    strip = focusOrOpenThreadScreen(strip, 't2');
    strip = updateActiveTabLayout(strip, (l) => splitPane(l, l.activePaneId, 'horizontal', { tab: br }));
    strip = pruneThreadFromTabStrip(strip, 't2');
    expect(strip.tabs).toHaveLength(1);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('t1');

    // Pruning the last remaining owner resets to empty Launcher Screen.
    strip = pruneThreadFromTabStrip(strip, 't1');
    expect(strip.tabs).toHaveLength(1);
    expect(isScreenEmpty(strip.tabs[0])).toBe(true);
  });

  it('closes empty tab on Cmd+W when multiple tabs exist', () => {
    let strip = createInitialTabStrip();
    strip = addWorkspaceTab(strip);
    expect(strip.tabs).toHaveLength(2);
    strip = closeActiveInTabStrip(strip);
    expect(strip.tabs).toHaveLength(1);
  });

  it('supports Screen aliases and strips legacy persisted settings tabs on deserializeTabStrip', () => {
    let strip = createInitialScreenStrip();
    strip = addScreen(strip);
    expect(strip.tabs).toHaveLength(2);
    const firstId = strip.tabs[0].id;
    strip = selectScreen(strip, firstId);
    expect(getActiveScreen(strip).id).toBe(firstId);
    strip = cycleScreen(strip, 1);
    expect(getActiveScreen(strip).id).toBe(strip.tabs[1].id);
    strip = closeScreen(strip, strip.tabs[1].id);
    expect(strip.tabs).toHaveLength(1);
    strip = closeActiveInScreenStrip(strip);
    expect(strip.tabs).toHaveLength(1);

    const legacyWithSettings = JSON.stringify({
      version: 2,
      activeTabId: 'tab-1',
      nextTabId: 2,
      tabs: [
        {
          id: 'tab-1',
          layout: {
            root: { kind: 'leaf', id: 'p1', tabs: ['t1', 'settings'], activeTabId: 'settings' },
            activePaneId: 'p1',
            zoomedPaneId: null,
            nextId: 2,
            tabsById: { settings: { kind: 'settings', id: 'settings', label: 'Settings' } },
          },
        },
      ],
    });
    const restored = deserializeTabStrip(legacyWithSettings, new Set(['t1']));
    expect(restored).not.toBeNull();
    const leaf = listLeaves(restored!.tabs[0].layout.root)[0];
    expect(leaf.tabs).toEqual(['t1']);
    expect(leaf.activeTabId).toBe('t1');
    expect(restored!.tabs[0].layout.tabsById?.settings).toBeUndefined();
  });
});

describe('child threads stay inside their parent Screen', () => {
  const parents: Record<string, string> = { child: 'root', grand: 'child' };
  const parentOf = (id: string): string | undefined => parents[id];
  const tabIds = (screen: { layout: LayoutState }): string[] =>
    listLeaves(screen.layout.root).flatMap((leaf) => leaf.tabs);
  const ids = new Set(['root', 'child', 'grand', 'other']);

  it('puts a grandchild into the root Screen', () => {
    let strip = focusOrOpenThreadScreen(createInitialTabStrip(), 'root');
    strip = focusOrOpenThreadScreen(strip, 'other');
    strip = focusOrOpenThreadInParentScreen(strip, 'grand', parentOf);
    expect(strip.tabs).toHaveLength(2);
    expect(strip.activeTabId).toBe(strip.tabs[0].id);
    expect(tabIds(strip.tabs[0])).toEqual(['root', 'grand']);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('root');
  });

  it('survives self-referencing, cyclic and missing parents', () => {
    const cyclic = (id: string): string | undefined => ({ a: 'b', b: 'a', self: 'self' })[id];
    expect(threadAncestry('a', cyclic)).toEqual(['b']);
    expect(threadAncestry('self', cyclic)).toEqual([]);
    expect(threadAncestry('orphan', cyclic)).toEqual([]);
    for (const id of ['self', 'orphan']) {
      const strip = focusOrOpenThreadInParentScreen(createInitialTabStrip(), id, cyclic);
      expect(strip.tabs).toHaveLength(1);
      expect(getScreenOwnerThreadId(strip.tabs[0])).toBe(id);
    }
    const loop = focusOrOpenThreadInParentScreen(createInitialTabStrip(), 'a', cyclic);
    expect(loop.tabs).toHaveLength(1);
    expect(getScreenOwnerThreadId(loop.tabs[0])).toBe('b');
  });

  it('reuses the existing pane of a child or subagent in a split', () => {
    let strip = focusOrOpenThreadScreen(createInitialTabStrip(), 'root');
    strip = updateActiveTabLayout(strip, (l) =>
      splitPane(l, l.activePaneId, 'horizontal', {
        tab: { kind: 'thread', id: 'child', threadId: 'child' },
      }),
    );
    const sub = subagentTab('root', 'sa-1');
    strip = updateActiveTabLayout(strip, (l) => openTabInPane(l, l.activePaneId, sub));
    strip = updateActiveTabLayout(strip, (l) => openThreadInPane(l, 'p1', 'root'));
    for (const next of [
      focusOrOpenThreadInParentScreen(strip, 'child', parentOf),
      openSubagentInParentScreen(strip, sub, parentOf),
    ]) {
      expect(next.tabs).toHaveLength(1);
      expect(listLeaves(next.tabs[0].layout.root)).toHaveLength(2);
      expect(tabIds(next.tabs[0])).toEqual(['root', 'child', sub.id]);
      expect(next.tabs[0].layout.activePaneId).not.toBe('p1');
      expect(getScreenOwnerThreadId(next.tabs[0])).toBe('root');
    }
  });

  it('absorbs a lone leftover child Screen but keeps one with other tabs', () => {
    let lone = focusOrOpenThreadScreen(createInitialTabStrip(), 'root');
    lone = focusOrOpenThreadScreen(lone, 'child');
    const absorbed = focusOrOpenThreadInParentScreen(lone, 'child', parentOf);
    expect(absorbed.tabs).toHaveLength(1);
    expect(tabIds(absorbed.tabs[0])).toEqual(['root', 'child']);
    expect(getScreenOwnerThreadId(absorbed.tabs[0])).toBe('root');

    const busy = updateActiveTabLayout(lone, (l) =>
      openTabInPane(l, l.activePaneId, filesTab('/repo')),
    );
    const kept = focusOrOpenThreadInParentScreen(busy, 'child', parentOf);
    expect(kept.tabs).toHaveLength(2);
    expect(kept.activeTabId).toBe(kept.tabs[1].id);
    expect(tabIds(kept.tabs[1])).toHaveLength(2);
    expect(getScreenOwnerThreadId(kept.tabs[1])).toBe('child');
  });

  it('keeps the parent as owner while the child is active', () => {
    let strip = focusOrOpenThreadInParentScreen(createInitialTabStrip(), 'child', parentOf);
    expect(getActiveThreadId(strip.tabs[0].layout)).toBe('child');
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('root');
    strip = focusOrOpenThreadScreen(strip, 'child');
    expect(strip.tabs[0].ownerThreadId).toBe('root');
    strip = updateActiveTabLayout(strip, (l) =>
      openTabInPane(l, l.activePaneId, filesTab('/repo')),
    );
    const files = tabIds(strip.tabs[0])[2];
    strip = closeTabInScreen(strip, strip.tabs[0].id, 'p1', files);
    expect(strip.tabs[0].ownerThreadId).toBe('root');
    strip = pruneThreadFromTabStrip(strip, 'other');
    expect(strip.tabs[0].ownerThreadId).toBe('root');
    strip = pruneThreadFromTabStrip(strip, 'root');
    expect(strip.tabs).toHaveLength(1);
    expect(strip.tabs[0].ownerThreadId).toBe('child');
  });

  it('round trips with the child active, keeping both tabs and the parent as owner', () => {
    const sub = subagentTab('child', 'sa-2');
    let strip = openSubagentInParentScreen(createInitialTabStrip(), sub, parentOf);
    strip = focusOrOpenThreadInParentScreen(strip, 'child', parentOf);
    const restored = deserializeTabStrip(serializeTabStrip(strip), ids, undefined, parentOf)!;
    expect(restored.tabs).toHaveLength(1);
    expect(tabIds(restored.tabs[0])).toEqual(['root', 'child', sub.id]);
    expect(restored.tabs[0].ownerThreadId).toBe('root');
    expect(getScreenOwnerThreadId(restored.tabs[0])).toBe('root');

    // Without a persisted owner the topmost ancestor present wins.
    const raw = JSON.parse(serializeTabStrip(strip));
    delete raw.tabs[0].ownerThreadId;
    const recovered = deserializeTabStrip(JSON.stringify(raw), ids, undefined, parentOf)!;
    expect(recovered.tabs[0].ownerThreadId).toBe('root');
    expect(tabIds(recovered.tabs[0])).toEqual(['root', 'child', sub.id]);
  });

  it('still gives an explicit "Open in Own Screen" subagent its own Screen', () => {
    let strip = focusOrOpenThreadScreen(createInitialTabStrip(), 'root');
    strip = openSubagentAsOwnScreen(strip, subagentTab('root', 'sa-1'));
    expect(strip.tabs).toHaveLength(2);
    expect(getScreenOwner(strip.tabs[1])?.kind).toBe('subagent');
  });
});
