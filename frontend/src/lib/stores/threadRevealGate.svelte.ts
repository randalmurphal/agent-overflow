// stores/threadRevealGate.svelte.ts
//
// OWNS the reveal GATE: `revealBoundary`, the sequencer that derives it
// (`recomputeReveal`), and the transaction wrapper that makes every smoother
// mutation and its gate derivation one operation. Also owns the two
// disposal entry points that are nothing but "mutate the registry, then
// re-derive" (`disposeSmootherFor`, `disposeSmoothersForItems`).
//
// MUST NOT decide row text. Nothing here reads or writes an item's summary,
// routes a delta, or touches the retained reasoning tails —
// `threadRevealSmoothers.ts` owns those resources and
// `threadStreamingReveal.svelte.ts` owns the row-text chokepoint. The gate
// keys off item lifecycle, smoother backlog and (turnIndex, itemIndex) order.

import { compareTimelinePositions, type TimelinePosition } from '../utils/timelinePosition';
import type { Item } from '../types/models';
import { inPostsTurn } from '../utils/postsRows';
import { createReentrantTrampoline } from '../utils/reentrantTrampoline';
import {
  throwCollectedErrors,
  type RevealSmootherRegistry,
} from './threadRevealSmoothers';

export interface RevealGateOptions {
  registry: RevealSmootherRegistry;
  /** Current item for an id, or undefined when not loaded. */
  getItemById(itemId: string): Item | undefined;
  /** The current item window, sorted by (turnIndex, itemIndex). */
  getItems(): Item[];
  markLiveAppend(): void;
  /**
   * Rows whose replacement the pane is holding back
   * (threadRowPromotions.svelte.ts). Each gates like an open stream until
   * its hold ends, whether or not a smoother is left for it.
   */
  heldItemIds?(): Iterable<string>;
  /**
   * Every pass ends here, after the boundary is published. The pane's
   * send-queue handover hangs off this: which rows are RENDERED changes
   * when the gate moves and when the window under it changes, and every
   * window commit runs inside `mutateSmoothersAndRecompute`, so this one
   * notification covers both without a second watcher over the timeline.
   * Must not mutate items or smoothers.
   */
  onRevealSettled?(): void;
}

export interface RevealGate {
  /** Reveal gate position; null = render everything. */
  readonly revealBoundary: TimelinePosition | null;
  /**
   * Whether the row's text is whole and shown though its message still
   * streams: a later row of the same posts-turn message took over, and the
   * gate moved past this one. Reactive.
   */
  isClosedProse(itemId: string): boolean;
  recomputeReveal(): void;
  /**
   * A smoother mutation and its gate derivation are one operation. Cleanup
   * errors must not strand a boundary that still names the removed smoother.
   */
  mutateSmoothersAndRecompute(context: string, mutate: () => void): void;
  disposeSmootherFor(itemId: string): void;
  disposeSmoothersForItems(items: readonly { id: string }[]): void;
  /** Pane clear / thread switch: the gate has no window to describe. */
  clearBoundary(): void;
}

/** Earliest position wins; a tie goes to the later candidate. */
function earlierItem(frontier: Item | null, item: Item): Item {
  return frontier === null || compareTimelinePositions(item, frontier) <= 0
    ? item
    : frontier;
}

export function createRevealGate(options: RevealGateOptions): RevealGate {
  const { registry } = options;
  const itemSmoothers = registry.smoothers;
  // Show this scope's rows through its earliest open or draining item.
  // The thread and each agent advance independently. Between rounds the
  // active turn can disappear while the row is still revealing.
  let revealBoundary: TimelinePosition | null = $state.raw(null);
  // The last open prose row of a posts turn as of the last pass.
  let openProse: TimelinePosition | null = $state.raw(null);

  // Replacement reconciliation encloses its required commit callback and
  // finalizes this gate even on failure. Field patches commit lifecycle and
  // text before finalization too. Thread switch and clear dispose the outgoing
  // smoothers. There is no parallel reactive watcher over the timeline.

  function sameBoundary(
    a: TimelinePosition | null,
    b: TimelinePosition | null,
  ): boolean {
    if (a === null || b === null) return a === b;
    return compareTimelinePositions(a, b) === 0;
  }

  // On release, mark an append only when the window still holds a later row.
  function boundaryChangeReleasesRows(
    prev: TimelinePosition,
    next: TimelinePosition | null,
  ): boolean {
    const successor = next ?? options.getItems().at(-1);
    return !!successor && compareTimelinePositions(successor, prev) > 0;
  }

  /**
   * Reveal sequencer. Recomputes the reveal frontier from current smoother
   * state and (turnIndex, itemIndex) order, then:
   *   - publishes `revealBoundary` (the frontier's position, or null when no
   *     message in this scope is open or draining),
   *   - pauses smoothers for withheld successors so they animate from their
   *     start when their turn comes rather than snapping in text that streamed
   *     while hidden, and resumes the frontier.
   *
   * The frontier is never rushed AND never skipped — for every kind, prose
   * and reasoning alike. A withheld successor simply waits for the frontier
   * to drain, in full, at the ordinary reveal cadence (capped by
   * MAX_ADAPTIVE_CHARS_PER_SEC; no rush regime exists any more — the
   * successor-waiting fast-drain was removed 2026-08-05 because the rush
   * read as an unwanted zoom and clustered the released rows into one janky
   * flush, and the bounded-backlog skip that briefly replaced it was
   * rejected because dropping characters is worse than waiting for them).
   *
   * That wait stays short in practice because the wire is BURSTY: tool-call
   * execution, API round-trips, and the model's own pauses are stretches
   * with no appends during which the frontier keeps draining and catches
   * back up to zero. The queue is self-correcting, so a backlog is a
   * transient condition, not a growing one. Do not "fix" a pileup by
   * skipping, rushing, or popping the frontier.
   *
   * The frontier is the earliest item in this scope whose stream
   * is still open, whose smoother is still revealing, OR whose replacement
   * row the pane is holding back (`heldItemIds`). Catch-up during an
   * input gap is not message completion: releasing there lets a command row
   * mount, disappear on the next text burst, then mount again, repeatedly
   * shrinking/growing the bottom-follow target. The item's terminal patch
   * is the release condition, together with an empty reveal buffer; a posts
   * turn's message that goes on in a later row releases the earlier one the
   * same way. No extra visibility state or frame timers are needed.
   *
   * This derivation stays private to the reveal modules. Mutation entry
   * points own its scheduling, including failed commits and disposal; callers
   * cannot prepare a replacement and forget the matching finalization.
   *
   * Reentrancy: defensive guard against any synchronous `onReveal` fired
   * from within a pass calling back into this function (historically the
   * oversized-backlog snap did exactly that; today's pass only schedules
   * async work, but the guard is cheap and the corruption mode — the
   * outer pass overwriting the boundary and pause/resume decisions the
   * nested pass computed from fresher state — is silent).
   *
   * The re-run loop is CAPPED (`createReentrantTrampoline`). A pass that
   * re-enters on every lap would spin here inside one macrotask with nothing
   * reported — the same unbounded-synchronous-loop class as the quiet-work
   * scheduler and svelte's flush loops, and the same answer: abandon and
   * report.
   */
  const recomputeReveal = createReentrantTrampoline(
    'threadStreamingReveal.recomputeReveal',
    recomputeRevealPass,
  );

  function mutateSmoothersAndRecompute(
    context: string,
    mutate: () => void,
  ): void {
    const errors: unknown[] = [];
    try {
      mutate();
    } catch (error) {
      errors.push(error);
    }
    try {
      recomputeReveal();
    } catch (error) {
      errors.push(error);
    }
    if (errors.length === 1) throw errors[0];
    if (errors.length > 1) {
      throw new AggregateError(errors, `${context} and reveal recompute failed`);
    }
  }

  function disposeSmootherFor(itemId: string): void {
    mutateSmoothersAndRecompute(
      `streaming reveal smoother disposal for ${itemId}`,
      () => registry.disposeRemovedItem(itemId),
    );
  }

  function disposeSmoothersForItems(items: readonly { id: string }[]): void {
    if (items.length === 0) return;
    mutateSmoothersAndRecompute('streaming reveal item disposal', () => {
      const errors: unknown[] = [];
      for (const item of items) {
        try {
          registry.disposeRemovedItem(item.id);
        } catch (error) {
          errors.push(error);
        }
      }
      throwCollectedErrors(errors, 'streaming reveal item disposal failed');
    });
  }

  /**
   * The last open prose row of a posts turn. One provider message there is
   * several rows, split at its post tags and all streaming until the message
   * ends, but only the last of them still gets text.
   */
  function lastOpenPostsProse(): Item | null {
    let last: Item | null = null;
    for (const id of itemSmoothers.keys()) {
      const item = options.getItemById(id);
      if (!item || item.status !== 'streaming' || item.kind !== 'assistant_text' || !inPostsTurn(item)) continue;
      if (last === null || compareTimelinePositions(item, last) > 0) last = item;
    }
    return last;
  }

  /** Whether item is an earlier row of the message whose last row is open. */
  function precedesOpenProse(item: Item): boolean {
    return openProse !== null && item.kind === 'assistant_text' && inPostsTurn(item)
      && compareTimelinePositions(item, openProse) < 0;
  }

  function isClosedProse(itemId: string): boolean {
    const item = options.getItemById(itemId);
    return item !== undefined && precedesOpenProse(item)
      && (revealBoundary === null || compareTimelinePositions(item, revealBoundary) < 0);
  }

  function recomputeRevealPass(): void {
    let frontier: Item | null = null;
    const lastProse = lastOpenPostsProse();
    const nextOpenProse = lastProse && { turnIndex: lastProse.turnIndex, itemIndex: lastProse.itemIndex };
    if (!sameBoundary(openProse, nextOpenProse)) openProse = nextOpenProse;
    for (const [id, entry] of itemSmoothers) {
      const item = options.getItemById(id);
      if (!item) continue;
      if (entry.smoother.isCaughtUp()) {
        // An empty buffer is only a pause until this specific message ends,
        // or until a later row of the message takes over its text.
        if (item.status !== 'streaming' || precedesOpenProse(item)) continue;
      }
      frontier = earlierItem(frontier, item);
    }
    if (options.heldItemIds) {
      for (const id of options.heldItemIds()) {
        const item = options.getItemById(id);
        if (!item) continue;
        frontier = earlierItem(frontier, item);
      }
    }

    if (frontier) {
      const f = frontier;
      for (const [id, entry] of itemSmoothers) {
        const item = options.getItemById(id);
        if (!item) continue;
        // Withheld successors pause; the frontier (and any earlier top-level
        // smoother, though none should outrank it) resumes. Nothing else
        // happens here — the frontier drains at its own cadence whether or
        // not rows are queued behind it (see the header comment).
        if (compareTimelinePositions(item, f) > 0) entry.smoother.pause();
        else entry.smoother.resume();
      }
    } else {
      // Nothing is gating — make sure no smoother is left paused (the
      // frontier may have drained between recomputes).
      for (const entry of itemSmoothers.values()) entry.smoother.resume();
    }

    const next: TimelinePosition | null = frontier
      ? { turnIndex: frontier.turnIndex, itemIndex: frontier.itemIndex }
      : null;
    const prev = revealBoundary;
    if (!sameBoundary(prev, next)) {
      revealBoundary = next;
      // Withheld rows are already in the pane. Releasing them can mount
      // new content without a provider event in this flush.
      if (prev !== null && boundaryChangeReleasesRows(prev, next)) {
        options.markLiveAppend();
      }
    }
    options.onRevealSettled?.();
  }

  return {
    get revealBoundary() {
      return revealBoundary;
    },
    isClosedProse,
    recomputeReveal,
    mutateSmoothersAndRecompute,
    disposeSmootherFor,
    disposeSmoothersForItems,
    clearBoundary() {
      revealBoundary = null;
      openProse = null;
    },
  };
}
