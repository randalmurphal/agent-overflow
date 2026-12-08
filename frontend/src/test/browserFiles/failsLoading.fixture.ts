// Leaves the page changed as it loads, then fails to load: its afterAll
// never runs, so the next file's open retires it.
import { it } from 'vitest';
import { leavePageAtLoad } from './fixtureState';

it('never runs', () => {});

await leavePageAtLoad('failed', 'aoFailedLeftover');
throw new Error('failsLoading.fixture.ts fails while loading');
