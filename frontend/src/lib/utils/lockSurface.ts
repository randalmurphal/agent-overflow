import { suppressNativeContextMenu } from './browserHistoryGuard';
import { createLifetime, type Lifetime } from './lifetime';

/** Cover app portals as well as the root, and stop global shortcuts while locked. */
export function createLockSurface(overlay: HTMLElement) {
  const life = createLifetime();
  // Owns the body observer while locked.
  let lockLife: Lifetime | null = null;
  let locked = false;
  const previous = new Map<HTMLElement, boolean>();
  const events = ['keydown', 'keyup', 'click', 'pointerdown', 'contextmenu', 'paste', 'drop'] as const;
  overlay.style.position = 'relative';
  overlay.style.zIndex = '2147483647';

  const cover = () => {
    for (const child of document.body.children) {
      if (!(child instanceof HTMLElement) || child === overlay || previous.has(child)) continue;
      previous.set(child, child.inert);
      child.inert = true;
    }
    for (const child of previous.keys()) if (!child.isConnected) previous.delete(child);
  };
  const blockOutside = (event: Event) => {
    if (locked && !event.composedPath().includes(overlay)) {
      // Inert content leaves only the cover in the tab order. Let a keyboard
      // user return to it if focus moved to the body during authentication.
      if (!(event instanceof KeyboardEvent && event.key === 'Tab')) event.preventDefault();
      event.stopImmediatePropagation();
    }
  };
  const stopAtCover = (event: Event) => {
    if (!locked) return;
    // Stopped here, a right-click never reaches the window guard, so the
    // native-menu policy is applied first.
    if (event.type === 'contextmenu') suppressNativeContextMenu(event as MouseEvent);
    event.stopPropagation();
  };
  for (const event of events) {
    life.listen(window, event, blockOutside, true);
    life.listen(overlay, event, stopAtCover);
  }

  function setLocked(value: boolean): void {
    if (locked === value) return;
    locked = value;
    if (locked) {
      cover();
      lockLife = life.child();
      lockLife.observe(new MutationObserver(cover), document.body, { childList: true });
    } else {
      lockLife?.dispose();
      lockLife = null;
      for (const [child, inert] of previous) child.inert = inert;
      previous.clear();
    }
  }
  return {
    setLocked,
    dispose(): void {
      setLocked(false);
      life.dispose();
    },
  };
}
