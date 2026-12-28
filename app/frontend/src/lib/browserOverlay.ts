export const MIN_OVERLAY_DIMENSION_DIP = 10;

export interface OverlayRectLike {
  left: number;
  top: number;
  width: number;
  height: number;
  right?: number;
  bottom?: number;
}

export interface EmbeddedOverlayBounds {
  x: number;
  y: number;
  width: number;
  height: number;
  visible: boolean;
}

export interface EmbeddedOverlayEligibility {
  tabId: string;
  isEmbedded: boolean;
  isActiveTab: boolean;
  tabNotFound: boolean;
  tabState?: string;
  overlaySuppressed: boolean;
  vaultPopoverOpen: boolean;
  slotConnected?: boolean;
  slotHidden?: boolean;
}

export interface EmbeddedBoundsInput {
  slotRect: OverlayRectLike | null;
  viewportWidth: number;
  viewportHeight: number;
  uiScale: number;
  chromeBottom?: number;
  paneRect?: OverlayRectLike | null;
  minSizeDip?: number;
}

export type OverlaySyncCallback = (
  tabId: string,
  windowId: string,
  bounds: EmbeddedOverlayBounds,
  force: boolean,
) => void;

export interface EmbeddedOverlayController {
  push(
    tabId: string,
    windowId: string,
    bounds: EmbeddedOverlayBounds,
    force?: boolean,
  ): boolean;
  hide(tabId: string, windowId: string, force?: boolean): boolean;
  hideAll(force?: boolean): void;
  hasTouched(tabId: string, windowId: string): boolean;
  isSyncedVisible(tabId: string, windowId: string): boolean;
  canFocusNativeWindow(state: EmbeddedOverlayEligibility & { windowId: string }): boolean;
  reset(): void;
}

const HIDDEN_OVERLAY_BOUNDS: EmbeddedOverlayBounds = {
  x: 0,
  y: 0,
  width: 0,
  height: 0,
  visible: false,
};

export function normalizeUIScale(raw: number): number {
  return Number.isFinite(raw) && raw > 0 ? raw : 1;
}

export function canShowEmbeddedOverlay(state: EmbeddedOverlayEligibility): boolean {
  return Boolean(
    state.tabId &&
      state.isEmbedded &&
      state.isActiveTab &&
      !state.tabNotFound &&
      state.tabState !== 'closed' &&
      state.tabState !== 'crashed' &&
      !state.overlaySuppressed &&
      !state.vaultPopoverOpen &&
      state.slotConnected !== false &&
      state.slotHidden !== true,
  );
}

function isFiniteRect(rect: OverlayRectLike | null | undefined): rect is OverlayRectLike {
  return Boolean(
    rect &&
      Number.isFinite(rect.left) &&
      Number.isFinite(rect.top) &&
      Number.isFinite(rect.width) &&
      Number.isFinite(rect.height),
  );
}

export function computeEmbeddedOverlayBounds(
  input: EmbeddedBoundsInput,
): EmbeddedOverlayBounds {
  const { slotRect, viewportWidth, viewportHeight, chromeBottom, paneRect } = input;
  if (!isFiniteRect(slotRect) || slotRect.width <= 0 || slotRect.height <= 0) {
    return { ...HIDDEN_OVERLAY_BOUNDS };
  }
  if (
    !Number.isFinite(viewportWidth) ||
    !Number.isFinite(viewportHeight) ||
    viewportWidth <= 0 ||
    viewportHeight <= 0
  ) {
    return { ...HIDDEN_OVERLAY_BOUNDS };
  }

  const scale = normalizeUIScale(input.uiScale);
  const minSizeDip =
    typeof input.minSizeDip === 'number' && Number.isFinite(input.minSizeDip) && input.minSizeDip >= 0
      ? input.minSizeDip
      : MIN_OVERLAY_DIMENSION_DIP;

  const slotRight =
    typeof slotRect.right === 'number' && Number.isFinite(slotRect.right)
      ? Math.min(slotRect.left + slotRect.width, slotRect.right)
      : slotRect.left + slotRect.width;
  const slotBottom =
    typeof slotRect.bottom === 'number' && Number.isFinite(slotRect.bottom)
      ? Math.min(slotRect.top + slotRect.height, slotRect.bottom)
      : slotRect.top + slotRect.height;

  let left = Math.max(0, slotRect.left);
  let top = Math.max(0, slotRect.top);
  let right = Math.min(viewportWidth, slotRight);
  let bottom = Math.min(viewportHeight, slotBottom);

  if (isFiniteRect(paneRect) && paneRect.width > 0 && paneRect.height > 0) {
    const paneRight =
      typeof paneRect.right === 'number' && Number.isFinite(paneRect.right)
        ? Math.min(paneRect.left + paneRect.width, paneRect.right)
        : paneRect.left + paneRect.width;
    const paneBottom =
      typeof paneRect.bottom === 'number' && Number.isFinite(paneRect.bottom)
        ? Math.min(paneRect.top + paneRect.height, paneRect.bottom)
        : paneRect.top + paneRect.height;
    left = Math.max(left, paneRect.left);
    top = Math.max(top, paneRect.top);
    right = Math.min(right, paneRight);
    bottom = Math.min(bottom, paneBottom);
  }

  if (typeof chromeBottom === 'number' && Number.isFinite(chromeBottom)) {
    top = Math.max(top, chromeBottom);
  }

  const cssWidth = right - left;
  const cssHeight = bottom - top;
  if (cssWidth <= 0 || cssHeight <= 0) {
    return { ...HIDDEN_OVERLAY_BOUNDS };
  }

  const maxDipW = Math.max(0, Math.round(viewportWidth * scale));
  const maxDipH = Math.max(0, Math.round(viewportHeight * scale));
  const x = Math.min(maxDipW, Math.max(0, Math.round(left * scale)));
  const y = Math.min(maxDipH, Math.max(0, Math.round(top * scale)));
  const width = Math.min(Math.max(0, maxDipW - x), Math.max(0, Math.round(cssWidth * scale)));
  const height = Math.min(Math.max(0, maxDipH - y), Math.max(0, Math.round(cssHeight * scale)));

  if (width <= minSizeDip || height <= minSizeDip) {
    return { ...HIDDEN_OVERLAY_BOUNDS };
  }

  return { x, y, width, height, visible: true };
}

function sanitizeOverlayBounds(bounds: EmbeddedOverlayBounds): EmbeddedOverlayBounds {
  if (!bounds.visible) {
    return { ...HIDDEN_OVERLAY_BOUNDS };
  }
  const x = Number.isFinite(bounds.x) ? Math.max(0, Math.round(bounds.x)) : 0;
  const y = Number.isFinite(bounds.y) ? Math.max(0, Math.round(bounds.y)) : 0;
  const width = Number.isFinite(bounds.width) ? Math.max(0, Math.round(bounds.width)) : 0;
  const height = Number.isFinite(bounds.height) ? Math.max(0, Math.round(bounds.height)) : 0;
  if (width <= MIN_OVERLAY_DIMENSION_DIP || height <= MIN_OVERLAY_DIMENSION_DIP) {
    return { ...HIDDEN_OVERLAY_BOUNDS };
  }
  return { x, y, width, height, visible: true };
}

export function buildOverlayBoundsKey(
  tabId: string,
  windowId: string,
  bounds: EmbeddedOverlayBounds,
): string {
  const clean = sanitizeOverlayBounds(bounds);
  return `${tabId}|${windowId}|${clean.x}|${clean.y}|${clean.width}|${clean.height}|${clean.visible ? 1 : 0}`;
}

export function createEmbeddedOverlayController(
  syncFn: OverlaySyncCallback,
): EmbeddedOverlayController {
  const lastSentKeyByTab = new Map<string, string>();
  const visibleTabs = new Map<string, { tabId: string; windowId: string }>();
  const touchedTabs = new Map<string, { tabId: string; windowId: string }>();

  const tabKeyOf = (tabId: string, windowId: string): string => `${tabId}|${windowId || 'main'}`;

  const push = (
    tabId: string,
    windowId: string,
    bounds: EmbeddedOverlayBounds,
    force = false,
  ): boolean => {
    if (!tabId) return false;
    const winId = windowId || 'main';
    const clean = sanitizeOverlayBounds(bounds);
    const tKey = tabKeyOf(tabId, winId);
    const bKey = buildOverlayBoundsKey(tabId, winId, clean);
    if (!force && lastSentKeyByTab.get(tKey) === bKey) {
      return false;
    }
    lastSentKeyByTab.set(tKey, bKey);
    touchedTabs.set(tKey, { tabId, windowId: winId });
    if (clean.visible) {
      visibleTabs.set(tKey, { tabId, windowId: winId });
    } else {
      visibleTabs.delete(tKey);
    }
    syncFn(tabId, winId, clean, force);
    return true;
  };

  const hide = (tabId: string, windowId: string, force = false): boolean =>
    push(tabId, windowId, HIDDEN_OVERLAY_BOUNDS, force);

  const hideAll = (force = true): void => {
    const targets = [...touchedTabs.values()];
    for (const entry of targets) {
      hide(entry.tabId, entry.windowId, force);
    }
  };

  const hasTouched = (tabId: string, windowId: string): boolean =>
    touchedTabs.has(tabKeyOf(tabId, windowId));

  const isSyncedVisible = (tabId: string, windowId: string): boolean =>
    visibleTabs.has(tabKeyOf(tabId, windowId));

  const canFocusNativeWindow = (
    state: EmbeddedOverlayEligibility & { windowId: string },
  ): boolean => {
    if (
      !state.tabId ||
      state.tabNotFound ||
      state.tabState === 'closed' ||
      state.tabState === 'crashed'
    ) {
      return false;
    }
    if (!state.isEmbedded) {
      return true;
    }
    return canShowEmbeddedOverlay(state) && isSyncedVisible(state.tabId, state.windowId);
  };

  const reset = (): void => {
    lastSentKeyByTab.clear();
    visibleTabs.clear();
    touchedTabs.clear();
  };

  return {
    push,
    hide,
    hideAll,
    hasTouched,
    isSyncedVisible,
    canFocusNativeWindow,
    reset,
  };
}
