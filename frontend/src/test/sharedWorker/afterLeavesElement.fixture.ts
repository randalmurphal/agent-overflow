import { expect, it } from 'vitest';
import { expectOwnListenerAndTimer, fixtureState } from './fixtureState';

it("starts after the previous file's teardown import evaluated, without the teardown's listener, with the module's and its own working", async () => {
  expect(fixtureState().teardownEvaluations, 'the teardown import settled before the previous file retired').toBe(1);
  expect(document.getElementById(fixtureState().mask)?.closest('[data-mask-sprite]'), "the worker's mask sprite stays").toBeTruthy();
  expect(document.querySelectorAll('[data-mask-sprite=""]'), 'one root per sprite module').toHaveLength(1);
  expect(document.querySelectorAll('style[data-mask-sprite-styles=""]'), 'one stylesheet per sprite module').toHaveLength(1);
  expect([document.cookie, localStorage.getItem('ao-left'), sessionStorage.getItem('ao-left')], 'cookies and storage are cleared').toEqual(['', null, null]);
  const hits = await expectOwnListenerAndTimer('afterLeavesElement');
  expect({ teardown: hits.teardown, teardownModule: hits.teardownModule }).toEqual({ teardown: 0, teardownModule: 1 });
});
