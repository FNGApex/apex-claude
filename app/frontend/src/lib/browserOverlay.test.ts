import { describe, expect, it, vi } from 'vitest';
import {
  MIN_OVERLAY_DIMENSION_DIP,
  buildOverlayBoundsKey,
  canShowEmbeddedOverlay,
  computeEmbeddedOverlayBounds,
  createEmbeddedOverlayController,
  normalizeUIScale,
  type EmbeddedOverlayBounds,
  type EmbeddedOverlayEligibility,
} from './browserOverlay';

function eligibleState(
  overrides: Partial<EmbeddedOverlayEligibility & { windowId: string }> = {},
): EmbeddedOverlayEligibility & { windowId: string } {
  return {
    tabId: 'bt-1',
    windowId: 'main',
    isEmbedded: true,
    isActiveTab: true,
    tabNotFound: false,
    tabState: 'active',
    overlaySuppressed: false,
    vaultPopoverOpen: false,
    slotConnected: true,
    slotHidden: false,
    ...overrides,
  };
}

describe('normalizeUIScale', () => {
  it('returns positive finite scales and falls back to 1 otherwise', () => {
    expect(normalizeUIScale(1)).toBe(1);
    expect(normalizeUIScale(1.25)).toBe(1.25);
    expect(normalizeUIScale(0.85)).toBe(0.85);
    expect(normalizeUIScale(0)).toBe(1);
    expect(normalizeUIScale(-1.5)).toBe(1);
    expect(normalizeUIScale(Number.NaN)).toBe(1);
    expect(normalizeUIScale(Number.POSITIVE_INFINITY)).toBe(1);
  });
});

describe('computeEmbeddedOverlayBounds', () => {
  it('computes exact DIP bounds excluding topbar, sidebar, and URL bar at uiScale=1', () => {
    const bounds = computeEmbeddedOverlayBounds({
      slotRect: { left: 260, top: 108, width: 940, height: 672 },
      viewportWidth: 1200,
      viewportHeight: 800,
      uiScale: 1,
      chromeBottom: 108,
      paneRect: { left: 260, top: 108, width: 940, height: 672 },
    });

    expect(bounds).toEqual({
      x: 260,
      y: 108,
      width: 940,
      height: 672,
      visible: true,
    });
  });

  it('scales CSS pixels to exact window DIPs across non-1.0 uiScale without overflowing viewport DIPs', () => {
    // 1200x800 DIP window at uiScale=1.25 has a 960x640 CSS viewport.
    const scaled = computeEmbeddedOverlayBounds({
      slotRect: { left: 200, top: 80, width: 760, height: 560 },
      viewportWidth: 960,
      viewportHeight: 640,
      uiScale: 1.25,
    });
    expect(scaled).toEqual({
      x: 250,
      y: 100,
      width: 950,
      height: 700,
      visible: true,
    });

    // Fractional scale rounding must never overshoot viewport DIP edges.
    const fractional = computeEmbeddedOverlayBounds({
      slotRect: { left: 211.7, top: 93.6, width: 748.3, height: 546.4 },
      viewportWidth: 960,
      viewportHeight: 640,
      uiScale: 1.15,
    });
    expect(fractional.visible).toBe(true);
    expect(fractional.x + fractional.width).toBeLessThanOrEqual(Math.round(960 * 1.15));
    expect(fractional.y + fractional.height).toBeLessThanOrEqual(Math.round(640 * 1.15));
  });

  it('clips transient slot overlap strictly below chromeBottom and inside paneRect', () => {
    const clippedToChromeAndPane = computeEmbeddedOverlayBounds({
      slotRect: { left: 240, top: 0, width: 1000, height: 780 },
      viewportWidth: 1200,
      viewportHeight: 800,
      uiScale: 1,
      chromeBottom: 112,
      paneRect: { left: 260, top: 112, width: 470, height: 668 },
    });

    expect(clippedToChromeAndPane).toEqual({
      x: 260,
      y: 112,
      width: 470,
      height: 668,
      visible: true,
    });
  });

  it('clips negative coordinates without shifting the right or bottom edge', () => {
    const bounds = computeEmbeddedOverlayBounds({
      slotRect: { left: -100, top: -40, width: 500, height: 400 },
      viewportWidth: 1200,
      viewportHeight: 800,
      uiScale: 1,
    });

    expect(bounds).toEqual({
      x: 0,
      y: 0,
      width: 400,
      height: 360,
      visible: true,
    });
  });

  it('returns hidden bounds for degenerate, collapsed, offscreen, NaN, or zero-viewport rects', () => {
    const hidden: EmbeddedOverlayBounds = { x: 0, y: 0, width: 0, height: 0, visible: false };

    expect(
      computeEmbeddedOverlayBounds({
        slotRect: null,
        viewportWidth: 1200,
        viewportHeight: 800,
        uiScale: 1,
      }),
    ).toEqual(hidden);

    expect(
      computeEmbeddedOverlayBounds({
        slotRect: { left: 260, top: 100, width: MIN_OVERLAY_DIMENSION_DIP, height: 500 },
        viewportWidth: 1200,
        viewportHeight: 800,
        uiScale: 1,
      }),
    ).toEqual(hidden);

    expect(
      computeEmbeddedOverlayBounds({
        slotRect: { left: 260, top: 100, width: 500, height: MIN_OVERLAY_DIMENSION_DIP },
        viewportWidth: 1200,
        viewportHeight: 800,
        uiScale: 1,
      }),
    ).toEqual(hidden);

    expect(
      computeEmbeddedOverlayBounds({
        slotRect: { left: 1250, top: 100, width: 400, height: 500 },
        viewportWidth: 1200,
        viewportHeight: 800,
        uiScale: 1,
      }),
    ).toEqual(hidden);

    expect(
      computeEmbeddedOverlayBounds({
        slotRect: { left: Number.NaN, top: 100, width: 400, height: 500 },
        viewportWidth: 1200,
        viewportHeight: 800,
        uiScale: 1,
      }),
    ).toEqual(hidden);

    expect(
      computeEmbeddedOverlayBounds({
        slotRect: { left: 260, top: 100, width: 400, height: 500 },
        viewportWidth: 0,
        viewportHeight: 800,
        uiScale: 1,
      }),
    ).toEqual(hidden);

    // Clipped below threshold by chromeBottom
    expect(
      computeEmbeddedOverlayBounds({
        slotRect: { left: 260, top: 80, width: 500, height: 30 },
        viewportWidth: 1200,
        viewportHeight: 800,
        uiScale: 1,
        chromeBottom: 100,
      }),
    ).toEqual(hidden);
  });

  it('isolates bounds for Chat+Browser split and dual Browser+Browser panes', () => {
    const viewportWidth = 1440;
    const viewportHeight = 900;
    const chatPlusBrowser = computeEmbeddedOverlayBounds({
      // Sidebar=240, Chat pane=600, Browser pane=600 (right half)
      slotRect: { left: 841, top: 106, width: 599, height: 772 },
      viewportWidth,
      viewportHeight,
      uiScale: 1,
      chromeBottom: 106,
      paneRect: { left: 841, top: 106, width: 599, height: 772 },
    });

    const browserLeft = computeEmbeddedOverlayBounds({
      slotRect: { left: 240, top: 106, width: 599, height: 772 },
      viewportWidth,
      viewportHeight,
      uiScale: 1,
      chromeBottom: 106,
      paneRect: { left: 240, top: 106, width: 599, height: 772 },
    });

    expect(chatPlusBrowser).toEqual({ x: 841, y: 106, width: 599, height: 772, visible: true });
    expect(browserLeft).toEqual({ x: 240, y: 106, width: 599, height: 772, visible: true });
    // Strictly disjoint horizontally
    expect(browserLeft.x + browserLeft.width).toBeLessThan(chatPlusBrowser.x);
  });
});

describe('canShowEmbeddedOverlay', () => {
  it('allows showing only when tab is live, active, embedded, mounted, and unsuppressed', () => {
    expect(canShowEmbeddedOverlay(eligibleState())).toBe(true);
    expect(canShowEmbeddedOverlay(eligibleState({ tabId: '' }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ isEmbedded: false }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ isActiveTab: false }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ overlaySuppressed: true }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ vaultPopoverOpen: true }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ tabNotFound: true }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ tabState: 'closed' }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ tabState: 'crashed' }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ slotConnected: false }))).toBe(false);
    expect(canShowEmbeddedOverlay(eligibleState({ slotHidden: true }))).toBe(false);
  });
});

describe('createEmbeddedOverlayController', () => {
  it('blocks setNativeWindowVisible for embedded tabs until valid visible bounds are synced', () => {
    const syncFn = vi.fn();
    const ctrl = createEmbeddedOverlayController(syncFn);

    // Before bounds are synced -> must NOT focus native window.
    expect(ctrl.isSyncedVisible('bt-1', 'main')).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState())).toBe(false);

    // Syncing hidden or degenerate bounds still blocks native focus.
    ctrl.push('bt-1', 'main', { x: 200, y: 100, width: 8, height: 500, visible: true });
    expect(syncFn).toHaveBeenLastCalledWith(
      'bt-1',
      'main',
      { x: 0, y: 0, width: 0, height: 0, visible: false },
      false,
    );
    expect(ctrl.isSyncedVisible('bt-1', 'main')).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState())).toBe(false);

    // Syncing valid visible bounds enables native focus only when unsuppressed.
    ctrl.push('bt-1', 'main', { x: 260, y: 108, width: 800, height: 600, visible: true });
    expect(ctrl.isSyncedVisible('bt-1', 'main')).toBe(true);
    expect(ctrl.canFocusNativeWindow(eligibleState())).toBe(true);
    expect(ctrl.canFocusNativeWindow(eligibleState({ overlaySuppressed: true }))).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState({ vaultPopoverOpen: true }))).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState({ isActiveTab: false }))).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState({ tabNotFound: true }))).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState({ tabState: 'crashed' }))).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState({ slotConnected: false }))).toBe(false);

    // Hiding immediately disables native focus again.
    ctrl.hide('bt-1', 'main');
    expect(ctrl.isSyncedVisible('bt-1', 'main')).toBe(false);
    expect(ctrl.canFocusNativeWindow(eligibleState())).toBe(false);
  });

  it('allows focusing non-embedded external browser tabs whenever live', () => {
    const ctrl = createEmbeddedOverlayController(vi.fn());
    expect(
      ctrl.canFocusNativeWindow(
        eligibleState({ isEmbedded: false, overlaySuppressed: true, slotConnected: false }),
      ),
    ).toBe(true);
    expect(ctrl.canFocusNativeWindow(eligibleState({ isEmbedded: false, tabNotFound: true }))).toBe(
      false,
    );
    expect(
      ctrl.canFocusNativeWindow(eligibleState({ isEmbedded: false, tabState: 'closed' })),
    ).toBe(false);
    expect(
      ctrl.canFocusNativeWindow(eligibleState({ isEmbedded: false, tabState: 'crashed' })),
    ).toBe(false);
  });

  it('deduplicates identical bounds, normalizes hidden bounds, and supports force-hide', () => {
    const syncFn = vi.fn();
    const ctrl = createEmbeddedOverlayController(syncFn);

    const b: EmbeddedOverlayBounds = { x: 260, y: 108, width: 800, height: 600, visible: true };
    expect(ctrl.push('bt-1', 'main', b)).toBe(true);
    expect(ctrl.push('bt-1', 'main', b)).toBe(false);
    expect(syncFn).toHaveBeenCalledTimes(1);

    // Hidden bounds always normalize x/y/width/height to 0.
    expect(ctrl.push('bt-1', 'main', { x: 260, y: 108, width: 800, height: 600, visible: false })).toBe(
      true,
    );
    expect(syncFn).toHaveBeenLastCalledWith(
      'bt-1',
      'main',
      { x: 0, y: 0, width: 0, height: 0, visible: false },
      false,
    );
    // Duplicate hide is skipped unless forced (e.g., unmount/tab switch).
    expect(ctrl.hide('bt-1', 'main')).toBe(false);
    expect(ctrl.hide('bt-1', 'main', true)).toBe(true);
    expect(syncFn).toHaveBeenCalledTimes(3);

    expect(buildOverlayBoundsKey('bt-1', 'main', { x: 99, y: 88, width: 700, height: 500, visible: false })).toBe(
      'bt-1|main|0|0|0|0|0',
    );
  });

  it('isolates state across multiple browser tabs and force-hides all on teardown', () => {
    const syncFn = vi.fn();
    const ctrl = createEmbeddedOverlayController(syncFn);

    ctrl.push('bt-left', 'main', { x: 240, y: 106, width: 500, height: 700, visible: true });
    ctrl.push('bt-right', 'main', { x: 742, y: 106, width: 500, height: 700, visible: true });

    expect(ctrl.isSyncedVisible('bt-left', 'main')).toBe(true);
    expect(ctrl.isSyncedVisible('bt-right', 'main')).toBe(true);

    // Hiding left tab must not disturb right tab.
    ctrl.hide('bt-left', 'main');
    expect(ctrl.isSyncedVisible('bt-left', 'main')).toBe(false);
    expect(ctrl.isSyncedVisible('bt-right', 'main')).toBe(true);

    // Force-hiding all sends hidden bounds for every touched tab.
    ctrl.hideAll(true);
    expect(ctrl.isSyncedVisible('bt-left', 'main')).toBe(false);
    expect(ctrl.isSyncedVisible('bt-right', 'main')).toBe(false);
    expect(ctrl.hasTouched('bt-left', 'main')).toBe(true);
    expect(ctrl.hasTouched('bt-right', 'main')).toBe(true);

    const lastTwo = syncFn.mock.calls.slice(-2);
    expect(lastTwo).toEqual([
      ['bt-left', 'main', { x: 0, y: 0, width: 0, height: 0, visible: false }, true],
      ['bt-right', 'main', { x: 0, y: 0, width: 0, height: 0, visible: false }, true],
    ]);

    ctrl.reset();
    expect(ctrl.hasTouched('bt-left', 'main')).toBe(false);
    expect(ctrl.isSyncedVisible('bt-right', 'main')).toBe(false);
  });
});
