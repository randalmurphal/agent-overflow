// Runs after skipsAll.fixture.ts in the same page, and fails for what that
// file left.
import { it } from 'vitest';
import { expectCleanAfter } from './fixtureState';

it('starts on a clean page after a file none of whose tests ran', () => {
  expectCleanAfter('skipped');
});
