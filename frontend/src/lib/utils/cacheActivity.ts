// A count of work that fills renderer caches without user input: streamed
// item frames applied to a timeline. The idle trim (stores/idleMemoryTrim.ts)
// samples it on each check, so an unattended turn, which brings no input,
// still releases cold caches once its stream goes quiet.
//
// One integer increment per call: callers may run it on every flush.

let activity = 0;

/** Records that work filling renderer caches just ran. */
export function noteCacheActivity(): void {
  activity += 1;
}

/** Monotonic count of `noteCacheActivity` calls. */
export function cacheActivityCount(): number {
  return activity;
}
