// Scales all rem-based text by adjusting the root font-size on <html>.
// The browser default is 16px; the app's body text (--text-sm) is
// 0.8125rem = 13px at that default. All text-[Npx] classes have been
// converted to rem equivalents so they respond to this.

import { CLIENT_PREFERENCE_DEFAULTS } from '../utils/clientPreferencesSchema';
import { settingRange } from '../utils/settingRange';
import { getSettings, updateSetting } from './settings.svelte';
import { createStore } from '../utils/store.svelte';
import { createLifetime } from '../utils/lifetime';
import { nowMs } from '../utils/clock';
import { WHEEL_ZOOM_MIN_INTERVAL_MS } from '../pageTiming';

export const BODY_TEXT_PX = CLIENT_PREFERENCE_DEFAULTS.fontSize;
export const [MIN_FONT_SIZE, MAX_FONT_SIZE] = settingRange('fontSize');
const BROWSER_DEFAULT_ROOT_PX = 16;

const store = createStore();
const lastFontSize = store.value<number | null>(() => null);

export function applyFontScale(fontSize: number): void {
  if (fontSize === lastFontSize.current) return;
  lastFontSize.current = fontSize;

  if (fontSize === BODY_TEXT_PX) {
    document.documentElement.style.removeProperty('font-size');
  } else {
    const rootPx = (fontSize * BROWSER_DEFAULT_ROOT_PX) / BODY_TEXT_PX;
    document.documentElement.style.setProperty('font-size', `${rootPx}px`);
  }
}

/** Steps Interface scale; returns the size it lands on. */
function adjustFontSize(delta: number): number {
  const current = getSettings().fontSize;
  const next = Math.max(MIN_FONT_SIZE, Math.min(MAX_FONT_SIZE, current + delta));
  if (next !== current) {
    void updateSetting('fontSize', next);
  }
  return next;
}

function handleZoomKeydown(e: KeyboardEvent): void {
  const mod = (e.metaKey || e.ctrlKey) && !e.altKey;
  if (!mod) return;

  if (e.key === '+' || e.key === '=') {
    e.preventDefault();
    adjustFontSize(1);
  } else if (e.key === '-') {
    e.preventDefault();
    adjustFontSize(-1);
  } else if (e.key === '0') {
    e.preventDefault();
    const current = getSettings().fontSize;
    if (current !== BODY_TEXT_PX) {
      void updateSetting('fontSize', BODY_TEXT_PX);
    }
  }
}

export function installZoomKeybindings(): () => void {
  const life = createLifetime();
  life.listen(window, 'keydown', handleZoomKeydown);
  return life.dispose;
}

/** Wheel travel, in pixels, that changes Interface scale by one step. */
export const WHEEL_ZOOM_STEP_PX = 100;

export interface WheelZoomStep {
  /** Travel carried toward the next step, signed like `deltaY`. */
  readonly carry: number;
  /** -1 zooms out, 1 zooms in, 0 changes nothing. */
  readonly step: -1 | 0 | 1;
}

/**
 * Folds one wheel event into the carried travel. Line and page deltas
 * (non-zero `deltaMode`) count as one full step per notch. A direction
 * flip drops the carry. While `cooling` (a step landed less than
 * WHEEL_ZOOM_MIN_INTERVAL_MS ago) the carry saturates at one step, and
 * after a step the remainder is kept below one, so at most one step lands
 * per interval however fast the wheel turns.
 */
export function accumulateWheelZoom(
  carry: number,
  deltaY: number,
  deltaMode: number,
  cooling: boolean,
): WheelZoomStep {
  const delta = deltaMode === 0 ? deltaY : Math.sign(deltaY) * WHEEL_ZOOM_STEP_PX;
  if (delta === 0 || !Number.isFinite(delta)) return { carry, step: 0 };
  const base = Math.sign(carry) === -Math.sign(delta) ? 0 : carry;
  const next = base + delta;
  const direction = Math.sign(next);
  if (Math.abs(next) < WHEEL_ZOOM_STEP_PX) return { carry: next, step: 0 };
  if (cooling) return { carry: direction * WHEEL_ZOOM_STEP_PX, step: 0 };
  const remainder = Math.min(Math.abs(next) - WHEEL_ZOOM_STEP_PX, WHEEL_ZOOM_STEP_PX - 1);
  // Wheel up (negative deltaY) zooms in, as browsers do.
  return { carry: direction * remainder, step: direction < 0 ? 1 : -1 };
}

/**
 * The attribute of a surface that zooms its own content with Ctrl+wheel
 * (the diagram viewer and image lightbox, `utils/panZoom.svelte.ts`):
 * Interface scale leaves a wheel inside it alone.
 */
export const OWNS_WHEEL_ZOOM_ATTR = 'data-owns-wheel-zoom';

/**
 * Ctrl+wheel steps Interface scale like Ctrl+= and Ctrl+-. The wheel
 * listener is non-passive, so it is attached only while Ctrl is held:
 * ordinary scrolling never meets a blocking listener. Ctrl on every
 * platform, not Meta, matching the scroll code's `ctrlKey` zoom guards.
 * A macOS trackpad pinch arrives as a `ctrlKey` wheel with no keydown and
 * stays with the platform. It listens on `window` in the capture phase,
 * so a scroller that consumes every wheel it gets (xterm's) cannot take
 * the gesture first; a surface that zooms its own content opts out with
 * OWNS_WHEEL_ZOOM_ATTR.
 */
export function installZoomWheel(): () => void {
  const life = createLifetime();
  let armed: (() => void) | null = null;
  let carry = 0;
  let lastStepAt = Number.NEGATIVE_INFINITY;

  const disarm = (): void => {
    armed?.();
    armed = null;
    carry = 0;
  };

  const onWheel = (e: WheelEvent): void => {
    if (!e.ctrlKey) {
      // The keyup went to an iframe or a native view.
      disarm();
      return;
    }
    if (e.altKey || e.defaultPrevented) return;
    if (e.target instanceof Element && e.target.closest(`[${OWNS_WHEEL_ZOOM_ATTR}]`)) return;
    e.preventDefault();
    const now = nowMs();
    const result = accumulateWheelZoom(carry, e.deltaY, e.deltaMode, now - lastStepAt < WHEEL_ZOOM_MIN_INTERVAL_MS);
    carry = result.carry;
    if (result.step === 0) return;
    lastStepAt = now;
    const landed = adjustFontSize(result.step);
    // At an edge of the range, travel toward it can never step: drop it, so
    // a small turn later does not land a step the person no longer expects.
    if (landed === MIN_FONT_SIZE || landed === MAX_FONT_SIZE) carry = 0;
  };

  life.listen(window, 'keydown', (e: KeyboardEvent) => {
    if (e.ctrlKey && armed === null) {
      armed = life.listen(window, 'wheel', onWheel, { capture: true, passive: false });
    }
  }, true);
  life.listen(window, 'keyup', (e: KeyboardEvent) => {
    if (e.key === 'Control' || !e.ctrlKey) disarm();
  }, true);
  life.listen(window, 'blur', disarm);
  return life.dispose;
}
