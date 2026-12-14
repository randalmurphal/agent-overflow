import { measureDensity } from '../densityLadder';

// Within the available row, fold usage details before ellipsizing the model,
// then keep the provider icon and tighten gaps around the actions.
export type ComposerToolbarDensity = 'full' | 'summary' | 'compact' | 'tight';

const RUNGS: readonly ComposerToolbarDensity[] = ['full', 'summary', 'compact', 'tight'];

export function measureComposerToolbarDensity(toolbar: HTMLElement): ComposerToolbarDensity {
  return measureDensity(toolbar, RUNGS);
}
