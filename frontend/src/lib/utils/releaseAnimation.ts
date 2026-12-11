import { ignoreThrow } from './ignoreFailure';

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
