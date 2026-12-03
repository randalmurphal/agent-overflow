// One shared 1-minute tick for relative timestamps ("2m ago") in the
// sidebar. Previously every ProjectList and ThreadRow did not need one:
// the sidebar's time labels refreshed as a SIDE EFFECT of the per-beat tree
// rebuilds; with those rebuilds cut off, this clock is what keeps an
// idle row's label creeping forward.
let minuteNow = $state(Date.now());
let armed = false;
let timer: ReturnType<typeof setInterval> | null = null;

const MINUTE_MS = 60_000;

function startTimer(): void {
  if (timer !== null || typeof window === 'undefined') return;
  timer = setInterval(() => {
    minuteNow = Date.now();
  }, MINUTE_MS);
}

function stopTimer(): void {
  if (timer === null) return;
  clearInterval(timer);
  timer = null;
}

function handleVisibilityChange(): void {
  if (!armed) return;
  if (document.hidden) {
    stopTimer();
    return;
  }
  minuteNow = Date.now();
  startTimer();
}

/**
 * Current time, updated once a minute while the page is visible. Reading it
 * arms the shared interval on first use; hiding the page pauses the timer and
 * returning refreshes immediately.
 */
export function getMinuteNow(): number {
  if (!armed && typeof window !== 'undefined') {
    armed = true;
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', handleVisibilityChange);
      if (!document.hidden) startTimer();
    } else {
      startTimer();
    }
  }
  return minuteNow;
}

export function resetMinuteClockForTest(): void {
  stopTimer();
  if (armed && typeof document !== 'undefined') {
    document.removeEventListener('visibilitychange', handleVisibilityChange);
  }
  armed = false;
  minuteNow = Date.now();
}
