// Leaves the page changed in every way the browser project's retirement
// undoes (src/test/browserFiles.ts), and a DOM prototype member replaced,
// which fails this file.
import { it } from 'vitest';
import { page } from 'vitest/browser';
import { maskSpriteRef } from '../../lib/utils/maskSprite';
import { shippedFontsLoaded } from '../browserFonts';
import { fixtureState } from './fixtureState';

it('leaves the document, the viewport, a mask, a listener, a timer and a frame loop behind', async () => {
  fixtureState.fonts = shippedFontsLoaded();
  fixtureState.mask = /#([\w-]+)/.exec(maskSpriteRef('browser-files-fixture', 24, 24, 'fill="black"', '<rect width="24" height="24"/>'))![1]!;
  // A test that empties the body takes the page's sprite with it, and a
  // new mask then makes the sprite module build another root.
  document.body.replaceChildren();
  maskSpriteRef('browser-files-fixture-2', 24, 24, 'fill="black"', '<rect width="12" height="12"/>');
  fixtureState.viewport = { width: window.innerWidth, height: window.innerHeight };
  const input = document.createElement('input');
  input.id = 'ao-left';
  document.body.append(input);
  input.select();
  input.focus();
  document.documentElement.setAttribute('data-ao-left', '');
  document.documentElement.style.setProperty('--ao-left', '1');
  document.body.className = 'ao-left';
  const style = document.createElement('style');
  style.id = 'ao-left-style';
  style.textContent = 'body { margin: 7px; }';
  document.head.append(style);
  document.cookie = 'aoLeft=1; path=/';
  window.scrollTo(0, 0);
  await page.viewport(fixtureState.viewport.width - 100, fixtureState.viewport.height - 100);
  window.addEventListener('ao-fixture', () => fixtureState.windowHits++);
  setInterval(() => fixtureState.intervalTicks++, 5);
  const frame = () => {
    fixtureState.frames++;
    requestAnimationFrame(frame);
  };
  requestAnimationFrame(frame);
  Object.defineProperty(HTMLElement.prototype, 'aoFixtureLeftover', { value: () => 0, configurable: true });
});
