// Leaves the page changed as it loads, and runs none of its tests: its
// afterAll never runs, so the next file's open retires it.
import { it } from 'vitest';
import { leavePageAtLoad } from './fixtureState';

await leavePageAtLoad('skipped', 'aoSkippedLeftover');

it.skip('never runs', () => {});
