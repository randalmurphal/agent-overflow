// A recent advance keeps the spring ready between chunks and lets a
// viewport resize ride the glide. New content can glide after any gap.
export const LIVE_CONTENT_ACTIVE_HOLD_MS = 500;

export function isLiveContentActive(now: number, lastLiveContentAt: number): boolean {
  return now - lastLiveContentAt < LIVE_CONTENT_ACTIVE_HOLD_MS;
}
