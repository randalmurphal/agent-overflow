import { keyboardPullPlugin, type KeyboardPullPlugin } from '../../native/plugins';
import { createLifetime } from '../../utils/lifetime';
import { motionReduced } from '../../utils/reducedMotion';

interface Pull {
  input: HTMLTextAreaElement;
  frame: HTMLElement;
  height: number;
  x: number;
  y: number;
  claimed: boolean;
  distance?: number;
}

// Android gives the WebView its full height as soon as IME control starts.
// Keep the timeline and its composer together above the moving keyboard.
// Lifting just the composer clamps scrollTop by an entire keyboard height.
function inset(bottom: number): string {
  return `max(0px, 100dvh - ${bottom}px)`;
}

// Android can acknowledge finish(true) before the WebView shrinks again.
// Keep the inset until layout catches up, unless the OS dismissed the IME.
function waitForKeyboardLayout(height: number): Promise<void> {
  return new Promise(resolve => {
    const life = createLifetime();
    const release = () => {
      life.dispose();
      resolve();
    };
    life.listen(window, 'resize', () => {
      if (window.innerHeight <= height) release();
    });
    life.timeout(release, 600);
  });
}

export function createKeyboardPull() {
  const slop = 16;
  const dismissDistance = 88;
  let drag: Pull | undefined;
  let settling = false;
  let plugin: KeyboardPullPlugin | null = null;

  async function finish(cancelled: boolean) {
    const current = drag;
    drag = undefined;
    if (!current || current.distance === undefined) return;
    const hide = !cancelled && current.distance >= dismissDistance && current.input === document.activeElement;
    if (plugin) {
      settling = true;
      const duration = motionReduced() ? 0 : 150;
      current.frame.style.transition = `margin-bottom ${duration}ms ease-in-out`;
      current.frame.style.marginBottom = hide ? '0px' : inset(current.height);
      try {
        await plugin.finish({ hide, duration });
      } catch (err) {
        console.warn('Could not finish keyboard pull', err);
      }
      current.frame.style.transition = '';
      if (!hide && window.innerHeight > current.height) await waitForKeyboardLayout(current.height);
      current.frame.style.marginBottom = '';
      current.input.style.maxHeight = '';
      settling = false;
    }
    if (hide) current.input.blur();
  }

  function attach(surface: HTMLElement) {
    const life = createLifetime();
    void keyboardPullPlugin().then(value => { if (!life.disposed) plugin = value; });
    life.listen(surface, 'touchstart', event => {
      void finish(true);
      const input = document.activeElement;
      if (settling || event.touches.length !== 1 || !(input instanceof HTMLTextAreaElement) ||
          !input.hasAttribute('data-composer-input')) return;
      const frame = surface.closest<HTMLElement>('[data-chat-column]');
      if (!frame?.contains(input)) return;
      const { clientX: x, clientY: y } = event.touches[0];
      drag = { input, frame, height: window.innerHeight, x, y, claimed: false };
    }, { passive: true });
    life.listen(surface, 'touchmove', event => {
      if (!drag) return;
      const touch = event.touches[0];
      const dy = touch.clientY - drag.y;
      if (event.touches.length !== 1 || document.activeElement !== drag.input ||
          dy < -slop || Math.abs(touch.clientX - drag.x) > Math.max(slop, dy)) {
        void finish(true);
        return;
      }
      // The timeline's own input router excludes nested scrollers.
      if (!drag.claimed || (drag.distance === undefined && dy <= slop)) return;
      // The temporary full viewport would lift the short draft's four-line cap.
      if (plugin && drag.distance === undefined) {
        drag.input.style.maxHeight = getComputedStyle(drag.input).maxHeight;
      }
      drag.distance = dy;
      if (plugin) {
        const distance = Math.max(0, dy - slop);
        drag.frame.style.marginBottom = inset(drag.height + distance);
        void plugin.move({ pixels: Math.round(distance * window.devicePixelRatio) })
          .catch(err => {
            console.warn('Could not move keyboard', err);
            void finish(true);
            plugin = null;
          });
      }
    }, { passive: true });
    life.listen(surface, 'touchend', () => finish(false));
    life.listen(surface, 'touchcancel', () => finish(true));
    life.add(() => { void finish(true); plugin = null; });
    return life.dispose;
  }

  return { attach, claim: () => { if (drag) drag.claimed = true; } };
}
