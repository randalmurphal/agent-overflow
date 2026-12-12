// When the desktop sidebar's peek opens and closes. The peek lays the whole
// sidebar over the panes while the rail shows (`sidebarPresentation()` is
// `peek`); this module owns the timing, and the component supplies what
// holds an open peek up.
//
// Opening takes a short dwell on the rail with a mouse and no button down,
// so a pointer crossing the rail on its way to a monitor on the left, or
// mid-drag, never opens it. The rail's Expand button is not part of the
// dwell: resting on it shows its tooltip and leaves the click to it. After
// the peek closes under the pointer (Escape, a thread opened from it), the
// rail does not open it again until the pointer has left the rail.
// Closing waits a short grace after whatever held it lets go (the pointer
// leaving, focus leaving, a menu it opened closing), so a pointer that
// slips out and back does not flicker it. Window blur, Escape and a
// dropped drag close it at once.

import { PEEK_LEAVE_GRACE_MS, PEEK_OPEN_DWELL_MS } from '../../pageTiming';
import { createLifetime } from '../../utils/lifetime';

export interface SidebarPeekHooks {
  open(): void;
  close(): void;
  /** Whether something keeps an open peek up right now. */
  held(): boolean;
}

export interface SidebarPeekIntent {
  /** The pointer is over the rail: on its Expand button, or elsewhere on it. */
  railHover(event: Pick<PointerEvent, 'pointerType' | 'buttons'>, onToggle: boolean): void;
  /** The pointer left the rail before the dwell ran out. */
  railLeave(): void;
  /** The peek closed under the pointer: the rail waits for it to leave. */
  suppressUntilRailLeave(): void;
  /** The pointer is somewhere other than the rail. */
  pointerAwayFromRail(): void;
  readonly suppressed: boolean;
  /** The pointer came back into the peek: a pending close is off. */
  panelEnter(): void;
  /** Something that held the peek let go: close after the grace unless held. */
  release(): void;
  closeNow(): void;
  dispose(): void;
}

export function createSidebarPeekIntent(hooks: SidebarPeekHooks): SidebarPeekIntent {
  const life = createLifetime();
  let dwell: (() => void) | null = null;
  let grace: (() => void) | null = null;
  let suppressed = false;

  const cancelDwell = (): void => {
    dwell?.();
    dwell = null;
  };
  const cancelGrace = (): void => {
    grace?.();
    grace = null;
  };

  return {
    railHover(event, onToggle) {
      if (event.pointerType !== 'mouse' || event.buttons !== 0 || suppressed) return;
      if (onToggle) {
        cancelDwell();
        return;
      }
      if (dwell !== null) return;
      dwell = life.timeout(() => {
        dwell = null;
        hooks.open();
      }, PEEK_OPEN_DWELL_MS);
    },
    railLeave() {
      cancelDwell();
      suppressed = false;
    },
    suppressUntilRailLeave() {
      cancelDwell();
      suppressed = true;
    },
    pointerAwayFromRail() {
      suppressed = false;
    },
    get suppressed() {
      return suppressed;
    },
    panelEnter: cancelGrace,
    release() {
      if (grace !== null) return;
      grace = life.timeout(() => {
        grace = null;
        if (!hooks.held()) hooks.close();
      }, PEEK_LEAVE_GRACE_MS);
    },
    closeNow() {
      cancelDwell();
      cancelGrace();
      hooks.close();
    },
    dispose: life.dispose,
  };
}
