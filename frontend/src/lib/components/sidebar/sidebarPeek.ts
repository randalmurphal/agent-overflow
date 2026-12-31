// When the desktop sidebar's peek opens on hover and closes by itself.
// The rail's project and Assistants tiles open their scoped peek beside the
// rail after a short dwell (so crossing the rail never flashes a card) and
// switch between tiles with a shorter dwell (so a diagonal move into an
// open card never flips it to a neighbour). Search opens the full peek over
// the panes. This module owns the timers; `Sidebar.svelte` supplies what
// opens, closes and holds a peek.
//
// Closing waits a short grace after whatever held it lets go (the pointer
// leaving both the tile and the card, focus leaving, a menu it opened
// closing), so crossing the gap from a tile to its card or slipping out and
// back never flickers it. Window blur, Escape and a dropped drag close it
// at once.

import { PEEK_LEAVE_GRACE_MS, PEEK_OPEN_DWELL_MS, PEEK_SWITCH_DWELL_MS } from '../../pageTiming';
import { createLifetime } from '../../utils/lifetime';

export interface SidebarPeekHooks<TTarget = unknown> {
  open(target: TTarget, tile: HTMLElement): void;
  close(): void;
  /** Whether a scoped tile peek is currently open. */
  isScopedOpen(): boolean;
  /** Whether `target` is already the open peek. */
  isShowing(target: TTarget): boolean;
  /** Whether something keeps an open peek up right now. */
  held(): boolean;
}

export interface SidebarPeekIntent<TTarget = unknown> {
  /** The mouse entered a rail tile: arm the open or switch dwell. */
  tileHover(event: Pick<PointerEvent, 'pointerType' | 'buttons'>, target: TTarget, tile: HTMLElement): void;
  /** The mouse left a rail tile: drop any pending dwell and start the leave grace. */
  tileLeave(event: Pick<PointerEvent, 'pointerType'>): void;
  /** Cancel any pending hover dwell without touching an open peek. */
  cancelHover(): void;
  /** The pointer entered the peek: keep it open and cancel any tile switch dwell. */
  panelEnter(): void;
  /** Something that held the peek let go: close after the grace unless held. */
  release(): void;
  closeNow(): void;
  dispose(): void;
}

export function createSidebarPeekIntent<TTarget = unknown>(
  hooks: SidebarPeekHooks<TTarget>,
): SidebarPeekIntent<TTarget> {
  const life = createLifetime();
  let dwell: (() => void) | null = null;
  let grace: (() => void) | null = null;

  const cancelDwell = (): void => {
    dwell?.();
    dwell = null;
  };
  const cancelGrace = (): void => {
    grace?.();
    grace = null;
  };

  const release = (): void => {
    cancelGrace();
    if (hooks.held()) return;
    grace = life.timeout(() => {
      grace = null;
      if (!hooks.held()) hooks.close();
    }, PEEK_LEAVE_GRACE_MS);
  };

  return {
    tileHover(event, target, tile) {
      if (event.pointerType !== 'mouse' || event.buttons !== 0) return;
      cancelGrace();
      cancelDwell();
      if (hooks.isShowing(target)) return;
      const delay = hooks.isScopedOpen() ? PEEK_SWITCH_DWELL_MS : PEEK_OPEN_DWELL_MS;
      dwell = life.timeout(() => {
        dwell = null;
        hooks.open(target, tile);
      }, delay);
    },
    tileLeave(event) {
      if (event.pointerType !== 'mouse') return;
      cancelDwell();
      release();
    },
    cancelHover: cancelDwell,
    panelEnter() {
      cancelDwell();
      cancelGrace();
    },
    release,
    closeNow() {
      cancelDwell();
      cancelGrace();
      hooks.close();
    },
    dispose: life.dispose,
  };
}
