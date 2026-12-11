// What the fixture files of scripts/check-browser-files.mjs share across
// the files of their page, which evaluates this module once.
import { expect, vi } from 'vitest';
import { page } from 'vitest/browser';

export const fixtureState = {
  evaluations: 0,
  /** Calls of the leaving file's window listener, interval and frame loop. */
  windowHits: 0,
  intervalTicks: 0,
  frames: 0,
  /** The page's size before the leaving file changed it. */
  viewport: { width: 0, height: 0 },
  fonts: null as Promise<void> | null,
  /** A mask the leaving file registered with the page's sprite. */
  mask: '',
  /** A composer-height class the leaving file registered with the page's stylesheet. */
  composerHeight: '',
  /** `page.viewport` before the leaving file wrapped it. */
  viewportCall: null as ((width: number, height: number) => Promise<void>) | null,
  /** Calls of the listeners the files that never reached their afterAll left. */
  unretiredHits: 0,
};

/** Leaves the page changed at a file's top level, as a file that never
 * reaches its afterAll can, and a DOM prototype member (`member`) replaced. */
export async function leavePageAtLoad(tag: string, member: string): Promise<void> {
  fixtureState.viewport = { width: window.innerWidth, height: window.innerHeight };
  const node = document.createElement('div');
  node.id = `ao-${tag}`;
  document.body.append(node);
  const style = document.createElement('style');
  style.id = `ao-${tag}-style`;
  document.head.append(style);
  document.documentElement.setAttribute(`data-ao-${tag}`, '');
  document.cookie = `ao-${tag}=1; path=/`;
  localStorage.setItem(`ao-${tag}`, '1');
  vi.stubGlobal(`ao_${tag}`, 1);
  window.addEventListener('ao-unretired', () => fixtureState.unretiredHits++);
  await page.viewport(fixtureState.viewport.width - 50, fixtureState.viewport.height - 50);
  Object.defineProperty(HTMLElement.prototype, member, { value: () => 0, configurable: true });
}

/** Expects the page `leavePageAtLoad(tag)` left to be clean. */
export function expectCleanAfter(tag: string): void {
  expect(document.getElementById(`ao-${tag}`)).toBeNull();
  expect(document.getElementById(`ao-${tag}-style`)).toBeNull();
  expect(document.documentElement.hasAttribute(`data-ao-${tag}`)).toBe(false);
  expect(document.cookie).not.toContain(`ao-${tag}`);
  expect(localStorage.getItem(`ao-${tag}`)).toBeNull();
  expect(`ao_${tag}` in globalThis).toBe(false);
  expect({ width: window.innerWidth, height: window.innerHeight }).toEqual(fixtureState.viewport);
  const hits = fixtureState.unretiredHits;
  window.dispatchEvent(new Event('ao-unretired'));
  expect(fixtureState.unretiredHits).toBe(hits);
}

fixtureState.evaluations++;
