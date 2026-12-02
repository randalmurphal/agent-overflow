/** Track display cadence across monitor changes without pricing one missed
 * frame as a slower display. State persists across individual chases. */
export function createFrameCadence(): (gapMs: number) => number | null {
  let average: number | null = null;
  let shiftedGap = 0;
  let shiftedSamples = 0;
  return (gapMs) => {
    // 20–1000Hz includes low-refresh panels and high-refresh desktop modes.
    // Larger gaps are suspension/stalls, not a useful display-clock sample.
    if (!Number.isFinite(gapMs) || gapMs < 1 || gapMs > 50) {
      shiftedSamples = 0;
      return average;
    }
    if (average !== null && (gapMs > average * 1.5 || gapMs < average / 1.5)) {
      const sameStep = shiftedSamples > 0 && Math.abs(gapMs - shiftedGap) <= Math.max(gapMs, shiftedGap) * 0.1;
      shiftedSamples = sameStep ? shiftedSamples + 1 : 1;
      shiftedGap = gapMs;
      if (shiftedSamples < 3) return average;
      average = gapMs;
    } else {
      average = average === null ? gapMs : average + (gapMs - average) * 0.15;
    }
    shiftedSamples = 0;
    return average;
  };
}

// A browser can present on one display while its animation timestamps follow
// another. The signature is in the clocks themselves: a repeated timestamp,
// or a timestamp unit that runs a different rate from the delivered period
// (144Hz on 165Hz differs by 13%). Callback lateness under load moves single
// gaps, never the medians, so load is not mistaken for a foreign clock.
// Evidence holds whole-frame stepping past the longest beat between such
// clocks; an isolated glitch releases fast.
const CLOCK_MISMATCH_EVIDENCE_TICKS = 8;
const CLOCK_MISMATCH_HOLD_TICKS = 64;
const CLOCK_RATE_TOLERANCE = 0.08;
// Recent-window medians: the timestamp unit follows a refresh-rate change
// within the window, and the delivered period ignores symmetric callback
// jitter and occasional dropped frames where an average drifts.
const PERIOD_WINDOW = 32;
const PERIOD_REFRESH_TICKS = 8;
const PERIOD_WARMUP_SAMPLES = 8;

export class MedianWindow {
  private readonly values = new Float64Array(PERIOD_WINDOW);
  private readonly sorted = new Float64Array(PERIOD_WINDOW);
  private samples = 0;
  median = 0;

  push(value: number): void {
    this.values[this.samples % PERIOD_WINDOW] = value;
    this.samples += 1;
    if (this.samples < PERIOD_WARMUP_SAMPLES) return;
    if (this.median !== 0 && this.samples % PERIOD_REFRESH_TICKS !== 0) return;
    const count = Math.min(this.samples, PERIOD_WINDOW);
    this.sorted.set(this.values.subarray(0, count));
    this.sorted.subarray(0, count).sort();
    this.median = this.sorted[count >> 1];
  }
}

let sharedDisplayCadence = createFrameCadence();
let sharedDisplayFrameStep = createFrameStep();
let sharedDisplayPeriodMs: number | null = null;

/** Resolve one consecutive rAF interval using delivery-vs-presentation clock
 * detection and update the shared display period estimate. Returns the
 * resolved frame step duration in ms (or 0 for non-finite inputs). */
export function observeDisplayFrameStepMs(
  elapsedMs: number,
  presentedMs: number = elapsedMs,
): number {
  if (!Number.isFinite(elapsedMs) || !Number.isFinite(presentedMs)) return 0;
  const resolvedMs = sharedDisplayFrameStep.step(elapsedMs, presentedMs);
  sharedDisplayPeriodMs = sharedDisplayCadence(resolvedMs);
  return resolvedMs;
}

/** True while the shared display clock is in foreign-clock fallback mode. */
export function isObservedDisplayClockFallbackActive(): boolean {
  return sharedDisplayFrameStep.fallbackActive();
}

/** Most recently observed display frame period in ms, or null before any
 * animation loop has observed two consecutive frames. */
export function getObservedDisplayFramePeriodMs(): number | null {
  return sharedDisplayPeriodMs;
}

/** Test-only reset for shared display cadence state. */
export function __resetObservedDisplayFramePeriodForTest(): void {
  sharedDisplayCadence = createFrameCadence();
  sharedDisplayFrameStep = createFrameStep();
  sharedDisplayPeriodMs = null;
}


/** Elapsed animation time for one tick. Frame timestamps are vsync-aligned
 * while callback time jitters with main-thread scheduling, so the timestamp
 * delta is the step whenever the timestamp clock tracks delivery. Under a
 * foreign clock the step is whole delivered frames, counted from the
 * timestamp when it advanced and from callback time when it repeated. */
export interface FrameStep {
  step(elapsedMs: number, presentedMs: number): number;
  /** True while the last step fell back to whole delivered frames. */
  fallbackActive(): boolean;
}

export function createFrameStep(): FrameStep {
  const unit = new MedianWindow();
  const delivered = new MedianWindow();
  let mismatchTicks = 0;
  const step = (elapsedMs: number, presentedMs: number): number => {
    if (!Number.isFinite(elapsedMs) || !Number.isFinite(presentedMs)) throw new RangeError('Frame step requires finite times');
    // Gaps beyond 50ms are stalls or suspension, not display cadence.
    if (presentedMs >= 1 && presentedMs <= 50) unit.push(presentedMs);
    if (elapsedMs >= 1 && elapsedMs <= 50) delivered.push(elapsedMs);
    if (delivered.median === 0) {
      // Carry repeat evidence from the very first repeated timestamp so the
      // next advancing timestamp does not double-count intervals already
      // credited while the presentation clock stayed frozen.
      if (presentedMs <= 0 && elapsedMs >= 1) {
        mismatchTicks = Math.min(CLOCK_MISMATCH_HOLD_TICKS, mismatchTicks + CLOCK_MISMATCH_EVIDENCE_TICKS);
      } else if (mismatchTicks > 0) {
        mismatchTicks -= 1;
      }
      if (presentedMs <= 0) return Math.max(elapsedMs, 0);
      return mismatchTicks > 0 ? Math.min(presentedMs, Math.max(elapsedMs, 0)) : presentedMs;
    }
    if (unit.median === 0) {
      if (presentedMs <= 0) {
        mismatchTicks = Math.min(CLOCK_MISMATCH_HOLD_TICKS, mismatchTicks + CLOCK_MISMATCH_EVIDENCE_TICKS);
      } else if (mismatchTicks > 0) {
        mismatchTicks -= 1;
      }
      if (mismatchTicks > 0) {
        return Math.max(1, Math.round(elapsedMs / delivered.median)) * delivered.median;
      }
      return presentedMs > 0 ? presentedMs : Math.max(elapsedMs, 0);
    }
    const presentedFrames = Math.round(presentedMs / unit.median);
    // A timestamp under one unit can only be a faster refresh rate; follow it.
    if (presentedMs > 0 && presentedFrames === 0) return presentedMs;
    const sampleAgrees = presentedMs >= 1 && elapsedMs >= 1
      && Math.abs(presentedMs - elapsedMs) <= elapsedMs * CLOCK_RATE_TOLERANCE;
    const mediansDisagree = Math.abs(unit.median - delivered.median) > delivered.median * CLOCK_RATE_TOLERANCE;
    const evidence = presentedMs <= 0 || (mediansDisagree && !sampleAgrees);
    if (evidence) mismatchTicks = Math.min(CLOCK_MISMATCH_HOLD_TICKS, mismatchTicks + CLOCK_MISMATCH_EVIDENCE_TICKS);
    else if (mismatchTicks > 0) mismatchTicks -= 1;
    if (mismatchTicks === 0) return presentedMs;
    const deliveredFrames = Math.max(1, Math.round(elapsedMs / delivered.median));
    const frames = presentedMs <= 0 ? deliveredFrames : Math.min(presentedFrames, deliveredFrames);
    return Math.max(1, frames) * delivered.median;
  };
  return { step, fallbackActive: () => mismatchTicks > 0 };
}
