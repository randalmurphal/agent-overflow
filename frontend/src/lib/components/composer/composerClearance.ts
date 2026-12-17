import { createAnimationFrameBatcher } from '../../utils/animationFrameBatcher';
import { motionReduced } from '../../utils/reducedMotion';

const layout = createAnimationFrameBatcher('composer: release reserved space');

// Let a new row replace the space below it. A glide needs one layout
// between frames so the virtualizer can replace its estimate. Instant
// pinning needs the final padding in that same layout to avoid overshoot.
export function releaseAfterRowLayout(release: () => void, queued?: Promise<void>): () => void {
  let cancelled = false;
  let frame: number | undefined;
  function schedule() {
    if (cancelled) return;
    if (motionReduced()) release();
    else frame = layout.request(() => {
      frame = layout.request(release);
    });
  }
  if (queued) void queued.then(schedule);
  else schedule();
  return () => {
    cancelled = true;
    if (frame !== undefined) layout.cancel(frame);
  };
}
