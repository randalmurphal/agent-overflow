// Multi-pass `scrollToIndex` for TimelineVirtualizer. Destination rows may
// be unmeasured, and each measurement batch can move the target, so a
// navigation re-writes until the target is stable, a settle window passes
// without movement, or the pass budget runs out. The adapter calls
// `converge()` from its post-flush effect, after the DOM reflects the
// engine, and `noteCompensation()` for each compensation it delivered.

import { createLifetime } from '../lifetime';
import type { VirtualEngine } from './engine';
import type { ScrollToIndexAlign } from './types';

// Each pass renews a 150ms settle window (upstream timing), which then
// also waits out INDEX_SCROLL_SETTLE_FRAMES rendered frames.
export const INDEX_SCROLL_SETTLE_MS = 150;
// The measurement a pass's write causes lands in the first frame rendered
// after it: the write's scroll event mounts rows, and their ResizeObserver
// delivery follows that frame's rAF callbacks. The second rAF is the first
// point where that delivery has run. A main thread too busy to render for
// 150ms otherwise ended the navigation before the measurement that moved
// its destination, which then stayed off screen.
export const INDEX_SCROLL_SETTLE_FRAMES = 2;
export const INDEX_SCROLL_MAX_PASSES = 8;
// How far a write may land from the target the adapter asked for (a
// pending index scroll's destination, a delivered compensation) and still
// count as that request. Covers fractional scrollTop quantization.
export const SCROLL_TAKEOVER_TOLERANCE_PX = 2;

export interface IndexScrollConvergenceDeps {
  engine: Pick<
    VirtualEngine,
    | 'targetOffsetFor'
    | 'sizeAt'
    | 'getTotalSize'
    | 'getViewportSize'
    | 'getItemOffset'
    | 'isMeasuredAt'
  >;
  /** Row keys of the data the engine holds. */
  keys(): readonly unknown[];
  headerSize(): number;
  footerSize(): number;
  /** The observed scroller, or undefined before one attaches. */
  scroller(): Pick<HTMLElement, 'scrollHeight' | 'clientHeight'> | undefined;
  /** Bounded, ledger-aware viewport top. */
  viewportTop(): number;
  /** The host's reader-input revision; undefined when the host has none. */
  readerInputRevision(): number | undefined;
  applyScrollTarget(top: number): void;
  /** Forward a pass's write readback as an explicit placement. */
  noteScrollTopWritten(top: number, kind: 'place'): void;
}

export interface IndexScrollConvergence {
  /** Begin a navigation to the row `key` (currently at `index`) and run
   * its first pass. Replaces any pending navigation. */
  start(key: unknown, index: number, opts?: { align?: ScrollToIndexAlign; offset?: number }): void;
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
  /** The key's index as of the last pass; a cache, never the truth. */
  index: number;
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
  /** The destination row's size at the first pass that wrote against a
   * MEASURED destination; NaN until such a pass. Align-end only: the
   * baseline that lets convergence exclude the destination's own GROWTH
   * from later targets. */
  destinationSizeBaseline: number;
  /** The height from the destination's top to the end of the rows, at the
   * first pass that found the target clamped by that end with every row in
   * between measured; NaN until such a pass. The baseline that keeps later
   * growth there out of the clamp. */
  tailExtentBaseline: number;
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
    const count = deps.keys().length;
    for (let at = index; at < count; at++) {
      if (!engine.isMeasuredAt(at)) return false;
    }
    return true;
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
    const revision = deps.readerInputRevision();
    if (revision !== undefined && revision !== navigation.inputRevision) {
      clear();
      return;
    }
    // The row, wherever the current data put it. Gone means the data
    // dropped it (a prune, a window replaced under a stale navigation):
    // nothing to land on, and no row that happens to share its old index
    // is a substitute.
    const keys = deps.keys();
    const index = keys.indexOf(navigation.key);
    if (index < 0) {
      clear();
      return;
    }
    navigation.index = index;
    const headerSize = deps.headerSize();
    const clampedTarget =
      engine.targetOffsetFor(navigation.index, navigation.align, navigation.extraOffset) +
      headerSize;
    let target = clampedTarget;
    // An align-end target decomposes as offset(index) + size(index) −
    // viewport, so it moves for two reasons with different owners. Rows
    // ABOVE moving (ΔOffset: a fold's RO landing, an estimate correcting)
    // is exactly what the passes exist to hold the anchor across. The
    // destination's OWN size growing past what the first measured write
    // saw (ΔSize > 0: a streaming tail regrowing under a bottom restore)
    // is live content, and chasing it re-fired the stale navigation as
    // tagged instant writes. Excluding the growth makes a growth-only pass
    // compute the target it already wrote, so the early return below
    // keeps the navigation quiet while the controller's spring glides the
    // growth, without giving up the ΔOffset holds. A destination SHRINK is
    // deliberately not excluded: it is either the measurement correction
    // the passes exist for or the destination itself folding, and both
    // must converge. Estimate-to-measured hops stay live too: the baseline
    // only exists once a write was computed from a measured destination.
    if (navigation.align === 'end' && Number.isFinite(navigation.destinationSizeBaseline)) {
      const growth = engine.sizeAt(navigation.index) - navigation.destinationSizeBaseline;
      if (growth > 0) target -= growth;
    }
    // The end of the rows clamps a target that lies past it, so that
    // target also moves when the rows from the destination on grow. While
    // one of them is an estimate, that is the correction the passes exist
    // for. Once all are measured it is live content (a log's next line, a
    // row appended), no more the navigation's to follow than the align-end
    // growth above: a view that had landed at the end moved with it.
    // Growth past the first fully measured extent stays out of the clamp.
    const total = engine.getTotalSize();
    const viewport = engine.getViewportSize();
    const tailExtent = total - engine.getItemOffset(navigation.index);
    if (Number.isFinite(navigation.tailExtentBaseline)) {
      // Whatever the growth: enough of it brings the target into reach.
      const growth = tailExtent - navigation.tailExtentBaseline;
      if (growth > 0) {
        target = Math.min(target, Math.max(0, total - viewport - growth) + headerSize);
      }
    } else if (
      clampedTarget >= Math.max(0, total - viewport) + headerSize &&
      measuredFrom(navigation.index)
    ) {
      navigation.tailExtentBaseline = tailExtent;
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
    if (scroller && Number.isFinite(navigation.expectedPosition)) {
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
    deps.applyScrollTarget(target);
    if (
      navigation.align === 'end' &&
      !Number.isFinite(navigation.destinationSizeBaseline) &&
      engine.isMeasuredAt(navigation.index)
    ) {
      navigation.destinationSizeBaseline = engine.sizeAt(navigation.index);
    }
    const landed = scroller
      ? deps.viewportTop()
      : Math.min(
          Math.max(0, target),
          Math.max(
            0,
            engine.getTotalSize() + headerSize + deps.footerSize() - engine.getViewportSize(),
          ),
        );
    navigation.expectedPosition = landed;
    // A consumer that does not forward its readback leaves this write
    // invisible until its scroll event, and a hold correction in the same
    // flush would compute from the old offset and undo the navigation.
    if (scroller) deps.noteScrollTopWritten(landed, 'place');
    navigation.reached = Math.abs(landed - Math.max(0, target)) <= SCROLL_TAKEOVER_TOLERANCE_PX;
  }

  return {
    start(key, index, opts = {}) {
      clear();
      pending = {
        key,
        index,
        align: opts.align ?? 'start',
        extraOffset: opts.offset ?? 0,
        lastTarget: Number.NaN,
        expectedPosition: Number.NaN,
        reached: false,
        destinationSizeBaseline: Number.NaN,
        tailExtentBaseline: Number.NaN,
        passesLeft: INDEX_SCROLL_MAX_PASSES,
        inputRevision: deps.readerInputRevision() ?? 0,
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
