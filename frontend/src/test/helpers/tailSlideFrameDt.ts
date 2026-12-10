// Frame-step oracle for browser continuity tests that sample a thinking
// tail's line slide across real frames.
//
// TailClampedText drains its offset once per frame-coordinator dispatch, by
// the step the coordinator credits that dispatch (`getCurrentFrameStepMs`,
// which falls back to whole delivered-median frames under a foreign or
// synthetic timestamp clock). That step comes from module-level state
// (`scroll/cadence.ts`): its median windows and mismatch hold carry
// history from earlier scenarios and files on the shared page, so a bound
// rebuilt from the sampler's own clocks drifts from the steps the slide
// took, both ways: too tight rejects a legitimate drain, too loose hides an
// uncompensated line. The recorder below reads the step of every dispatch
// instead, so the bound is the drain the slide was allowed, exactly; the
// step itself is `createFrameStep`'s contract (`scroll/cadence.test.ts`).

import {
  createAnimationFrameBatcher,
  getCurrentFrameId,
  getCurrentFrameStepMs,
} from '../../lib/utils/animationFrameBatcher';
import { stepSlide } from '../../lib/utils/tailSlide';

/** Sub-pixel glyph geometry and the slide's 0.25px quantization. */
export const GLYPH_SLACK_PX = 3;

const FRAME_MS = 1000 / 60;

export interface PaintedSample {
  /** Timestamp of the dispatch that requested the sample. */
  frameTime: number;
  /** `performance.now()` in that dispatch. */
  wall: number;
  /** Last dispatch whose writes the sample's geometry reflects. */
  dispatch: number;
}

export interface FrameStepRecorder {
  /**
   * Resolves after the next dispatch has painted: from a message task the
   * dispatch posts, which runs after its rAF callbacks, ResizeObserver
   * deliveries and paint, whatever order the callbacks ran in.
   */
  sample(): Promise<PaintedSample>;
  /** Steps credited by the dispatches after `from` through `to`, in order. */
  stepsBetween(from: number, to: number): number[];
  stop(): void;
}

/**
 * Record the step of every coordinator dispatch from now on. The recorder
 * requests the next dispatch from inside each one, so it sees every
 * dispatch the slide can step on, sampled or not.
 */
export function startFrameStepRecorder(): FrameStepRecorder {
  const frames = createAnimationFrameBatcher('test-frame-step-recorder', 'before-dom-update');
  const ids: number[] = [];
  const steps: number[] = [];
  let waiters: Array<(sample: PaintedSample) => void> = [];
  let handle = 0;
  let stopped = false;
  let lastTs: number | null = null;

  const record = (ts: number): void => {
    handle = 0;
    if (stopped) return;
    // The first dispatch of a coordinated chain has no step: the slide
    // then steps at most one 60Hz frame, or by its own timestamp gap.
    steps.push(getCurrentFrameStepMs() ?? Math.max(FRAME_MS, lastTs === null ? 0 : ts - lastTs));
    ids.push(getCurrentFrameId()!);
    lastTs = ts;
    handle = frames.request(record);
    if (waiters.length === 0) return;
    const pending = waiters;
    waiters = [];
    const wall = performance.now();
    const channel = new MessageChannel();
    channel.port1.onmessage = () => {
      channel.port1.close();
      const sample = { frameTime: ts, wall, dispatch: ids[ids.length - 1]! };
      for (const resolve of pending) resolve(sample);
    };
    channel.port2.postMessage(null);
  };
  handle = frames.request(record);

  return {
    sample: () => new Promise((resolve) => {
      waiters.push(resolve);
    }),
    stepsBetween(from, to) {
      const out: number[] = [];
      for (let i = 0; i < ids.length; i += 1) {
        if (ids[i]! > from && ids[i]! <= to) out.push(steps[i]!);
      }
      return out;
    },
    stop() {
      stopped = true;
      if (handle !== 0) frames.cancel(handle);
      handle = 0;
    },
  };
}

/**
 * Farthest the line slide can move a visible glyph between two samples:
 * the drain of the offset pending at the first, one step per dispatch in
 * between, plus the glyph slack.
 */
export function legitGlyphMove(pendingTy: number, steps: readonly number[]): number {
  let offset = pendingTy;
  for (const step of steps) offset = stepSlide(offset, step);
  return pendingTy - offset + GLYPH_SLACK_PX;
}
