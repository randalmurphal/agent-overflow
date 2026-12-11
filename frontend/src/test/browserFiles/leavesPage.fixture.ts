// Leaves the page changed in every way the browser project's retirement
// undoes (src/test/browserFiles.ts), and a DOM prototype member replaced,
// which fails this file.
import { it } from 'vitest';
import { page } from 'vitest/browser';
import { composerHeightClass } from '../../lib/utils/composerHeightClass';
import { maskSpriteClass } from '../../lib/utils/maskSprite';
import { shippedFontsLoaded } from '../browserFonts';
import { fixtureState } from './fixtureState';

it('leaves the document, the viewport, a mask, a listener, a timer and a frame loop behind', async () => {
  fixtureState.fonts = shippedFontsLoaded();
  fixtureState.mask = maskSpriteClass('browser-files-fixture', 24, 24, 'fill="black"', '<rect width="24" height="24"/>');
  fixtureState.composerHeight = composerHeightClass(144);
  // A test that empties the body takes the page's sprite with it, and a
  // new mask then makes the sprite module build another root.
  document.body.replaceChildren();
  maskSpriteClass('browser-files-fixture-2', 24, 24, 'fill="black"', '<rect width="12" height="12"/>');
  // Emptied again, the body loses the rebuilt root too.
  document.body.replaceChildren();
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
  // The retirement's viewport restore resizes the page, so a resize lands
  // during it; this wrapper makes one land every time. What the file's
  // resize listener would write then must not reach the next file.
  window.addEventListener('resize', () => {
    localStorage.setItem('ao-resized', '1');
    document.body.append(Object.assign(document.createElement('div'), { id: 'ao-resized' }));
  });
  const viewport = page.viewport.bind(page);
  fixtureState.viewportCall = viewport;
  // It also runs once the file closed, so the timer it sets is installed
  // between files: released at once and reported.
  page.viewport = (width, height) => {
    window.dispatchEvent(new Event('resize'));
    setTimeout(() => fixtureState.intervalTicks++, 60_000);
    return viewport(width, height);
  };
  Object.defineProperty(HTMLElement.prototype, 'aoFixtureLeftover', { value: () => 0, configurable: true });
});
