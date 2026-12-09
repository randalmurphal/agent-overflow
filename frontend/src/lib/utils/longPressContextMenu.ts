// A long press is the phone's right-click.
//
// Every menu in the app opens from a `contextmenu` handler: the sidebar
// rows, the project header, the terminal tabs, the pane title's rename, the
// delegated link and diagram hosts. The phone has no right button, and what
// its engines do with a long press is not one thing: Chrome on Android
// raises `contextmenu` itself, Chromium under touch emulation (the e2e
// compact project) raises nothing and sends the compatibility mouse
// sequence on release, and the Android WebView the shell runs in is
// verified on neither yet. So the app owns the gesture. ONE window-level
// detector, live only under the compact layout, turns a held touch into a
// synthetic `contextmenu` at the pressed element. Every existing handler
// works on the phone with no per-site wiring, and the e2e suite drives the
// same path a device does.
//
// Exactly one `contextmenu` reaches handlers per press. An engine that
// raises its own during the hold wins (its event arrives first and the
// timer is dropped); once the synthetic one has fired AND something
// handled it, a native one for the same press is swallowed. Both directions
// matter: a handler like the project list's "New Thread" creates something
// per event. A synthetic event nobody handled is forgotten instead, so a
// long press on chat prose or a link with no menu of its own keeps whatever
// the engine does natively (select the word, offer the link).
//
// After a handled press, the compatibility `mousedown` / `mouseup` / `click`
// an engine may send on release are swallowed at window capture, ahead of
// every document listener. Without that the row's click would open the
// thread under the menu, and the Popover's outside-mousedown would close
// the menu the same instant it opened.
//
// Editable targets are left alone entirely: a long press in the composer is
// the engine's paste menu, and nothing here has a better one.

import { nowMs } from './clock';
import { createLifetime } from './lifetime';

/** How long a touch holds still before it is a long press. Android's own
 *  long-press timeout is 400ms, so an engine that raises `contextmenu`
 *  itself gets there first. */
export const LONG_PRESS_HOLD_MS = 500;
/** Movement that turns a hold into a scroll. */
export const LONG_PRESS_SLOP_PX = 8;
/** How long after release the compatibility mouse sequence may still
 *  arrive (a fresh press ends the window early). The tap hold waits the
 *  same window for a tap's click (tapHold.ts). */
export const COMPAT_GRACE_MS = 700;

const EDITABLE_SELECTOR = 'input, textarea, select, [contenteditable]:not([contenteditable="false"])';

interface Press {
  pointerId: number;
  target: Element;
  x: number;
  y: number;
  /** Cancels the pending hold timer; null once it fired or was dropped. */
  cancelHold: (() => void) | null;
  /** The `contextmenu` this press produced, ours or the engine's. */
  fired: MouseEvent | null;
}

interface Options {
  /** Whether the detector is live: the app passes the compact layout. */
  isActive: () => boolean;
}

/**
 * Install the detector on `window`. Called once from App.svelte; returns the
 * disposer.
 */
export function installLongPressContextMenu(options: Options): () => void {
  if (typeof window === 'undefined') return () => {};
  const { isActive } = options;
  const life = createLifetime();

  let press: Press | null = null;
  let swallowUntil = 0;

  function dropPress(): void {
    press?.cancelHold?.();
    press = null;
  }

  function fire(): void {
    const current = press;
    if (!current) return;
    current.cancelHold = null;
    if (!current.target.isConnected) {
      press = null;
      return;
    }
    const event = new MouseEvent('contextmenu', {
      bubbles: true,
      cancelable: true,
      composed: true,
      view: window,
      clientX: current.x,
      clientY: current.y,
      button: 2,
    });
    current.fired = event;
    current.target.dispatchEvent(event);
    if (!event.defaultPrevented) {
      // Nobody has a menu here: leave the press to the engine.
      press = null;
      return;
    }
    // The standard Android long-press acknowledgement; a no-op where the
    // platform does not vibrate or the frame lacks activation.
    navigator.vibrate?.(10);
  }

  function handlePointerDown(e: PointerEvent): void {
    dropPress();
    swallowUntil = 0;
    if (!isActive() || e.pointerType !== 'touch' || !e.isPrimary || e.button !== 0) return;
    const target = e.target instanceof Element ? e.target : null;
    if (!target || target.closest(EDITABLE_SELECTOR)) return;
    press = {
      pointerId: e.pointerId,
      target,
      x: e.clientX,
      y: e.clientY,
      cancelHold: life.timeout(fire, LONG_PRESS_HOLD_MS),
      fired: null,
    };
  }

  function handlePointerMove(e: PointerEvent): void {
    if (!press || press.pointerId !== e.pointerId || press.fired) return;
    if (Math.hypot(e.clientX - press.x, e.clientY - press.y) > LONG_PRESS_SLOP_PX) dropPress();
  }

  function handlePointerEnd(e: PointerEvent): void {
    if (!press || press.pointerId !== e.pointerId) return;
    const handled = press.fired?.defaultPrevented ?? false;
    dropPress();
    if (handled) swallowUntil = nowMs() + COMPAT_GRACE_MS;
  }

  function handleContextMenu(e: MouseEvent): void {
    if (!press || e === press.fired) return;
    if (press.fired?.defaultPrevented) {
      // The engine's own long-press event, after ours was handled.
      e.preventDefault();
      e.stopImmediatePropagation();
      return;
    }
    // The engine got there first: it owns this press.
    press.cancelHold?.();
    press.cancelHold = null;
    press.fired = e;
  }

  function handleCompatMouse(e: MouseEvent): void {
    if (swallowUntil === 0) return;
    if (nowMs() > swallowUntil) {
      swallowUntil = 0;
      return;
    }
    e.stopImmediatePropagation();
    e.preventDefault();
    if (e.type === 'click') swallowUntil = 0;
  }

  const capture = { capture: true } as const;
  life.listen(window, 'pointerdown', handlePointerDown, capture);
  life.listen(window, 'pointermove', handlePointerMove, capture);
  life.listen(window, 'pointerup', handlePointerEnd, capture);
  life.listen(window, 'pointercancel', handlePointerEnd, capture);
  life.listen(window, 'contextmenu', handleContextMenu, capture);
  life.listen(window, 'mousedown', handleCompatMouse, capture);
  life.listen(window, 'mouseup', handleCompatMouse, capture);
  life.listen(window, 'click', handleCompatMouse, capture);
  return () => {
    press = null;
    swallowUntil = 0;
    life.dispose();
  };
}
