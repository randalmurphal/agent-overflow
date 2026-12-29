// When the full sidebar peek closes by itself. The peek lays the whole
// sidebar over the panes while the rail shows (`sidebarPresentation()` is
// `peek`); this module owns the timing, and the component supplies what
// holds an open peek up.
//
// Closing waits a short grace after whatever held it lets go (the pointer
// leaving, focus leaving, a menu it opened closing), so a pointer that
// slips out and back does not flicker it. Window blur, Escape and a
// dropped drag close it at once.

import { PEEK_LEAVE_GRACE_MS } from '../../pageTiming';
import { createLifetime } from '../../utils/lifetime';

export interface SidebarPeekHooks {
  close(): void;
  /** Whether something keeps an open peek up right now. */
  held(): boolean;
}

export interface SidebarPeekIntent {
  /** The pointer came back into the peek: a pending close is off. */
  panelEnter(): void;
  /** Something that held the peek let go: close after the grace unless held. */
  release(): void;
  closeNow(): void;
  dispose(): void;
}

export function createSidebarPeekIntent(hooks: SidebarPeekHooks): SidebarPeekIntent {
  const life = createLifetime();
  let grace: (() => void) | null = null;

  const cancelGrace = (): void => {
    grace?.();
    grace = null;
  };

  return {
    panelEnter: cancelGrace,
    release() {
      if (grace !== null) return;
      grace = life.timeout(() => {
        grace = null;
        if (!hooks.held()) hooks.close();
      }, PEEK_LEAVE_GRACE_MS);
    },
    closeNow() {
      cancelGrace();
      hooks.close();
    },
    dispose: life.dispose,
  };
}
