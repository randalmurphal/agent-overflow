// Dual-clock frame-step upper bound for browser continuity tests that sample
// line-slide motion across real requestAnimationFrame ticks.
//
// Two browser scheduling facts shape the sampler and the bound:
//
//   1. `animationFrameBatcher` and the sampler register separate rAF
//      callbacks whose order within a frame changes as either one re-arms.
//      A geometry read inside the sampler's callback that runs after the
//      batcher's sees the reveal's lines laid out before ResizeObserver
//      inverts them onto the slide, and an order change moves a slide step
//      to the other side of the read. `sampleAnimationFrame` reads after the
//      frame paints instead, so the motion between samples `i - 1` and `i`
//      is the frames that ran between them, whatever the callback order.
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

/**
 * Wait for the next frame to paint and record its presentation and delivery
 * times. Resolves from a message task the frame callback posts, which runs
 * after that frame's rAF callbacks, ResizeObserver deliveries and paint.
 */
export function sampleAnimationFrame(): Promise<{ frameTime: number; wall: number }> {
  return new Promise((resolve) => {
    requestAnimationFrame((frameTime) => {
      const wall = performance.now();
      const channel = new MessageChannel();
      channel.port1.onmessage = () => {
        channel.port1.close();
        resolve({ frameTime, wall });
      };
      channel.port2.postMessage(null);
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

    // Production counts min(presented, delivered) whole frames per
    // dispatched frame, at least one, on its own delivered median. Its
    // median can differ from the sampler's (its window predates the
    // sampler), so a delivered count rounded here can land one frame short
    // of production's at a half-frame boundary; and an interval spanning
    // two dispatched frames credits at least one median each, however
    // soon the second arrived. The presented frames bound both.
    let count = Math.max(1, Math.round(delivered / wallMed));
    if (presented > 0 && unitMed > 0) {
      count = Math.round(presented / unitMed);
      if (count === 0) continue;
    }
    bound = Math.max(bound, count * wallMed);
  }
  return bound;
}

/** Upper bound on the legitimate slide-step dt (ms) between painted samples `i - 1` and `i`. */
export function paintedSlideDt(frames: readonly TimedFrame[], i: number): number {
  return frameStepBound(frames, i);
}
