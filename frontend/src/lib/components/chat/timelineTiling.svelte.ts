import { untrack } from 'svelte';
import type { ThreadPane } from '../../stores/thread.svelte';
import { getActiveTurn } from '../../stores/threadStatuses.svelte';
import type { AnimationFrameBatcher } from '../../utils/animationFrameBatcher';
import { nowMs } from '../../utils/clock';
import { createLifetime } from '../../utils/lifetime';
import { isLiveContentActive } from '../../utils/liveContentActivity';

// Short WebKit scrollers can allocate a new full-height backing surface
// on every append. Cross the 2048 px tiling threshold behind the viewport
// clip. The rows keep the viewport's width through 100cqw.
const TILED_WIDTH = 'width:max(100%, 2049px);';
const SHORT_STREAM_CEILING_PX = 2200;
const DRAIN_MS = 2000;

export function isWebKitEngine(
  userAgent = typeof navigator !== 'undefined' ? navigator.userAgent : '',
): boolean {
  return /AppleWebKit\//.test(userAgent) && !/(?:Chrome|Chromium|Edg|OPR|HappyDOM)\//.test(userAgent);
}

export function createTimelineTiling(
  getPane: () => Pick<ThreadPane, 'threadId' | 'lastLiveContentAt'>,
  frames: AnimationFrameBatcher,
) {
  if (!isWebKitEngine()) return;

  let short = $state(true);
  let widthRule = $state('');
  const active = $derived(getActiveTurn(getPane().threadId) !== null);
  let draining = $derived.by(() => (void getPane().threadId, false));
  let deadline = 0;

  // Only a short, completed turn needs a wake-up. Further measurements
  // can extend the hold without cancelling and replacing a timer per frame.
  $effect(() => {
    if (!short || active || !draining) return;
    const life = createLifetime();
    function release(): void {
      const left = deadline - nowMs();
      if (left > 1) life.timeout(release, left);
      else draining = false;
    }
    release();
    return life.dispose;
  });

  // Changing the parent inside the rows' ResizeObserver delivery would
  // leave its own resize undelivered. Apply the width before the next one.
  $effect(() => {
    const next = short && (active || draining) ? TILED_WIDTH : '';
    if (next === untrack(() => widthRule)) return;
    const frame = frames.request(() => { widthRule = next; });
    return () => frames.cancel(frame);
  });

  return {
    get widthRule() { return widthRule; },
    measure(height: number): void {
      short = height <= SHORT_STREAM_CEILING_PX;
      if (!short) return;
      const stamp = getPane().lastLiveContentAt;
      if (stamp === undefined) return;
      const now = nowMs();
      if (!isLiveContentActive(now, stamp)) return;
      deadline = now + DRAIN_MS;
      draining = true;
    },
  };
}
