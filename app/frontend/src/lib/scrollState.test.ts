import { describe, expect, it, vi } from 'vitest';
import {
  bottomOffset,
  consumesScroll,
  createViewportSync,
  followsInput,
  followsScroll,
  listScrollTop,
  readerTarget,
  scrollKeyDirection,
  type ReaderLayout,
} from './scrollState';
import { blockMeasureKey, buildLayoutMetrics, computeVirtualWindow } from './virtual';

function view(scrollTop: number, scrollHeight = 1200, clientHeight = 200) {
  return { scrollTop, scrollHeight, clientHeight };
}

function layout(ids: string[], heights: number[], origin = 10): ReaderLayout {
  const blocks = ids.map((id) => ({ id, kind: 'user' as const, text: id }));
  const measured = new Map(blocks.map((b, i) => [blockMeasureKey(b), heights[i]]));
  return { blocks, metrics: buildLayoutMetrics(blocks, measured), origin };
}

describe('scroll intent', () => {
  it('discards the old DOM baseline after hidden layout or a reused canvas', () => {
    expect(followsScroll(true, undefined, view(0, 9000))).toBe(true);
    expect(followsScroll(false, undefined, view(1000))).toBe(false);
  });

  it('releases on the first upward input before native scroll and ignores stale readback', () => {
    const live = view(1000);
    const pinned = followsInput(true, -0.25, live);
    expect(pinned).toBe(false);
    expect(followsScroll(pinned, 1000, live)).toBe(false);
    expect(followsInput(false, 1, live)).toBe(true);
    expect(followsInput(false, 1, view(500))).toBe(false);
    expect(followsInput(true, -1, view(0, 100))).toBe(true);
    expect(followsInput(true, 0, live)).toBe(true);
  });

  it('ignores programmatic readback after layout growth and browser clamps on shrink', () => {
    expect(followsScroll(true, 1000, view(1000, 3900))).toBe(true);
    expect(followsScroll(true, 1000, view(500, 700))).toBe(true);
    expect(followsScroll(true, 1000, view(0, 100))).toBe(true);
    expect(followsScroll(true, 1000, view(799.5, 1000))).toBe(true);
  });

  it('keeps a pin when layout clamps to zero and regrows before the scroll event', () => {
    const regrown = view(0, 27335);
    expect(followsScroll(true, 27135, regrown, false)).toBe(true);
    expect(followsScroll(true, 27135, regrown, true)).toBe(false);
    expect(followsScroll(true, 1000, view(997, 1400), false)).toBe(true);
  });

  it('detects even a short active drag during growth and only follows again on return', () => {
    expect(followsScroll(true, 1000, view(997, 1400), true)).toBe(false);
    expect(followsScroll(true, 1000, view(989), true)).toBe(false);
    expect(followsScroll(false, 989, view(993))).toBe(false);
    expect(followsScroll(false, 993, view(999))).toBe(true);
  });

  it('releases on Ctrl+Home and Cmd+ArrowUp while leaving modified shortcuts alone', () => {
    for (const key of ['Home', 'ArrowUp']) {
      expect(followsInput(true, scrollKeyDirection(key, false, true), view(1000))).toBe(false);
    }
    expect(scrollKeyDirection('End', false, true)).toBe(1);
    expect(scrollKeyDirection('ArrowDown', false, true)).toBe(1);
    expect(scrollKeyDirection(' ', false, true)).toBe(0);
    expect(scrollKeyDirection('PageUp', false, true)).toBe(0);
  });

  it('keeps explicit search/focus jumps unpinned even when clamped to the tail', () => {
    expect(followsScroll(false, 1000, view(1000))).toBe(false);
    expect(followsScroll(false, 1000, view(1000, 4500))).toBe(false);
    expect(followsScroll(false, 1000, view(990, 1190))).toBe(false);
  });

  it('lets nested scroll regions consume wheel, touch and key directions up to their edges', () => {
    expect(consumesScroll(view(3), -1, false)).toBe(true);
    expect(consumesScroll(view(0), -1, false)).toBe(false);
    expect(consumesScroll(view(0), -1, true)).toBe(true);
    expect(consumesScroll(view(0), 1, false)).toBe(true);
    expect(consumesScroll(view(1000), 1, false)).toBe(false);
    expect(consumesScroll(view(0, 100), -1, true)).toBe(false);
    for (const key of ['Home', 'PageUp', 'ArrowUp']) expect(scrollKeyDirection(key, false)).toBe(-1);
    for (const key of ['End', 'PageDown', 'ArrowDown']) expect(scrollKeyDirection(key, false)).toBe(1);
    expect(scrollKeyDirection(' ', true)).toBe(-1);
    expect(scrollKeyDirection(' ', false)).toBe(1);
    expect(scrollKeyDirection('Enter', false)).toBe(0);
  });
});

describe('virtual coordinates and reader anchoring', () => {
  it('renders the tail on wake, pane resize and thread reuse despite stale DOM offsets', () => {
    const ids = Array.from({ length: 400 }, (_, i) => String(i));
    const { metrics } = layout(ids, ids.map(() => 40.25));
    for (const [stale, height] of [[0, 600], [1234, 717], [80000, 301]]) {
      const top = listScrollTop(true, stale, 56.5, metrics.totalHeight, height);
      const win = computeVirtualWindow(metrics, top, height);
      expect(win.topSpacerPx).toBeLessThanOrEqual(metrics.totalHeight - height);
      expect(win.endIndex).toBe(ids.length);
    }
    expect(listScrollTop(false, 120, 56.5, metrics.totalHeight, 600)).toBe(63.5);
    expect(listScrollTop(false, 15, 56.5, metrics.totalHeight, 600)).toBe(0);
  });

  it('compensates only rows fully above the reader, including fractional adjustments', () => {
    const ids = ['a', 'b', 'c', 'd'];
    const before = layout(ids, [50, 50, 900, 100]);
    const after = layout(ids, [70, 49.75, 100, 600]);
    expect(readerTarget(before, after, view(110), 110).top).toBe(129.75);
    expect(readerTarget(before, after, view(109), 109).top).toBe(129);
    expect(readerTarget(before, after, view(25), 25).top).toBe(25);
    expect(readerTarget(after, after, view(130), 130, -0.25).top).toBe(129.75);
    expect(readerTarget(after, before, view(130), 130, -0.25).top).toBe(110);
  });

  it('uses live movement during history fetch and excludes appended output and the removed banner', () => {
    const before = layout(['a', 'b', 'c'], [100, 100, 800], 54.5);
    const page = layout(['x', 'y', 'a', 'b', 'c', 'new'], [300, 200, 150, 120, 800, 900]);
    // Reader moved from the load bar to b. Include x, y and growth of a only.
    const { top } = readerTarget(before, page, view(180, 2480), 0);
    expect(top).toBe(685.5);
    expect(readerTarget(page, page, view(top, 2480), top).top).toBe(top);
    const measured = layout(['x', 'y', 'a', 'b', 'c', 'new'], [320, 195, 150, 120, 800, 1100]);
    expect(readerTarget(page, measured, view(top, 2695), top).top).toBe(top + 15);
    expect(readerTarget(before, page, view(0, 2480), 0).top).toBe(455.5);
  });

  it.each([0, 24])('keeps the original first row through late prepend growth at %i', (start) => {
    const before = layout(['a', 'b'], [100, 800], 46);
    const ids = ['x', 'y', 'a', 'b'];
    const page = layout(ids, [300, 200, 100, 800]);
    const first = readerTarget(before, page, view(start, 1424), start);
    expect(first.top).toBe(start + 464);
    expect(first.anchor?.offset).toBe(start - 46);
    const anchored = { ...page, anchor: first.anchor };
    const measured = layout(ids, [300, 700, 100, 800]);
    const second = readerTarget(anchored, measured, view(first.top, 1924), first.top);
    expect(second.top).toBe(first.top + 500);
    expect(measured.origin + measured.metrics.offsets[2] - second.top).toBe(46 - start);

    // Moving into y or jumping there explicitly releases the old first row.
    const moved = readerTarget(anchored, measured, view(first.top - 10, 1924), first.top);
    expect(moved.top).toBe(first.top - 10);
    expect(moved.anchor).toBeUndefined();
    expect(readerTarget(page, measured, view(first.top, 1924), first.top).top).toBe(first.top);
  });

  it('counts browser clamping once when the rows above shrink and tolerates eviction', () => {
    const before = layout(['a', 'b'], [800, 390]);
    const after = layout(['a', 'b'], [600, 390]);
    expect(readerTarget(before, after, view(800, 1000), 950).top).toBe(750);
    expect(readerTarget(before, layout(['c'], [900]), view(450), 450).top).toBe(450);
  });
});

describe('bottom settling', () => {
  function frames() {
    const callbacks = new Map<number, FrameRequestCallback>();
    let id = 0;
    return {
      requestAnimationFrame(cb: FrameRequestCallback) {
        callbacks.set(++id, cb);
        return id;
      },
      cancelAnimationFrame(key: number) { callbacks.delete(key); },
      advance() {
        for (const [key, cb] of [...callbacks]) {
          callbacks.delete(key);
          cb(0);
        }
      },
      callbacks,
    };
  }

  it('coalesces ticks, corrects unmeasured tail growth, stops and restarts on a late resize', async () => {
    const clock = frames();
    const dom = view(50);
    const sync = vi.fn(() => {
      const gap = bottomOffset(dom) - dom.scrollTop;
      dom.scrollTop = bottomOffset(dom);
      return gap > 2 ? 'growing' as const : 'pinned' as const;
    });
    const loop = createViewportSync(async () => {}, sync, clock);
    const first = loop.schedule();
    void loop.schedule();
    expect(sync).not.toHaveBeenCalled();
    await first;
    expect(sync).toHaveBeenCalledTimes(1);
    expect(dom.scrollTop).toBe(1000);
    dom.scrollHeight += 350;
    clock.advance();
    expect(dom.scrollTop).toBe(1350);
    clock.advance();
    expect(clock.callbacks.size).toBe(0);
    dom.clientHeight = 150;
    await loop.schedule();
    expect(dom.scrollTop).toBe(1400);
  });

  it('cancels pending ticks and frames on switch, hide, destroy or input', async () => {
    const clock = frames();
    const sync = vi.fn(() => 'growing' as const);
    const loop = createViewportSync(async () => {}, sync, clock);
    const stale = loop.schedule();
    loop.cancel();
    await stale;
    expect(sync).not.toHaveBeenCalled();
    await loop.schedule();
    const [queued] = clock.callbacks.values();
    loop.cancel();
    expect(clock.callbacks.size).toBe(0);
    queued(0);
    expect(sync).toHaveBeenCalledTimes(1);
  });

  it('bounds perpetual growth and does not schedule retries for a reader', async () => {
    const clock = frames();
    let pinned = true;
    const sync = vi.fn(() => pinned ? 'growing' as const : 'done' as const);
    const loop = createViewportSync(async () => {}, sync, clock);
    await loop.schedule();
    for (let i = 0; i < 10; i++) clock.advance();
    expect(sync).toHaveBeenCalledTimes(5);
    pinned = false;
    await loop.schedule();
    expect(clock.callbacks.size).toBe(0);
  });
});
