// PerItemSmoother — per-item word-aligned reveal controller.
//
// Owns a chunked canonical source plus an animated cursor into it. New
// wire chunks are scanned once to maintain pending word-unit boundaries;
// reveal ticks never index the cumulative string. This matters because
// indexing a V8 cons string flattens the whole prefix after each append.
// A subscriber callback fires whenever the cursor advances. The reveal
// cadence is word-aligned at a base rate of ~160 chars/sec; a gap above
// 80 chars engages adaptive catch-up, rate-clamped at
// MAX_ADAPTIVE_CHARS_PER_SEC. The 500ms in that math is a lower bound
// on urgency, not a completion promise — under the clamp a fat backlog
// takes as long as the ceiling implies.
//
// Word-alignment rule: a "word" is a run of non-whitespace; whitespace
// is revealed with the preceding word's trailing space so whitespace
// never appears alone. Each tick advances by zero or more whole
// (word + trailing whitespace) units, never landing mid-word. If the
// next unit is bigger than the per-tick char budget, the budget
// accumulates until it's large enough; long unbroken tokens (URLs)
// reveal as a single chunk when the budget catches up.
//
// Nothing is ever skipped, rushed, or popped. Every character the wire
// delivers animates, in order, at no more than the ceiling. That is
// affordable because the stream is BURSTY: tool-call execution, API
// round-trips, and the model's own pauses are idle stretches with no
// appends, and the drain keeps running through them. A backlog is
// therefore transient by construction — it is paid off in the next gap,
// not carried forever — so a fat burst just means the reveal keeps
// working for a while. Do not add a skip, a rush regime, or a bound to
// "fix" a backlog; the queue is self-correcting and the smooth in-order
// animation is the product.
//
// Pure TypeScript — no Svelte coupling. Consumers wire `onReveal` to
// whatever store update they need.
import {
  getObservedDisplayFramePeriodMs,
  __resetObservedDisplayFramePeriodForTest,
} from '../../utils/scroll/cadence';

import {
  createAnimationFrameBatcher,
  getCurrentFrameId,
} from '../../utils/animationFrameBatcher';
import { nowMs } from '../../utils/clock';

export interface SmoothingClock {
  now(): number;
  /** The callback receives the animation frame timestamp when the clock has one. */
  schedule(cb: (frameTimestamp?: number) => void): number;
  cancel(handle: number): void;
}

const revealFrameBatcher = createAnimationFrameBatcher('streaming-reveal');

const defaultClock: SmoothingClock = {
  now: nowMs,
  schedule(cb) {
    return revealFrameBatcher.request(cb);
  },
  cancel(handle) {
    revealFrameBatcher.cancel(handle);
  },
};

export const BASE_CHARS_PER_SEC = 160;
export const ADAPTIVE_TRIGGER_CHARS = 80;
export const ADAPTIVE_CATCHUP_MS = 500;
// Bound markdown parsing and DOM mutation cadence independently of display
// refresh. A shared wall-clock grid batches active panes into the same slot.
// Reveal budgets still accrue from elapsed time, preserving the reveal rate.
export const MIN_REVEAL_TICK_INTERVAL_MS = 15;
// A slot holds several frames on a high-refresh display. There, one pane's
// reveal per frame keeps each frame's style, layout, paint and raster inside
// the frame budget (four panes packed into one 165Hz frame ran 4-11ms against
// a 6ms budget and dropped the frame the scroll spring was gliding on). At
// 60Hz a slot is one frame, so packing stays. No pane waits past two slots.
const REVEAL_STARVATION_MS = MIN_REVEAL_TICK_INTERVAL_MS * 2;
// The longest frame gap that is a paint period rather than a stall, and
// so the most elapsed time one processed tick accrues budget for. Any
// paint cadence down to 20Hz, the gate's two-slot wait plus a panel
// frame, and ordinary jitter all earn their full elapsed time, so a slow
// paint keeps the ceiling within reach. A longer gap is a stall (a long
// task, a GC pause, an occluded window): the tick after it accrues this
// much instead of the whole gap, so the reveal resumes at its pace rather
// than landing the gap's text at once. The thinking tail's line slide
// drains each gap up to this same bound (SLIDE_MAX_CATCHUP_FRAMES), so
// the lines it tickers keep pace with the text that lands on any pattern
// of paints and recover from a stall with it; the scroll spring resumes
// at its pace after any gap over a frame (SPRING_MAX_CATCHUP_STEPS). The
// backlog the gap built is paid
// off at the ceiling afterwards, as any backlog is. The frame gate
// measures the panel's period from gaps up to this bound for the same
// reason.
export const MAX_REVEAL_TICK_DT_MS = 50;
let revealFrameAt = -1;
let previousFrameAt = -1;
let framePeriodMs = 0;

function observeFramePeriod(frameTimestamp: number): void {
  if (frameTimestamp !== previousFrameAt) {
    const gap = frameTimestamp - previousFrameAt;
    if (previousFrameAt >= 0 && gap >= 1 && gap <= MAX_REVEAL_TICK_DT_MS) {
      // Smooth the observed panel period so one slightly early 60Hz VSync
      // callback (e.g. 14.8ms jitter) does not trip the high-refresh gate.
      framePeriodMs = framePeriodMs === 0 ? gap : framePeriodMs + (gap - framePeriodMs) * 0.25;
    }
    previousFrameAt = frameTimestamp;
  }
}

function frameCarriesReveal(
  frameKey: number,
  effectivePeriodMs: number,
  elapsedSinceLastTickMs: number,
): boolean {
  if (effectivePeriodMs === 0 || effectivePeriodMs >= MIN_REVEAL_TICK_INTERVAL_MS) return true;
  if (revealFrameAt !== frameKey) {
    revealFrameAt = frameKey;
    return true;
  }
  return elapsedSinceLastTickMs >= REVEAL_STARVATION_MS;
}

export function __resetRevealFrameGateForTest(): void {
  revealFrameAt = -1;
  previousFrameAt = -1;
  framePeriodMs = 0;
  __resetObservedDisplayFramePeriodForTest();
}
// Ceiling on the adaptive catch-up RATE. When a fat wire burst (an
// Anthropic-API paragraph landing in one chunk) opens a large lag, the
// adaptive rate (`lag / 0.5s`) wants thousands of chars/sec; this
// clamps the reveal to a bounded pace instead. Refresh-rate
// independent by construction — the per-tick cap below used to be the
// only ceiling, and since rAF ticks at display refresh it allowed
// cap × Hz chars/sec (~840 cps at 60Hz, ~2310 at 165Hz; 2026-07-04
// report: "catches up by speeding up a ton...too fast at its peak").
//
// Superseded values: 840 (the intended 60Hz ceiling) → 1000 (2026-07,
// alongside removing the oversized-backlog reveal snap) → 400
// (2026-07-29, the sustained rush read as an unwanted zoom) → 320
// (2026-08-05, below).
//
// 320 is exactly 2× BASE_CHARS_PER_SEC — the user's ceiling on how fast
// catch-up may ever read ("MAYBE 2x at most"), set when the
// successor-waiting fast-drain was removed. With no rush path left this
// is the only speed the reveal can reach; the ceiling is a
// taste-and-load dial and a backlog simply takes proportionally longer.
//
// The contract this replaces the old rush with: a successor row behind a
// big backlog WAITS. It waits for the whole readable drain, at this rate,
// however long that is — nothing is skipped to release it sooner. That is
// not a stall in practice because the wire is bursty: the drain keeps
// ticking through tool-call execution, API round-trips, and model pauses,
// which is exactly when it catches back up to zero. Lag is transient by
// construction. If a queue seems to pile up, the fix is here (this
// ceiling, this cadence) — never a skip or a rush.
//
// The scroll spring's follow cap must stay comfortably above the px/s
// this implies (~345 px/s; see scroll/spring.ts
// SPRING_MAX_VELOCITY_PX_PER_FRAME) — raise the two in step.
export const MAX_ADAPTIVE_CHARS_PER_SEC = 320;
// Hard cap on how many characters the smoother may reveal in a single
// PROCESSED tick, regardless of accumulated budget. With the rate
// ceiling above owning speed and MAX_REVEAL_TICK_DT_MS owning the stall
// rule, this is purely the per-frame WORK bound: one tick's markdown
// re-parse + DOM mutation stays bounded. It sits well above one tick's
// accrual (320/48 ≈ 6.7 chars at the slowest regular processed cadence,
// 9.6 at the longest wait the gate grants) because the reveal is
// word-aligned: budget a unit does not fit carries to the next tick, and
// the cap must leave room for the units that then fit together (two
// four-letter words and their spaces are 10), or it, not the rate,
// becomes the ceiling. Excess budget is clamped after each tick (not
// rolled over) so leftover budget never bursts a multi-tick chunk. No
// rush regime survives — the end-of-turn drain (END_OF_TURN_DRAIN_MS)
// went in 2026-07 and the successor-waiting fast-drain in 2026-08, both
// because rushed reveal motion read as jank; a long final message
// finishing a few seconds after the wire settles is the accepted trade
// for uniform reveal speed. One path still puts more than this cap in a
// single delta, and it doesn't speed the ANIMATION up: `revealImmediately`
// (low power / streaming-off) hands over the pending buffer in one
// mutation instead of animating at all.
export const MAX_ADVANCE_PER_TICK_CHARS = 21;

export interface PerItemSmootherOptions {
  /**
   * Seed for the received buffer (mid-flight resume). `revealed` seeds
   * from it too — a smoother always starts caught up, so a mid-flight
   * feature deploy or turn-resume sees no visible jump and the emitted
   * deltas reconstruct everything AFTER the seed exactly.
   */
  initialReceived?: string;
  /**
   * Fires every time the reveal cursor advances (including on `snap`).
   * The callback receives only the new visible delta and the exclusive
   * cursor. Consumers materialize the growing prefix through `getRevealed`
   * only when they need an authoritative full-string update.
   */
  onReveal: (
    delta: string,
    revealedEnd: number,
    previousCodeUnit: number,
  ) => void;
  /**
   * Low-power seam: when this returns true, the next processed tick
   * snaps everything pending instead of animating, so revealed text
   * tracks the wire chunk-for-chunk with one DOM mutation per chunk.
   * Sampled per tick (not latched), so flipping the app's low-power
   * setting mid-stream takes effect on the next scheduled frame.
   */
  revealImmediately?: () => boolean;
  /** Optional clock injection for deterministic tests. */
  clock?: SmoothingClock;
}

const MAX_RECEIVED_PARTS = 256;
const UNIT_NONE = 0;
const UNIT_LEADING_WHITESPACE = 1;
const UNIT_WORD = 2;
const UNIT_TRAILING_WHITESPACE = 3;
type PendingUnitPhase =
  | typeof UNIT_NONE
  | typeof UNIT_LEADING_WHITESPACE
  | typeof UNIT_WORD
  | typeof UNIT_TRAILING_WHITESPACE;

export class PerItemSmoother {
  private receivedParts: string[];
  // Parts before `compactedPartCount` are already coalesced batches so
  // compaction copies each incoming delta at most once instead of O(n²).
  private compactedPartCount: number;
  private compactedLength: number;
  // Monotonic read cursor into `receivedParts` for O(1) sequential slicing.
  private readPartIndex = 0;
  private readPartStart = 0;
  private receivedLength: number;
  private receivedCache: string | null;
  private revealedEnd: number;
  private revealedLastCodeUnit: number;
  private onReveal: ((
    delta: string,
    revealedEnd: number,
    previousCodeUnit: number,
  ) => void) | null;
  private revealImmediately: (() => boolean) | undefined;
  private readonly clock: SmoothingClock;

  // Absolute end offsets for each pending (word + trailing whitespace)
  // unit. Only the last entry is mutable as more wire bytes extend it.
  // Consumed entries are released in batches so the queue stays bounded.
  private pendingUnitEnds: number[] = [];
  private pendingUnitHead = 0;
  private pendingUnitPhase: PendingUnitPhase = UNIT_NONE;

  private lastTickAt: number;
  private lastTickFrameAt: number | null = null;
  private rafHandle: number | null = null;
  private readonly runScheduledTick = (frameTimestamp?: number): void => {
    this.rafHandle = null;
    this.tick(frameTimestamp);
  };
  private disposed = false;
  // Fractional character budget accumulates across ticks so a slow
  // tick (low rAF rate) still averages out to ~rate chars per second.
  private revealBudget = 0;
  // While paused, the smoother accumulates `received` (appendDelta still
  // grows it) but advances `revealed` zero — `scheduleTick` no-ops. The
  // reveal sequencer pauses a row whose turn to reveal hasn't come yet, so
  // when it is finally revealed it animates from where it left off rather
  // than snapping in a chunk that streamed invisibly. It replays the whole
  // withheld backlog, unconditionally — a row that streamed while it was
  // withheld gets the same word-by-word reveal as one that streamed live.
  private paused = false;

  constructor(opts: PerItemSmootherOptions) {
    const initial = opts.initialReceived ?? '';
    this.receivedParts = initial.length > 0 ? [initial] : [];
    this.compactedPartCount = initial.length > 0 ? 1 : 0;
    this.compactedLength = initial.length;
    this.receivedLength = initial.length;
    this.receivedCache = initial;
    this.revealedEnd = initial.length;
    this.revealedLastCodeUnit = initial.length > 0
      ? initial.charCodeAt(initial.length - 1)
      : -1;
    this.onReveal = opts.onReveal;
    this.revealImmediately = opts.revealImmediately;
    this.clock = opts.clock ?? defaultClock;
    this.lastTickAt = this.clock.now();
  }

  /** Append a new wire delta. Schedules the next tick if needed. */
  appendDelta(delta: string): void {
    if (this.disposed) return;
    if (delta.length === 0) return;
    const start = this.receivedLength;
    this.receivedParts.push(delta);
    this.receivedLength += delta.length;
    this.receivedCache = null;
    this.appendPendingUnitEnds(delta, start);
    if (this.receivedParts.length - this.compactedPartCount >= MAX_RECEIVED_PARTS) {
      this.compactTailParts();
    }
    this.scheduleTick();
  }

  /** Synchronously reveal everything in `received`. */
  snap(): void {
    if (this.disposed) return;
    if (this.rafHandle != null) {
      this.clock.cancel(this.rafHandle);
      this.rafHandle = null;
    }
    this.lastTickFrameAt = null;
    this.lastTickAt = this.clock.now();
    if (this.revealedEnd >= this.receivedLength) return;
    const delta = this.sliceReceived(this.revealedEnd, this.receivedLength);
    this.revealedEnd = this.receivedLength;
    this.clearPendingUnits();
    this.revealBudget = 0;
    this.emitReveal(delta);
  }

  /**
   * Hold reveal at its current cursor. `appendDelta` keeps accumulating
   * `received`; no rAF advances `revealed` until `resume`. Idempotent.
   */
  pause(): void {
    if (this.disposed || this.paused) return;
    this.paused = true;
    if (this.rafHandle != null) {
      this.clock.cancel(this.rafHandle);
      this.rafHandle = null;
    }
  }

  /** Resume reveal after `pause`. Re-schedules a tick if behind. Idempotent. */
  resume(): void {
    if (this.disposed || !this.paused) return;
    this.paused = false;
    this.lastTickAt = this.clock.now();
    this.lastTickFrameAt = null;
    this.scheduleTick();
  }

  isPaused(): boolean {
    return this.paused;
  }

  isCaughtUp(): boolean {
    return this.revealedEnd >= this.receivedLength;
  }

  /**
   * The revealed text through `end`, a cursor this smoother has reached:
   * all of it by default. A view of the received text, so the smoother
   * keeps no second copy of what it revealed.
   */
  getRevealed(end = this.revealedEnd): string {
    if (end < 0 || end > this.revealedEnd) {
      throw new RangeError(
        `streaming smoother revealed text requested through ${end}, revealed through ${this.revealedEnd}`,
      );
    }
    return this.getReceived().slice(0, end);
  }

  getReceived(): string {
    if (this.receivedCache !== null) return this.receivedCache;
    return this.compactReceivedParts();
  }

  /**
   * Pending unrevealed characters (received − revealed). The snap to
   * received text (page hide and show, hidden-page event flushes, reconnect)
   * calls `snap()` directly, which no-ops when caught up, rather than gating
   * on this; exposed as an accessor for tests and lag-based decisions.
   */
  getLag(): number {
    return this.receivedLength - this.revealedEnd;
  }

  /** Cancel pending rAF and release retained buffers and callbacks. Idempotent. */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    if (this.rafHandle != null) {
      this.clock.cancel(this.rafHandle);
      this.rafHandle = null;
    }
    this.clearPendingUnits();
    this.receivedParts = [];
    this.compactedPartCount = 0;
    this.compactedLength = 0;
    this.readPartIndex = 0;
    this.readPartStart = 0;
    this.receivedLength = 0;
    this.receivedCache = '';
    this.revealedEnd = 0;
    this.revealedLastCodeUnit = -1;
    this.revealBudget = 0;
    this.onReveal = null;
    this.revealImmediately = undefined;
  }

  private appendPendingUnitEnds(delta: string, absoluteStart: number): void {
    if (this.pendingUnitHead >= this.pendingUnitEnds.length) {
      this.clearPendingUnits();
    }
    for (let index = 0; index < delta.length; index++) {
      const absoluteEnd = absoluteStart + index + 1;
      const whitespace = isWhitespaceCode(delta.charCodeAt(index));

      if (this.pendingUnitPhase === UNIT_NONE) {
        this.pendingUnitEnds.push(absoluteEnd);
        this.pendingUnitPhase = whitespace
          ? UNIT_LEADING_WHITESPACE
          : UNIT_WORD;
        continue;
      }

      if (
        this.pendingUnitPhase === UNIT_TRAILING_WHITESPACE &&
        !whitespace
      ) {
        this.pendingUnitEnds.push(absoluteEnd);
        this.pendingUnitPhase = UNIT_WORD;
        continue;
      }

      this.pendingUnitEnds[this.pendingUnitEnds.length - 1] = absoluteEnd;
      if (this.pendingUnitPhase === UNIT_LEADING_WHITESPACE && !whitespace) {
        this.pendingUnitPhase = UNIT_WORD;
      } else if (this.pendingUnitPhase === UNIT_WORD && whitespace) {
        this.pendingUnitPhase = UNIT_TRAILING_WHITESPACE;
      }
    }
  }

  private emitReveal(delta: string): void {
    const previousCodeUnit = this.revealedLastCodeUnit;
    this.revealedLastCodeUnit = delta.charCodeAt(delta.length - 1);
    this.onReveal?.(delta, this.revealedEnd, previousCodeUnit);
  }

  private clearPendingUnits(): void {
    this.pendingUnitEnds = [];
    this.pendingUnitHead = 0;
    this.pendingUnitPhase = UNIT_NONE;
  }

  private consumePendingUnitsThrough(end: number): void {
    while (
      this.pendingUnitHead < this.pendingUnitEnds.length &&
      this.pendingUnitEnds[this.pendingUnitHead] <= end
    ) {
      this.pendingUnitHead++;
    }
    if (this.pendingUnitHead >= this.pendingUnitEnds.length) {
      this.clearPendingUnits();
      return;
    }
    if (this.pendingUnitHead >= 128) {
      this.pendingUnitEnds = this.pendingUnitEnds.slice(this.pendingUnitHead);
      this.pendingUnitHead = 0;
    }
  }

  private nextPendingUnitLength(): number {
    const end = this.pendingUnitEnds[this.pendingUnitHead];
    if (end === undefined) {
      throw new Error('streaming smoother is behind with no pending word unit');
    }
    return end - this.revealedEnd;
  }

  private advanceEndWithinBudget(chars: number): number {
    let end = this.revealedEnd;
    let budget = chars;
    for (
      let index = this.pendingUnitHead;
      index < this.pendingUnitEnds.length;
      index++
    ) {
      const unitEnd = this.pendingUnitEnds[index];
      const unitLength = unitEnd - end;
      if (unitLength > budget) break;
      end = unitEnd;
      budget -= unitLength;
    }
    return end;
  }

  private compactTailParts(): void {
    const batchStart = this.compactedPartCount;
    const batch = this.receivedParts.slice(batchStart).join('');
    this.receivedParts[batchStart] = batch;
    this.receivedParts.length = batchStart + 1;
    if (this.readPartIndex >= batchStart) {
      this.readPartIndex = batchStart;
      this.readPartStart = this.compactedLength;
    }
    this.compactedPartCount = batchStart + 1;
    this.compactedLength += batch.length;
  }

  private compactReceivedParts(): string {
    const received = this.receivedParts.join('');
    if (received.length !== this.receivedLength) {
      throw new Error(
        `streaming smoother source length mismatch: ${received.length} != ${this.receivedLength}`,
      );
    }
    this.receivedParts = received.length > 0 ? [received] : [];
    this.compactedPartCount = received.length > 0 ? 1 : 0;
    this.compactedLength = received.length;
    this.readPartIndex = 0;
    this.readPartStart = 0;
    this.receivedCache = received;
    return received;
  }

  private sliceReceived(from: number, to: number): string {
    if (from < 0 || to < from || to > this.receivedLength) {
      throw new RangeError(
        `streaming smoother source slice outside 0..${this.receivedLength}: ${from}..${to}`,
      );
    }
    if (from === to) return '';

    const advanceCursor = from >= this.readPartStart;
    let index = advanceCursor ? this.readPartIndex : 0;
    let absolute = advanceCursor ? this.readPartStart : 0;
    let first = '';
    let pieces: string[] | null = null;
    const parts = this.receivedParts;
    for (; index < parts.length; index++) {
      const part = parts[index];
      const partEnd = absolute + part.length;
      if (partEnd <= from) {
        absolute = partEnd;
        if (advanceCursor) {
          this.readPartIndex = index + 1;
          this.readPartStart = absolute;
        }
        continue;
      }
      if (absolute >= to) break;

      const sliceStart = from > absolute ? from - absolute : 0;
      const sliceEnd = to < partEnd ? to - absolute : part.length;
      const piece = sliceStart === 0 && sliceEnd === part.length
        ? part
        : part.slice(sliceStart, sliceEnd);
      if (piece.length > 0) {
        if (first.length === 0) {
          first = piece;
        } else if (pieces === null) {
          pieces = [first, piece];
        } else {
          pieces.push(piece);
        }
      }
      absolute = partEnd;
    }
    const result = pieces === null ? first : pieces.join('');
    if (result.length !== to - from) {
      throw new Error(
        `streaming smoother source slice length mismatch: ${result.length} != ${to - from}`,
      );
    }
    return result;
  }

  private scheduleTick(): void {
    if (this.disposed) return;
    if (this.paused) return;
    if (this.rafHandle != null) return;
    if (this.isCaughtUp()) return;
    this.rafHandle = this.clock.schedule(this.runScheduledTick);
  }

  private tick(frameTimestamp?: number): void {
    if (this.disposed) return;
    // Low-power: reveal everything pending in one mutation instead of
    // animating. Checked at the tick (not in appendDelta) so the
    // reveal stays asynchronous — a synchronous snap inside
    // getOrCreateSmoothing's construction path would fire onReveal
    // before the caller's smoother reference exists. lastTickAt is
    // advanced so a later flip back to animated cadence doesn't see
    // the whole low-power stint as one giant dt (a ballooned budget
    // dumps a full per-tick cap on the first animated frame instead
    // of easing in at word cadence).
    if (this.revealImmediately?.()) {
      this.lastTickAt = this.clock.now();
      this.snap();
      return;
    }
    const now = this.clock.now();
    // Inside the shared rAF coordinator, use its monotonic frame ID and
    // foreign-clock-aware delivery period so repeated presentation timestamps
    // from a slower monitor cannot collapse four high-Hz panes onto one frame.
    // Custom test clocks outside the coordinator keep raw timestamp tracking.
    const coordinatedFrameId = getCurrentFrameId();
    const frameKey = coordinatedFrameId ?? frameTimestamp;
    if (coordinatedFrameId === null && frameTimestamp !== undefined) {
      observeFramePeriod(frameTimestamp);
    }
    const effectivePeriodMs =
      coordinatedFrameId !== null ? (getObservedDisplayFramePeriodMs() ?? 0) : framePeriodMs;
    // Refresh-rate decoupling: high-Hz panels re-schedule without
    // processing until the next wall-clock grid slot. The grid is shared
    // across ALL smoothers (see MIN_REVEAL_TICK_INTERVAL_MS), and inside
    // a slot the frame gate spreads panes over the slot's frames.
    // On <=66Hz panels (period >= MIN_REVEAL_TICK_INTERVAL_MS), every new
    // rAF frame is already its own slot; gating on wall-clock buckets
    // would beat against VSync jitter and drop 33ms reveal hitches.
    // lastTickAt is NOT advanced on skipped frames, so the processed
    // tick's dt (and budget) covers the full elapsed time.
    const panelIsSlotRate =
      frameKey !== undefined && effectivePeriodMs >= MIN_REVEAL_TICK_INTERVAL_MS;
    const sameSlot = panelIsSlotRate
      ? this.lastTickFrameAt === frameKey
        && now - this.lastTickAt < MIN_REVEAL_TICK_INTERVAL_MS
      : Math.floor(now / MIN_REVEAL_TICK_INTERVAL_MS) ===
        Math.floor(this.lastTickAt / MIN_REVEAL_TICK_INTERVAL_MS);
    if (
      sameSlot
      || (frameKey !== undefined && !frameCarriesReveal(frameKey, effectivePeriodMs, now - this.lastTickAt))
    ) {
      this.scheduleTick();
      return;
    }
    const dt = Math.min(MAX_REVEAL_TICK_DT_MS, Math.max(0, now - this.lastTickAt));
    this.lastTickAt = now;
    if (frameKey !== undefined) this.lastTickFrameAt = frameKey;
    if (this.isCaughtUp()) return;

    // Always exactly where the last reveal left off — there is no floor,
    // no skip-ahead, and no way for `revealed` to disagree with the sum
    // of the emitted deltas.
    const start = this.revealedEnd;
    const lag = this.receivedLength - start;
    // Two regimes only: steady word cadence, and adaptive catch-up
    // clamped at MAX_ADAPTIVE_CHARS_PER_SEC. There is no rush mode.
    let charsPerSec = BASE_CHARS_PER_SEC;
    if (lag > ADAPTIVE_TRIGGER_CHARS) {
      // Rate-clamped: the target-500ms drain math is a lower bound on
      // urgency, MAX_ADAPTIVE_CHARS_PER_SEC an upper bound on speed —
      // a fat burst drains at the ceiling for as long as it takes
      // rather than proportionally faster the fatter it is.
      charsPerSec = Math.min(
        MAX_ADAPTIVE_CHARS_PER_SEC,
        Math.max(charsPerSec, (lag * 1000) / ADAPTIVE_CATCHUP_MS),
      );
    }
    this.revealBudget += (charsPerSec * dt) / 1000;

    // Per-tick advance cap: even when adaptive math wants to drain a
    // large lag in one frame, never ANIMATE more than the cap, so a fat
    // backlog never lands as one giant re-parse in a single frame.
    const nextUnitLen = this.nextPendingUnitLength();
    // The cap expands for one oversized word unit (URL, long identifier)
    // so the reveal never stalls on a token no tick can fit; word
    // alignment wins over the work bound in that single case.
    const perTickCap =
      nextUnitLen > MAX_ADVANCE_PER_TICK_CHARS
        ? nextUnitLen
        : MAX_ADVANCE_PER_TICK_CHARS;
    const rawCap = Math.floor(this.revealBudget);
    const advanceCap = rawCap > perTickCap ? perTickCap : rawCap;
    let nextEnd = start;
    if (advanceCap > 0) {
      nextEnd = this.advanceEndWithinBudget(advanceCap);
    }
    this.revealBudget -= nextEnd - start;
    if (nextEnd > start) {
      const delta = this.sliceReceived(start, nextEnd);
      this.revealedEnd = nextEnd;
      this.consumePendingUnitsThrough(nextEnd);
      this.emitReveal(delta);
    }
    // Clamp residual budget so accumulated catch-up budget can't burst
    // into a multi-tick chunk on the next frame. Budget first: on nearly
    // every steady tick it sits at or below the cap, and the word scan
    // exists only to spot the oversized-unit case, which genuinely needs
    // more budget than the cap to make any progress at all — clamping
    // there would stall that token forever.
    if (this.revealBudget > MAX_ADVANCE_PER_TICK_CHARS) {
      const unitAhead =
        this.revealedEnd === start
          ? nextUnitLen
          : this.isCaughtUp()
            ? 0
            : this.nextPendingUnitLength();
      if (unitAhead <= MAX_ADVANCE_PER_TICK_CHARS) {
        this.revealBudget = MAX_ADVANCE_PER_TICK_CHARS;
      }
    }
    this.scheduleTick();
  }
}

function isWhitespaceCode(code: number): boolean {
  return code === 32 || code === 9 || code === 10 || code === 13;
}
