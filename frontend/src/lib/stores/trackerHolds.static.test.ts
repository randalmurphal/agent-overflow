// A tracker store holds keyed entries through `createTrackerHolds`
// (trackerHolds.svelte.ts), which owns the count, the release and the
// single exit. A store that counts its holders by hand, or keeps a second
// entry map beside the helper, keeps a copy of that bookkeeping.

import { describe, expect, it } from 'vitest';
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
  'lib/stores/trackerConnections.svelte.ts': 'not yet moved to createTrackerHolds',
  'lib/stores/trackerProjectBoards.svelte.ts': 'not yet moved to createTrackerHolds',
  'lib/stores/trackerSetup.svelte.ts': 'not yet moved to createTrackerHolds',
  'lib/stores/trackerTicket.svelte.ts': 'a set of surfaces, each with its own shown and poker flags, not a count',
  'lib/stores/trackerTime.svelte.ts': 'a week leaves when no holder shows it (settle), not at the last release',
  'lib/stores/trackerTimeDraft.svelte.ts': 'a held card with its state in a second map; a candidate for the helper',
  'lib/stores/trackerTimeWrites.svelte.ts': 'a count with no entry or first read; a pending write outlives the last release',
};

// The stores that hold through the helper, each named once it moved.
const ADOPTERS: string[] = [];

const HELPER = 'lib/stores/trackerHolds.svelte.ts';

function fileOf(name: string): string {
  const file = sources.files(/\.svelte\.ts$/).find((f) => repoPath(f) === `lib/stores/${name}.svelte.ts`);
  if (!file) throw new Error(`${name}.svelte.ts is not scanned; update ADOPTERS if it moved`);
  return file;
}

describe('tracker store holds', () => {
  it('counts holders and releases only in createTrackerHolds', () => {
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
      'Tracker stores that count holders or mark releases by hand:',
      'Hold entries through createTrackerHolds (trackerHolds.svelte.ts).',
    );
  });

  it('keeps no entry map beside the helper in the stores that adopted it', () => {
    for (const name of ADOPTERS) {
      const text = sources.text(fileOf(name));
      expect(text, `${name} holds through createTrackerHolds`).toMatch(/import \{[^}]*\bcreateTrackerHolds\b[^}]*\} from '\.\/trackerHolds\.svelte'/);
      expect(text, `${name} keeps its entries in createTrackerHolds, not in a SvelteMap of its own`).not.toMatch(/new SvelteMap</);
    }
  });
});
