// Transport-reconnect and background-resume scroll recovery for the
// stick-to-bottom controller. While a catch-up epoch collects missed
// content, a following controller pauses per-delivery follow; on finish it
// lands once, as a snap or a short glide (`resolveReconnectCatchup`), and
// only if nothing about the reader's position or viewport width changed.

import { motionReduced } from '../reducedMotion';
import { resolveReconnectCatchup } from './resolver';
import type { SpringChase } from './springTypes';
import type { BottomGeometry, CatchupLandingDecision, ReconnectScrollRecovery } from './types';

export interface ReconnectBounds {
  height: number;
  width: number;
}

/**
 * Content height and width to compare across a reconnect. Virtualized
 * surfaces pass `externalGeometry`: they publish full document height and
 * scroller width through the host, and measuring a mounted
 * row-plane rect would cap growth at the overscan window height.
 */
export function readReconnectBounds(
  surface: HTMLElement | undefined,
  content: HTMLElement | undefined,
  externalGeometry?: () => ReconnectBounds | undefined,
): ReconnectBounds | undefined {
  if (!surface) return undefined;
  if (externalGeometry) {
    return externalGeometry() ?? { height: surface.scrollHeight, width: surface.clientWidth };
  }
  if (content) {
    const rect = content.getBoundingClientRect();
    return { height: rect.height, width: rect.width };
  }
  return { height: surface.scrollHeight, width: surface.clientWidth };
}

export interface ReconnectRecoveryDeps {
  scrollEl(): HTMLElement | undefined;
  contentEl(): HTMLElement | undefined;
  /** Current virtualizer bounds when a list owns geometry. */
  externalGeometry?: () => ReconnectBounds | undefined;
  /** At the bottom, not escaped, and not paused. */
  following(): boolean;
  /** Reader-input revision; any change ends catch-up eligibility. */
  inputRevision(): number;
  /** Escape revision; any change ends catch-up eligibility. */
  escapeRevision(): number;
  /** Take a follow pause lease that does not re-pin on release. */
  pauseFollow(): () => void;
  /** Reconcile the live range after layout. */
  readBottomGeometry(): BottomGeometry;
  spring: Pick<SpringChase, 'cancel' | 'start' | 'isActive' | 'clearStructuralAppend' | 'consumeDocumentResume'>;
  /** Snap to `target` through the follow write path. */
  snapToBottom(target: number): void;
}

export function createReconnectRecovery(
  deps: ReconnectRecoveryDeps,
): () => ReconnectScrollRecovery {
  return function beginReconnectRecovery() {
    const surface = deps.scrollEl();
    const content = deps.contentEl();
    const followed = deps.following();
    const wasChasing = followed && deps.spring.isActive();
    const inputRevision = deps.inputRevision();
    const initialEscapeRevision = deps.escapeRevision();
    const before = readReconnectBounds(surface, content, deps.externalGeometry);
    const release = followed ? deps.pauseFollow() : () => {};
    if (followed) {
      deps.spring.cancel();
      deps.spring.clearStructuralAppend();
    }
    let done = false;
    return {
      cancel() {
        if (done) return;
        done = true;
        release();
      },
      finish(options?: { hadChange?: boolean }): CatchupLandingDecision {
        if (done) return 'none';
        done = true;
        release();
        if (!surface || surface !== deps.scrollEl() || content !== deps.contentEl() || !before) return 'none';
        const after = readReconnectBounds(surface, content, deps.externalGeometry);
        if (!after) return 'none';
        const style = getComputedStyle(surface);
        const viewport = surface.clientHeight
          - (Number.parseFloat(style.paddingTop) || 0)
          - (Number.parseFloat(style.paddingBottom) || 0);
        const { target, scrollTop: currentTop } = deps.readBottomGeometry();
        const decision = resolveReconnectCatchup({
          eligible: followed && deps.following()
            && deps.inputRevision() === inputRevision
            && deps.escapeRevision() === initialEscapeRevision
            && Math.abs(after.width - before.width) <= 1,
          growth: after.height - before.height,
          distance: target - currentTop,
          viewport,
          reducedMotion: motionReduced(),
          hadChange: wasChasing || options?.hadChange === true,
        });
        deps.spring.consumeDocumentResume();
        if (decision === 'none') return 'none';
        if (decision === 'snap') {
          deps.spring.cancel();
          deps.spring.clearStructuralAppend();
          deps.snapToBottom(target);
        } else {
          deps.spring.start();
        }
        return decision;
      },
    };
  };
}
