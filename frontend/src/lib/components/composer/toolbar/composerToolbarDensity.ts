import { measureDensity } from '../densityLadder';

/**
 * The toolbar's density ladder; the cheapest sufficient rung wins.
 *
 *  - `full`    — model, effort, context chip (if non-default), options icon,
 *    and Send all render at full width.
 *  - `compact` — model label may ellipsize down to a readable floor so long
 *    model names never push Send off screen on narrow panes or 360px phones.
 *  - `tight`   — drops the model chevron, closes cluster gaps, and lets the
 *    model trigger shrink freely so Send stays reachable at 320px.
 */
export type ComposerToolbarDensity = 'full' | 'compact' | 'tight';

const RUNGS: readonly ComposerToolbarDensity[] = ['full', 'compact', 'tight'];

export function measureComposerToolbarDensity(toolbar: HTMLElement): ComposerToolbarDensity {
  return measureDensity(toolbar, RUNGS);
}
