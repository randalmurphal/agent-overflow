// The accepted step can differ from both a CSS pixel and a device
// pixel under zoom. The browser adapter supplies the measured grid.
export class ScrollGrid {
  // Whole-pixel flooring needs exact deltas. Other grids center interior
  // samples in an accepted interval. Those encodings are mutually exclusive.
  constructor(
    readonly quantum: number,
    readonly readbackError = 0,
    private readonly encoding: 'floor' | number = 0,
  ) {
    if (!Number.isFinite(quantum) || quantum <= 0 || !Number.isFinite(readbackError) || readbackError < 0
      || (encoding !== 'floor' && !Number.isFinite(encoding))) {
      throw new RangeError('Invalid scroll grid');
    }
  }

  matches(other: ScrollGrid | null): boolean {
    return other !== null && this.quantum === other.quantum && this.encoding === other.encoding;
  }

  // WKWebView floors the DOM position but independently rounds the native
  // delta. Send the displacement both accept, including for backward shifts.
  encodeDelta(delta: number): number {
    return this.encoding === 'floor' ? Math.floor(delta) : delta;
  }

  deltaTo(before: number, target: number, sample?: SampledPosition): number {
    let position = sample ?? target;
    if (position !== target && this.encoding !== 'floor') position += this.encoding;
    return this.encodeDelta(position - before);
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
  return (bounded !== target && Math.abs(bounded - current) <= scrollReadbackTolerance(grid, current) ? current : bounded) as SampledPosition;
}
