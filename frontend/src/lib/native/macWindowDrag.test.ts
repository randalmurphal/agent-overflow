import { expect, it, onTestFinished, vi } from 'vitest';
import { installMacWindowChrome } from './macWindowChrome.svelte';
import { installMacWindowDrag } from './macWindowDrag';

function setup() {
  const messages: string[] = [];
  vi.stubGlobal('webkit', { messageHandlers: { external: { postMessage: (m: string) => messages.push(m) } } });
  expect(installMacWindowDrag()).toBeUndefined();
  vi.stubGlobal('__aoMacWindowChrome', { fullscreen: false });
  onTestFinished(installMacWindowChrome());
  const release = installMacWindowDrag()!;
  onTestFinished(release);
  return { messages, release };
}

function press(target: Element = document.body, init: MouseEventInit = {}, type = 'mousedown') {
  target.dispatchEvent(new MouseEvent(type, { bubbles: true, clientY: 26, detail: 1, ...init }));
}

function move(buttons = 1) {
  window.dispatchEvent(new PointerEvent('pointermove', { buttons }));
}

it('posts one drag on first movement, cancels stale presses and routes a double click separately', () => {
  const { messages, release } = setup();
  for (const event of ['mouseup', 'pointercancel', 'blur']) {
    press();
    window.dispatchEvent(new Event(event));
    move();
  }
  press();
  move(0);
  move();
  press(document.body, { clientY: 4 });
  expect(messages).toEqual([]);
  move();
  move();
  press(document.body, { detail: 2 });
  move();
  press(document.body, { detail: 2, clientY: 51 }, 'dblclick');
  release();
  press();
  move();
  expect(messages).toEqual(['wails:drag', 'wails:drag:doubleclick']);
});

it('excludes the resize edge, lower content, other buttons, modifiers and nested control targets', () => {
  const { messages } = setup();
  function gesture(target: Element, init: MouseEventInit) {
    press(target, init);
    move();
    press(target, init, 'dblclick');
  }
  for (const init of [{ clientY: 3 }, { clientY: 52 }, { button: 1 }, { button: 2 },
    { ctrlKey: true }, { metaKey: true }, { altKey: true }]) gesture(document.body, init);

  for (const tag of ['button', 'a', 'input', 'textarea', 'select', 'div role="button"', 'div role="tab"',
    'div role="menuitem"', 'div role="separator"', 'div draggable="true"', 'div contenteditable="true"',
    'div data-no-window-drag']) {
    const host = document.createElement('div');
    host.innerHTML = `<${tag}>`;
    const control = host.firstElementChild!;
    const icon = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    control.append(icon);
    document.body.append(host);
    gesture(icon, {});
    host.remove();
  }
  expect(messages).toEqual([]);
});
