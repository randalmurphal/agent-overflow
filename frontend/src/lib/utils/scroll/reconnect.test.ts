import { describe, expect, it } from 'vitest';
import { createReconnectRecovery, readReconnectBounds } from './reconnect';

function surface(scrollHeight: number, clientWidth: number): HTMLElement {
  const el = document.createElement('div');
  Object.defineProperty(el, 'scrollHeight', { value: scrollHeight });
  Object.defineProperty(el, 'clientWidth', { value: clientWidth });
  return el;
}

function content(height: number, width: number): HTMLElement {
  const el = document.createElement('div');
  el.getBoundingClientRect = () => ({ height, width }) as DOMRect;
  return el;
}

describe('readReconnectBounds', () => {
  it('has no bounds without a surface', () => {
    expect(readReconnectBounds(undefined, content(10, 10))).toBeUndefined();
  });

  it('prefers external geometry over a mounted row-plane rect', () => {
    expect(
      readReconnectBounds(surface(900, 300), content(200, 300), () => ({ height: 5000, width: 320 })),
    ).toEqual({ height: 5000, width: 320 });
  });

  it('falls back to the surface before any external sample', () => {
    expect(readReconnectBounds(surface(900, 300), content(200, 300), () => undefined)).toEqual({
      height: 900,
      width: 300,
    });
  });

  it('measures the content element, else the surface', () => {
    expect(readReconnectBounds(surface(900, 300), content(200, 280))).toEqual({
      height: 200,
      width: 280,
    });
    expect(readReconnectBounds(surface(900, 300), undefined)).toEqual({ height: 900, width: 300 });
  });
});

describe('createReconnectRecovery', () => {
  const VIEWPORT = 600;

  function setup() {
    const scrollEl = document.createElement('div');
    Object.defineProperty(scrollEl, 'clientHeight', { value: VIEWPORT });
    const state = {
      bounds: { height: 1000, width: 400 },
      following: true,
      inputRevision: 0,
      escapeRevision: 0,
      paused: 0,
      released: 0,
      snaps: [] as number[],
      glides: 0,
    };
    const begin = createReconnectRecovery({
      scrollEl: () => scrollEl,
      contentEl: () => undefined,
      externalGeometry: () => ({ ...state.bounds }),
      following: () => state.following,
      inputRevision: () => state.inputRevision,
      escapeRevision: () => state.escapeRevision,
      pauseFollow: () => {
        state.paused++;
        return () => state.released++;
      },
      readBottomGeometry: () => ({ target: state.bounds.height - VIEWPORT, scrollTop: 400 }),
      spring: {
        cancel: () => {},
        start: () => state.glides++,
        isActive: () => false,
        clearStructuralAppend: () => {},
        consumeDocumentResume: () => {},
      },
      snapToBottom: (target) => state.snaps.push(target),
    });
    return { state, begin };
  }

  it('snaps to the bottom after more than the catch-up glide limit of distance', () => {
    const { state, begin } = setup();
    const recovery = begin();
    expect(state.paused).toBe(1);
    state.bounds.height += 300;
    recovery.finish();
    expect(state.released).toBe(1);
    expect(state.snaps).toEqual([state.bounds.height - VIEWPORT]);
  });

  it('glides through a short few-line catch-up within the glide limit', () => {
    const { state, begin } = setup();
    const recovery = begin();
    state.bounds.height += 100;
    recovery.finish();
    expect(state.snaps).toEqual([]);
    expect(state.glides).toBe(1);
  });

  it('catches up when hadChange is reported even if net height did not grow (sliding cut)', () => {
    const scrollEl = document.createElement('div');
    Object.defineProperty(scrollEl, 'clientHeight', { value: VIEWPORT });
    const snaps: number[] = [];
    let consumed = 0;
    const customBegin = createReconnectRecovery({
      scrollEl: () => scrollEl,
      contentEl: () => undefined,
      externalGeometry: () => ({ height: 1000, width: 400 }),
      following: () => true,
      inputRevision: () => 0,
      escapeRevision: () => 0,
      pauseFollow: () => () => {},
      readBottomGeometry: () => ({ target: 400, scrollTop: 150 }),
      spring: {
        cancel: () => {},
        start: () => {},
        isActive: () => false,
        clearStructuralAppend: () => {},
        consumeDocumentResume: () => { consumed += 1; },
      },
      snapToBottom: (target) => snaps.push(target),
    });
    const rec = customBegin();
    expect(rec.finish({ hadChange: true })).toBe('snap');
    expect(snaps).toEqual([400]);
    expect(consumed).toBe(1);
  });

  it.each([
    ['width reflow', (state: ReturnType<typeof setup>['state']) => { state.bounds.width += 2; }],
    ['reader input', (state: ReturnType<typeof setup>['state']) => { state.inputRevision++; }],
    ['escape', (state: ReturnType<typeof setup>['state']) => { state.escapeRevision++; }],
    ['lost follow', (state: ReturnType<typeof setup>['state']) => { state.following = false; }],
  ])('leaves the position alone after %s', (_label, change) => {
    const { state, begin } = setup();
    const recovery = begin();
    state.bounds.height += VIEWPORT * 2;
    change(state);
    recovery.finish();
    expect(state.snaps).toEqual([]);
    expect(state.glides).toBe(0);
  });

  it('takes no lease when not following and releases a lease once', () => {
    const { state, begin } = setup();
    state.following = false;
    begin().finish();
    expect(state.paused).toBe(0);

    state.following = true;
    const recovery = begin();
    recovery.cancel();
    recovery.cancel();
    recovery.finish();
    expect(state.released).toBe(1);
    expect(state.snaps).toEqual([]);
  });
});
