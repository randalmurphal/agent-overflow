import { render } from '@testing-library/svelte';
import { createRawSnippet } from 'svelte';
import { describe, expect, it, onTestFinished, vi } from 'vitest';
import startupChrome from '../../../../internal/startuppage/macChrome.js?raw';
import ModalHarness from '../components/primitives/__tests__/ModalHarness.svelte';
import OverlayShell from '../components/primitives/OverlayShell.svelte';
import { createLifetime } from '../utils/lifetime';
import { installMacWindowChrome } from './macWindowChrome.svelte';
import { installMacWindowDrag } from './macWindowDrag';

function setup(page: 'shell' | 'startup') {
  const messages: string[] = [];
  vi.stubGlobal('webkit', { messageHandlers: { external: { postMessage: (m: string) => messages.push(m) } } });
  const life = createLifetime();
  onTestFinished(life.dispose);
  if (page === 'startup') {
    document.body.setAttribute('data-ao-startup', '');
    life.add(() => {
      document.body.removeAttribute('data-ao-startup');
      document.body.classList.remove('ao-mac');
    });
    // Run the embedded script with the listeners owned by this test's page.
    const run = new Function('addEventListener', startupChrome);
    run((type: string, handler: EventListener) => life.listen(window, type, handler));
    expect(document.body.classList.contains('ao-mac')).toBe(true);
  } else {
    expect(installMacWindowDrag()).toBeUndefined();
    vi.stubGlobal('__aoMacWindowChrome', { fullscreen: false });
    life.add(installMacWindowChrome());
    life.add(installMacWindowDrag()!);
  }
  return { messages, release: life.dispose };
}

function press(target: Element = document.body, init: MouseEventInit = {}, type = 'mousedown') {
  target.dispatchEvent(new MouseEvent(type, { bubbles: true, clientX: 150, clientY: 26, detail: 1, ...init }));
}

function move(buttons = 1) {
  window.dispatchEvent(new PointerEvent('pointermove', { buttons }));
}

function gesture(target: Element, init: MouseEventInit = {}) {
  press(target, init);
  move();
  press(target, init, 'dblclick');
}

describe.each(['shell', 'startup'] as const)('%s titlebar', page => {
  it('posts one drag on first movement, cancels stale presses and routes a double click separately', () => {
    const { messages, release } = setup(page);
    for (const event of ['mouseup', 'pointercancel', 'blur']) {
      press();
      window.dispatchEvent(new Event(event));
      move();
    }
    press();
    move(0);
    move();
    press(document.body, { clientX: 5, clientY: 4 });
    expect(messages).toEqual([]);
    move();
    move();
    press(document.body, { detail: 2 });
    move();
    press(document.body, { detail: 2, clientX: window.innerWidth - 5, clientY: 51 }, 'dblclick');
    release();
    gesture(document.body);
    expect(messages).toEqual(['wails:drag', 'wails:drag:doubleclick']);
  });

  it('excludes resize edges, lower content, other buttons, modifiers and nested control targets', () => {
    const { messages } = setup(page);
    for (const init of [{ clientX: 4 }, { clientX: window.innerWidth - 4 }, { clientY: 3 }, { clientY: 52 },
      { button: 1 }, { button: 2 }, { ctrlKey: true }, { metaKey: true }, { altKey: true }]) gesture(document.body, init);

    for (const tag of ['button', 'a', 'input', 'textarea', 'select', 'div role="button"', 'div role="tab"',
      'div role="menuitem"', 'div role="separator"', 'div draggable="true"', 'div contenteditable="true"',
      'div data-no-window-drag']) {
      const host = document.createElement('div');
      host.innerHTML = `<${tag}>`;
      const control = host.firstElementChild!;
      const icon = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
      control.append(icon);
      document.body.append(host);
      gesture(icon);
      host.remove();
    }
    expect(messages).toEqual([]);
  });
});

it('skips the window gestures in fullscreen', () => {
  vi.stubGlobal('__aoMacWindowChrome', { fullscreen: true });
  onTestFinished(installMacWindowChrome());
  expect(installMacWindowDrag()).toBeUndefined();
});

it('leaves a press and double click on either backdrop to the overlay', () => {
  const { messages } = setup('shell');
  const dismiss = vi.fn();
  const modal = render(ModalHarness, { onClose: dismiss });
  const backdrop = document.querySelector<HTMLElement>('[data-modal-backdrop]')!;
  gesture(backdrop);
  backdrop.click();
  expect(dismiss).toHaveBeenCalledOnce();
  modal.unmount();
  const overlay = render(OverlayShell, {
    open: true, ariaLabel: 'Settings', onScrimClick: dismiss, scrimTestId: 'scrim',
    children: createRawSnippet(() => ({ render: () => '<div></div>' })),
  });
  const scrim = overlay.getByTestId('scrim');
  gesture(scrim);
  scrim.click();
  expect(dismiss).toHaveBeenCalledTimes(2);
  expect(messages).toEqual([]);
});
