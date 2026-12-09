// Dual-clock frame-step upper bound for browser continuity tests that sample
// line-slide motion across real requestAnimationFrame ticks.
//
// Two browser scheduling facts prevent comparing slide displacement solely
// against `frames[i-1].t - frames[i-2].t`:
//
//   1. `animationFrameBatcher` re-arms its next rAF synchronously inside its
//      own callback while an async sampler awaits a microtask before queueing
//      the next rAF, so the step visible between samples i-1 and i can have
//      run with either frame i-1 or frame i.
//   2. Under loaded software Chromium, presentation timestamps (`frameTime`)
//      can advance in synthetic 16.67 ms steps while callback delivery wall
//      time (`performance.now()`) averages 21-30 ms. `cadence.ts` switches to
//      delivered-median stepping when the 32-sample medians diverge by more
//      than 8%, refreshing medians every 8 samples.
//
// This helper derives its bound solely from the sampler's own `{ t, wall }`
// observations (never from `animationFrameBatcher` internal state) so a real
// cadence regression on a healthy clock still fails the continuity oracle.

export interface TimedFrame {
  /** Presentation timestamp from `requestAnimationFrame`, relative to t0 (ms). */
  t: number;
  /** Callback delivery timestamp from `performance.now()`, relative to t0 (ms). */
  wall: number;
}

const MIN_CADENCE_GAP_MS = 1;
const MAX_CADENCE_GAP_MS = 50;
const CADENCE_WINDOW = 32;
const CADENCE_WARMUP = 8;
const CADENCE_REFRESH_TICKS = 8;
const CLOCK_RATE_TOLERANCE = 0.08;
const MISMATCH_EVIDENCE_TICKS = 8;
const MISMATCH_HOLD_TICKS = 64;

/** Wait for the next animation frame and record both presentation and delivery times. */
export function sampleAnimationFrame(): Promise<{ frameTime: number; wall: number }> {
  return new Promise((resolve) => {
    requestAnimationFrame((frameTime) => {
      resolve({ frameTime, wall: performance.now() });
    });
  });
}

function windowMedian(values: readonly number[], endExclusive: number): number {
  const start = Math.max(0, endExclusive - CADENCE_WINDOW);
  const count = endExclusive - start;
  if (count < CADENCE_WARMUP) return 0;
  const sorted = values.slice(start, endExclusive).sort((a, b) => a - b);
  return sorted[count >> 1]!;
}

/**
 * Whether the window medians disagree at any end within one refresh epoch of
 * `end`: the batcher's medians refresh every 8 samples at a phase the sampler
 * cannot see.
 */
function mediansDisagree(unitSamples: readonly number[], wallSamples: readonly number[], end: number): boolean {
  const minEnd = Math.max(CADENCE_WARMUP, end - CADENCE_REFRESH_TICKS);
  for (let at = end; at >= minEnd; at -= 1) {
    const wallMed = windowMedian(wallSamples, at);
    const unitMed = windowMedian(unitSamples, Math.min(unitSamples.length, at));
    if (wallMed > 0 && unitMed > 0 && Math.abs(unitMed - wallMed) > wallMed * CLOCK_RATE_TOLERANCE) return true;
  }
  return false;
}

function frameStepBound(frames: readonly TimedFrame[], index: number): number {
  if (index < 1 || index >= frames.length) return 0;
  const presented = Math.max(0, frames[index]!.t - frames[index - 1]!.t);
  const delivered = Math.max(0, frames[index]!.wall - frames[index - 1]!.wall);
  // On a healthy clock production steps by `presented` (ignoring a single late
  // callback delivery), falling back to `delivered` only when timestamps stop
  // advancing (`presented <= 0`) or foreign-clock evidence is active below.
  let bound = presented > 0 ? presented : delivered;

  const unitSamples: number[] = [];
  const wallSamples: number[] = [];
  let mismatchHold = 0;
  for (let k = 1; k <= index; k += 1) {
    const dt = frames[k]!.t - frames[k - 1]!.t;
    const dw = frames[k]!.wall - frames[k - 1]!.wall;
    if (Number.isFinite(dt) && dt >= MIN_CADENCE_GAP_MS && dt <= MAX_CADENCE_GAP_MS) {
      unitSamples.push(dt);
    }
    if (Number.isFinite(dw) && dw >= MIN_CADENCE_GAP_MS && dw <= MAX_CADENCE_GAP_MS) {
      wallSamples.push(dw);
    }
    // `cadence.ts` evidence: a repeated timestamp, or medians that disagree
    // while this sample's two clocks disagree too. Its hold keeps
    // delivered-median stepping after the medians agree again.
    const sampleAgrees = dt >= MIN_CADENCE_GAP_MS && dw >= MIN_CADENCE_GAP_MS
      && Math.abs(dt - dw) <= dw * CLOCK_RATE_TOLERANCE;
    const evidence = (dt <= 0 && dw >= MIN_CADENCE_GAP_MS)
      || (!sampleAgrees && mediansDisagree(unitSamples, wallSamples, wallSamples.length));
    if (evidence) {
      mismatchHold = Math.min(MISMATCH_HOLD_TICKS, mismatchHold + MISMATCH_EVIDENCE_TICKS);
    } else if (mismatchHold > 0) {
      mismatchHold -= 1;
    }
  }
  if (wallSamples.length < CADENCE_WARMUP) return bound;

  // Check up to one refresh epoch back so any phase offset between the
  // sampler and animationFrameBatcher's 8-sample refresh counter is covered.
  const minEnd = Math.max(CADENCE_WARMUP, wallSamples.length - CADENCE_REFRESH_TICKS);
  for (let end = wallSamples.length; end >= minEnd; end -= 1) {
    const wallMed = windowMedian(wallSamples, end);
    if (wallMed <= 0) continue;
    const unitEnd = Math.min(unitSamples.length, end);
    const unitMed = windowMedian(unitSamples, unitEnd);
    const clockDiverged =
      presented <= 0 ||
      mismatchHold > 0 ||
      (unitMed > 0 && Math.abs(unitMed - wallMed) > wallMed * CLOCK_RATE_TOLERANCE);
    if (!clockDiverged) continue;

    const deliveredFrames = Math.max(1, Math.round(delivered / wallMed));
    let count = deliveredFrames;
    if (presented > 0 && unitMed > 0) {
      const presentedFrames = Math.round(presented / unitMed);
      if (presentedFrames === 0) continue;
      count = Math.min(presentedFrames, deliveredFrames);
    }
    bound = Math.max(bound, Math.max(1, count) * wallMed);
  }
  return bound;
}

/** Upper bound on the legitimate slide-step dt (ms) between samples `i - 1` and `i`. */
export function paintedSlideDt(frames: readonly TimedFrame[], i: number): number {
  return Math.max(
    frameStepBound(frames, i),
    i >= 2 ? frameStepBound(frames, i - 1) : 0,
  );
}
