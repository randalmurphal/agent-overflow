// Runs after leavesPage.fixture.ts in the same page.
import { expect, it, vi } from 'vitest';
import { mount, unmount } from 'svelte';
import EventSlotTarget from '../integration/svelte-patch-fixtures/EventSlotTarget.svelte';
import { page } from 'vitest/browser';
import { shippedFontsLoaded } from '../browserFonts';
import { fixtureState } from './fixtureState';

it('starts on a clean page that kept its modules, fonts, stylesheet and masks', async () => {
  expect(fixtureState.evaluations, 'the page evaluated the shared module once').toBe(1);
  expect(shippedFontsLoaded(), 'the fonts loaded once for the page').toBe(fixtureState.fonts);
  expect(document.fonts.check('400 12px "Geist Sans"')).toBe(true);
  expect(document.querySelectorAll('style[data-vite-dev-id$="/src/app.css"]')).toHaveLength(1);

  // Markup a cache kept names the page's masks by id and stylesheet class.
  expect(document.getElementById(fixtureState.mask)?.closest('svg[data-mask-sprite]')).toBeTruthy();
  expect(document.querySelectorAll('svg[data-mask-sprite=""]'), 'one root per sprite module').toHaveLength(1);
  const spriteStyles = document.querySelectorAll('style[data-mask-sprite-styles=""]');
  expect(spriteStyles, 'one stylesheet per sprite module').toHaveLength(1);
  expect(spriteStyles[0]?.textContent).toContain(`.${fixtureState.mask}{`);
  const composerHeightStyles = document.querySelectorAll('style[data-composer-height-styles=""]');
  expect(composerHeightStyles, 'one shared composer-height stylesheet').toHaveLength(1);
  expect(composerHeightStyles[0]?.textContent).toContain(`.${fixtureState.composerHeight}{`);
  expect(document.getElementById('ao-left')).toBeNull();
  expect(document.getElementById('ao-left-style')).toBeNull();
  expect(document.documentElement.hasAttribute('data-ao-left')).toBe(false);
  expect(document.documentElement.style.getPropertyValue('--ao-left')).toBe('');
  expect(document.body.className).toBe('');
  expect(document.activeElement).toBe(document.body);
  expect(document.getSelection()?.rangeCount ?? 0).toBe(0);
  expect(document.cookie).not.toContain('aoLeft');
  expect({ width: window.innerWidth, height: window.innerHeight }).toEqual(fixtureState.viewport);
  page.viewport = fixtureState.viewportCall!;
  expect([localStorage.getItem('ao-resized'), document.getElementById('ao-resized')], "the restore's resize ran no listener of the file").toEqual([null, null]);

  const before = { ...fixtureState };
  window.dispatchEvent(new Event('ao-fixture'));
  await new Promise((resolve) => setTimeout(resolve, 50));
  await new Promise((resolve) => requestAnimationFrame(resolve));
  expect({ windowHits: fixtureState.windowHits, intervalTicks: fixtureState.intervalTicks, frames: fixtureState.frames })
    .toEqual({ windowHits: before.windowHits, intervalTicks: before.intervalTicks, frames: before.frames });
});

it("leaves Svelte's event cleanup on the page clock", () => {
  const onClicked = vi.fn();
  const target = document.body.appendChild(document.createElement('div'));
  const app = mount(EventSlotTarget, { target, props: { onClicked } });
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  try {
    target.querySelector('button')!.click();
    expect(onClicked).toHaveBeenCalledOnce();
    expect(vi.getTimerCount()).toBe(0);
  } finally {
    vi.useRealTimers();
    unmount(app);
    target.remove();
  }
});
