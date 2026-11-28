// Popover in real Chromium: with `panel` its floating wrapper paints an
// opaque surface with a border, so content that is not a Menu reads over
// the page behind it; without it the wrapper paints nothing.

import { afterEach, expect, it } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import '../../../../app.css';
import Harness from './PopoverHarness.svelte';

const mounted: object[] = [];

afterEach(() => {
  for (const app of mounted.splice(0)) unmount(app);
});

/** The alpha of a computed color: 0 for `transparent` and `rgba(..., 0)`. */
function alpha(color: string): number {
  const canvas = document.createElement('canvas');
  canvas.width = canvas.height = 1;
  const ctx = canvas.getContext('2d')!;
  ctx.fillStyle = color;
  ctx.fillRect(0, 0, 1, 1);
  return ctx.getImageData(0, 0, 1, 1).data[3] / 255;
}

async function surface(panel: boolean): Promise<CSSStyleDeclaration> {
  mounted.push(mount(Harness, { target: document.body, props: { open: true, panel } }));
  await tick();
  await new Promise((resolve) => requestAnimationFrame(resolve));
  return getComputedStyle(document.querySelector<HTMLElement>('[data-popover]')!);
}

it('paints an opaque bordered surface when it is the panel', async () => {
  const style = await surface(true);
  expect(alpha(style.backgroundColor)).toBe(1);
  expect(style.borderTopWidth).toBe('1px');
  expect(style.boxShadow).not.toBe('none');
});

it('paints nothing of its own otherwise, leaving the surface to a Menu', async () => {
  const style = await surface(false);
  expect(alpha(style.backgroundColor)).toBe(0);
  expect(style.borderTopWidth).toBe('0px');
  expect(style.boxShadow).toBe('none');
});
