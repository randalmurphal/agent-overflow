// Dev-only `window.__stickState` hook so a user reproducing a sticky-scroll
// bug can dump a controller's internal state in one console call. Installed
// only while uiRenderTrace is enabled (DEBUG=1 build flag), so production
// builds carry no surface. Each attach reinstalls it, so the most recently
// attached controller wins, matching the trace semantics; detach removes it
// only if no newer controller replaced it.

import { isUiRenderTraceEnabled, setBugReportStickState } from '../uiRenderTrace';
import type { ScrollIntent } from './intent';
import type { SpringChase } from './springTypes';

declare global {
  interface Window {
    __stickState?: () => Record<string, unknown>;
  }
}

export interface StickStateFlags {
  isAtBottomState: boolean;
  escapedFromLockState: boolean;
  isNearBottomState: boolean;
  pauseDepth: number;
  warm: boolean;
}

export interface StickStateDevHookSources {
  flags(): StickStateFlags;
  spring: Pick<SpringChase, 'stopRequested' | 'token' | 'refusalLatched'>;
  intent: Pick<ScrollIntent, 'debugState'>;
  scrollEl(): HTMLElement | undefined;
  targetScrollTop(): number;
}

export interface StickStateDevHook {
  install(): void;
  uninstall(): void;
}

export function createStickStateDevHook(sources: StickStateDevHookSources): StickStateDevHook {
  let installed: (() => Record<string, unknown>) | undefined;

  // A structured, copy-paste-friendly snapshot for bug reports.
  function snapshot(): Record<string, unknown> {
    const { isAtBottomState, escapedFromLockState, isNearBottomState, pauseDepth, warm } =
      sources.flags();
    const scrollEl = sources.scrollEl();
    const dist = scrollEl
      ? scrollEl.scrollHeight - scrollEl.scrollTop - scrollEl.clientHeight
      : null;
    return {
      // Core decision flags: the gates that determine whether contentRO
      // positive-delta will pin and whether the spring can start.
      isAtBottomState,
      escapedFromLockState,
      isNearBottomState,
      pauseDepth,
      warm,
      springStopRequested: sources.spring.stopRequested(),
      springToken: sources.spring.token(),
      springWriteRefusalLatched: sources.spring.refusalLatched(),
      // Intent windows + restore-snap consent (consumed by
      // forceStick({reason:'restore'})).
      ...sources.intent.debugState(),
      // Geometry snapshot for cross-referencing the trace.
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      distanceFromBottom: dist === null ? null : Math.round(dist),
      target: scrollEl ? Math.round(sources.targetScrollTop()) : null,
      // Public getters as the consumer would see them, so the dump makes
      // "isAtBottom returned the wrong value" diagnoses obvious.
      publicIsSticky: isAtBottomState && !escapedFromLockState && pauseDepth === 0,
      publicIsAtBottom: !escapedFromLockState && (isAtBottomState || isNearBottomState),
    };
  }

  return {
    install() {
      if (typeof window === 'undefined' || !isUiRenderTraceEnabled()) return;
      const hook = () => snapshot();
      installed = hook;
      window.__stickState = hook;
      setBugReportStickState(hook);
    },
    uninstall() {
      if (typeof window === 'undefined' || !installed) return;
      if (window.__stickState === installed) {
        delete window.__stickState;
        setBugReportStickState(null);
      }
      installed = undefined;
    },
  };
}
