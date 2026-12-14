import { measureDensity } from './densityLadder';

// Fit the working label and preview first, then tighten gaps and pulses.
export type ActivityRailDensity = 'full' | 'compact' | 'minimal' | 'tight';

const RUNGS: readonly ActivityRailDensity[] = ['full', 'compact', 'minimal', 'tight'];

export function measureActivityRailDensity(row: HTMLElement): ActivityRailDensity {
  return measureDensity(row, RUNGS);
}
