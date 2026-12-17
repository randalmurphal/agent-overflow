// The engine measures from row zero. Scroll events, host writes and public
// offsets all use the scroller's current frame, including the header and
// any displacement held in layout while the reader moves.
import { observedScrollTopFromEvent } from '../scroll/eventObservation';
import { createScrollLayout } from '../scroll/layout';
import { travelSinceLayout } from '../scroll/ledger';
import type { ScrollShiftMark, ScrollWriteKind } from '../scroll/types';
import { mergeCompensations, type VirtualEngine } from './engine';
import { createIndexScrollConvergence } from './indexScrollConvergence';
import type {
  ControlledVirtualizerScrollHost,
  EngineCompensation,
  EngineUpdate,
  ScrollToIndexAlign,
  StandaloneVirtualizerScrollHost,
  VirtualizerScrollHost,
} from './types';

interface ListPositionSource {
  readonly engine: VirtualEngine;
  readonly host: VirtualizerScrollHost;
  readonly scroller: HTMLElement | undefined;
  readonly header: number;
  readonly footer: number;
  keys(): readonly unknown[];
  reconcile(): void;
  invalidate(): void;
  onPlacement(): void;
}

type PendingShift = { change: EngineCompensation } & (
  | { host: ControlledVirtualizerScrollHost; mark: ScrollShiftMark }
  | { host: StandaloneVirtualizerScrollHost; mark: null }
);

export function createListPosition(source: ListPositionSource) {
  const { engine } = source;
  let top = 0;
  let pending: PendingShift | null = null;
  // A mutation may sample travel before the scroll event reaches the
  // ledger. Ignore that one stale ledger value until it catches up.
  let staleTop: number | null = null;

  const layout = createScrollLayout((delta, _el, before) => {
    // A shrink can clamp the viewport as soon as the margin leaves.
    // Include any travel that reached the DOM before its scroll event.
    top = before;
    shiftAfterCommit(delta);
  });

  function rowStart(): number {
    return source.header + layout.origin;
  }

  function readingEdge(offset = top): number {
    return offset - rowStart();
  }

  function engineOffset(offset: number): number {
    return Math.max(0, readingEdge(offset));
  }

  function boxHeight(): number {
    return engine.getTotalSize() + source.header + source.footer;
  }

  function contentHeight(): number {
    return boxHeight() + layout.origin;
  }

  function ledger() {
    const host = source.host;
    return host.kind === 'controlled' ? host : null;
  }

  function offset(): number {
    const known = ledger()?.knownScrollTop();
    if (known == null || known === staleTop) return top;
    staleTop = null;
    return known;
  }

  function liveTop(): number {
    const el = source.scroller;
    if (!el) return top;
    const host = ledger();
    return host?.liveScrollTopForMutation() ?? host?.knownScrollTop() ?? Math.max(0, el.scrollTop);
  }

  // Keep content under a finger stable from contact. Only a drag takes
  // ownership from bottom follow, so a tap can still follow new output.
  function readingAnchorWanted(offset?: number): boolean {
    const host = source.host;
    if (host.kind === 'controlled') return layout.touching || !host.followsBottom();
    return host.trackReadingAnchor?.(offset) ?? true;
  }

  // Before changing the rows, classify them against the live viewport.
  // Keep the pre-clamp position for a shrinking row's measurement.
  function syncBeforeMutation(checkClamp: boolean): void {
    const el = source.scroller;
    if (!el) return;
    const live = liveTop();
    if (Math.abs(live - top) <= 0.01) return;
    if (checkClamp && live < top && live >= Math.max(0, el.scrollHeight - el.clientHeight) - 1) return;
    layout.noteTravel(live - top);
    staleTop = ledger()?.knownScrollTop() ?? null;
    top = live;
    engine.noteScrollOffset(engineOffset(top));
  }

  function revalidate(el: HTMLElement): void {
    const host = ledger();
    const known = host?.knownScrollTop() ?? null;
    top = host?.liveScrollTopForMutation() ?? known ?? Math.max(0, el.scrollTop);
    staleTop = known !== null && Math.abs(top - known) > 0.01 ? known : null;
    update(engine.applyScroll(engineOffset(top)));
  }

  function eventTop(event: Event, el: HTMLElement): number {
    return ledger()?.knownScrollTop() ?? observedScrollTopFromEvent(event) ?? Math.max(0, el.scrollTop);
  }

  function observe(next: number, notify?: (offset: number) => void): void {
    const travel = Math.abs(next - top) > 0.01 ? next - top : 0;
    if (travel && engine.getAnchorBoundary() !== null) engine.clearAnchorBoundary();
    staleTop = null;
    top = next;
    update(engine.applyScroll(engineOffset(top)));
    notify?.(next);
    layout.noteScroll(next, travel);
  }

  // A placement replaces the view. A spring frame can land between a
  // prepend and its DOM commit and still needs the pending correction.
  function noteScrollTopWritten(next: number, kind: ScrollWriteKind): void {
    staleTop = null;
    top = next;
    engine.noteScrollOffset(engineOffset(top));
    if (kind === 'shift') return;
    engine.clearAnchorBoundary();
    if (kind !== 'follow') {
      pending = null;
      source.onPlacement();
    }
  }

  // A change in the leading space translates every row like a head splice.
  // The host must apply this distance even when it has just resumed follow.
  function leadingShift(delta: number): EngineCompensation {
    return { kind: 'head-splice', delta };
  }

  function capture(change: EngineCompensation): PendingShift {
    const host = source.host;
    return host.kind === 'controlled'
      ? { change, host, mark: host.captureShiftMark(top) }
      : { change, host, mark: null };
  }

  // Share the first pre-layout position and clamp mark across the flush.
  function queue(change: EngineCompensation): void {
    if (pending) pending.change = mergeCompensations(pending.change, change);
    else pending = capture(change);
  }

  function headerChanged(previous: number): void {
    if (pending || top >= previous + layout.origin) queue(leadingShift(source.header - previous));
  }

  function queueUpdate(result: EngineUpdate | null): void {
    if (result?.compensation) queue(result.compensation);
  }

  function update(result: EngineUpdate | null): void {
    if (!result) return;
    source.invalidate();
    queueUpdate(result);
  }

  // Called once the spacer and row offsets reflect this flush. Return
  // whether the reading anchor needs a new baseline.
  function commit(box: HTMLElement | undefined): boolean {
    const shift = pending;
    pending = null;
    if (shift) {
      const { host, change } = shift;
      const reading = host.onCompensation && (host.kind === 'standalone' || !host.followsBottom());
      const delta = layout.shift(reading ? box : undefined, top, change.delta);
      if (delta === null) {
        engine.noteScrollOffset(engineOffset(top));
      } else {
        if (delta !== change.delta) shift.change = leadingShift(delta);
        write(shift);
      }
    }
    navigation.converge();
    return shift !== null;
  }

  // A more precise reference (for example a focused editor inside a row)
  // supersedes index alignment. Keep the correction relative during motion.
  function preserveScrollAnchor(delta: number, box: HTMLElement | undefined): void {
    navigation.clear();
    syncBeforeMutation(false);
    shiftAfterCommit(layout.shift(box, top, delta));
  }

  // After the row flush, publish the new extent even if the same rows
  // stay mounted. A held shift changes the window without a scroll echo.
  function shiftAfterCommit(delta: number | null): void {
    if (delta === null) engine.reconcileScrollOffset(engineOffset(top));
    else write(capture(leadingShift(delta)));
    source.invalidate();
  }

  function write({ change, host, mark }: PendingShift): void {
    const el = source.scroller;
    const live = liveTop();
    let base = top;
    if (el && Math.abs(live - top) > 0.01) {
      base = change.delta < 0 ? top + travelSinceLayout(el, top, live) : live;
    }
    const effective = { ...change, target: Math.max(0, base + change.delta) };
    let landed: number | undefined;
    if (mark !== null) {
      const result = host.onCompensation(effective, mark);
      if (result.status === 'applied') {
        landed = result.top;
        if (result.kind === 'shift') navigation.noteCompensation(result.actualDelta);
        else navigation.clear();
      } else {
        landed = el?.scrollTop;
      }
    } else {
      const kind = host.onCompensation?.(effective, live);
      landed = el?.scrollTop;
      if (kind === 'place') navigation.clear();
      if (kind === 'shift' && landed !== undefined) navigation.noteCompensation(landed - base);
    }
    if (landed === undefined) return;
    // A clamp or redirect can change the window without a new scroll event.
    staleTop = null;
    top = landed;
    update(engine.reconcileScrollOffset(engineOffset(top)));
  }

  const navigation = createIndexScrollConvergence({
    engine,
    keys: source.keys,
    headerSize: rowStart,
    scroller: () => source.scroller,
    viewportTop: liveTop,
    readerInputRevision: () => source.host.readerInputRevision(),
    applyScrollTarget(target) {
      source.host.applyScrollTarget(target);
      return top;
    },
  });

  function scrollToIndex(index: number, opts: { align?: ScrollToIndexAlign; offset?: number }): void {
    navigation.clear();
    layout.settle();
    source.reconcile();
    const keys = source.keys();
    if (!keys.length) return;
    const clamped = Math.min(Math.max(0, index), keys.length - 1);
    navigation.start(keys[clamped], clamped, opts);
  }

  return {
    attach: layout.attach,
    restoreRange: layout.settle,
    clearNavigation: navigation.clear,
    get top() { return top; },
    rowStart, readingEdge, engineOffset, boxHeight, contentHeight, offset, liveTop, readingAnchorWanted,
    syncBeforeMutation, revalidate, eventTop, observe, noteScrollTopWritten,
    headerChanged, queueUpdate, update, commit, preserveScrollAnchor, scrollToIndex,
  };
}
