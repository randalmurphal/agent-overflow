import { ignoreThrow } from './ignoreFailure';

/** Handle returned by {@link animateAndRelease}. */
export interface ManagedAnimation {
  readonly animation: Animation;
  /** Idempotently cancel and detach the animation and run `onDone` once. */
  readonly release: () => void;
}

/**
 * Fully detach a Web Animations `Animation` from its target, effect, timeline,
 * and handlers. In WebKit (WKWebView), `cancel()` alone leaves the
 * WebAnimation, its KeyframeEffect, its target element (even when detached),
 * and any JSEventListener pinned on DocumentTimeline.
 */
export function releaseAnimation(animation: Animation): void {
  // Clear handlers before cancel() so neither late finish nor cancel fires.
  animation.onfinish = null;
  animation.oncancel = null;
  animation.cancel();
  animation.effect = null;
  // Engines whose Animation.prototype.timeline is getter-only throw TypeError
  // in strict mode.
  ignoreThrow(() => {
    animation.timeline = null;
  }, 'best-effort');
}

/**
 * Start a Web Animations `Animation` on `target` and guarantee it is fully
 * released via {@link releaseAnimation} when it finishes, is cancelled
 * externally, or when `release()` is called. Release calls `cancel()`, so
 * `fill: 'forwards'` end states are dropped on finish; callers must still
 * invoke `release()` on component teardown. `release()` is idempotent and
 * invokes `onDone` at most once.
 */
export function animateAndRelease(
  target: Animatable,
  keyframes: Keyframe[] | PropertyIndexedKeyframes | null,
  options?: number | KeyframeAnimationOptions,
  onDone?: (animation: Animation) => void,
): ManagedAnimation {
  const animation = target.animate(keyframes, options);
  let released = false;
  const release = (): void => {
    if (released) return;
    released = true;
    releaseAnimation(animation);
    onDone?.(animation);
  };
  animation.onfinish = release;
  animation.oncancel = release;
  return { animation, release };
}
