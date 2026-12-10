import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  __resetAnimationFrameCoordinatorForTest,
  createAnimationFrameBatcher,
  getCurrentFrameStepMs,
} from '../../lib/utils/animationFrameBatcher';
import { stepSlide } from '../../lib/utils/tailSlide';
import { GLYPH_SLACK_PX, legitGlyphMove, startFrameStepRecorder, type FrameStepRecorder } from './tailSlideFrameDt';

const LINE_PX = 19.5;

// The real frame coordinator on a scripted display: each dispatch advances
// the rAF timestamp by its presented gap and the clock by its delivered gap.
// A consumer standing in for the line slide re-arms every dispatch and
// records the step it was credited, as TailClampedText reads it.
describe('frame step recorder', () => {
  let pending: FrameRequestCallback[];
  let ts: number;
  let wall: number;
  let slideSteps: number[];
  let stopSlide: () => void;

  beforeEach(() => {
    __resetAnimationFrameCoordinatorForTest();
    pending = [];
    ts = 1000;
    wall = 1000;
    vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => pending.push(callback));
    vi.stubGlobal('cancelAnimationFrame', () => {});
    vi.spyOn(performance, 'now').mockImplementation(() => wall);
    slideSteps = [];
    const slide = createAnimationFrameBatcher('test-slide');
    let stopped = false;
    const step = (): void => {
      if (stopped) return;
      const credited = getCurrentFrameStepMs();
      if (credited !== null) slideSteps.push(credited);
      slide.request(step);
    };
    slide.request(step);
    stopSlide = () => {
      stopped = true;
    };
  });

  afterEach(() => {
    stopSlide();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    __resetAnimationFrameCoordinatorForTest();
  });

  function dispatch(presented: number, delivered: number): void {
    ts += presented;
    wall += delivered;
    const callbacks = pending.splice(0);
    for (const callback of callbacks) callback(ts);
  }

  function run(gaps: ReadonlyArray<readonly [presented: number, delivered: number]>): void {
    for (const [presented, delivered] of gaps) dispatch(presented, delivered);
  }

  async function sampleAt(recorder: FrameStepRecorder, presented: number, delivered: number) {
    const sample = recorder.sample();
    dispatch(presented, delivered);
    return sample;
  }

  const repeat = (count: number, presented: number, delivered: number) =>
    Array.from({ length: count }, () => [presented, delivered] as const);

  it('bounds a step that counts one delivered frame below a whole extra line', async () => {
    // A 26ms delivered median against 16.67ms timestamps: a dispatch that
    // presents two units but was delivered one median after the last steps
    // one median, 26ms. Draining 75px by 26ms moves a glyph 36.7px; an
    // uncompensated line on top of it (56.2px) is a teleport.
    run(repeat(40, 16.67, 26));
    const recorder = startFrameStepRecorder();
    const first = await sampleAt(recorder, 16.67, 26);
    const second = await sampleAt(recorder, 33.34, 26);
    recorder.stop();

    const steps = recorder.stepsBetween(first.dispatch, second.dispatch);
    expect(steps).toEqual([slideSteps.at(-1)]);
    expect(steps[0]).toBeCloseTo(26, 6);
    const drain = 75 - stepSlide(75, 26);
    expect(drain).toBeCloseTo(36.7, 1);
    expect(drain).toBeLessThanOrEqual(legitGlyphMove(75, steps));
    expect(drain + LINE_PX).toBeGreaterThan(legitGlyphMove(75, steps));
  });

  it('bounds a step by the cadence history the slide had before the sampler started', async () => {
    // The shared cadence's window still holds 26ms deliveries from before
    // the recorder; the sampler then sees 20ms ones. 40ms delivered counts
    // two of the retained 26ms medians, a 52ms step the sampler's own
    // clocks would put at 40ms.
    run(repeat(24, 16.67, 26));
    const recorder = startFrameStepRecorder();
    run(repeat(11, 16.67, 20));
    const first = await sampleAt(recorder, 16.67, 20);
    const second = await sampleAt(recorder, 33.34, 40);
    recorder.stop();

    const steps = recorder.stepsBetween(first.dispatch, second.dispatch);
    expect(steps).toEqual([slideSteps.at(-1)]);
    expect(steps[0]).toBeCloseTo(52, 6);
    expect(75 - stepSlide(75, steps[0]!)).toBeLessThanOrEqual(legitGlyphMove(75, steps));
    expect(75 - stepSlide(75, 40)).toBeLessThan(75 - stepSlide(75, steps[0]!) - GLYPH_SLACK_PX);
  });

  // CI trace (capped-lists-slow, f50 -> f51): 33.3ms presented on a
  // synthetic 16.67ms clock, ty 66 -> 22, two ~21ms fallback frames.
  it('passes the CI drain when one dispatch counts two delivered frames', async () => {
    run(repeat(40, 16.67, 21.25));
    const recorder = startFrameStepRecorder();
    const first = await sampleAt(recorder, 16.67, 21.25);
    const second = await sampleAt(recorder, 33.34, 32);
    recorder.stop();

    const steps = recorder.stepsBetween(first.dispatch, second.dispatch);
    expect(steps[0]).toBeCloseTo(42.5, 6);
    expect(stepSlide(66, steps[0]!)).toBeCloseTo(22, 0);
    expect(44).toBeLessThanOrEqual(legitGlyphMove(66, steps));
    expect(66).toBeGreaterThan(legitGlyphMove(66, steps));
  });

  it('counts every dispatch between two samples, sampled or not', async () => {
    run(repeat(40, 16.67, 21.25));
    const recorder = startFrameStepRecorder();
    const first = await sampleAt(recorder, 16.67, 21.25);
    // A catch-up dispatch 12ms after the last runs before the sampler asks
    // again; each of the two dispatches steps one 21.25ms median.
    dispatch(16.67, 12);
    const second = await sampleAt(recorder, 16.67, 18);
    recorder.stop();

    const steps = recorder.stepsBetween(first.dispatch, second.dispatch);
    expect(steps).toEqual(slideSteps.slice(-2));
    expect(steps.reduce((sum, step) => sum + step, 0)).toBeCloseTo(42.5, 6);
    expect(44).toBeLessThanOrEqual(legitGlyphMove(66, steps));
    expect(66).toBeGreaterThan(legitGlyphMove(66, steps));
  });

  it('bounds a healthy 60Hz frame by one frame of drain', async () => {
    const recorder = startFrameStepRecorder();
    run(repeat(20, 16.67, 16.67));
    const first = await sampleAt(recorder, 16.67, 16.67);
    const second = await sampleAt(recorder, 16.67, 16.67);
    recorder.stop();

    const steps = recorder.stepsBetween(first.dispatch, second.dispatch);
    expect(steps).toHaveLength(1);
    expect(steps[0]).toBeCloseTo(16.67, 6);
    // A doubled drain or a snap to zero exceeds it.
    expect(30 - stepSlide(30, 33.34)).toBeGreaterThan(legitGlyphMove(30, steps));
    expect(30).toBeGreaterThan(legitGlyphMove(30, steps));
  });

  it('stops requesting frames once stopped', () => {
    stopSlide();
    dispatch(16.67, 16.67);
    expect(pending).toHaveLength(0);
    const recorder = startFrameStepRecorder();
    expect(pending).toHaveLength(1);
    recorder.stop();
    dispatch(16.67, 16.67);
    expect(pending).toHaveLength(0);
  });
});
