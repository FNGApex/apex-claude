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

// A transient clamp can lower the offset and then disappear before the scroll
// event. Only infer an upward drag while the native scrollbar is active.
// Wheel, keyboard and touch release the pin through followsInput before scroll.
export function followsScroll(
  pinned: boolean,
  lastTop: number | undefined,
  view: Viewport,
  active = false,
): boolean {
  if (lastTop === undefined) return pinned;
  const bottom = bottomOffset(view);
  if (active && view.scrollTop < lastTop && bottom - view.scrollTop > 1) return false;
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

export function scrollKeyDirection(key: string, shift: boolean, modified = false): number {
  // Preserve Ctrl/Cmd+Home/End and document navigation with Cmd+Arrow.
  if (modified && (key === ' ' || key === 'PageUp' || key === 'PageDown')) return 0;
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
  anchor?: { index: number; offset: number; target: number };
}

// A browser clamp may have already applied some or all of the shrink above
// the reader. Always clamp the compensated original position just once.
export function readerTarget(
  previous: ReaderLayout,
  next: ReaderLayout,
  view: Viewport,
  lastTop: number,
  remainder = 0,
): { top: number; anchor?: ReaderLayout['anchor'] } {
  const bottom = bottomOffset(view);
  const clamped = lastTop > bottom && bottom - view.scrollTop <= 1;
  const top = (clamped ? lastTop : view.scrollTop) + remainder;
  const clamp = (value: number) => Math.max(0, Math.min(bottom, value));

  // At the history banner the first message starts below the viewport edge.
  // After a prepend that edge lies inside a new row. Keep the old message and
  // its negative offset through remeasurement until the reader moves.
  const anchor = previous.anchor?.target === top ? previous.anchor : undefined;
  if (previous.metrics === next.metrics && previous.origin === next.origin) {
    return { top: clamp(top), anchor };
  }
  const index = anchor?.index ?? findIndexAtOffset(
    previous.metrics.offsets, previous.metrics.count, top - previous.origin,
  );
  const block = previous.blocks[index];
  if (!block) return { top: clamp(top) };
  const nextIndex = matchingIndex(next.blocks, block, index);
  if (nextIndex < 0) return { top: clamp(top) };
  const offset = anchor?.offset ?? top - previous.origin - previous.metrics.offsets[index];
  const target = clamp(next.origin + next.metrics.offsets[nextIndex] + offset);
  return {
    top: target,
    anchor: offset < 0 ? { index: nextIndex, offset, target } : undefined,
  };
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

function matchingIndex(blocks: readonly DisplayBlock[], block: DisplayBlock, index: number): number {
  if (blocks[index]?.id === block.id) return index;
  // A prepended tool run may have absorbed the old leading tool/group.
  const id = block.kind === 'tool_group' ? block.blocks[0]?.id : block.id;
  return blocks.findIndex((b) =>
    b.id === block.id || (b.kind === 'tool_group' && b.blocks.some((child) => child.id === id)),
  );
}
