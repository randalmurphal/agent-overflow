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

  // The integer n represents [n, n+1). Aim at its center and add
  // half a step because the browser floors the request.
  encodePosition(top: number): number {
    return this.truncated && top > 0 ? top + (1 + this.quantum) / 2 : top;
  }

  encodeDelta(delta: number, before: number): number {
    // WKWebView at unit scale floors the DOM position but independently
    // rounds the native delta. Send the displacement both accept.
    if (this.encoding === 'floor') return Math.floor(delta);
    if (!this.truncated) return delta;

    // WebKit adds the delta to the reported integer but moves its native
    // layer by the unscaled delta. Choose the request closest to the
    // native step count among those that land on the intended DOM step.
    const q = this.quantum;
    const steps = Math.round(delta / q);
    if (steps === 0) return 0;
    // q > 1, so at most one step can report this integer. Recover
    // how much was truncated, allowing for float32 at both positions.
    const origin = Math.round((before + 0.5) / q);
    const start = origin * q - before;
    const margin = (Math.abs(before) + Math.abs(delta)) * 2 ** -22 + q * 1e-5;
    if (margin * 2 >= q - 1 || start < -margin || start > 1 + margin) {
      // An old scale or imprecise origin. The interval common to
      // all hidden fractions runs from steps*q + 1 to (steps+1)*q.
      return steps * q + (1 + q) / 2;
    }
    const low = steps * q + start;
    return clamp(steps, low + margin, low + q - margin);
  }

  deltaTo(before: number, target: number, sample?: SampledPosition): number {
    const position = sample ?? target;
    if (position === before) return 0;
    const delta = position - before;
    if (position !== target) {
      // An interior sample already names a step. Only its origin
      // still needs centering on a truncated grid.
      if (this.truncated) return this.encodeDelta(delta - 0.5, before);
      if (typeof this.encoding === 'number') return position + this.encoding - before;
    }
    return this.encodeDelta(delta, before);
  }

  reports(position: number, current: number): boolean {
    if (this.truncated) return position >= current && position < current + 1;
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
