import { describe, expect, it, vi } from 'vitest';
import {
  elementSwallowsKeybinds,
  ensureVisibleActiveFocus,
  findSpatialNeighbor,
  installGlobalTuiNavigation,
  isInsideChatCanvas,
  isInsideCollapsibleOrStreamBlock,
  isTextEntryElement,
  listFocusableElements,
  shouldAutoFocusComposer,
  stepLinearFocus,
  type RectLike,
} from './tuiNav';
import { listLeaves, subagentTab } from './layout';
import {
  createInitialTabStrip,
  focusOrOpenThreadInParentScreen,
  focusOrOpenThreadScreen,
  getScreenOwnerThreadId,
  openSubagentInParentScreen,
  type TabStripState,
  type WorkspaceTab,
} from './tabs';

interface MockElement {
  id: string;
  tagName: string;
  type?: string;
  disabled?: boolean;
  hidden?: boolean;
  isContentEditable?: boolean;
  rect: RectLike;
  attrs: Record<string, string>;
  classes: Set<string>;
  closestMatches: Set<string>;
  children: MockElement[];
  focusCount: number;
  getBoundingClientRect(): RectLike;
  getAttribute(name: string): string | null;
  hasAttribute(name: string): boolean;
  closest(selector: string): MockElement | null;
  contains(other: unknown): boolean;
  querySelectorAll(selector: string): MockElement[];
  focus(): void;
  classList: { contains(name: string): boolean };
}

function makeRect(left: number, top: number, width: number, height: number): RectLike {
  return {
    left,
    top,
    right: left + width,
    bottom: top + height,
    width,
    height,
  };
}

function makeEl(
  id: string,
  rect: RectLike,
  opts: {
    tagName?: string;
    type?: string;
    disabled?: boolean;
    hidden?: boolean;
    isContentEditable?: boolean;
    attrs?: Record<string, string>;
    classes?: string[];
    closestMatches?: string[];
    children?: MockElement[];
  } = {},
): MockElement {
  const attrs = opts.attrs ?? {};
  const classes = new Set(opts.classes ?? []);
  const closestMatches = new Set(opts.closestMatches ?? []);
  const children = opts.children ?? [];

  const el: MockElement = {
    id,
    tagName: (opts.tagName ?? 'BUTTON').toUpperCase(),
    type: opts.type,
    disabled: opts.disabled,
    hidden: opts.hidden,
    isContentEditable: opts.isContentEditable,
    rect,
    attrs,
    classes,
    closestMatches,
    children,
    focusCount: 0,
    getBoundingClientRect() {
      return el.rect;
    },
    getAttribute(name: string) {
      return name in el.attrs ? el.attrs[name] : null;
    },
    hasAttribute(name: string) {
      return name in el.attrs;
    },
    closest(selector: string) {
      const parts = selector.split(',').map((s) => s.trim());
      for (const part of parts) {
        if (el.closestMatches.has(part)) return el;
      }
      return null;
    },
    contains(other: unknown) {
      if (other === el) return true;
      return el.children.some((c) => c.contains(other));
    },
    querySelectorAll() {
      const all: MockElement[] = [];
      const walk = (nodes: MockElement[]) => {
        for (const n of nodes) {
          all.push(n);
          walk(n.children);
        }
      };
      walk(el.children);
      return all;
    },
    focus() {
      el.focusCount += 1;
    },
    classList: {
      contains(name: string) {
        return classes.has(name);
      },
    },
  };
  return el;
}

describe('isTextEntryElement', () => {
  it('detects textareas, text-like inputs, contenteditable, and editor/native-arrow scopes', () => {
    const r = makeRect(0, 0, 100, 30);
    expect(isTextEntryElement(makeEl('ta', r, { tagName: 'textarea' }))).toBe(true);
    expect(isTextEntryElement(makeEl('in-default', r, { tagName: 'input' }))).toBe(true);
    expect(isTextEntryElement(makeEl('in-text', r, { tagName: 'input', type: 'text' }))).toBe(true);
    expect(isTextEntryElement(makeEl('in-search', r, { tagName: 'input', type: 'search' }))).toBe(true);
    expect(isTextEntryElement(makeEl('in-url', r, { tagName: 'input', type: 'url' }))).toBe(true);
    expect(isTextEntryElement(makeEl('in-email', r, { tagName: 'input', type: 'email' }))).toBe(true);
    expect(isTextEntryElement(makeEl('in-pw', r, { tagName: 'input', type: 'password' }))).toBe(true);
    expect(isTextEntryElement(makeEl('in-num', r, { tagName: 'input', type: 'number' }))).toBe(true);
    expect(
      isTextEntryElement(makeEl('ce', r, { tagName: 'div', attrs: { contenteditable: 'true' } })),
    ).toBe(true);
    expect(isTextEntryElement(makeEl('ce-prop', r, { tagName: 'div', isContentEditable: true }))).toBe(
      true,
    );
    expect(
      isTextEntryElement(makeEl('cm', r, { tagName: 'div', closestMatches: ['.cm-editor'] })),
    ).toBe(true);
    expect(
      isTextEntryElement(
        makeEl('native', r, { tagName: 'div', closestMatches: ['[data-tui-native-arrows]'] }),
      ),
    ).toBe(true);
  });

  it('returns false for buttons, non-text inputs, selects, and nullish values', () => {
    const r = makeRect(0, 0, 100, 30);
    expect(isTextEntryElement(makeEl('btn', r, { tagName: 'button' }))).toBe(false);
    expect(isTextEntryElement(makeEl('chk', r, { tagName: 'input', type: 'checkbox' }))).toBe(false);
    expect(isTextEntryElement(makeEl('rad', r, { tagName: 'input', type: 'radio' }))).toBe(false);
    expect(isTextEntryElement(makeEl('sub', r, { tagName: 'input', type: 'submit' }))).toBe(false);
    expect(isTextEntryElement(makeEl('sel', r, { tagName: 'select' }))).toBe(false);
    expect(isTextEntryElement(null)).toBe(false);
    expect(isTextEntryElement(undefined)).toBe(false);
  });
});

describe('findSpatialNeighbor', () => {
  it('navigates cleanly in all 4 directions across a 2x2 grid', () => {
    const a = makeEl('A', makeRect(0, 0, 100, 32));
    const b = makeEl('B', makeRect(120, 0, 100, 32));
    const c = makeEl('C', makeRect(0, 48, 100, 32));
    const d = makeEl('D', makeRect(120, 48, 100, 32));
    const all = [a, b, c, d];

    expect(findSpatialNeighbor(a, 'ArrowRight', all)).toBe(b);
    expect(findSpatialNeighbor(a, 'ArrowDown', all)).toBe(c);
    expect(findSpatialNeighbor(a, 'ArrowLeft', all)).toBeNull();
    expect(findSpatialNeighbor(a, 'ArrowUp', all)).toBeNull();

    expect(findSpatialNeighbor(d, 'ArrowLeft', all)).toBe(c);
    expect(findSpatialNeighbor(d, 'ArrowUp', all)).toBe(b);
    expect(findSpatialNeighbor(d, 'ArrowRight', all)).toBeNull();
    expect(findSpatialNeighbor(d, 'ArrowDown', all)).toBeNull();

    // Also supports plain directional labels.
    expect(findSpatialNeighbor(b, 'down', all)).toBe(d);
    expect(findSpatialNeighbor(c, 'right', all)).toBe(d);
  });

  it('walks across a horizontal toolbar and drops cleanly into a wide pane below', () => {
    const t1 = makeEl('t1', makeRect(10, 10, 40, 24));
    const t2 = makeEl('t2', makeRect(56, 10, 40, 24));
    const t3 = makeEl('t3', makeRect(102, 10, 40, 24));
    const prompt = makeEl('prompt', makeRect(10, 56, 380, 60));
    const cardLeft = makeEl('cardLeft', makeRect(10, 136, 180, 36));
    const cardRight = makeEl('cardRight', makeRect(210, 136, 180, 36));
    const all = [t1, t2, t3, prompt, cardLeft, cardRight];

    expect(findSpatialNeighbor(t1, 'ArrowRight', all)).toBe(t2);
    expect(findSpatialNeighbor(t2, 'ArrowRight', all)).toBe(t3);
    expect(findSpatialNeighbor(t2, 'ArrowDown', all)).toBe(prompt);
    expect(findSpatialNeighbor(prompt, 'ArrowUp', all)).toBe(t3);
    // Symmetric tie below wide prompt favors first (leftmost) aligned card.
    expect(findSpatialNeighbor(prompt, 'ArrowDown', all)).toBe(cardLeft);
    expect(findSpatialNeighbor(cardLeft, 'ArrowRight', all)).toBe(cardRight);
  });

  it('jumps seamlessly from sidebar into nearest main-pane control (aligned and half-plane fallback)', () => {
    const sideItem = makeEl('side', makeRect(10, 200, 180, 28));
    const paneTop = makeEl('paneTop', makeRect(240, 80, 320, 28));
    const paneMid = makeEl('paneMid', makeRect(240, 212, 320, 28));
    const paneBot = makeEl('paneBot', makeRect(240, 310, 320, 28));

    // Aligned row wins when vertically overlapping.
    expect(findSpatialNeighbor(sideItem, 'ArrowRight', [sideItem, paneTop, paneMid, paneBot])).toBe(
      paneMid,
    );

    // Smooth fallback to closest vertical neighbor when nothing strictly overlaps vertically.
    const paneNear = makeEl('paneNear', makeRect(240, 255, 320, 28));
    expect(findSpatialNeighbor(sideItem, 'ArrowRight', [sideItem, paneTop, paneNear, paneBot])).toBe(
      paneNear,
    );
  });

  it('ignores enclosing ancestor containers and zero-sized hidden candidates', () => {
    const row1 = makeEl('row1', makeRect(10, 50, 200, 26));
    const row2 = makeEl('row2', makeRect(10, 80, 200, 26));
    const hiddenRow = makeEl('hidden', makeRect(10, 65, 0, 0));
    const listbox = makeEl('listbox', makeRect(0, 40, 220, 300), {
      tagName: 'div',
      children: [row1, row2, hiddenRow],
    });

    expect(findSpatialNeighbor(row1, 'ArrowDown', [listbox, row1, hiddenRow, row2])).toBe(row2);
  });
});

describe('stepLinearFocus', () => {
  it('wraps cleanly forward and backward across candidates', () => {
    const items = ['a', 'b', 'c'];
    expect(stepLinearFocus('a', 1, items)).toBe('b');
    expect(stepLinearFocus('c', 1, items)).toBe('a');
    expect(stepLinearFocus('a', -1, items)).toBe('c');
    expect(stepLinearFocus(null, 1, items)).toBe('a');
    expect(stepLinearFocus(null, -1, items)).toBe('c');
    expect(stepLinearFocus('missing', 1, items)).toBe('a');
    expect(stepLinearFocus('a', 1, [])).toBeNull();
  });
});

describe('listFocusableElements & ensureVisibleActiveFocus', () => {
  it('filters out disabled, hidden, inert, and zero-area controls', () => {
    const good = makeEl('good', makeRect(0, 0, 80, 24));
    const disabledBtn = makeEl('disabled', makeRect(0, 30, 80, 24), { disabled: true });
    const ariaDisabled = makeEl('aria-dis', makeRect(0, 60, 80, 24), {
      attrs: { 'aria-disabled': 'true' },
    });
    const zeroRect = makeEl('zero', makeRect(0, 90, 0, 24));
    const hiddenInput = makeEl('hid', makeRect(0, 120, 80, 24), {
      tagName: 'input',
      type: 'hidden',
    });
    const insideAriaHidden = makeEl('in-hidden', makeRect(0, 150, 80, 24), {
      closestMatches: ['[aria-hidden="true"]'],
    });

    const root = makeEl('root', makeRect(0, 0, 800, 600), {
      tagName: 'div',
      children: [good, disabledBtn, ariaDisabled, zeroRect, hiddenInput, insideAriaHidden],
    });

    const list = listFocusableElements(root as unknown as ParentNode);
    expect(list).toEqual([good]);
  });

  it('prefers data-tui-autofocus, then aria-selected, then .active, then first visible control', () => {
    const first = makeEl('first', makeRect(0, 0, 80, 24));
    const activeCls = makeEl('active', makeRect(0, 30, 80, 24), { classes: ['active'] });
    const selected = makeEl('selected', makeRect(0, 60, 80, 24), {
      attrs: { 'aria-selected': 'true' },
    });
    const auto = makeEl('auto', makeRect(0, 90, 80, 24), {
      attrs: { 'data-tui-autofocus': '' },
    });

    const body = makeEl('body', makeRect(0, 0, 1000, 800), { tagName: 'body' });

    const rootAll = makeEl('r1', makeRect(0, 0, 800, 600), {
      tagName: 'div',
      children: [first, activeCls, selected, auto],
    });
    expect(
      ensureVisibleActiveFocus(rootAll as unknown as HTMLElement, { activeElement: body, body }),
    ).toBe(auto);
    expect(auto.focusCount).toBe(1);

    const rootNoAuto = makeEl('r2', makeRect(0, 0, 800, 600), {
      tagName: 'div',
      children: [first, activeCls, selected],
    });
    expect(
      ensureVisibleActiveFocus(rootNoAuto as unknown as HTMLElement, { activeElement: null, body }),
    ).toBe(selected);
    expect(selected.focusCount).toBe(1);

    const rootActiveOnly = makeEl('r3', makeRect(0, 0, 800, 600), {
      tagName: 'div',
      children: [first, activeCls],
    });
    expect(
      ensureVisibleActiveFocus(rootActiveOnly as unknown as HTMLElement, {
        activeElement: body,
        body,
      }),
    ).toBe(activeCls);
    expect(activeCls.focusCount).toBe(1);

    const rootPlain = makeEl('r4', makeRect(0, 0, 800, 600), {
      tagName: 'div',
      children: [first],
    });
    expect(
      ensureVisibleActiveFocus(rootPlain as unknown as HTMLElement, { activeElement: body, body }),
    ).toBe(first);
    expect(first.focusCount).toBe(1);
  });

  it('preserves focus when a visible interactive element inside scope already has focus, and recovers when outside or hidden', () => {
    const body = makeEl('body', makeRect(0, 0, 1000, 800), { tagName: 'body' });
    const a = makeEl('a', makeRect(0, 0, 80, 24));
    const b = makeEl('b', makeRect(0, 30, 80, 24));
    const outside = makeEl('outside', makeRect(500, 0, 80, 24));
    const hiddenFocused = makeEl('hiddenFocused', makeRect(0, 0, 0, 0));
    const focusSpy = vi.spyOn(a, 'focus');

    const scope = makeEl('scope', makeRect(0, 0, 400, 600), {
      tagName: 'div',
      children: [a, b, hiddenFocused],
    });

    // Already focused visible child -> preserved, no extra focus() call.
    expect(
      ensureVisibleActiveFocus(scope as unknown as HTMLElement, { activeElement: b, body }),
    ).toBe(b);
    expect(focusSpy).not.toHaveBeenCalled();

    // Active element outside scope -> recovers to `a`.
    expect(
      ensureVisibleActiveFocus(scope as unknown as HTMLElement, { activeElement: outside, body }),
    ).toBe(a);
    expect(focusSpy).toHaveBeenCalledTimes(1);

    // Active element hidden (0x0 rect) -> recovers to `a`.
    expect(
      ensureVisibleActiveFocus(scope as unknown as HTMLElement, {
        activeElement: hiddenFocused,
        body,
      }),
    ).toBe(a);
    expect(focusSpy).toHaveBeenCalledTimes(2);
  });

  it('installGlobalTuiNavigation is SSR/headless-safe when document is absent', () => {
    const cleanup = installGlobalTuiNavigation();
    expect(typeof cleanup).toBe('function');
    expect(() => cleanup()).not.toThrow();
  });

  it('detects targets inside [data-slot="chat-canvas"] including text nodes via parentElement', () => {
    const r = makeRect(0, 0, 200, 100);
    const inCanvas = makeEl('stream', r, {
      tagName: 'div',
      closestMatches: ['[data-slot="chat-canvas"]'],
    });
    const textNode = { parentElement: inCanvas };
    const outside = makeEl('sidebar', r, { tagName: 'aside' });

    expect(isInsideChatCanvas(inCanvas)).toBe(true);
    expect(isInsideChatCanvas(textNode)).toBe(true);
    expect(isInsideChatCanvas(outside)).toBe(false);
    expect(isInsideChatCanvas(null)).toBe(false);
  });

  it('does not force-focus stream controls on chat-canvas whitespace clicks, while preserving recovery outside chat canvas', async () => {
    const collapsibleBtn = makeEl('collapsible', makeRect(20, 40, 220, 24), { tagName: 'button' });
    const streamWhitespace = makeEl('stream', makeRect(0, 0, 500, 400), {
      tagName: 'div',
      closestMatches: ['[data-slot="chat-canvas"]'],
      children: [collapsibleBtn],
    });
    const sidebarBtn = makeEl('sidebarBtn', makeRect(10, 10, 180, 28), { tagName: 'button' });
    const sidebarWhitespace = makeEl('sidebar', makeRect(0, 0, 220, 400), {
      tagName: 'aside',
      children: [sidebarBtn],
    });
    const body = makeEl('body', makeRect(0, 0, 1000, 800), {
      tagName: 'body',
      children: [collapsibleBtn, sidebarBtn],
    });

    const listeners = new Map<string, Set<(event: unknown) => void>>();
    const docAttrs: Record<string, string> = {};
    const mockDoc = {
      documentElement: {
        setAttribute(k: string, v: string) {
          docAttrs[k] = v;
        },
        removeAttribute(k: string) {
          delete docAttrs[k];
        },
      },
      body,
      activeElement: body as unknown,
      querySelectorAll() {
        return [];
      },
      addEventListener(type: string, fn: (event: unknown) => void) {
        if (!listeners.has(type)) listeners.set(type, new Set());
        listeners.get(type)!.add(fn);
      },
      removeEventListener(type: string, fn: (event: unknown) => void) {
        listeners.get(type)?.delete(fn);
      },
    };

    vi.stubGlobal('document', mockDoc);
    try {
      const cleanup = installGlobalTuiNavigation({
        root: body as unknown as HTMLElement,
      });

      // Flush initial mount focus microtask and reset focus state to body.
      await Promise.resolve();
      collapsibleBtn.focusCount = 0;
      sidebarBtn.focusCount = 0;
      mockDoc.activeElement = body;

      // Whitespace click inside chat canvas must NOT force-focus collapsible button.
      for (const fn of listeners.get('pointerup') ?? []) {
        fn({ button: 0, target: streamWhitespace });
      }
      for (const fn of listeners.get('click') ?? []) {
        fn({ button: 0, target: streamWhitespace });
      }
      await Promise.resolve();
      expect(collapsibleBtn.focusCount).toBe(0);
      expect(sidebarBtn.focusCount).toBe(0);

      // Whitespace click outside chat canvas still triggers focus recovery.
      for (const fn of listeners.get('click') ?? []) {
        fn({ button: 0, target: sidebarWhitespace });
      }
      await Promise.resolve();
      expect(collapsibleBtn.focusCount).toBe(1);

      cleanup();
    } finally {
      vi.unstubAllGlobals();
    }
  });
});

describe('elementSwallowsKeybinds', () => {
  it('returns false for nullish, non-object values, and the composer promptEl itself', () => {
    const r = makeRect(0, 0, 200, 60);
    const promptEl = makeEl('prompt', r, {
      tagName: 'textarea',
      closestMatches: ['[role="dialog"]'],
    });

    expect(elementSwallowsKeybinds(null)).toBe(false);
    expect(elementSwallowsKeybinds(undefined)).toBe(false);
    expect(elementSwallowsKeybinds('text')).toBe(false);
    expect(elementSwallowsKeybinds(42)).toBe(false);
    expect(elementSwallowsKeybinds(promptEl, promptEl)).toBe(false);
  });

  it('returns true for inputs, textareas, selects, editable elements, and swallowing roles/attributes', () => {
    const r = makeRect(0, 0, 120, 32);

    expect(elementSwallowsKeybinds(makeEl('in-text', r, { tagName: 'input', type: 'text' }))).toBe(
      true,
    );
    expect(elementSwallowsKeybinds(makeEl('in-chk', r, { tagName: 'input', type: 'checkbox' }))).toBe(
      true,
    );
    expect(elementSwallowsKeybinds(makeEl('in-rad', r, { tagName: 'input', type: 'radio' }))).toBe(
      true,
    );
    expect(elementSwallowsKeybinds(makeEl('in-rng', r, { tagName: 'input', type: 'range' }))).toBe(
      true,
    );
    expect(elementSwallowsKeybinds(makeEl('ta', r, { tagName: 'textarea' }))).toBe(true);
    expect(elementSwallowsKeybinds(makeEl('sel', r, { tagName: 'select' }))).toBe(true);

    expect(
      elementSwallowsKeybinds(makeEl('ce-true', r, { tagName: 'div', attrs: { contenteditable: 'true' } })),
    ).toBe(true);
    expect(
      elementSwallowsKeybinds(makeEl('ce-empty', r, { tagName: 'div', attrs: { contenteditable: '' } })),
    ).toBe(true);
    expect(
      elementSwallowsKeybinds(
        makeEl('ce-plain', r, { tagName: 'div', attrs: { contenteditable: 'plaintext-only' } }),
      ),
    ).toBe(true);
    expect(
      elementSwallowsKeybinds(makeEl('ce-prop', r, { tagName: 'div', isContentEditable: true })),
    ).toBe(true);

    for (const role of ['dialog', 'menu', 'listbox', 'combobox']) {
      expect(
        elementSwallowsKeybinds(makeEl(`role-${role}`, r, { tagName: 'div', attrs: { role } })),
      ).toBe(true);
    }
    expect(
      elementSwallowsKeybinds(makeEl('aria-modal', r, { tagName: 'div', attrs: { 'aria-modal': 'true' } })),
    ).toBe(true);
    expect(
      elementSwallowsKeybinds(
        makeEl('swallow', r, { tagName: 'div', attrs: { 'data-swallows-keys': 'true' } }),
      ),
    ).toBe(true);
  });

  it('detects descendants inside swallowing containers via closest and parentElement fallback', () => {
    const r = makeRect(0, 0, 120, 32);
    const selectors = [
      '[role="dialog"]',
      '[role="menu"]',
      '[role="listbox"]',
      '[role="combobox"]',
      '[data-swallows-keys="true"]',
      '[aria-modal="true"]',
      '.cm-editor',
      '[data-tui-native-arrows]',
    ];
    for (const sel of selectors) {
      expect(
        elementSwallowsKeybinds(
          makeEl(`child-${sel}`, r, { tagName: 'button', closestMatches: [sel] }),
        ),
      ).toBe(true);
    }

    const menu = makeEl('menu', r, { tagName: 'div', attrs: { role: 'menu' } });
    const textNode = { parentElement: menu };
    expect(elementSwallowsKeybinds(textNode)).toBe(true);

    const plainParent = makeEl('plain', r, { tagName: 'div' });
    expect(elementSwallowsKeybinds({ parentElement: plainParent })).toBe(false);
  });

  it('returns false for contenteditable="false", passive containers, links, and ordinary buttons', () => {
    const r = makeRect(0, 0, 120, 32);
    expect(
      elementSwallowsKeybinds(
        makeEl('ce-false', r, { tagName: 'div', attrs: { contenteditable: 'false' } }),
      ),
    ).toBe(false);
    expect(elementSwallowsKeybinds(makeEl('body', r, { tagName: 'body' }))).toBe(false);
    expect(elementSwallowsKeybinds(makeEl('html', r, { tagName: 'html' }))).toBe(false);
    expect(elementSwallowsKeybinds(makeEl('pane', r, { tagName: 'div', classes: ['pane'] }))).toBe(
      false,
    );
    expect(elementSwallowsKeybinds(makeEl('tab', r, { tagName: 'div', classes: ['tab'] }))).toBe(
      false,
    );
    expect(
      elementSwallowsKeybinds(makeEl('canvas', r, { tagName: 'div', classes: ['chat-canvas'] })),
    ).toBe(false);
    expect(
      elementSwallowsKeybinds(makeEl('wrap', r, { tagName: 'div', classes: ['stream-wrap'] })),
    ).toBe(false);
    expect(elementSwallowsKeybinds(makeEl('btn', r, { tagName: 'button' }))).toBe(false);
    expect(elementSwallowsKeybinds(makeEl('link', r, { tagName: 'a' }))).toBe(false);
  });
});

describe('isInsideCollapsibleOrStreamBlock', () => {
  it('detects collapsible-block, collapsible-trigger, data-block-id directly and via closest', () => {
    const r = makeRect(0, 0, 200, 40);
    expect(
      isInsideCollapsibleOrStreamBlock(
        makeEl('cb', r, { tagName: 'div', attrs: { 'data-slot': 'collapsible-block' } }),
      ),
    ).toBe(true);
    expect(
      isInsideCollapsibleOrStreamBlock(
        makeEl('ct', r, { tagName: 'button', attrs: { 'data-slot': 'collapsible-trigger' } }),
      ),
    ).toBe(true);
    expect(
      isInsideCollapsibleOrStreamBlock(
        makeEl('bid', r, { tagName: 'div', attrs: { 'data-block-id': 'b1' } }),
      ),
    ).toBe(true);

    expect(
      isInsideCollapsibleOrStreamBlock(
        makeEl('in-cb', r, { tagName: 'span', closestMatches: ['[data-slot="collapsible-block"]'] }),
      ),
    ).toBe(true);
    expect(
      isInsideCollapsibleOrStreamBlock(
        makeEl('in-ct', r, {
          tagName: 'span',
          closestMatches: ['[data-slot="collapsible-trigger"]'],
        }),
      ),
    ).toBe(true);
    expect(
      isInsideCollapsibleOrStreamBlock(
        makeEl('in-bid', r, { tagName: 'span', closestMatches: ['[data-block-id]'] }),
      ),
    ).toBe(true);
  });

  it('walks parentElement for text nodes without closest and rejects non-block elements', () => {
    const r = makeRect(0, 0, 200, 40);
    const trigger = makeEl('ct', r, {
      tagName: 'button',
      attrs: { 'data-slot': 'collapsible-trigger' },
    });
    const textNode = { parentElement: trigger };
    const deepTextNode = { parentElement: { parentElement: trigger } };
    const outside = makeEl('outside', r, { tagName: 'button' });

    expect(isInsideCollapsibleOrStreamBlock(textNode)).toBe(true);
    expect(isInsideCollapsibleOrStreamBlock(deepTextNode)).toBe(true);
    expect(isInsideCollapsibleOrStreamBlock(outside)).toBe(false);
    expect(isInsideCollapsibleOrStreamBlock({ parentElement: outside })).toBe(false);
    expect(isInsideCollapsibleOrStreamBlock(null)).toBe(false);
    expect(isInsideCollapsibleOrStreamBlock(undefined)).toBe(false);
    expect(isInsideCollapsibleOrStreamBlock('str')).toBe(false);
  });
});

describe('shouldAutoFocusComposer', () => {
  const r = makeRect(0, 0, 200, 40);

  it('allows auto-focus when tabbing back into active TUI with passive or navigation elements focused', () => {
    const passiveTargets: unknown[] = [
      null,
      undefined,
      makeEl('body', r, { tagName: 'body' }),
      makeEl('pane', r, { tagName: 'div', classes: ['pane'] }),
      makeEl('tab', r, { tagName: 'div', classes: ['tab'] }),
      makeEl('chat-canvas', r, { tagName: 'div', classes: ['chat-canvas'] }),
      makeEl('stream-wrap', r, { tagName: 'div', classes: ['stream-wrap'] }),
      makeEl('sidebar-thread', r, { tagName: 'button', classes: ['thread-row'] }),
      makeEl('top-screen-tab', r, { tagName: 'button', attrs: { role: 'tab' } }),
    ];

    for (const activeElement of passiveTargets) {
      expect(
        shouldAutoFocusComposer({
          focused: true,
          modalOpen: false,
          hasTextSelection: false,
          activeElement,
        }),
      ).toBe(true);
    }
  });

  it('returns false when unfocused, modalOpen, pending permission, pending vault request, or text selection is active', () => {
    const body = makeEl('body', r, { tagName: 'body' });
    expect(shouldAutoFocusComposer({ focused: false, activeElement: body })).toBe(false);
    expect(
      shouldAutoFocusComposer({ focused: true, modalOpen: true, activeElement: body }),
    ).toBe(false);
    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasPendingPermission: true,
        activeElement: body,
      }),
    ).toBe(false);
    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasPendingVaultRequest: true,
        activeElement: body,
      }),
    ).toBe(false);
    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasPendingQuestion: true,
        activeElement: body,
      }),
    ).toBe(false);
    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasTextSelection: true,
        activeElement: body,
      }),
    ).toBe(false);
  });

  it('detects visible [aria-modal="true"] fallback and ignores unrelated non-modal [role="dialog"]', () => {
    const body = makeEl('body', r, { tagName: 'body' });
    const visibleModal = makeEl('modal', makeRect(0, 0, 400, 300), {
      tagName: 'div',
      attrs: { 'aria-modal': 'true', role: 'dialog' },
    });
    const hiddenModal = makeEl('hidden-modal', makeRect(0, 0, 0, 0), {
      tagName: 'div',
      attrs: { 'aria-modal': 'true', role: 'dialog' },
    });
    const nonModalDialog = makeEl('popover', makeRect(0, 0, 200, 120), {
      tagName: 'div',
      attrs: { role: 'dialog' },
    });

    const queryResults = { value: [] as MockElement[] };
    const mockDoc = {
      activeElement: body as unknown,
      querySelectorAll(selector: string) {
        if (selector === '[aria-modal="true"]') {
          return queryResults.value;
        }
        return [];
      },
    };

    vi.stubGlobal('document', mockDoc);
    try {
      // Visible aria-modal="true" blocks auto-focus.
      queryResults.value = [visibleModal];
      expect(shouldAutoFocusComposer({ focused: true, hasTextSelection: false })).toBe(false);

      // Hidden / zero-size aria-modal="true" does not block.
      queryResults.value = [hiddenModal];
      expect(shouldAutoFocusComposer({ focused: true, hasTextSelection: false })).toBe(true);

      // Non-modal [role="dialog"] popover does not block when focus is outside it.
      queryResults.value = [nonModalDialog];
      expect(
        shouldAutoFocusComposer({
          focused: true,
          hasTextSelection: false,
          activeElement: body,
        }),
      ).toBe(true);

      // Explicit modalOpen: false overrides DOM check.
      queryResults.value = [visibleModal];
      expect(
        shouldAutoFocusComposer({
          focused: true,
          modalOpen: false,
          hasTextSelection: false,
          activeElement: body,
        }),
      ).toBe(true);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('uses window.getSelection() fallback when hasTextSelection is omitted', () => {
    const body = makeEl('body', r, { tagName: 'body' });
    const mockWindow = {
      getSelection: () => ({ isCollapsed: false, toString: () => 'selected text' }),
    };
    vi.stubGlobal('window', mockWindow);
    try {
      expect(
        shouldAutoFocusComposer({ focused: true, modalOpen: false, activeElement: body }),
      ).toBe(false);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('blocks when activeElement swallows keybinds, allows contenteditable="false" and promptEl', () => {
    const promptEl = makeEl('prompt', r, { tagName: 'textarea' });
    const otherTextarea = makeEl('other-ta', r, { tagName: 'textarea' });
    const inputText = makeEl('input-text', r, { tagName: 'input', type: 'text' });
    const inputCheck = makeEl('input-check', r, { tagName: 'input', type: 'checkbox' });
    const select = makeEl('select', r, { tagName: 'select' });
    const ceTrue = makeEl('ce-true', r, { tagName: 'div', attrs: { contenteditable: 'true' } });
    const ceEmpty = makeEl('ce-empty', r, { tagName: 'div', attrs: { contenteditable: '' } });
    const cePlain = makeEl('ce-plain', r, {
      tagName: 'div',
      attrs: { contenteditable: 'plaintext-only' },
    });
    const ceProp = makeEl('ce-prop', r, { tagName: 'div', isContentEditable: true });
    const ceFalse = makeEl('ce-false', r, { tagName: 'div', attrs: { contenteditable: 'false' } });
    const inMenu = makeEl('in-menu', r, { tagName: 'button', closestMatches: ['[role="menu"]'] });
    const inDialog = makeEl('in-dialog', r, {
      tagName: 'button',
      closestMatches: ['[role="dialog"]'],
    });
    const inListbox = makeEl('in-lb', r, {
      tagName: 'div',
      closestMatches: ['[role="listbox"]'],
    });
    const inCombo = makeEl('in-cb', r, {
      tagName: 'div',
      closestMatches: ['[role="combobox"]'],
    });
    const inSwallow = makeEl('in-swallow', r, {
      tagName: 'button',
      closestMatches: ['[data-swallows-keys="true"]'],
    });

    for (const el of [
      otherTextarea,
      inputText,
      inputCheck,
      select,
      ceTrue,
      ceEmpty,
      cePlain,
      ceProp,
      inMenu,
      inDialog,
      inListbox,
      inCombo,
      inSwallow,
    ]) {
      expect(
        shouldAutoFocusComposer({
          focused: true,
          modalOpen: false,
          hasTextSelection: false,
          activeElement: el,
          promptEl,
        }),
      ).toBe(false);
    }

    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasTextSelection: false,
        activeElement: ceFalse,
        promptEl,
      }),
    ).toBe(true);
    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasTextSelection: false,
        activeElement: promptEl,
        promptEl,
      }),
    ).toBe(true);
  });

  it('guards focused collapsible/stream blocks only when focus is inside one', () => {
    const body = makeEl('body', r, { tagName: 'body' });
    const tabBtn = makeEl('tab-btn', r, { tagName: 'button', attrs: { role: 'tab' } });
    const inTrigger = makeEl('in-trigger', r, {
      tagName: 'button',
      closestMatches: ['[data-slot="collapsible-trigger"]'],
    });
    const inBlock = makeEl('in-block', r, {
      tagName: 'div',
      closestMatches: ['[data-slot="collapsible-block"]'],
    });
    const inDataBlock = makeEl('in-data-block', r, {
      tagName: 'button',
      closestMatches: ['[data-block-id]'],
    });

    for (const activeElement of [inTrigger, inBlock, inDataBlock]) {
      expect(
        shouldAutoFocusComposer({
          focused: true,
          modalOpen: false,
          hasTextSelection: false,
          focusedBlockId: 'b1',
          activeElement,
        }),
      ).toBe(false);
    }

    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasTextSelection: false,
        focusedBlockId: 'b1',
        activeElement: body,
      }),
    ).toBe(true);
    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasTextSelection: false,
        focusedBlockId: 'b1',
        activeElement: tabBtn,
      }),
    ).toBe(true);
    expect(
      shouldAutoFocusComposer({
        focused: true,
        modalOpen: false,
        hasTextSelection: false,
        focusedBlockId: null,
        activeElement: inTrigger,
      }),
    ).toBe(true);
  });
});

describe('child threads and native subagents open in the parent Screen', () => {
  const parents: Record<string, string> = { child: 'parent' };
  const parentOf = (id: string): string | undefined => parents[id];
  const sub = subagentTab('parent', 'sa-1', 'Scout');
  const tabIds = (screen: WorkspaceTab): string[] =>
    listLeaves(screen.layout.root).flatMap((leaf) => leaf.tabs);

  const withParentAndOther = (): TabStripState =>
    focusOrOpenThreadScreen(focusOrOpenThreadScreen(createInitialTabStrip(), 'parent'), 'other');

  it('adds a child thread to the existing parent Screen', () => {
    const strip = focusOrOpenThreadInParentScreen(withParentAndOther(), 'child', parentOf);
    expect(strip.tabs).toHaveLength(2);
    expect(strip.activeTabId).toBe(strip.tabs[0].id);
    expect(tabIds(strip.tabs[0])).toEqual(['parent', 'child']);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('parent');
  });

  it('creates the parent Screen first when a child thread has none', () => {
    const strip = focusOrOpenThreadInParentScreen(createInitialTabStrip(), 'child', parentOf);
    expect(strip.tabs).toHaveLength(1);
    expect(tabIds(strip.tabs[0])).toEqual(['parent', 'child']);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('parent');
  });

  it('adds a native subagent to the existing parent Screen', () => {
    const strip = openSubagentInParentScreen(withParentAndOther(), sub, parentOf);
    expect(strip.tabs).toHaveLength(2);
    expect(strip.activeTabId).toBe(strip.tabs[0].id);
    expect(tabIds(strip.tabs[0])).toEqual(['parent', sub.id]);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('parent');
  });

  it('creates the parent Screen first when a native subagent has none', () => {
    const strip = openSubagentInParentScreen(createInitialTabStrip(), sub, parentOf);
    expect(strip.tabs).toHaveLength(1);
    expect(tabIds(strip.tabs[0])).toEqual(['parent', sub.id]);
    expect(getScreenOwnerThreadId(strip.tabs[0])).toBe('parent');
  });
});
