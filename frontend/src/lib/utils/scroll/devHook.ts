// Dev-only `window.__stickState` hook so a user reproducing a sticky-scroll
// bug can dump a controller's internal state in one console call. Installed
// only while uiRenderTrace is enabled (DEBUG=1 build flag), so production
// builds carry no surface. Each attach reinstalls it, so the most recently
// attached controller wins, matching the trace semantics; detach removes it
// only if no newer controller replaced it.

import { isUiRenderTraceEnabled, setBugReportStickState } from '../uiRenderTrace';
import type { ScrollOwner } from './types';
import type { ScrollIntent } from './intent';
import type { SpringChase } from './springTypes';

declare global {
  interface Window {
    __stickState?: () => Record<string, unknown>;
  }
}

export interface StickStateFlags {
  owner: ScrollOwner;
  pauseDepth: number;
  warm: boolean;
}

export interface StickStateDevHookSources {
  flags(): StickStateFlags;
  spring: Pick<SpringChase, 'token' | 'refusalLatched'>;
  intent: Pick<ScrollIntent, 'debugState'>;
  scrollEl(): HTMLElement | undefined;
}

export interface StickStateDevHook {
  install(): void;
  uninstall(): void;
}

export function createStickStateDevHook(sources: StickStateDevHookSources): StickStateDevHook {
  let installed: (() => Record<string, unknown>) | undefined;

  // A structured, copy-paste-friendly snapshot for bug reports.
  function snapshot(): Record<string, unknown> {
    const { owner, pauseDepth, warm } = sources.flags();
    const scrollEl = sources.scrollEl();
    const dist = scrollEl
      ? scrollEl.scrollHeight - scrollEl.scrollTop - scrollEl.clientHeight
      : null;
    return {
      owner,
      pauseDepth,
      warm,
      springToken: sources.spring.token(),
      springWriteRefusalLatched: sources.spring.refusalLatched(),
      ...sources.intent.debugState(),
      // Geometry snapshot for cross-referencing the trace.
      scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
      scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      distanceFromBottom: dist === null ? null : Math.round(dist),
      target: scrollEl ? Math.round(Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight)) : null,
      publicIsSticky: owner === 'following' && pauseDepth === 0,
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
