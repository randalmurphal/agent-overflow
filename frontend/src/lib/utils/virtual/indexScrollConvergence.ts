// Multi-pass `scrollToIndex` for TimelineVirtualizer. Destination rows may
// be unmeasured, and each measurement batch can move the target, so a
// navigation re-writes until the target is stable, a settle window passes
// without movement, or the pass budget runs out. The adapter calls
// `converge()` from its post-flush effect, after the DOM reflects the
// engine, and `noteCompensation()` for each compensation it delivered.

import { createLifetime } from '../lifetime';
import { clamp } from '../math';
import type { VirtualEngine } from './engine';
import type { ScrollToIndexAlign } from './types';

// Each pass renews a 150ms settle window (upstream timing), which then
// also waits out INDEX_SCROLL_SETTLE_FRAMES rendered frames.
export const INDEX_SCROLL_SETTLE_MS = 150;
// A placement can mount rows whose measurements arrive after the first
// animation frame callback. Wait through the second callback so a busy
// thread cannot expire navigation before that first delivery.
export const INDEX_SCROLL_SETTLE_FRAMES = 2;
export const INDEX_SCROLL_MAX_PASSES = 8;
// How far a write may land from the target the adapter asked for (a
// pending index scroll's destination, a delivered compensation) and still
// count as that request. Covers fractional scrollTop quantization.
export const SCROLL_TAKEOVER_TOLERANCE_PX = 2;

export interface IndexScrollConvergenceDeps {
  engine: Pick<
    VirtualEngine,
    | 'sizeAt'
    | 'getItemCount'
    | 'getViewportSize'
    | 'getItemOffset'
    | 'isMeasuredAt'
  >;
  heldPosition(key: unknown): number | undefined;
  rowStart(): number;
  contentHeight(): number;
  /** The observed scroller, or undefined before one attaches. */
  scroller(): Pick<HTMLElement, 'scrollHeight' | 'clientHeight'> | undefined;
  /** Bounded, ledger-aware viewport top. */
  viewportTop(): number;
  readerInputRevision(): number;
  /** Perform one placement and return its browser-rounded position. */
  applyScrollTarget(top: number): number;
}

export interface IndexScrollConvergence {
  /** Replace any pending navigation and run the first pass for this row. */
  start(key: unknown, opts?: { align?: ScrollToIndexAlign; offset?: number }): void;
  /** Run one pass against the current layout. No-op with nothing pending. */
  converge(): void;
  /** A compensation of `delta` moved the viewport on the navigation's
   * behalf; shift where the last pass expects the viewport to be. */
  noteCompensation(delta: number): void;
  /** Drop the pending navigation and its settle timers. */
  clear(): void;
  isActive(): boolean;
}

interface PendingIndexScroll {
  /** The destination ROW, by key. A navigation outlives its first write
   * by settle windows of real time, and the data can change under it
   * meanwhile: the viewport fill's load-older prepends a page, a subtree
   * hydrates, a run folds. Its index is re-resolved from the key on every
   * pass, so a head splice moves the navigation with its row instead of
   * redirecting it to whichever row now sits at the old index. */
  key: unknown;
  align: ScrollToIndexAlign;
  extraOffset: number;
  lastTarget: number;
  /** Where the last pass's write left the viewport, read back from the
   * scroller, shifted by every compensation delivered since. NaN until
   * the first pass writes. */
  expectedPosition: number;
  /** Whether the last write landed on its target. False when the browser
   * clamped it because the DOM had not caught up with the engine's rows
   * yet. */
  reached: boolean;
  /** First measured landing size for end alignment. */
  destinationSize?: number;
  /** Measured distance from this row to the end, including the footer,
   * if the end limited the jump. */
  tailExtent?: number;
  passesLeft: number;
  inputRevision: number;
  /** Cancels the settle window's timer. */
  settleTimer: (() => void) | undefined;
  settleFrame: number | undefined;
}

export function createIndexScrollConvergence(
  deps: IndexScrollConvergenceDeps,
): IndexScrollConvergence {
  const { engine } = deps;
  // Owns the settle timers; `clear` releases the pending one.
  const life = createLifetime();
  let pending: PendingIndexScroll | undefined;

  function cancelSettle(navigation: PendingIndexScroll): void {
    navigation.settleTimer?.();
    if (navigation.settleFrame !== undefined) cancelAnimationFrame(navigation.settleFrame);
    navigation.settleTimer = undefined;
    navigation.settleFrame = undefined;
  }

  function clear(): void {
    if (pending) cancelSettle(pending);
    pending = undefined;
  }

  // The settle window: the floor of real time, then rendered frames. A
  // hidden document renders no frames, so its navigation stays pending
  // until the document is shown; the takeover guard and the pass budget,
  // not this window, keep a pending navigation from fighting other motion.
  function armSettle(navigation: PendingIndexScroll): void {
    cancelSettle(navigation);
    navigation.settleTimer = life.timeout(() => {
      navigation.settleTimer = undefined;
      if (pending !== navigation) return;
      let frames = 0;
      const frame = () => {
        if (pending !== navigation) {
          navigation.settleFrame = undefined;
          return;
        }
        frames++;
        if (frames < INDEX_SCROLL_SETTLE_FRAMES) {
          navigation.settleFrame = requestAnimationFrame(frame);
          return;
        }
        navigation.settleFrame = undefined;
        clear();
      };
      navigation.settleFrame = requestAnimationFrame(frame);
    }, INDEX_SCROLL_SETTLE_MS);
  }

  function measuredFrom(index: number): boolean {
    const count = engine.getItemCount();
    for (let at = index; at < count; at++) {
      if (!engine.isMeasuredAt(at)) return false;
    }
    return true;
  }

  function alignedTop({ align, extraOffset }: PendingIndexScroll, top: number, size: number, viewport: number): number {
    switch (align) {
      case 'start': return top + extraOffset;
      case 'end': return top + size - viewport + extraOffset;
      case 'center': return top + (size - viewport) / 2 + extraOffset;
      case 'nearest': {
        const current = deps.viewportTop();
        if (top < current) return top + extraOffset;
        if (top + size > current + viewport) return top + size - viewport + extraOffset;
        return current;
      }
    }
  }

  // A pass may only continue a journey nobody else has redirected. The
  // pending scroll survives across real time (settle windows, up to 8
  // passes), and an engine update inside that window would otherwise
  // re-fire the stale absolute target over whatever motion had taken
  // over: a spring glide yanked back mid-animation by a late row
  // re-measure. So each pass first checks the live position against where
  // its own last write left it, adjusted for compensations delivered on
  // the navigation's behalf. Moved beyond tolerance means a reader gesture
  // or the controller's follow owns the viewport now: the navigation is
  // stale and dies, it never fights.
  function converge(): void {
    const navigation = pending;
    if (!navigation) return;
    if (deps.readerInputRevision() !== navigation.inputRevision) {
      clear();
      return;
    }
    // The row, wherever the current data put it. Gone means the data
    // dropped it (a prune, a window replaced under a stale navigation):
    // nothing to land on, and no row that happens to share its old index
    // is a substitute.
    const index = deps.heldPosition(navigation.key);
    if (index === undefined) {
      clear();
      return;
    }
    // Align and bound in scroller coordinates. A saved position can
    // show space before the first row or content after the last one.
    const top = deps.rowStart() + engine.getItemOffset(index);
    const size = engine.sizeAt(index);
    const viewport = engine.getViewportSize();
    const height = deps.contentHeight();
    const end = navigation.tailExtent === undefined ? height : Math.min(height, top + navigation.tailExtent);
    const limit = Math.max(0, end - viewport);

    // Measurements above the destination still move it. Once measured,
    // its own growth and growth of a tail that limited the jump belong
    // to follow. A shrink still corrects the landing.
    const alignedSize = Math.min(size, navigation.destinationSize ?? size);
    const target = clamp(alignedTop(navigation, top, alignedSize, viewport), 0, limit);
    if (navigation.tailExtent === undefined && target === limit && measuredFrom(index)) {
      navigation.tailExtent = height - top;
    }

    // An unchanged target needs no write once the last one landed. Check
    // before reading scroller layout so no-op convergence passes skip
    // forced scrollHeight/clientHeight/scrollTop reads on dirty frames.
    // One the browser clamped short is written again: a navigation issued
    // in the same flush as a data change writes before the DOM holds the
    // new rows, and the pass after that flush is the one that can reach
    // the target.
    if (target === navigation.lastTarget && navigation.reached) return;
    const scroller = deps.scroller();
    if (!scroller) return;
    if (Number.isFinite(navigation.expectedPosition)) {
      // Where should the viewport be if nobody but this navigation (and
      // the compensations delivered on its behalf) has moved it? The
      // expectation, re-clamped against the CURRENT layout: when the
      // content under the navigation shrinks (a run collapsing in view),
      // the browser clamps scrollTop with no write from anyone. That is
      // the navigation's own ground shifting, not a takeover, and the
      // restore pass that follows is exactly the one that puts the
      // anchored row back. The browser's range, not the engine's: the
      // scroller can hold content after the rows (chat's "Load newer
      // messages" footer), and the browser clamps against all of it.
      const expected = Math.max(0, Math.min(
        navigation.expectedPosition,
        scroller.scrollHeight - scroller.clientHeight,
      ));
      // Bounded ledger-aware viewport position so an uncommitted `scrollBy`
      // compensation or macOS elastic bounce does not self-cancel
      // convergence.
      if (Math.abs(deps.viewportTop() - expected) > SCROLL_TAKEOVER_TOLERANCE_PX) {
        clear();
        return;
      }
    }
    if (navigation.passesLeft <= 0) {
      clear();
      return;
    }
    navigation.passesLeft--;
    navigation.lastTarget = target;
    armSettle(navigation);
    const landed = deps.applyScrollTarget(target);
    if (navigation.align === 'end' && navigation.destinationSize === undefined && engine.isMeasuredAt(index)) {
      navigation.destinationSize = size;
    }
    navigation.expectedPosition = landed;
    navigation.reached = Math.abs(landed - target) <= SCROLL_TAKEOVER_TOLERANCE_PX;
  }

  return {
    start(key, opts = {}) {
      clear();
      pending = {
        key,
        align: opts.align ?? 'start',
        extraOffset: opts.offset ?? 0,
        lastTarget: Number.NaN,
        expectedPosition: Number.NaN,
        reached: false,
        passesLeft: INDEX_SCROLL_MAX_PASSES,
        inputRevision: deps.readerInputRevision(),
        settleTimer: undefined,
        settleFrame: undefined,
      };
      converge();
    },
    converge,
    noteCompensation(delta) {
      if (pending && Number.isFinite(pending.expectedPosition)) {
        pending.expectedPosition += delta;
      }
    },
    clear,
    isActive: () => pending !== undefined,
  };
}
