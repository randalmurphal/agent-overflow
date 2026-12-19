// Regression tests for "waapi-webkit-release" and "each-outro-cursor" in the Svelte patch
// (frontend/patches/README.md).
//
// In WebKit (WKWebView), calling `animation.cancel()` alone leaves the
// WebAnimation, its KeyframeEffect, its target Element (even when detached),
// and any JSEventListener (`onfinish = noop`) retained on DocumentTimeline.
// Upstream Svelte 5.60.2 has three leaks in transitions.js + effects.js:
//   1. The dummy animation's `onfinish` calls `animation.cancel()` without
//      clearing `effect`, `timeline`, or `onfinish` before `start()` overwrites
//      `animation`.
//   2. `abort()` leaves `timeline` attached and assigns `onfinish = noop`
//      instead of `null`.
//   3. Zero-duration synchronous outros complete before `outro` is assigned,
//      offscreen moves never run `transition.stop()`, and destroying an effect
//      never aborts an in-flight FLIP animation on `effect.nodes.a`.
//
// The keyed list test also checks that releasing finished rows does not
// strand the next removal. Drop each hunk when its tests pass upstream.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import { get, set, state } from 'svelte/internal/client';
import WaapiReleaseHost from './svelte-patch-fixtures/WaapiReleaseHost.svelte';

interface FakeAnimation {
  readonly id: string;
  readonly target: Element;
  readonly options: KeyframeAnimationOptions | number | undefined;
  readonly keyframes: Keyframe[] | PropertyIndexedKeyframes | null;
  playState: AnimationPlayState;
  currentTime: number | null;
  effect: AnimationEffect | null;
  timeline: AnimationTimeline | null;
  onfinish: ((this: Animation, ev: Event) => unknown) | null;
  oncancel: ((this: Animation, ev: Event) => unknown) | null;
  cancelled: number;
  cancel(): void;
  finish(): void;
}

const FAKE_TIMELINE = { currentTime: 0 } as unknown as AnimationTimeline;
let created: FakeAnimation[] = [];
let readOnlyTimeline = false;

function installControllableAnimateStub() {
  vi.spyOn(Element.prototype, 'animate').mockImplementation(function (
    this: Element,
    keyframes: Keyframe[] | PropertyIndexedKeyframes | null,
    options?: number | KeyframeAnimationOptions,
  ) {
    const id = this.getAttribute('data-id') ?? this.tagName.toLowerCase();
    const effect = { target: this } as unknown as AnimationEffect;
    const anim: FakeAnimation = {
      id,
      target: this,
      options,
      keyframes,
      playState: 'running',
      currentTime: 0,
      effect,
      timeline: FAKE_TIMELINE,
      onfinish: null,
      oncancel: null,
      cancelled: 0,
      cancel() {
        this.cancelled += 1;
        this.playState = 'idle';
        this.currentTime = null;
        if (typeof this.oncancel === 'function') {
          this.oncancel.call(this as unknown as Animation, new Event('cancel'));
        }
      },
      finish() {
        this.playState = 'finished';
        if (typeof this.onfinish === 'function') {
          this.onfinish.call(this as unknown as Animation, new Event('finish'));
        }
      },
    };
    if (readOnlyTimeline) {
      Object.defineProperty(anim, 'timeline', {
        configurable: true,
        get: () => FAKE_TIMELINE,
        set: () => {
          throw new TypeError('timeline is read-only');
        },
      });
    }
    created.push(anim);
    return anim as unknown as Animation;
  });
}

function installRectStub() {
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    const parent = this.parentElement;
    const idx = parent ? Array.prototype.indexOf.call(parent.children, this) : 0;
    return new DOMRect(0, idx * 20, 100, 20);
  });
}

function expectReleased(anim: FakeAnimation, label: string): void {
  expect(anim.cancelled, `${label}: cancel()`).toBeGreaterThanOrEqual(1);
  expect(anim.effect, `${label}: effect`).toBeNull();
  expect(anim.timeline, `${label}: timeline`).toBeNull();
  expect(anim.onfinish, `${label}: onfinish`).toBeNull();
  expect(anim.oncancel, `${label}: oncancel`).toBeNull();
}

async function drainMicrotasks() {
  await Promise.resolve();
  await Promise.resolve();
}

beforeEach(() => {
  created = [];
  readOnlyTimeline = false;
  installControllableAnimateStub();
  installRectStub();
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('svelte patch: waapi-webkit-release', () => {
  it('releases dummy and main animations on intro and outro completion while preserving events', async () => {
    const visible = state(false);
    const events: string[] = [];
    const target = document.body.appendChild(document.createElement('div'));
    const app = mount(WaapiReleaseHost, {
      target,
      props: {
        mode: 'single',
        getVisible: () => get(visible),
        onEvent: (e) => events.push(e),
      },
    });
    flushSync();

    // Intro: dummy -> main -> finish
    set(visible, true);
    flushSync();
    await drainMicrotasks();
    expect(created).toHaveLength(1);
    const introDummy = created[0];
    introDummy.finish();
    expectReleased(introDummy, 'intro dummy');
    expect(created).toHaveLength(2);
    const introMain = created[1];
    introMain.finish();
    expectReleased(introMain, 'intro main');
    expect(events).toEqual(['introstart', 'introend']);

    // Outro: dummy -> main -> finish
    set(visible, false);
    flushSync();
    await drainMicrotasks();
    expect(created).toHaveLength(3);
    const outroDummy = created[2];
    outroDummy.finish();
    expectReleased(outroDummy, 'outro dummy');
    expect(created).toHaveLength(4);
    const outroMain = created[3];
    outroMain.finish();
    expectReleased(outroMain, 'outro main');
    expect(events).toEqual(['introstart', 'introend', 'outrostart', 'outroend']);
    expect(target.querySelector('[data-id="single"]')).toBeNull();

    await Promise.resolve(unmount(app));
    target.remove();
  });

  it('releases synchronous zero-duration outro animations immediately after detachment', async () => {
    const visible = state(true);
    const events: string[] = [];
    const target = document.body.appendChild(document.createElement('div'));
    const app = mount(WaapiReleaseHost, {
      target,
      props: {
        mode: 'zero-outro',
        getVisible: () => get(visible),
        onEvent: (e) => events.push(e),
      },
    });
    flushSync();
    expect(created).toHaveLength(0);

    set(visible, false);
    flushSync();
    expect(events).toEqual(['outroend']);
    expect(target.querySelector('[data-id="zero"]')).toBeNull();
    expect(created).toHaveLength(1);
    expectReleased(created[0], 'zero-duration outro');

    await Promise.resolve(unmount(app));
    target.remove();
  });

  it('keeps shorter nested outro applied until sibling finishes, then releases all animations', async () => {
    const visible = state(true);
    const target = document.body.appendChild(document.createElement('div'));
    const app = mount(WaapiReleaseHost, {
      target,
      props: { mode: 'nested', getVisible: () => get(visible) },
    });
    flushSync();
    await drainMicrotasks();
    // Finish any initial intros (none on initial mount because should_intro is false for local).
    created.length = 0;

    set(visible, false);
    flushSync();
    await drainMicrotasks();
    expect(created).toHaveLength(2);
    const outerDummy = created.find((a) => a.id === 'outer')!;
    const innerDummy = created.find((a) => a.id === 'inner')!;
    outerDummy.finish();
    innerDummy.finish();
    expectReleased(outerDummy, 'nested outer dummy');
    expectReleased(innerDummy, 'nested inner dummy');

    expect(created).toHaveLength(4);
    const outerMain = created.filter((a) => a.id === 'outer')[1];
    const innerMain = created.filter((a) => a.id === 'inner')[1];

    // Inner finishes first while outer is still running: inner stays connected
    // so its fill:'forwards' end state must NOT be cancelled early.
    innerMain.finish();
    expect(innerMain.target.isConnected).toBe(true);
    expect(innerMain.cancelled).toBe(0);

    // Outer finishes: effect destroys and both outros are released.
    outerMain.finish();
    expect(outerMain.target.isConnected).toBe(false);
    expectReleased(innerMain, 'nested inner main');
    expectReleased(outerMain, 'nested outer main');

    await Promise.resolve(unmount(app));
    target.remove();
  });

  it('releases FLIP dummy and main animations on finish, reorder interruption, and mid-flight teardown', async () => {
    const items = state<number[]>([1, 2, 3]);
    const target = document.body.appendChild(document.createElement('div'));
    const app = mount(WaapiReleaseHost, {
      target,
      props: {
        mode: 'flip',
        getVisible: () => true,
        getItems: () => get(items),
      },
    });
    flushSync();
    await drainMicrotasks();

    // 1. Reorder and complete both dummy and main FLIP animations.
    set(items, [3, 1, 2]);
    flushSync();
    await drainMicrotasks();
    expect(created).toHaveLength(3);
    const dummies1 = created.slice();
    for (const a of dummies1) a.finish();
    for (const a of dummies1) expectReleased(a, `flip1 dummy ${a.id}`);

    const mains1 = created.slice(3);
    expect(mains1).toHaveLength(3);
    for (const a of mains1) a.finish();
    for (const a of mains1) expectReleased(a, `flip1 main ${a.id}`);

    // 2. Reorder and interrupt mid-main with another reorder.
    created.length = 0;
    set(items, [2, 3, 1]);
    flushSync();
    await drainMicrotasks();
    for (const a of created.slice()) a.finish();
    const mains2 = created.slice(3);
    expect(mains2).toHaveLength(3);

    set(items, [1, 2, 3]);
    flushSync();
    await drainMicrotasks();
    for (const a of mains2) expectReleased(a, `flip2 interrupted main ${a.id}`);

    // 3. Unmount while FLIP animations are in flight (still on dummy or main):
    // destroy() must abort effect.nodes.a so detached rows never stay pinned.
    const inFlight = created.slice(6);
    expect(inFlight).toHaveLength(3);
    inFlight[0].finish(); // move one to main while two remain on dummy
    const allBeforeUnmount = created.slice(6);
    await Promise.resolve(unmount(app));
    for (const a of allBeforeUnmount) expectReleased(a, `flip unmount ${a.id}`);

    target.remove();
  });

  it('does not throw if a tick transition is aborted mid-flight or timeline is read-only', async () => {
    let rafCb: FrameRequestCallback | null = null;
    vi.spyOn(window, 'requestAnimationFrame').mockImplementation((cb) => {
      rafCb = cb;
      return 1;
    });

    const visible = state(false);
    const target = document.body.appendChild(document.createElement('div'));
    const app = mount(WaapiReleaseHost, {
      target,
      props: { mode: 'tick', getVisible: () => get(visible) },
    });
    flushSync();

    readOnlyTimeline = true;
    set(visible, true);
    flushSync();
    await drainMicrotasks();
    expect(created).toHaveLength(1);
    // Finish dummy -> starts tick loop + main animation.
    created[0].finish();
    expect(created).toHaveLength(2);

    // Abort mid-flight via unmount (read-only timeline must not throw).
    await expect(Promise.resolve(unmount(app))).resolves.toBeUndefined();
    expect(created[1].cancelled).toBeGreaterThanOrEqual(1);
    expect(created[1].effect).toBeNull();
    expect(created[1].onfinish).toBeNull();

    // A queued rAF tick after abort must exit cleanly without reading undefined.playState.
    expect(rafCb).not.toBeNull();
    expect(() => rafCb?.(16)).not.toThrow();

    target.remove();
  });
});

describe('svelte patch: each-outro-cursor', () => {
  it('still removes the tail after reviving the last pending row in an outro group', async () => {
    const items = state([1, 2, 3, 4, 5]);
    const target = document.body.appendChild(document.createElement('div'));
    const app = mount(WaapiReleaseHost, {
      target,
      props: { mode: 'flip', getVisible: () => true, getItems: () => get(items) },
    });
    try {
      flushSync();
      set(items, [1, 5]);
      flushSync();
      // Leave 2 pending. Its siblings 3 and 4 are finished but still
      // mounted until the whole group completes.
      // Finishing each delay creates the main animation in the same array.
      for (const animation of created) {
        if (animation.id !== '2') animation.finish();
      }
      expect(target.textContent).toBe('12345');

      // Bringing 2 back releases 3 and 4 in the same pass that must drop 5.
      set(items, [1, 2]);
      flushSync();
      for (const animation of created) animation.finish();
      expect(target.textContent).toBe('12');
    } finally {
      await unmount(app);
      target.remove();
    }
  });
});
