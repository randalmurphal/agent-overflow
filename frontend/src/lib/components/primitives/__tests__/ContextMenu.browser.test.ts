import { afterEach, expect, it } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import { page } from 'vitest/browser';
import '../../../../app.css';
import Harness from './ContextMenuHarness.svelte';
import { setCompactLayoutForTest } from '../../../stores/layoutMode.svelte';

const mounted: object[] = [];

function openMenu(): HTMLElement {
  return document.querySelector<HTMLElement>('[data-context-menu] [role=menu]')!;
}

afterEach(() => {
  for (const app of mounted.splice(0)) unmount(app);
  setCompactLayoutForTest(false);
});

it.each([
  { layout: 'a short landscape phone', compact: true },
  { layout: 'a short desktop window', compact: false },
])('keeps a menu taller than $layout inside it, its rows scrolling to the last', async ({ compact }) => {
  await page.viewport(640, 320);
  setCompactLayoutForTest(compact);
  mounted.push(mount(Harness, { target: document.body, props: { x: 30, y: 200, more: 30 } }));
  await tick();
  await new Promise((resolve) => requestAnimationFrame(resolve));
  const menu = openMenu();
  const box = menu.getBoundingClientRect();
  const height = window.visualViewport?.height ?? window.innerHeight;
  expect(box.top).toBeGreaterThanOrEqual(0);
  expect(box.bottom).toBeLessThanOrEqual(height);
  const last = [...menu.querySelectorAll<HTMLElement>('[role="menuitem"]')].at(-1)!;
  expect(last.textContent).toContain('Row 30');
  last.scrollIntoView({ block: 'nearest' });
  await new Promise((resolve) => requestAnimationFrame(resolve));
  const row = last.getBoundingClientRect();
  expect(row.top).toBeGreaterThanOrEqual(box.top);
  expect(row.bottom).toBeLessThanOrEqual(box.bottom + 0.5);
  // Its own rows scroll, not the page.
  expect(document.scrollingElement!.scrollTop).toBe(0);
});

it.each([false, true])('anchors to the press when there is room (compact %s)', async compact => {
  await page.viewport(640, 320);
  setCompactLayoutForTest(compact);
  mounted.push(mount(Harness, { target: document.body, props: { x: 40, y: 60 } }));
  await tick();
  const menu = openMenu();
  expect(menu.getBoundingClientRect()).toMatchObject({ left: 40, top: 60 });
  expect(menu.contains(document.elementFromPoint(48, 68))).toBe(true);
  expect(document.elementFromPoint(12, 12)?.closest('[data-context-menu]')).toBeNull();
});

it('fits a long work log label inside both edges of a phone screen', async () => {
  await page.viewport(412, 460);
  setCompactLayoutForTest(true);
  const firstLabel = 'Change 45m: Review keyboard navigation and scrolling in all three release builds';
  mounted.push(mount(Harness, { target: document.body, props: { x: 360, y: 140, firstLabel } }));
  await tick();
  const menu = openMenu();
  expect(menu.getBoundingClientRect()).toMatchObject({ left: 4, right: 408 });
  expect(menu.scrollWidth).toBe(menu.clientWidth);
});

it('keeps the first layout of expanded rows inside the viewport', async () => {
  await page.viewport(640, 320);
  mounted.push(mount(Harness, { target: document.body, props: { x: 30, y: 250 } }));
  await tick();
  await new Promise((resolve) => requestAnimationFrame(resolve));
  const menu = openMenu();
  const height = window.visualViewport?.height ?? window.innerHeight;
  const grown = document.createElement('div');
  grown.style.height = '120px';
  menu.appendChild(grown);
  const box = menu.getBoundingClientRect();
  expect(box.height).toBeGreaterThan(120);
  expect(box.bottom).toBeCloseTo(height - 4);
  grown.remove();
  expect(menu.getBoundingClientRect().bottom).toBeCloseTo(height - 4);
});

it('keeps an open menu scrollable inside a shrinking visual viewport', async () => {
  await page.viewport(640, 480);
  const viewport = window.visualViewport!;
  const previous = Object.getOwnPropertyDescriptor(viewport, 'height');
  try {
    Object.defineProperty(viewport, 'height', { value: 300, configurable: true });
    mounted.push(mount(Harness, { target: document.body, props: { x: 638, y: 478, more: 20 } }));
    await tick();
    const menu = openMenu();
    expect(menu.getBoundingClientRect().right).toBeCloseTo(636);
    expect(menu.getBoundingClientRect().bottom).toBeCloseTo(296);
    Object.defineProperty(viewport, 'height', { value: 210, configurable: true });
    viewport.dispatchEvent(new Event('resize'));
    await tick();
    const box = menu.getBoundingClientRect();
    expect(box.top).toBeCloseTo(4);
    expect(box.bottom).toBeCloseTo(206);
    const last = [...menu.querySelectorAll<HTMLElement>('[role="menuitem"]')].at(-1)!;
    last.scrollIntoView({ block: 'nearest' });
    expect(last.getBoundingClientRect().bottom).toBeLessThanOrEqual(box.bottom);
    expect(document.scrollingElement!.scrollTop).toBe(0);
  } finally {
    if (previous) Object.defineProperty(viewport, 'height', previous);
    else Reflect.deleteProperty(viewport, 'height');
  }
});
