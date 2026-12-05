// `createTrackerHolds` (trackerHolds.svelte.ts) owns a tracker store's
// holder count, its idempotent release and the single exit. This ratchet
// matches the idiom the helper replaced, a `holders` counter stepped by
// hand and a `released = true` flag, in tracker stores other than the
// helper. It matches those spellings only, so its allowlist names the
// stores that use them, not every hand-rolled hold.

import { describe, it } from 'vitest';
import { expectAllowlistExact, repoPath, scannedSources } from '../../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>('/src/lib/stores/tracker*.svelte.ts', {
  query: '?raw',
  import: 'default',
  eager: true,
}));

const HAND_ROLLED = [/\bholders\b\s*(\+\+|--|[+-]=)/, /\breleased\s*=\s*true\b/];

// Shrink-only: delete an entry when its store holds through the helper.
const HAND_ROLLED_ALLOWLIST: Record<string, string> = {
  'lib/stores/trackerBoardChoices.svelte.ts': 'one module-wide count that owns an effect root; no keyed entries',
  'lib/stores/trackerTicket.svelte.ts': 'a set of surfaces, each with its own shown and poker flags, not a count',
  'lib/stores/trackerTime.svelte.ts': 'a week leaves when no holder shows it (settle), not at the last release',
  'lib/stores/trackerTimeDraft.svelte.ts': 'a held card with its state in a second map; a candidate for the helper',
  'lib/stores/trackerTimeWrites.svelte.ts': 'a count with no entry or first read; a pending write outlives the last release',
};

const HELPER = 'lib/stores/trackerHolds.svelte.ts';

describe('tracker store holds', () => {
  it('steps no `holders` counter and sets no `released = true` flag outside createTrackerHolds', () => {
    const offenders = new Map<string, string[]>();
    for (const file of sources.files(/\.svelte\.ts$/)) {
      const path = repoPath(file);
      if (path === HELPER) continue;
      const lines = sources.text(file).split('\n');
      const hits = lines.flatMap((line, i) => (HAND_ROLLED.some((re) => re.test(line)) ? [`${i + 1}: ${line.trim()}`] : []));
      if (hits.length > 0) offenders.set(path, hits);
    }
    expectAllowlistExact(
      offenders,
      HAND_ROLLED_ALLOWLIST,
      'Tracker stores that step a `holders` counter or set `released = true` by hand:',
      'Hold entries through createTrackerHolds (trackerHolds.svelte.ts).',
    );
  });
});
