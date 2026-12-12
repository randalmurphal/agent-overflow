import type { ScrollGrid } from './grid';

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
