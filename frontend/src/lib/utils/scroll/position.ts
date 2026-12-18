import { clamp } from '../math';

// The accepted step can differ from both a CSS pixel and a device
// pixel under zoom. The browser adapter supplies the measured grid.
export class ScrollGrid {
  // Some engines floor the delta, others truncate the reported position.
  // A numeric offset centers interior samples in an accepted interval.
  constructor(
    readonly quantum: number,
    readonly readbackError = 0,
    private readonly encoding: 'floor' | 'truncated' | number = 0,
  ) {
    if (!Number.isFinite(quantum) || quantum <= 0 || !Number.isFinite(readbackError) || readbackError < 0
      || (typeof encoding === 'number' && !Number.isFinite(encoding))) {
      throw new RangeError('Invalid scroll grid');
    }
  }

  matches(other: ScrollGrid | null): boolean {
    return other !== null && this.quantum === other.quantum && this.encoding === other.encoding;
  }

  get truncated(): boolean {
    return this.encoding === 'truncated';
  }

  // The truncated integer n represents [n, n+1). Since q > 1, the
  // step nearest its center is normally the only one it can report.
  // At large offsets WebKit can round the preceding step up to n
  // in float32 before dropping the fractional part.
  private stepAt(top: number): number {
    const n = Math.round(top);
    const step = Math.round((n + 0.5) / this.quantum);
    return Math.fround((step - 1) * this.quantum) >= n ? step - 1 : step;
  }

  encodePosition(top: number): number {
    return this.truncated && top > 0 ? (this.stepAt(top) + 0.5) * this.quantum : top;
  }

  encodeDelta(delta: number, before: number): number {
    // WKWebView at unit scale floors the DOM position but independently
    // rounds the native delta. Send the displacement both accept.
    if (this.encoding === 'floor') return Math.floor(delta);
    if (!this.truncated) return delta;
    const from = this.stepAt(before);
    return this.moveSteps(before, from, from + Math.round(delta / this.quantum));
  }

  // Zoomed-out WebKit adds the request to the reported integer but
  // moves its native layer by the unscaled delta. Send the value closest
  // to the step count that lands in the target step's interval.
  private moveSteps(before: number, from: number, to: number): number {
    if (from === to) return 0;
    const q = this.quantum;
    const low = to * q - before;
    // A request exactly on the lower edge can round down a step.
    // Use a fixed fraction of a step, independent of document length.
    const margin = q * 1e-5;
    return clamp(to - from, low + margin, low + q - margin);
  }

  deltaTo(before: number, target: number, sample?: SampledPosition): number {
    const position = sample ?? target;
    if (position === before) return 0;
    // An interior sample already names a step.
    if (this.truncated) {
      const to = position === target ? this.stepAt(position) : Math.round(position / this.quantum);
      return this.moveSteps(before, this.stepAt(before), to);
    }
    if (position !== target && typeof this.encoding === 'number') return position + this.encoding - before;
    return this.encodeDelta(position - before, before);
  }

  reports(position: number, current: number): boolean {
    if (this.truncated) return Math.round(position / this.quantum) === this.stepAt(current);
    return Math.abs(position - current) <= scrollReadbackTolerance(this, current);
  }
}

/** Engine readbacks may round a grid position again through float32. */
export function scrollReadbackTolerance(grid: ScrollGrid, position: number): number {
  return grid.readbackError + Math.abs(position) * 2 ** -23 + grid.quantum * 1e-6;
}

// Only the sampler can supply an intermediate spring position.
declare const sampled: unique symbol;
export type SampledPosition = number & { readonly [sampled]: true };

/** Sample a continuous position without changing its velocity or losing phase. */
export function sampleScrollPosition(modeled: number, current: number, target: number, grid: ScrollGrid): SampledPosition {
  // An exact endpoint may lie between accepted positions. Request it only
  // when the continuous path is near it, never merely because a readback is.
  if (Math.abs(modeled - target) <= grid.quantum / 2) return target as SampledPosition;
  const nearest = Math.max(0, Math.round(modeled / grid.quantum) * grid.quantum);
  // A zoom change can leave the existing readback between new grid points.
  // Wait for the path to reach the next point instead of moving backwards.
  const sampled = modeled >= current ? Math.max(current, nearest) : Math.min(current, nearest);
  const bounded = current <= target ? Math.min(sampled, target) : Math.max(sampled, target);
  return (bounded !== target && grid.reports(bounded, current) ? current : bounded) as SampledPosition;
}
