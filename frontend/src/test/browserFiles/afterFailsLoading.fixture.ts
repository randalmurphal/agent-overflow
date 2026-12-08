// Runs after failsLoading.fixture.ts in the same page, and fails for what
// that file left.
import { it } from 'vitest';
import { expectCleanAfter } from './fixtureState';

it('starts on a clean page after a file that failed while loading', () => {
  expectCleanAfter('failed');
});
