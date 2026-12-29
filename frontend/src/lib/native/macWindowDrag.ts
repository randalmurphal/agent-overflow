import { createLifetime } from '../utils/lifetime';
import { postToHostBridge } from './hostBridge';
import { hasMacIntegratedChrome, isMacFullscreen } from './macWindowChrome.svelte';

const controls = [
  'button', 'a', 'input', 'textarea', 'select', '[role="button"]', '[role="menuitem"]',
  '[role="tab"]', '[role="separator"]', '[draggable="true"]', '[contenteditable="true"]',
  '[data-no-window-drag]', '[role="dialog"]', '[role="menu"]',
].join(',');

function eligible(event: MouseEvent): boolean {
  return event.button === 0 && !event.ctrlKey && !event.metaKey && !event.altKey
    && event.clientX >= 5 && event.clientX <= window.innerWidth - 5
    && event.clientY >= 4 && event.clientY < 52
    && event.target instanceof Element && !event.target.closest(controls);
}

// App's effect owns one set of listeners for the top document. AppKit
// needs a live primary-button drag event, not the initial click.
export function installMacWindowDrag(): (() => void) | undefined {
  if (!hasMacIntegratedChrome() || isMacFullscreen() || window !== window.top) return;
  const life = createLifetime();
  let armed = false;
  const clear = () => { armed = false; };
  life.listen(window, 'mousedown', event => {
    armed = event.detail === 1 && eligible(event);
  }, true);
  life.listen(window, 'pointermove', event => {
    if (!armed) return;
    clear();
    if (event.buttons & 1) postToHostBridge('wails:drag');
  }, true);
  life.listen(window, 'mouseup', clear, true);
  life.listen(window, 'pointercancel', clear, true);
  life.listen(window, 'blur', clear);
  life.listen(window, 'dblclick', event => {
    if (eligible(event)) postToHostBridge('wails:drag:doubleclick');
  }, true);
  return life.dispose;
}
