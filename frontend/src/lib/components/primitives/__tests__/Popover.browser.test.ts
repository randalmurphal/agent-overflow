// Popover in real Chromium: with `panel` its floating wrapper paints an
// opaque surface with a border, so content that is not a Menu reads over
// the page behind it; without it the wrapper paints nothing. Closing or
// unmounting an open popover releases every listener and observer it took.

import { afterEach, expect, it, onTestFinished, vi } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import { render } from '@testing-library/svelte';
import '../../../../app.css';
import Harness from './PopoverHarness.svelte';
import { POPOVER_VIEWPORT_MARGIN } from '../../../utils/popoverGeometry';
import { trackLiveListeners } from '../../../../test/helpers/liveListeners';
import { raf } from '../../../../test/helpers/browserFrames';
import { captureResizeObserverLoopErrors } from '../../../../test/helpers/resizeObserverLoopErrors';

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

it('fits new content near the right edge in one layout', async () => {
  const view = render(Harness, { props: { open: false, panel: true } });
  const anchor = view.getByTestId('popover-anchor');
  anchor.style.cssText = 'position: fixed; right: 8px; top: 10px';
  await view.rerender({ open: true });
  await raf();
  const errors = captureResizeObserverLoopErrors();
  onTestFinished(errors.stop);
  const content = view.getByTestId('popover-content');
  content.textContent = 'Opening a longer list of options';
  await raf();
  await raf();
  expect(errors.messages).toEqual([]);
  const label = document.createRange();
  label.selectNodeContents(content);
  expect(label.getClientRects()).toHaveLength(1);
  const panel = content.parentElement!;
  expect(panel.getBoundingClientRect().right).toBeLessThanOrEqual(innerWidth - POPOVER_VIEWPORT_MARGIN);
});

it('keeps the panel around a child with a fixed minimum width', async () => {
  const view = render(Harness, { props: { open: true, panel: true } });
  const content = view.getByTestId('popover-content');
  content.style.minWidth = '100vw';
  await raf();
  expect(content.parentElement!.offsetWidth).toBeGreaterThanOrEqual(content.offsetWidth);
});

it('fits a menu that grows taller than the viewport after opening', async () => {
  const view = render(Harness, { props: { open: true, panel: true } });
  await raf();
  const errors = captureResizeObserverLoopErrors();
  onTestFinished(errors.stop);
  const content = view.getByTestId('popover-content');
  const panel = content.parentElement!;
  content.style.height = '120vh';
  await raf();
  await raf();
  expect(panel.offsetHeight).toBe(innerHeight - 2 * POPOVER_VIEWPORT_MARGIN);
  expect(panel.scrollHeight).toBeGreaterThan(panel.clientHeight);
  expect(getComputedStyle(panel).overflowY).toBe('auto');
  expect(errors.messages).toEqual([]);
});

/** Observation targets taken from now on that are still watched, per observer. */
function trackObservers() {
  const targets = new Map<object, Set<Node>>();
  const spies = [ResizeObserver, MutationObserver].flatMap((Observer) => {
    const proto = Observer.prototype as { observe(target: Node, ...rest: never[]): void; disconnect(): void; unobserve?(target: Node): void };
    const { observe, disconnect, unobserve } = proto;
    const spies = [
      vi.spyOn(proto, 'observe').mockImplementation(function (this: object, target, ...rest) {
        targets.set(this, (targets.get(this) ?? new Set()).add(target));
        observe.call(this, target, ...rest);
      }),
      vi.spyOn(proto, 'disconnect').mockImplementation(function (this: object) {
        targets.delete(this);
        disconnect.call(this);
      }),
    ];
    if (unobserve) {
      spies.push(vi.spyOn(proto as Required<typeof proto>, 'unobserve').mockImplementation(function (this: object, target) {
        targets.get(this)?.delete(target);
        unobserve.call(this, target);
      }));
    }
    return spies;
  });
  const count = () => [...targets.values()].reduce((total, set) => total + set.size, 0);
  return { watched: count, restore: () => spies.forEach((spy) => spy.mockRestore()) };
}

it.each(['close', 'unmount'] as const)('releases its listeners and observers on %s', async (ending) => {
  const listeners = trackLiveListeners(document, window, window.visualViewport);
  const observers = trackObservers();
  const onClose = vi.fn();
  try {
    const view = render(Harness, { props: { open: false, onClose } });
    await tick();
    const before = listeners.live();
    await view.rerender({ open: true, onClose });
    await new Promise((resolve) => requestAnimationFrame(resolve));
    // pointerdown, mousedown, keydown, focusin, scroll, resize, visual viewport resize.
    expect(listeners.live() - before).toBeGreaterThanOrEqual(7);
    // The anchor and the floating element, each resize-observed, plus the
    // floating element's autofocus watch.
    expect(observers.watched()).toBeGreaterThanOrEqual(3);

    if (ending === 'close') await view.rerender({ open: false, onClose });
    else view.unmount();
    await tick();

    expect(listeners.live()).toBe(ending === 'close' ? before : 0);
    expect(observers.watched()).toBe(0);
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    document.body.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true }));
    expect(onClose).not.toHaveBeenCalled();
  } finally {
    listeners.restore();
    observers.restore();
  }
});
