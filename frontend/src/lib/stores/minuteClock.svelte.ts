// One shared 1-minute tick for relative timestamps ("2m ago") in the
// sidebar. Previously every ProjectList and ThreadRow did not need one:
// the sidebar's time labels refreshed as a SIDE EFFECT of the per-beat tree
// rebuilds; with those rebuilds cut off, this clock is what keeps an
// idle row's label creeping forward.
import { createStore, type Store } from '../utils/store.svelte';

const MINUTE_MS = 60_000;

/** The minute clock whose state, timer and listener `store` holds. */
export function createMinuteClock(store: Store): { getMinuteNow(): number } {
  const minuteNow = store.state(() => Date.now());
  // Written on the first read, which can be inside a $derived, so neither
  // latch is reactive.
  const armed = store.value(() => false);
  const stopTicking = store.value<(() => void) | null>(() => null);

  function startTimer(): void {
    if (stopTicking.current !== null) return;
    stopTicking.current = store.lifetime.interval(() => {
      minuteNow.current = Date.now();
    }, MINUTE_MS);
  }

  function handleVisibilityChange(): void {
    if (document.hidden) {
      stopTicking.current?.();
      stopTicking.current = null;
      return;
    }
    minuteNow.current = Date.now();
    startTimer();
  }

  return {
    /**
     * Current time, updated once a minute while the page is visible. Reading
     * it arms the shared interval on first use; hiding the page pauses the
     * timer and returning refreshes immediately.
     */
    getMinuteNow(): number {
      if (!armed.current && typeof window !== 'undefined') {
        armed.current = true;
        if (typeof document !== 'undefined') {
          store.lifetime.listen(document, 'visibilitychange', handleVisibilityChange);
          if (!document.hidden) startTimer();
        } else {
          startTimer();
        }
      }
      return minuteNow.current;
    },
  };
}

const store = createStore();
export const { getMinuteNow } = createMinuteClock(store);
