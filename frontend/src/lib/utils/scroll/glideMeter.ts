import { isHarnessSession } from '../../transport/harnessMode';
import { MedianWindow } from './cadence';

/** Cadence facts for one spring chase, in the units a reader can act on:
 * delivered frames, not callback time; grid quanta, not CSS pixels. */
interface ChaseCadenceStats {
  ticks: number;
  writes: number;
  /** Frames the display presented without a tick, summed over holes. */
  droppedFrames: number;
  /** Longest hole, in frames including the tick that ended it. */
  maxHoleFrames: number;
  /** Ticks whose callback ran more than half a frame after its timestamp. */
  lateTicks: number;
  /** Writes whose tick interval since the previous write differs from the interval before it. */
  unevenWrites: number;
  /** Ticks whose grid step differs from the previous tick's by two or more quanta. */
  stepJumps: number;
  /** Ticks stepped by whole delivered frames under a foreign timestamp clock. */
  fallbackTicks: number;
}

export interface GlideTotals extends ChaseCadenceStats {
  chases: number;
}

export function emptyGlideTotals(): GlideTotals {
  return {
    chases: 0, ticks: 0, writes: 0, droppedFrames: 0, maxHoleFrames: 0,
    lateTicks: 0, unevenWrites: 0, stepJumps: 0, fallbackTicks: 0,
  };
}

// Only the harness's active perf run collects page-wide counts. A chase
// can cross either boundary, so attribute each tick when it happens.
let measuring: GlideTotals | undefined;

export function measureGlides(totals: GlideTotals): () => void {
  measuring = totals;
  return () => { measuring = undefined; };
}

export class ChaseCadence implements ChaseCadenceStats {
  // A harness run can start mid-chase. The first gap it sees already
  // needs a reference period, even if the run starts during a stall.
  static start(tracing: boolean): ChaseCadence | null {
    return tracing || isHarnessSession() ? new ChaseCadence() : null;
  }

  ticks = 0;
  writes = 0;
  droppedFrames = 0;
  maxHoleFrames = 0;
  lateTicks = 0;
  unevenWrites = 0;
  stepJumps = 0;
  fallbackTicks = 0;
  private readonly period = new MedianWindow();
  private lastWriteTick = -1;
  private lastWriteInterval = 0;
  private previousStep = 0;
  private countedIn: GlideTotals | undefined;

  private count(key: Exclude<keyof ChaseCadenceStats, 'maxHoleFrames'>, amount = 1): void {
    this[key] += amount;
    if (measuring) measuring[key] += amount;
  }

  /** Delivered frame period so far, 0 until measured. */
  get periodMs(): number { return this.period.median; }

  /** Returns the delivered frames this tick spans (1 when unknown). */
  tick(frameGapMs: number | null, lateMs: number, stepQuanta: number, wrote: boolean, fallback: boolean): number {
    if (measuring && this.countedIn !== measuring) {
      this.countedIn = measuring;
      measuring.chases++;
    }
    this.count('ticks');
    let frames = 1;
    if (frameGapMs !== null && frameGapMs >= 1 && frameGapMs <= 50) this.period.push(frameGapMs);
    const period = this.period.median;
    if (frameGapMs !== null && frameGapMs > 0 && period > 0) {
      frames = Math.max(1, Math.round(frameGapMs / period));
      if (frames >= 2) {
        this.count('droppedFrames', frames - 1);
        if (frames > this.maxHoleFrames) this.maxHoleFrames = frames;
        if (measuring && frames > measuring.maxHoleFrames) measuring.maxHoleFrames = frames;
      }
    }
    if (period > 0 && lateMs > period / 2) this.count('lateTicks');
    if (wrote) {
      this.count('writes');
      const interval = this.ticks - this.lastWriteTick;
      if (this.lastWriteTick >= 0 && this.lastWriteInterval > 0 && interval !== this.lastWriteInterval) {
        this.count('unevenWrites');
      }
      if (this.lastWriteTick >= 0) this.lastWriteInterval = interval;
      this.lastWriteTick = this.ticks;
    }
    if (Math.abs(stepQuanta - this.previousStep) >= 2) this.count('stepJumps');
    this.previousStep = stepQuanta;
    if (fallback) this.count('fallbackTicks');
    return frames;
  }
}
