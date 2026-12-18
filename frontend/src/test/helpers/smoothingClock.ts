import type { SmoothingClock } from '../../lib/markdown/smoothing/PerItemSmoother';
import { FrameClock } from './frameClock';

export class FakeSmoothingClock extends FrameClock<number | undefined> implements SmoothingClock {
  /** One delivery after the full delay, using only the wall clock. */
  tickFrame(ms: number): void {
    this.tickAt(this.now() + ms, undefined);
  }

  /** Ordinary deliveries over the interval, with a final partial frame. */
  advanceFrames(ms: number): void {
    for (let left = ms; left > 0; left -= 16) this.tickFrame(Math.min(16, left));
  }

  /** A display timestamp lets the smoother apply its frame pacing rules. */
  paint(ms: number): void {
    const time = this.now() + ms;
    this.tickAt(time, time);
  }
}
