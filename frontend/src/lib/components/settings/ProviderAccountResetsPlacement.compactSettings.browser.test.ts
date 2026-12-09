// The compact cases of the reset button placement matrix on the Accounts page
// (src/test/helpers/resetsPlacement.ts says what each case checks). Each case
// waits on painted frames, so the matrix is split across files the browser
// project runs on separate pages: this one, ...compactSwitcher and the rest in
// ProviderAccountResetsPlacement.browser.test.ts.
import { it } from 'vitest';
import { CASES, isCompactCase, setupResetsPlacement } from '../../../test/helpers/resetsPlacement';

const { checkCase } = setupResetsPlacement();

it.each(CASES.filter(isCompactCase))('settings: %s', async (...c) => {
  await checkCase('settings', ...c);
});
