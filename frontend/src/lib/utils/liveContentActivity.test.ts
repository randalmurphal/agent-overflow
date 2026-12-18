import { expect, it } from 'vitest';
import { isLiveContentActive, LIVE_CONTENT_ACTIVE_HOLD_MS } from './liveContentActivity';

it('expires a content advance at the hold boundary', () => {
  const stamp = 700;
  const end = stamp + LIVE_CONTENT_ACTIVE_HOLD_MS;
  expect(isLiveContentActive(stamp, stamp)).toBe(true);
  expect(isLiveContentActive(end - 1, stamp)).toBe(true);
  expect(isLiveContentActive(end, stamp)).toBe(false);
  expect(isLiveContentActive(end, 0)).toBe(false);
});
