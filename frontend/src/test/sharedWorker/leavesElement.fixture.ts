// Leaves an element in the body whose removal adds a window listener and
// starts an import. The document reset removes it while the file retires,
// so both are this file's. It also leaves a cookie and storage after its
// tests' resets ran.
import { afterAll, it } from 'vitest';
import { maskSpriteRef } from '../../lib/utils/maskSprite';
import { fixtureState, listen } from './fixtureState';

class Leaver extends HTMLElement {
  disconnectedCallback(): void {
    listen('teardown');
    void import('./teardownModule');
  }
}

it('leaves an element that adds a listener and starts an import when it is removed, and a mask', () => {
  if (customElements.get('ao-fixture-leaver') === undefined) customElements.define('ao-fixture-leaver', Leaver);
  fixtureState().mask = /#([\w-]+)/.exec(maskSpriteRef('shared-worker-fixture', 24, 24, 'fill="black"', '<rect width="24" height="24"/>'))![1]!;
  // A test that empties the body takes the worker's sprite with it, and a
  // new mask then makes the sprite module build another root.
  document.body.replaceChildren();
  maskSpriteRef('shared-worker-fixture-2', 24, 24, 'fill="black"', '<rect width="12" height="12"/>');
  // Emptied again, the body loses the rebuilt root too.
  document.body.replaceChildren();
  document.body.append(document.createElement('ao-fixture-leaver'));
});

afterAll(() => {
  document.cookie = 'aoLeft=1; path=/';
  localStorage.setItem('ao-left', '1');
  sessionStorage.setItem('ao-left', '1');
});
