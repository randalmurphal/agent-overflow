import { describe, expect, it } from 'vitest';
import { stepSlide } from '../../lib/utils/tailSlide';
import { createFrameStep } from '../../lib/utils/scroll/cadence';
import { paintedSlideDt, type TimedFrame } from './tailSlideFrameDt';

const GLYPH_SLACK_PX = 3;

// Production steps on every frame the batcher dispatches, from cadence
// state that predates the sampler (the shared frame step outlives a mount).
// `history` frames run before the sampler starts; `missed` frames run
// without a sample. A sampled interval drains the steps credited inside it.
function sampleProduction(
  history: ReadonlyArray<readonly [presented: number, wall: number]>,
  gaps: ReadonlyArray<readonly [presented: number, wall: number]>,
  missed: ReadonlySet<number> = new Set(),
): { frames: TimedFrame[]; credited: number[] } {
  const cadence = createFrameStep();
  for (const [dt, dw] of history) cadence.step(dw, dt);
  const frames: TimedFrame[] = [{ t: 0, wall: 0 }];
  const credited: number[] = [0];
  let t = 0;
  let wall = 0;
  let pending = 0;
  gaps.forEach(([dt, dw], k) => {
    t += dt;
    wall += dw;
    pending += cadence.step(dw, dt);
    if (missed.has(k)) return;
    frames.push({ t, wall });
    credited.push(pending);
    pending = 0;
  });
  return { frames, credited };
}

function buildFrames(gaps: ReadonlyArray<readonly [presented: number, wall: number]>): TimedFrame[] {
  const frames: TimedFrame[] = [{ t: 0, wall: 0 }];
  let t = 0;
  let wall = 0;
  for (const [dt, dw] of gaps) {
    t += dt;
    wall += dw;
    frames.push({ t, wall });
  }
  return frames;
}

describe('paintedSlideDt', () => {
  it('stays tight on a healthy 60Hz clock and still catches an oversized step or snap', () => {
    const frames = buildFrames(Array.from({ length: 20 }, () => [16.67, 16.67] as const));
    const dt = paintedSlideDt(frames, 15);
    expect(dt).toBeCloseTo(16.67, 2);

    const pendingTy = 30;
    const legit = pendingTy - stepSlide(pendingTy, dt) + GLYPH_SLACK_PX;
    expect(legit).toBeCloseTo(13.5, 1);
    // A buggy 2-frame drain (33.3ms -> 17.3px) or snap-to-zero (30px) fails.
    expect(pendingTy - stepSlide(pendingTy, 33.33)).toBeGreaterThan(legit);
    expect(pendingTy).toBeGreaterThan(legit);
  });

  it('bounds each painted interval by its own frames, not the interval before it', () => {
    const frames = buildFrames([
      [16.67, 16.67],
      [33.34, 33.34],
      [16.67, 16.67],
    ]);
    expect(paintedSlideDt(frames, 2)).toBeCloseTo(33.34, 2);
    expect(paintedSlideDt(frames, 3)).toBeCloseTo(16.67, 2);
  });

  it('matches createFrameStep foreign-clock warmup hold without reading batcher state', () => {
    // Deterministic repro of loaded software Chromium: 8 warmup frames arrive
    // at 30.2ms wall time against synthetic 16.67ms rAF timestamps, followed by
    // 7 steady 16.67ms frames while the 8-sample median stays held.
    const gaps: Array<readonly [number, number]> = [
      ...Array.from({ length: 8 }, () => [16.67, 30.2] as const),
      ...Array.from({ length: 7 }, () => [16.67, 16.67] as const),
    ];

    const cadence = createFrameStep();
    const resolved: number[] = [];
    for (const [presented, wall] of gaps) {
      resolved.push(cadence.step(wall, presented));
    }
    // Frames 8..15 resolve to the held 30.2ms delivered median despite 16.67ms timestamps.
    for (let idx = 7; idx < 15; idx += 1) {
      expect(resolved[idx]).toBeCloseTo(30.2, 2);
    }

    const frames = buildFrames(gaps);
    for (let i = 8; i <= 15; i += 1) {
      const dt = paintedSlideDt(frames, i);
      expect(dt).toBeGreaterThanOrEqual(30.2 - 0.01);
      // Legitimate drain of ty=31.5 over 30.2ms (~17.3px) passes; snap-to-zero (31.5px) fails.
      const legit = 31.5 - stepSlide(31.5, dt) + GLYPH_SLACK_PX;
      expect(31.5 - stepSlide(31.5, 30.2)).toBeLessThanOrEqual(legit);
      expect(31.5).toBeGreaterThan(legit);
    }
  });

  it('allows multi-frame delivered-median catch-up on a throttled clock while rejecting snaps', () => {
    const gaps: Array<readonly [number, number]> = [
      ...Array.from({ length: 12 }, () => [16.67, 21.3] as const),
      [33.34, 42.6],
    ];
    const frames = buildFrames(gaps);
    const dt = paintedSlideDt(frames, frames.length - 1);
    expect(dt).toBeCloseTo(42.6, 1);

    // Matches CI observation: ty 39.8 -> 33.0 (dy -26.2) and ty 13.0 -> 4.3 (dy -8.8).
    expect(26.2).toBeLessThanOrEqual(39.8 - stepSlide(39.8, dt) + GLYPH_SLACK_PX);
    expect(39.8).toBeGreaterThan(39.8 - stepSlide(39.8, dt) + GLYPH_SLACK_PX);
    expect(8.8).toBeLessThanOrEqual(13.0 - stepSlide(13.0, dt) + GLYPH_SLACK_PX);
    expect(13.0).toBeGreaterThan(13.0 - stepSlide(13.0, dt) + GLYPH_SLACK_PX);
  });

  it('does not widen the bound for an isolated late callback on a healthy clock', () => {
    const gaps: Array<readonly [number, number]> = [
      ...Array.from({ length: 16 }, () => [16.67, 16.67] as const),
      [16.67, 50],
    ];
    const frames = buildFrames(gaps);
    const dt = paintedSlideDt(frames, frames.length - 1);
    expect(dt).toBeCloseTo(16.67, 2);

    const pendingTy = 30;
    const legit = pendingTy - stepSlide(pendingTy, dt) + GLYPH_SLACK_PX;
    expect(19.5).toBeGreaterThan(legit);
  });

  it('holds fallback stepping after the medians agree again while the mismatch hold lasts', () => {
    // A foreign clock (21ms delivered against 16.67ms timestamps) builds the
    // hold; then delivery settles within the rate tolerance. Once every window
    // of the last refresh epoch agrees, production still steps by the
    // delivered median until the hold drains.
    const gaps: Array<readonly [number, number]> = [
      ...Array.from({ length: 16 }, () => [16.67, 21] as const),
      ...Array.from({ length: 40 }, () => [16.67, 17.8] as const),
    ];
    const cadence = createFrameStep();
    const resolved = gaps.map(([presented, wall]) => cadence.step(wall, presented));
    const frames = buildFrames(gaps);
    for (let i = 16 + 25; i <= gaps.length; i += 1) {
      expect(resolved[i - 1]).toBeCloseTo(17.8, 2);
      expect(paintedSlideDt(frames, i)).toBeGreaterThanOrEqual(resolved[i - 1]! - 0.01);
    }
  });

  it('holds fallback stepping after a repeated timestamp even when medians agree', () => {
    const gaps: Array<readonly [number, number]> = [
      ...Array.from({ length: 32 }, () => [20, 20] as const),
      [0, 20],
      [12, 12],
      [12, 12],
    ];
    const cadence = createFrameStep();
    let lastResolved = 0;
    for (const [presented, wall] of gaps) {
      lastResolved = cadence.step(wall, presented);
    }
    expect(lastResolved).toBeCloseTo(20, 2);

    const frames = buildFrames(gaps);
    expect(paintedSlideDt(frames, frames.length - 1)).toBeCloseTo(20, 2);
  });

  // CI trace (capped-lists-slow): a 33.3ms interval on a synthetic 16.67ms
  // clock drained ty 66 -> 22, two 21ms delivered-median frames. Production
  // counts min(presented, delivered) whole frames per dispatched frame, so
  // an upper bound for the interval is its presented frames.
  it('bounds a two-unit interval when the delivered count rounds differently on the two medians', () => {
    // Production's median still holds 21ms frames from before the sampler
    // started; the sampler's own is 21.6ms. 32ms delivered rounds to two
    // frames on the first and one on the second.
    const { frames, credited } = sampleProduction(
      Array.from({ length: 24 }, () => [16.67, 21] as const),
      [...Array.from({ length: 12 }, () => [16.67, 21.6] as const), [33.34, 32]],
    );
    const last = frames.length - 1;
    expect(credited[last]).toBeCloseTo(42, 2);
    expect(66 - stepSlide(66, credited[last]!)).toBeGreaterThan(66 - stepSlide(66, 33.34) + GLYPH_SLACK_PX);

    const dt = paintedSlideDt(frames, last);
    expect(dt).toBeGreaterThanOrEqual(credited[last]!);
    expect(66).toBeGreaterThan(66 - stepSlide(66, dt) + GLYPH_SLACK_PX);
  });

  it('bounds an interval spanning two dispatched frames by both frames', () => {
    // The sampler misses a catch-up frame delivered 12ms after the last;
    // each of the two frames credits one 21.25ms median, 42.5ms for an
    // interval delivered in 30ms: ty 66 -> 22.
    const { frames, credited } = sampleProduction(
      [],
      [...Array.from({ length: 40 }, () => [16.67, 21.25] as const), [16.67, 12], [16.67, 18]],
      new Set([40]),
    );
    const last = frames.length - 1;
    expect(frames[last]!.wall - frames[last - 1]!.wall).toBeCloseTo(30, 2);
    expect(credited[last]).toBeCloseTo(42.5, 2);
    expect(stepSlide(66, credited[last]!)).toBeCloseTo(22, 0);

    const dt = paintedSlideDt(frames, last);
    expect(dt).toBeGreaterThanOrEqual(credited[last]!);
    expect(66).toBeGreaterThan(66 - stepSlide(66, dt) + GLYPH_SLACK_PX);
  });
});
