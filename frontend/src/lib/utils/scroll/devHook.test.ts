import { afterEach, describe, expect, it } from 'vitest';
import { setUiRenderTraceEnabled } from '../uiRenderTrace';
import { createStickStateDevHook, type StickStateFlags } from './devHook';

function scroller(): HTMLElement {
  const el = document.createElement('div');
  Object.defineProperty(el, 'scrollHeight', { value: 1000.4 });
  Object.defineProperty(el, 'clientHeight', { value: 600 });
  el.scrollTop = 300;
  return el;
}

function hookFor(flags: StickStateFlags, el: HTMLElement | null = scroller()) {
  return createStickStateDevHook({
    flags: () => flags,
    spring: { stopRequested: () => false, token: () => 3, refusalLatched: () => false },
    intent: {
      debugState: () => ({
        recentDownIntentActive: false,
        recentDownIntentUntil: 0,
        scrollbarDragSessionActive: false,
        scrollbarDragSessionVersion: 0,
        restoreSnapArmed: true,
        readerScrollActive: false,
      }),
    },
    scrollEl: () => el ?? undefined,
    targetScrollTop: () => 400.4,
  });
}

const FOLLOWING: StickStateFlags = {
  isAtBottomState: true,
  escapedFromLockState: false,
  isNearBottomState: true,
  pauseDepth: 0,
  warm: true,
};

describe('createStickStateDevHook', () => {
  afterEach(() => {
    setUiRenderTraceEnabled(false);
    delete window.__stickState;
  });

  it('installs nothing while the render trace is off', () => {
    setUiRenderTraceEnabled(false);
    hookFor(FOLLOWING).install();
    expect(window.__stickState).toBeUndefined();
  });

  it('dumps flags, intent, geometry and the public getters', () => {
    setUiRenderTraceEnabled(true);
    hookFor({ ...FOLLOWING, pauseDepth: 1 }).install();
    expect(window.__stickState?.()).toMatchObject({
      isAtBottomState: true,
      pauseDepth: 1,
      springToken: 3,
      restoreSnapArmed: true,
      scrollTop: 300,
      scrollHeight: 1000,
      clientHeight: 600,
      distanceFromBottom: 100,
      target: 400,
      publicIsSticky: false,
      publicIsAtBottom: true,
    });
  });

  it('reports null geometry without a scroller', () => {
    setUiRenderTraceEnabled(true);
    hookFor(FOLLOWING, null).install();
    expect(window.__stickState?.()).toMatchObject({
      scrollTop: null,
      distanceFromBottom: null,
      target: null,
    });
  });

  it('uninstalls only its own hook', () => {
    setUiRenderTraceEnabled(true);
    const older = hookFor(FOLLOWING);
    const newer = hookFor(FOLLOWING);
    older.install();
    newer.install();
    const newest = window.__stickState;
    older.uninstall();
    expect(window.__stickState).toBe(newest);
    newer.uninstall();
    expect(window.__stickState).toBeUndefined();
  });
});
