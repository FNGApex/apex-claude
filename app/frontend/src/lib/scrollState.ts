import type { DisplayBlock } from './stream';
import { findIndexAtOffset, type VirtualLayoutMetrics } from './virtual';

export interface Viewport {
  scrollTop: number;
  clientHeight: number;
  scrollHeight: number;
}

export function bottomOffset(view: Viewport): number {
  return Math.max(0, view.scrollHeight - view.clientHeight);
}

// Keep the last actual DOM readback after every write. A delayed scroll event at
// that offset says nothing about intent, even if new content has since arrived.
// Chromium may consume a scrollbar press without dispatching pointerdown to JS.
export function followsScroll(pinned: boolean, lastTop: number | undefined, view: Viewport): boolean {
  if (lastTop === undefined) return pinned;
  const bottom = bottomOffset(view);
  if (view.scrollTop < lastTop && bottom - view.scrollTop > 1) return false;
  if (view.scrollTop > lastTop && bottom - view.scrollTop <= 2) return true;
  return pinned;
}

// Wheel, touch and keyboard intent precede native scrolling. Do not let a
// pending bottom write consume even the first few pixels of upward movement.
export function followsInput(pinned: boolean, direction: number, view: Viewport): boolean {
  const bottom = bottomOffset(view);
  if (direction < 0 && bottom > 0) return false;
  if (direction > 0 && bottom - view.scrollTop <= 2) return true;
  return pinned;
}

export function consumesScroll(view: Viewport, direction: number, contained: boolean): boolean {
  const bottom = bottomOffset(view);
  return bottom > 0 && (contained || (direction < 0 ? view.scrollTop > 0 : view.scrollTop < bottom));
}

export function scrollKeyDirection(key: string, shift: boolean): number {
  switch (key) {
    case 'ArrowUp':
    case 'PageUp':
    case 'Home':
      return -1;
    case 'ArrowDown':
    case 'PageDown':
    case 'End':
      return 1;
    case ' ':
      return shift ? -1 : 1;
    default:
      return 0;
  }
}

export function listScrollTop(
  pinned: boolean,
  top: number,
  origin: number,
  totalHeight: number,
  viewportHeight: number,
): number {
  return Math.max(0, pinned ? totalHeight - viewportHeight : top - origin);
}

export interface ReaderLayout {
  blocks: readonly DisplayBlock[];
  metrics: VirtualLayoutMetrics;
  origin: number;
}

// A browser clamp may have already applied some or all of the shrink above
// the reader. Always clamp the compensated original position just once.
export function readerTarget(
  previous: ReaderLayout,
  next: ReaderLayout,
  view: Viewport,
  lastTop: number,
  remainder = 0,
): number {
  const bottom = bottomOffset(view);
  const clamped = lastTop > bottom && bottom - view.scrollTop <= 1;
  const top = (clamped ? lastTop : view.scrollTop) + remainder;
  return Math.max(0, Math.min(bottom, top + readerDelta(previous, next, top)));
}

// A tick renders the requested slice. A frame verifies late layout growth,
// with a hard stop for an unstable layout. Future resizes start a new pass.
export function createViewportSync(
  tick: () => Promise<void>,
  sync: () => 'done' | 'pinned' | 'growing',
  frames: Pick<Window, 'requestAnimationFrame' | 'cancelAnimationFrame'>,
) {
  let generation = 0;
  let pending = false;
  let frame: number | undefined;
  function cancel() {
    generation++;
    pending = false;
    if (frame !== undefined) frames.cancelAnimationFrame(frame);
    frame = undefined;
  }
  async function schedule() {
    if (pending) return;
    pending = true;
    const token = generation;
    await tick();
    if (token !== generation) return;
    pending = false;
    if (sync() === 'done' || token !== generation || frame !== undefined) return;
    let remaining = 4;
    const settle = () => {
      if (token !== generation) return;
      frame = undefined;
      if (sync() === 'growing' && token === generation && --remaining > 0) {
        frame = frames.requestAnimationFrame(settle);
      }
    };
    frame = frames.requestAnimationFrame(settle);
  }
  return { schedule, cancel, get generation() { return generation; } };
}

// Compare successive committed layouts at the live reading position. Only the
// prefix before the first visible row affects its position. This covers a
// prepend, banner removal and a whole batch of measurements in one adjustment.
function readerDelta(previous: ReaderLayout, next: ReaderLayout, top: number): number {
  if (previous.metrics === next.metrics && previous.origin === next.origin) return 0;
  const index = findIndexAtOffset(previous.metrics.offsets, previous.metrics.count, top - previous.origin);
  const block = previous.blocks[index];
  if (!block) return 0;
  let nextIndex = index;
  if (next.blocks[index]?.id !== block.id) {
    // A prepended tool run may have absorbed the old leading tool/group.
    const id = block.kind === 'tool_group' ? block.blocks[0]?.id : block.id;
    nextIndex = next.blocks.findIndex((b) =>
      b.id === block.id || (b.kind === 'tool_group' && b.blocks.some((child) => child.id === id)),
    );
    if (nextIndex < 0) return 0;
  }
  return next.origin - previous.origin + next.metrics.offsets[nextIndex] - previous.metrics.offsets[index];
}
