// How a tracker estimate reads: points, or time in seconds as hours or
// minutes. Shared by the Board screen and a dashboard number in a thread,
// which loads at startup without the Issues stores.

/** A row's estimate in the board's unit: points with every digit they
 * hold, the shortest that reads back as the same number, as the ticket's
 * field and an agent's read print them (Go's trackertools `estimate`), so
 * a value passed back is the value held; time (seconds) as hours or
 * minutes; null for a board without estimates or a row with none. */
export function formatEstimate(value: number | null | undefined, unit: string): string | null {
  return estimateIn(value, unit, String);
}

/** A sum of estimates, or an average of them, as `formatEstimate` words
 * one but with points to one decimal: a sum of fractions prints no
 * floating-point remainder. */
export function formatEstimateSum(value: number | null | undefined, unit: string): string | null {
  return estimateIn(value, unit, trimToTenth);
}

function estimateIn(value: number | null | undefined, unit: string, points: (n: number) => string): string | null {
  if (value == null || unit === 'none' || unit === '') return null;
  if (unit === 'time') {
    if (value < 3600) return `${Math.round(value / 60)}m`;
    return `${trimToTenth(value / 3600)}h`;
  }
  return points(value);
}

/** `n` to one decimal place, with no trailing `.0`. */
export function trimToTenth(n: number): string {
  return Number.isInteger(n) ? String(n) : n.toFixed(1).replace(/\.0$/, '');
}
