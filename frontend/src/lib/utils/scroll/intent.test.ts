// Characterization suite for the scroll intent machine.
//
// Written BEFORE the wheel-attribution rework so the behavior it pins is
// today's behavior, not the behavior we are about to build. The case that
// matters most here is `wheel up from a descendant escapes` — that is the
// latent bug (a nested scroller consumes the delta, the outer pane never
// moves, yet the outer machine treats it as "the user left the bottom").
// When attribution lands, that expectation flips deliberately and the diff
// says so.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  createScrollIntent,
  isSelectingInside,
  READER_SCROLL_IDLE_MS,
  SCROLLBAR_DRAG_SESSION_FAILSAFE_MS,
  setScrollIntentPlatformForTest,
  type ScrollIntent,
  type ScrollIntentDeps,
} from './intent';
import type { ChokepointWriteKind } from './chokepoint';
import { bottomClampTolerancePx, type LedgerObservation } from './ledger';
import { ScrollGrid } from './grid';
import { ARRIVAL_DISTANCE_PX, AUTO_FOLLOW_BOTTOM_EPSILON_PX } from './resolver';
import { registerNestedScroller } from './wheelAttribution';
import { observedScrollTopFromEvent } from './eventObservation';
import type { AttributedReaderInput } from './types';
import { trackLiveListeners } from '../../../test/helpers/liveListeners';
import { setUiRenderTraceEnabled } from '../uiRenderTrace';

const UNIT_GRID = new ScrollGrid(1);

// Fake clock helper for time-window tests (down-intent window, gesture
// sessions, reader-scroll idle tail).
const elapse = (ms: number) => vi.advanceTimersByTimeAsync(ms);

interface Harness {
  intent: ScrollIntent;
  scrollEl: HTMLDivElement;
  child: HTMLDivElement;
  deps: ScrollIntentDeps;
  state: {
    isAtBottom: boolean;
    escaped: boolean;
    restoreConsentArmed: boolean;
    distanceFromBottom: number;
    knownTop: number | null;
    ambiguousNext: boolean;
    elasticNext: boolean;
  };
  spring: {
    requestStop: ReturnType<typeof vi.fn>;
    cancel: ReturnType<typeof vi.fn>;
    clearStopRequest: ReturnType<typeof vi.fn>;
    clearStructuralAppend: ReturnType<typeof vi.fn>;
  };
  onAttributedReaderInput: ReturnType<typeof vi.fn<(input: AttributedReaderInput) => void>>;
  onObservedScrollMove: ReturnType<typeof vi.fn>;
  onReaderQuiescent: ReturnType<typeof vi.fn>;
  followBottom: ReturnType<typeof vi.fn>;
  recordProgrammaticWrite: (top: number, kind?: ChokepointWriteKind) => void;
}

function harness(
  geometry: { scrollHeight?: number; clientHeight?: number } = {},
): Harness {
  const scrollEl = document.createElement('div');
  const child = document.createElement('div');
  scrollEl.appendChild(child);
  document.body.appendChild(scrollEl);

  Object.defineProperty(scrollEl, 'scrollHeight', {
    configurable: true,
    get: () => geometry.scrollHeight ?? 2000,
  });
  Object.defineProperty(scrollEl, 'clientHeight', {
    configurable: true,
    get: () => geometry.clientHeight ?? 500,
  });

  const state = {
    isAtBottom: true,
    escaped: false,
    restoreConsentArmed: false,
    // Far enough from the bottom that a down-intent does NOT trip the
    // immediate re-stick branch; the tests that want that branch set it to 0.
    distanceFromBottom: 100,
    knownTop: 0 as number | null,
    ambiguousNext: false,
    elasticNext: false,
  };

  const spring = {
    requestStop: vi.fn(),
    cancel: vi.fn(),
    clearStopRequest: vi.fn(),
    clearStructuralAppend: vi.fn(),
  };
  const onAttributedReaderInput = vi.fn<(input: AttributedReaderInput) => void>();
  const onObservedScrollMove = vi.fn();
  const onReaderQuiescent = vi.fn();
  const followBottom = vi.fn();

  const deps: ScrollIntentDeps = {
    getScrollEl: () => scrollEl,
    isAtBottom: () => state.isAtBottom,
    setIsAtBottom: (next) => {
      state.isAtBottom = next;
    },
    escaped: () => state.escaped,
    setEscaped: (next) => {
      state.escaped = next;
    },
    restoreConsentArmed: () => state.restoreConsentArmed,
    setRestoreConsentArmed: (next) => {
      state.restoreConsentArmed = next;
    },
    isNearBottom: () => state.distanceFromBottom <= AUTO_FOLLOW_BOTTOM_EPSILON_PX,
    pauseDepth: () => 0,
    isScrollable: () => scrollEl.scrollHeight > scrollEl.clientHeight,
    distanceFromBottom: () => state.distanceFromBottom,
    bottomClampTolerancePx: () => bottomClampTolerancePx(UNIT_GRID),
    spring,
    observeScrollTop: (rawTop: number): LedgerObservation => {
      if (state.elasticNext || rawTop < 0) {
        state.elasticNext = false;
        return { kind: 'elastic', top: Math.max(0, rawTop), rawTop, distFromBottom: state.distanceFromBottom };
      }
      if (state.knownTop === null) {
        state.knownTop = rawTop;
        return { kind: 'authored', top: rawTop, delta: 0, distFromBottom: state.distanceFromBottom };
      }
      if (Math.abs(rawTop - state.knownTop) <= 0.5) {
        return { kind: 'authored', top: state.knownTop, delta: 0 };
      }
      const from = state.knownTop;
      const atNewMax = state.distanceFromBottom <= ARRIVAL_DISTANCE_PX;
      const wasAboveNewMax = from > rawTop + state.distanceFromBottom + ARRIVAL_DISTANCE_PX;
      if (atNewMax && wasAboveNewMax) {
        state.knownTop = rawTop;
        return { kind: 'clamp', from, top: rawTop, delta: rawTop - from, distFromBottom: state.distanceFromBottom };
      }
      const ambiguousShift = state.ambiguousNext;
      state.ambiguousNext = false;
      state.knownTop = rawTop;
      return {
        kind: 'moved',
        from,
        top: rawTop,
        delta: rawTop - from,
        distFromBottom: state.distanceFromBottom,
        ambiguousShift,
      };
    },
    peekScrollTop: (rawTop: number): LedgerObservation => {
      if (state.elasticNext || rawTop < 0) {
        return { kind: 'elastic', top: Math.max(0, rawTop), rawTop, distFromBottom: state.distanceFromBottom };
      }
      if (state.knownTop === null) {
        return { kind: 'authored', top: rawTop, delta: 0, distFromBottom: state.distanceFromBottom };
      }
      if (Math.abs(rawTop - state.knownTop) <= 0.5) {
        return { kind: 'authored', top: state.knownTop, delta: 0 };
      }
      const from = state.knownTop;
      return {
        kind: 'moved',
        from,
        top: rawTop,
        delta: rawTop - from,
        distFromBottom: state.distanceFromBottom,
        ambiguousShift: state.ambiguousNext,
      };
    },
    seedKnownTopIfUnset: () => {
      if (state.knownTop === null) state.knownTop = scrollEl.scrollTop;
    },
    onAttributedReaderInput,
    onObservedScrollMove,
    onReaderQuiescent,
    followBottom,
  };

  const intent = createScrollIntent(deps);
  intent.attach(scrollEl);

  return {
    intent,
    scrollEl,
    child,
    deps,
    state,
    spring,
    onAttributedReaderInput,
    onObservedScrollMove,
    onReaderQuiescent,
    followBottom,
    recordProgrammaticWrite: (top: number, kind: ChokepointWriteKind = 'place') => {
      state.knownTop = top;
      intent.noteProgrammaticWrite(top, kind);
    },
  };
}

function wheel(target: Element, init: WheelEventInit): void {
  const event = new WheelEvent('wheel', { bubbles: true, ...init });
  // happy-dom's WheelEvent drops modifier keys from the init dict, so a
  // ctrlKey passed above would arrive `undefined` and silently pass the
  // pinch-zoom guard it is meant to exercise. Stamp it explicitly.
  if (init.ctrlKey !== undefined) {
    Object.defineProperty(event, 'ctrlKey', { value: init.ctrlKey });
  }
  target.dispatchEvent(event);
}

function key(target: Element, k: string, modifiers: KeyboardEventInit = {}): void {
  target.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, key: k, ...modifiers }));
}

function touch(target: Element, type: string, clientY: number, clientX = 0): void {
  const event = new Event(type, { bubbles: true });
  Object.defineProperty(event, 'touches', {
    value: [{ clientY, clientX }],
  });
  target.dispatchEvent(event);
}

function pointerDown(
  target: Element,
  init: { button?: number; clientX?: number; isPrimary?: boolean } = {},
): void {
  // happy-dom's PointerEvent coverage is thin; a MouseEvent carries every
  // field the handler reads (button, clientX) and dispatches under the
  // 'pointerdown' type just the same.
  const event = new MouseEvent('pointerdown', {
    bubbles: true,
    button: init.button ?? 0,
    clientX: init.clientX ?? 0,
  });
  Object.defineProperty(event, 'isPrimary', { value: init.isPrimary ?? true });
  target.dispatchEvent(event);
}

let active: Harness | null = null;

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
});

afterEach(() => {
  // detach() clears the 30s scrollbar-drag failsafe timer and the document
  // listeners it installs; without it a gutter-drag test leaks both.
  active?.intent.detach();
  active?.scrollEl.remove();
  active = null;
  vi.useRealTimers();
});

function build(geometry?: { scrollHeight?: number; clientHeight?: number }): Harness {
  active = harness(geometry);
  return active;
}

describe('wheel', () => {
  it('up escapes bottom-follow', () => {
    const h = build();

    wheel(h.scrollEl, { deltaY: -10 });

    expect(h.state.escaped).toBe(true);
    expect(h.state.isAtBottom).toBe(false);
    expect(h.spring.requestStop).toHaveBeenCalled();
    expect(h.spring.cancel).toHaveBeenCalled();
  });

  it('up from an unregistered descendant escapes', () => {
    const h = build();

    wheel(h.child, { deltaY: -10 });

    expect(h.state.escaped).toBe(true);
  });

  it('down while escaped and away from the bottom records down intent without re-sticking', () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 100;

    wheel(h.scrollEl, { deltaY: 10 });

    expect(h.intent.debugState().recentDownIntentActive).toBe(true);
    expect(h.state.escaped).toBe(true);
  });

  it('down while escaped AT the bottom re-sticks immediately', () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 0;

    wheel(h.scrollEl, { deltaY: 10 });

    expect(h.state.escaped).toBe(false);
    expect(h.state.isAtBottom).toBe(true);
    expect(h.spring.clearStopRequest).toHaveBeenCalled();
  });

  it('down while already following records nothing', () => {
    const h = build();
    h.state.escaped = false;

    wheel(h.scrollEl, { deltaY: 10 });

    expect(h.intent.debugState().recentDownIntentActive).toBe(false);
  });

  it('ignores ctrl-wheel (pinch zoom)', () => {
    const h = build();

    wheel(h.scrollEl, { deltaY: -10, ctrlKey: true });

    expect(h.state.escaped).toBe(false);
  });

  it('ignores a zero delta', () => {
    const h = build();

    wheel(h.scrollEl, { deltaY: 0 });

    expect(h.state.escaped).toBe(false);
  });

  it('ignores wheel when the content does not overflow', () => {
    const h = build({ scrollHeight: 500, clientHeight: 500 });

    wheel(h.scrollEl, { deltaY: -10 });

    expect(h.state.escaped).toBe(false);
  });
});

// The outer pane does not move when a nested box absorbs the gesture, so
// nothing about the user's relationship to the outer pane changed. Before
// attribution this escaped bottom-follow and the pane silently stopped
// following mid-turn.
describe('nested-scroller attribution', () => {
  function nestedBox(
    h: Harness,
    geometry: { scrollTop: number; clientHeight?: number; scrollHeight?: number },
  ): { box: HTMLDivElement; leaf: HTMLSpanElement; release: () => void } {
    const box = document.createElement('div');
    h.child.appendChild(box);
    box.scrollTop = geometry.scrollTop;
    Object.defineProperty(box, 'clientHeight', {
      configurable: true,
      get: () => geometry.clientHeight ?? 100,
    });
    Object.defineProperty(box, 'scrollHeight', {
      configurable: true,
      get: () => geometry.scrollHeight ?? 500,
    });
    const leaf = document.createElement('span');
    box.appendChild(leaf);
    return { box, leaf, release: registerNestedScroller(box) };
  }

  it('wheel up consumed by a registered box does not escape', () => {
    const h = build();
    const { leaf, release } = nestedBox(h, { scrollTop: 200 });

    wheel(leaf, { deltaY: -10 });
    release();

    expect(h.state.escaped).toBe(false);
    expect(h.state.isAtBottom).toBe(true);
  });

  it('wheel up at the registered box top chains out and escapes', () => {
    const h = build();
    const { leaf, release } = nestedBox(h, { scrollTop: 0 });

    wheel(leaf, { deltaY: -10 });
    release();

    expect(h.state.escaped).toBe(true);
  });

  it('wheel down consumed by a registered box records no down intent', () => {
    const h = build();
    h.state.escaped = true;
    const { leaf, release } = nestedBox(h, { scrollTop: 0 });

    wheel(leaf, { deltaY: 10 });
    release();

    expect(h.intent.debugState().recentDownIntentActive).toBe(false);
  });

  it('wheel down at the registered box bottom chains out and records down intent', () => {
    const h = build();
    h.state.escaped = true;
    const { leaf, release } = nestedBox(h, {
      scrollTop: 400,
      clientHeight: 100,
      scrollHeight: 500,
    });

    wheel(leaf, { deltaY: 10 });
    release();

    expect(h.intent.debugState().recentDownIntentActive).toBe(true);
  });

  it('touch drag consumed by a registered box does not escape', () => {
    const h = build();
    const { leaf, release } = nestedBox(h, { scrollTop: 200 });

    touch(leaf, 'touchstart', 100);
    touch(leaf, 'touchmove', 140);
    release();

    expect(h.state.escaped).toBe(false);
  });

  it('touch drag at the registered box top chains out and escapes', () => {
    const h = build();
    const { leaf, release } = nestedBox(h, { scrollTop: 0 });

    touch(leaf, 'touchstart', 100);
    touch(leaf, 'touchmove', 140);
    release();

    expect(h.state.escaped).toBe(true);
  });

  it('an up key consumed by a registered box does not escape', () => {
    const h = build();
    const { leaf, release } = nestedBox(h, { scrollTop: 200 });

    key(leaf, 'ArrowUp');
    release();

    expect(h.state.escaped).toBe(false);
  });

  it('a down key consumed by a registered box records no down intent', () => {
    const h = build();
    h.state.escaped = true;
    const { leaf, release } = nestedBox(h, { scrollTop: 0 });

    key(leaf, 'End');
    release();

    expect(h.intent.debugState().recentDownIntentActive).toBe(false);
  });

  it('a down key at the registered box bottom chains out and records down intent', () => {
    const h = build();
    h.state.escaped = true;
    const { leaf, release } = nestedBox(h, { scrollTop: 400, clientHeight: 100, scrollHeight: 500 });

    key(leaf, 'End');
    release();

    expect(h.intent.debugState().recentDownIntentActive).toBe(true);
  });

  it('a rebound that replaces a nested-owned upward session keeps the outer travel that session chained', () => {
    const h = build();
    h.state.distanceFromBottom = 0;
    h.state.knownTop = 1500;
    h.scrollEl.scrollTop = 1500;
    const geometry = { scrollTop: 30 };
    const { box, leaf, release } = nestedBox(h, geometry);
    try {
      // The box owns the upward gesture while it has room.
      wheel(leaf, { deltaY: -30 });
      expect(h.state.escaped).toBe(false);

      // It reaches its top and the gesture chains to the outer scroller,
      // whose scroll event has not arrived when the lift's rebound does.
      box.scrollTop = 0;
      h.scrollEl.scrollTop = 1440;
      wheel(leaf, { deltaY: 1 });
      expect(h.state.escaped, 'the chained upward travel is the reader\'s').toBe(true);

      h.state.distanceFromBottom = 60;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.state.escaped).toBe(true);
    } finally {
      release();
    }
  });

  it('a finger reversal that replaces a nested-owned upward drag keeps the outer travel that drag chained', () => {
    const h = build();
    h.state.distanceFromBottom = 0;
    h.state.knownTop = 1500;
    h.scrollEl.scrollTop = 1500;
    const { box, leaf, release } = nestedBox(h, { scrollTop: 30 });
    try {
      // The box owns the downward finger drag (content up) while it has room.
      touch(leaf, 'touchstart', 100);
      touch(leaf, 'touchmove', 130);
      expect(h.state.escaped).toBe(false);

      // It reaches its top and the drag chains to the outer scroller, whose
      // scroll event has not arrived when the finger reverses as it lifts.
      box.scrollTop = 0;
      h.scrollEl.scrollTop = 1497;
      touch(leaf, 'touchmove', 128);
      expect(h.state.escaped, 'the chained upward travel is the reader\'s').toBe(true);

      h.state.distanceFromBottom = 3;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.state.escaped).toBe(true);
    } finally {
      release();
    }
  });
});

describe('keyboard', () => {
  it.each(['PageUp', 'ArrowUp', 'Home'])('%s escapes', (k) => {
    const h = build();

    key(h.scrollEl, k);

    expect(h.state.escaped).toBe(true);
  });

  it.each(['PageDown', 'ArrowDown', 'End'])('%s records down intent while escaped', (k) => {
    const h = build();
    h.state.escaped = true;

    key(h.scrollEl, k);

    expect(h.intent.debugState().recentDownIntentActive).toBe(true);
  });

  it('ignores unrelated keys', () => {
    const h = build();

    key(h.scrollEl, 'a');

    expect(h.state.escaped).toBe(false);
    expect(h.intent.debugState().recentDownIntentActive).toBe(false);
  });
});

describe('touch', () => {
  it('finger moving down (page scrolls up) escapes', () => {
    const h = build();

    touch(h.scrollEl, 'touchstart', 100);
    touch(h.scrollEl, 'touchmove', 140);

    expect(h.state.escaped).toBe(true);
  });

  it('finger moving up while escaped records down intent', () => {
    const h = build();
    h.state.escaped = true;

    touch(h.scrollEl, 'touchstart', 140);
    touch(h.scrollEl, 'touchmove', 100);

    expect(h.intent.debugState().recentDownIntentActive).toBe(true);
  });

  it('ignores sub-pixel jitter', () => {
    const h = build();

    touch(h.scrollEl, 'touchstart', 100);
    touch(h.scrollEl, 'touchmove', 100.5);

    expect(h.state.escaped).toBe(false);
  });

  it('touchend clears the baseline so the next gesture starts fresh', () => {
    const h = build();

    touch(h.scrollEl, 'touchstart', 100);
    touch(h.scrollEl, 'touchend', 100);
    // Without a baseline this move is ignored rather than read as a 40px drag.
    touch(h.scrollEl, 'touchmove', 140);

    expect(h.state.escaped).toBe(false);
  });

  it('a sideways drag (panning a wide block) does not escape on its vertical jitter', () => {
    const h = build();

    touch(h.child, 'touchstart', 100, 100);
    touch(h.child, 'touchmove', 104, 160);
    touch(h.child, 'touchmove', 107, 220);

    expect(h.state.escaped).toBe(false);
  });

  it('a drag that turns vertical escapes from where it turned', () => {
    const h = build();

    touch(h.child, 'touchstart', 100, 100);
    touch(h.child, 'touchmove', 102, 160);
    expect(h.state.escaped).toBe(false);
    touch(h.child, 'touchmove', 140, 165);

    expect(h.state.escaped).toBe(true);
  });
});

describe('pointer', () => {
  function withScrollbarGutter(h: Harness): void {
    Object.defineProperty(h.scrollEl, 'offsetWidth', { configurable: true, get: () => 110 });
    Object.defineProperty(h.scrollEl, 'clientWidth', { configurable: true, get: () => 100 });
    Object.defineProperty(h.scrollEl, 'getBoundingClientRect', {
      configurable: true,
      value: () => ({ left: 0, right: 110, top: 0, bottom: 500, width: 110, height: 500 }),
    });
  }

  it('middle-click escapes (autoscroll)', () => {
    const h = build();

    pointerDown(h.scrollEl, { button: 1 });

    expect(h.state.escaped).toBe(true);
  });

  it('press in the scrollbar gutter escapes and arms a drag session', () => {
    const h = build();
    withScrollbarGutter(h);

    pointerDown(h.scrollEl, { clientX: 105 });

    expect(h.state.escaped).toBe(true);
    expect(h.intent.debugState().scrollbarDragSessionActive).toBe(true);

    // A document pointerup ends the drag session.
    document.dispatchEvent(new MouseEvent('pointerup', { bubbles: true }));

    expect(h.intent.debugState().scrollbarDragSessionActive).toBe(false);
  });

  it('press in the content area does nothing', () => {
    const h = build();
    withScrollbarGutter(h);

    pointerDown(h.scrollEl, { clientX: 40 });

    expect(h.state.escaped).toBe(false);
    expect(h.intent.debugState().scrollbarDragSessionActive).toBe(false);
  });

  it('press with no scrollbar gutter does nothing', () => {
    const h = build();

    pointerDown(h.scrollEl, { clientX: 105 });

    expect(h.state.escaped).toBe(false);
  });

  it('a scrollbar drag that ends within the landing band of the bottom re-sticks', () => {
    const h = build();
    withScrollbarGutter(h);
    h.state.knownTop = 1400;
    h.scrollEl.scrollTop = 1400;
    pointerDown(h.scrollEl, { clientX: 105 });
    expect(h.state.escaped).toBe(true);

    // The thumb is dragged to the end; the scroller reports a bottom a few
    // pixels short (rounding, a bottom that moved on).
    h.state.distanceFromBottom = AUTO_FOLLOW_BOTTOM_EPSILON_PX - 1;
    h.scrollEl.scrollTop = 1500 - h.state.distanceFromBottom;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.state.escaped).toBe(false);
  });
});

describe('programmatic write tagging', () => {
  it('reads the event position once and shares the tagged observation', () => {
    const h = build();
    let top = 600;
    let reads = 0;
    Object.defineProperty(h.scrollEl, 'scrollTop', {
      configurable: true,
      get: () => {
        reads++;
        return top;
      },
      set: (next: number) => {
        top = next;
      },
    });
    h.recordProgrammaticWrite(top);
    const event = new Event('scroll');

    h.scrollEl.dispatchEvent(event);

    expect(reads).toBe(1);
    expect(observedScrollTopFromEvent(event)).toBe(600);
  });

  it('invalidates programmatic attribution before reader input moves the surface', () => {
    const h = build();
    let top = 600;
    let reads = 0;
    Object.defineProperty(h.scrollEl, 'scrollTop', {
      configurable: true,
      get: () => {
        reads++;
        return top;
      },
      set: (next: number) => {
        top = next;
      },
    });
    h.recordProgrammaticWrite(top);
    wheel(h.scrollEl, { deltaY: 10 });
    top = 640;
    const event = new Event('scroll');

    h.scrollEl.dispatchEvent(event);

    expect(reads).toBe(1);
    expect(observedScrollTopFromEvent(event)).toBe(640);
  });

  it('does not substitute an authored offset for an external scroll that raced its event', () => {
    const h = build();
    let top = 600;
    Object.defineProperty(h.scrollEl, 'scrollTop', {
      configurable: true,
      get: () => top,
      set: (next: number) => {
        top = next;
      },
    });
    h.recordProgrammaticWrite(top);

    top = 240;
    const event = new Event('scroll');
    h.scrollEl.dispatchEvent(event);

    expect(observedScrollTopFromEvent(event)).toBe(240);
    expect(h.onObservedScrollMove).toHaveBeenCalledOnce();
  });

  it('a scroll matching a recorded write is classified as authored, not reader movement', () => {
    const h = build();
    h.recordProgrammaticWrite(600);
    h.scrollEl.scrollTop = 600;

    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).not.toHaveBeenCalled();
  });

  it('a scroll away from the known position is observed as movement', () => {
    const h = build();
    h.scrollEl.scrollTop = 600;

    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).toHaveBeenCalledOnce();
  });

  it('absorbs repeated scroll events at the authored position without interpreting them as moves', () => {
    const h = build();
    h.recordProgrammaticWrite(600);
    h.scrollEl.scrollTop = 600;

    for (let i = 0; i < 6; i += 1) {
      h.scrollEl.dispatchEvent(new Event('scroll'));
    }
    expect(h.onObservedScrollMove).not.toHaveBeenCalled();

    h.scrollEl.scrollTop = 601;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).toHaveBeenCalledOnce();
  });

  it('observes a scroll to a different offset immediately', () => {
    const h = build();
    h.recordProgrammaticWrite(600);
    h.scrollEl.scrollTop = 601;

    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).toHaveBeenCalledOnce();
  });
});

describe('ledger classification in scroll handler', () => {
  it('ignores a descendant scroller\'s event that the capture-phase listener receives', () => {
    const h = build();
    h.scrollEl.scrollTop = 600;
    const nested = document.createElement('div');
    h.child.appendChild(nested);

    nested.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).not.toHaveBeenCalled();
  });

  it('ignores elastic rubber-band events outside content bounds', () => {
    const h = build();
    h.state.elasticNext = true;
    h.scrollEl.scrollTop = -12;

    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).not.toHaveBeenCalled();
  });

  it('does not treat a browser clamp onto a shrunken scroll range as reader movement', () => {
    const h = build();
    h.state.knownTop = 500;
    h.state.distanceFromBottom = 0;
    h.scrollEl.scrollTop = 468;

    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).not.toHaveBeenCalled();
  });

  it('records a gesture that lands at the bottom from above it', () => {
    const h = build();
    h.state.knownTop = 400;
    h.state.distanceFromBottom = 0;
    h.scrollEl.scrollTop = 500;

    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).toHaveBeenCalledOnce();
  });

  it('records a gesture that leaves the bottom for a position short of it', () => {
    const h = build();
    h.state.knownTop = 500;
    h.state.distanceFromBottom = 40;
    h.scrollEl.scrollTop = 460;

    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.onObservedScrollMove).toHaveBeenCalledOnce();
  });
});

describe('scroll event re-stick and down-landing', () => {
  it('re-sticks synchronously when a downward scroll lands at the bottom with live down intent', () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 100;
    // Baseline the re-stick direction check, then arm down intent.
    h.scrollEl.scrollTop = 400;
    h.scrollEl.dispatchEvent(new Event('scroll'));
    wheel(h.scrollEl, { deltaY: 10 });

    h.state.distanceFromBottom = 0;
    h.scrollEl.scrollTop = 500;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.state.escaped).toBe(false);
    expect(h.state.isAtBottom).toBe(true);
  });

  describe('a down gesture whose scroll lands after the down-intent window', () => {
    // A loaded host can deliver the landing scroll event long after the
    // wheel; the window is 250 ms.
    const PAST_WINDOW_MS = 300;
    const pastWindow = () => elapse(PAST_WINDOW_MS);

    // The wheel asks for `deltaY` px; the view sits 100 px above the bottom.
    function wheeledDownWhileEscaped(deltaY = 100): Harness {
      const h = build();
      h.state.escaped = true;
      h.state.distanceFromBottom = 100;
      h.scrollEl.scrollTop = 400;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      wheel(h.scrollEl, { deltaY });
      return h;
    }

    function landAt(h: Harness, distanceFromBottom: number, top = 500): void {
      h.state.distanceFromBottom = distanceFromBottom;
      h.scrollEl.scrollTop = top;
      h.scrollEl.dispatchEvent(new Event('scroll'));
    }

    it('re-sticks when it lands at the bottom', async () => {
      const h = wheeledDownWhileEscaped();
      await pastWindow();
      landAt(h, 0);

      expect(h.state.escaped).toBe(false);
      expect(h.state.isAtBottom).toBe(true);
    });

    it('stays escaped when it lands outside the re-stick epsilon', async () => {
      const h = wheeledDownWhileEscaped();
      await pastWindow();
      landAt(h, AUTO_FOLLOW_BOTTOM_EPSILON_PX + 1, 500 - AUTO_FOLLOW_BOTTOM_EPSILON_PX - 1);

      expect(h.state.escaped).toBe(true);
    });

    it('stays escaped after an upward escape in between', async () => {
      const h = wheeledDownWhileEscaped();
      wheel(h.scrollEl, { deltaY: -10 });
      await pastWindow();
      landAt(h, 0);

      expect(h.state.escaped).toBe(true);
    });

    it('is consumed by a landing short of the bottom that spends it, so a later scroll with no input to the end stays escaped', async () => {
      // Find-in-page, a focus scroll or an anchor moves the view with no
      // input of its own; the earlier gesture already landed.
      const h = wheeledDownWhileEscaped(40);
      landAt(h, 60, 440);
      expect(h.state.escaped).toBe(true);

      await pastWindow();
      landAt(h, 0, 500);

      expect(h.state.escaped).toBe(true);
    });

    it('is not consumed by a scroll the controller wrote', async () => {
      const h = wheeledDownWhileEscaped();
      h.recordProgrammaticWrite(450, 'shift');
      h.scrollEl.scrollTop = 450;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      await pastWindow();
      landAt(h, 0, 500);

      expect(h.state.escaped).toBe(false);
    });

    it('is armed again by a second wheel after its first landing', async () => {
      const h = wheeledDownWhileEscaped(40);
      landAt(h, 60, 440);
      await pastWindow();
      wheel(h.scrollEl, { deltaY: 60 });
      await pastWindow();
      landAt(h, 0, 500);

      expect(h.state.escaped).toBe(false);
    });

    it('stays escaped after the controller placed the view at the bottom and escaped again', async () => {
      const h = wheeledDownWhileEscaped();
      h.intent.clearRecentDownIntent();
      h.intent.setEscapedFromLock(true);
      await pastWindow();
      landAt(h, 0);

      expect(h.state.escaped).toBe(true);
    });

    describe('navigation keys typed into an editable inside the scroller', () => {
      beforeEach(() => setScrollIntentPlatformForTest(false));

      function escapedWith(target: () => HTMLElement): { h: Harness; field: HTMLElement } {
        const h = build();
        h.state.escaped = true;
        h.state.distanceFromBottom = 100;
        h.scrollEl.scrollTop = 400;
        h.scrollEl.dispatchEvent(new Event('scroll'));
        const field = target();
        h.child.append(field.closest('[contenteditable]') ?? field);
        return { h, field };
      }
      function islandButton(): HTMLElement {
        const editor = document.createElement('div');
        editor.setAttribute('contenteditable', 'true');
        const island = document.createElement('div');
        island.setAttribute('contenteditable', 'false');
        const button = document.createElement('button');
        island.append(button);
        editor.append(island);
        return button;
      }
      function editableLine(): HTMLElement {
        const editor = document.createElement('div');
        editor.setAttribute('contenteditable', 'true');
        const line = document.createElement('p');
        editor.append(line);
        return line;
      }
      const input = (type: string, attrs: Record<string, string> = {}) => () => {
        const el = document.createElement('input');
        el.type = type;
        for (const [name, value] of Object.entries(attrs)) el.setAttribute(name, value);
        return el;
      };
      const textarea = (attrs: Record<string, string> = {}) => () => {
        const el = document.createElement('textarea');
        for (const [name, value] of Object.entries(attrs)) el.setAttribute(name, value);
        return el;
      };

      it.each([
        ['End in a textarea', textarea(), 'End'],
        ['PageDown in a textarea', textarea(), 'PageDown'],
        ['ArrowDown in a textarea', textarea(), 'ArrowDown'],
        ['End in a text input', input('text'), 'End'],
        ['End in a number input', input('number'), 'End'],
        ['End in a select', () => document.createElement('select'), 'End'],
        ['End in a line inside a contenteditable', editableLine, 'End'],
      ])('%s arms no landing, so a later scroll with no input to the end stays escaped', async (_name, make, k) => {
        const { h, field } = escapedWith(make);
        key(field, k);
        await pastWindow();
        // A find-in-page or caret scroll reaches the end.
        landAt(h, 0, 500);

        expect(h.state.escaped).toBe(true);
      });

      it.each([
        ['a readonly textarea', textarea({ readonly: '' })],
        ['a disabled textarea', textarea({ disabled: '' })],
        ['a readonly text input', input('text', { readonly: '' })],
        ['a checkbox', input('checkbox')],
        ['a button in a non-editable island of an editor', islandButton],
      ])('End in %s scrolls the log, so its late landing at the bottom re-sticks', async (_name, make) => {
        const { h, field } = escapedWith(make);
        key(field, 'End');
        await pastWindow();
        landAt(h, 0, 500);

        expect(h.state.escaped).toBe(false);
      });

      it.each(['Home', 'PageUp'])('%s in a textarea moves the caret and keeps follow', (k) => {
        const h = build();
        const field = textarea()();
        h.child.append(field);
        key(field, k);

        expect(h.state.escaped).toBe(false);
      });

      // macOS binds these keys to scrolling, in an editor too.
      describe('on macOS', () => {
        beforeEach(() => setScrollIntentPlatformForTest(true));

        /** A textarea that scrolls, `scrollTop` px into its 500 px of content. */
        function scrollingTextarea(scrollTop: number): () => HTMLElement {
          return () => {
            const el = document.createElement('textarea');
            el.style.overflowY = 'auto';
            Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => 100 });
            Object.defineProperty(el, 'scrollHeight', { configurable: true, get: () => 500 });
            el.scrollTop = scrollTop;
            return el;
          };
        }

        function overflowingEditor(): HTMLElement {
          const el = document.createElement('div');
          el.setAttribute('contenteditable', 'true');
          Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => 100 });
          Object.defineProperty(el, 'scrollHeight', { configurable: true, get: () => 500 });
          return el;
        }

        it.each([
          ['End in a textarea', textarea(), 'End'],
          ['PageDown in a textarea', textarea(), 'PageDown'],
          ['End in a text input', input('text'), 'End'],
          ['End in a contenteditable', editableLine, 'End'],
          ['End in a textarea at its own end', scrollingTextarea(400), 'End'],
          ['End in a contenteditable whose content overflows a box that does not scroll', overflowingEditor, 'End'],
        ])('%s scrolls the log, so its late landing at the bottom re-sticks', async (_name, make, k) => {
          const { h, field } = escapedWith(make);
          key(field, k);
          await pastWindow();
          landAt(h, 0, 500);

          expect(h.state.escaped).toBe(false);
        });

        it.each([
          ['ArrowDown', 'ArrowDown', {}],
          ['Shift+End', 'End', { shiftKey: true }],
          ['Option+PageDown', 'PageDown', { altKey: true }],
          ['Command+End', 'End', { metaKey: true }],
        ])('%s in a textarea moves the caret and arms no landing', async (_name, k, modifiers) => {
          const { h, field } = escapedWith(textarea());
          key(field, k, modifiers);
          await pastWindow();
          landAt(h, 0, 500);

          expect(h.state.escaped).toBe(true);
        });

        it('End in a textarea that can still scroll down scrolls the textarea and arms no landing', async () => {
          const { h, field } = escapedWith(scrollingTextarea(100));
          key(field, 'End');
          await pastWindow();
          landAt(h, 0, 500);

          expect(h.state.escaped).toBe(true);
        });

        it.each(['Home', 'PageUp'])('%s in a textarea scrolls the log up and escapes', (k) => {
          const h = build();
          const field = textarea()();
          h.child.append(field);
          key(field, k);

          expect(h.state.escaped).toBe(true);
        });

        it('Home in a textarea that can still scroll up scrolls the textarea and keeps follow', () => {
          const h = build();
          const field = scrollingTextarea(100)();
          h.child.append(field);
          key(field, 'Home');

          expect(h.state.escaped).toBe(false);
        });

        it('ArrowUp in a textarea moves the caret and keeps follow', () => {
          const h = build();
          const field = textarea()();
          h.child.append(field);
          key(field, 'ArrowUp');

          expect(h.state.escaped).toBe(false);
        });
      });
    });

    it('a fractional wheel delta leaves no sub-pixel travel for a later no-input move onto the end', async () => {
      const h = build();
      h.state.escaped = true;
      h.state.distanceFromBottom = 600;
      h.scrollEl.scrollTop = 200;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      wheel(h.scrollEl, { deltaY: 100 });
      // The browser moved 99.33 px (DPR 1.5 rounding), far short of the end.
      landAt(h, 500.67, 299.33);
      await pastWindow();
      // With no input, something moves the view 3 px onto the end.
      landAt(h, 0, 302.33);

      expect(h.state.escaped).toBe(true);
    });

    describe('a smooth-scrolled wheel that lands over several events', () => {
      it('re-sticks when the first late event is mid-animation and the next reaches the end', async () => {
        const h = wheeledDownWhileEscaped();
        await pastWindow();
        // The first event a stalled main thread delivers is mid-animation;
        // the next is the end of the same gesture.
        landAt(h, 40, 460);
        await elapse(16);
        landAt(h, 0, 500);

        expect(h.state.escaped).toBe(false);
      });

      it('is cleared once its events spend the travel short of the bottom', async () => {
        const h = wheeledDownWhileEscaped(60);
        await pastWindow();
        landAt(h, 80, 420);
        landAt(h, 40, 460);
        expect(h.state.escaped).toBe(true);

        // No input: a find-in-page or focus scroll reaches the end.
        landAt(h, 0, 500);
        expect(h.state.escaped).toBe(true);
      });

      it('does not take a jump further than its travel as its landing', async () => {
        const h = build();
        h.state.escaped = true;
        h.state.distanceFromBottom = 1000;
        h.scrollEl.scrollTop = 400;
        h.scrollEl.dispatchEvent(new Event('scroll'));
        wheel(h.scrollEl, { deltaY: 100 });
        await pastWindow();
        // A find-in-page jump lands at the end, far beyond one notch.
        landAt(h, 0, 1400);

        expect(h.state.escaped).toBe(true);
      });

      it('is cleared when its travel is spent exactly', async () => {
        const h = build();
        h.state.escaped = true;
        h.state.distanceFromBottom = 67;
        h.scrollEl.scrollTop = 400;
        h.scrollEl.dispatchEvent(new Event('scroll'));
        wheel(h.scrollEl, { deltaY: 60 });
        await pastWindow();
        landAt(h, 7, 460);
        // A few pixels with no input reach the re-stick epsilon.
        landAt(h, 4, 463);

        expect(h.state.escaped).toBe(true);
      });

      it('is cleared by an upward scroll mid-gesture', async () => {
        const h = wheeledDownWhileEscaped();
        landAt(h, 50, 450);
        landAt(h, 70, 430);
        await pastWindow();
        landAt(h, 0, 500);

        expect(h.state.escaped).toBe(true);
      });

      it('is cleared by a native clamp landing short of where the wheel aimed', async () => {
        const h = wheeledDownWhileEscaped();
        await pastWindow();
        // The range shrank beneath the view: the browser clamps it to the
        // new maximum, below the ledger's knownTop.
        h.state.knownTop = 600;
        landAt(h, 0, 450);
        expect(h.state.escaped).toBe(true);

        landAt(h, 0, 480);
        expect(h.state.escaped).toBe(true);
      });

      it('is extended by a second wheel', async () => {
        const h = wheeledDownWhileEscaped(40);
        landAt(h, 70, 430);
        wheel(h.scrollEl, { deltaY: 60 });
        await pastWindow();
        landAt(h, 0, 500);

        expect(h.state.escaped).toBe(false);
      });

      it('measures a line-mode wheel in lines', async () => {
        const h = build();
        h.state.escaped = true;
        h.state.distanceFromBottom = 48;
        h.scrollEl.scrollTop = 400;
        h.scrollEl.dispatchEvent(new Event('scroll'));
        wheel(h.scrollEl, { deltaY: 3, deltaMode: WheelEvent.DOM_DELTA_LINE });
        await pastWindow();
        landAt(h, 0, 448);

        expect(h.state.escaped).toBe(false);
      });
    });

    describe('an anchoring shift while a landing is pending', () => {
      function shiftBy(h: Harness, px: number, distanceFromBottom: number): void {
        const nextTop = h.scrollEl.scrollTop + px;
        h.recordProgrammaticWrite(nextTop, 'shift');
        h.intent.translateShownEnd(px);
        landAt(h, distanceFromBottom, nextTop);
      }

      it('spends none of the travel, so the later landing at the bottom re-sticks', async () => {
        const h = wheeledDownWhileEscaped();
        // Rows inserted above shift the coordinate frame by the gesture's own size.
        shiftBy(h, 100, 100);
        await pastWindow();
        landAt(h, 0, 600);

        expect(h.state.escaped).toBe(false);
      });

      it('is not the landing when it reaches the bottom itself', async () => {
        const h = wheeledDownWhileEscaped();
        await pastWindow();
        shiftBy(h, 100, 0);

        expect(h.state.escaped).toBe(true);
      });
    });

    describe('End and PageDown carry their travel', () => {
      function keyedDownWhileEscaped(k: string, distanceFromBottom: number): Harness {
        const h = build();
        h.state.escaped = true;
        h.state.distanceFromBottom = distanceFromBottom;
        h.scrollEl.scrollTop = 400;
        h.scrollEl.dispatchEvent(new Event('scroll'));
        key(h.scrollEl, k);
        return h;
      }

      it('a late smooth End re-sticks at its final event', async () => {
        const h = keyedDownWhileEscaped('End', 1000);
        await pastWindow();
        landAt(h, 700, 700);
        landAt(h, 300, 1100);
        landAt(h, 0, 1400);

        expect(h.state.escaped).toBe(false);
      });

      it('a late End landing on the end it aimed at re-sticks though the bottom moved', async () => {
        const h = keyedDownWhileEscaped('End', 1000);
        await pastWindow();
        landAt(h, 700, 700);
        // Rows mounting at the tail moved the bottom 577 px below the end
        // End's scroll was computed for.
        landAt(h, 577, 1400);

        expect(h.state.escaped).toBe(false);
      });

      it('an upward event after End ends it', async () => {
        const h = keyedDownWhileEscaped('End', 1000);
        landAt(h, 700, 700);
        landAt(h, 750, 650);
        await pastWindow();
        landAt(h, 0, 1400);

        expect(h.state.escaped).toBe(true);
      });

      it('a controller write ends an End', async () => {
        const h = keyedDownWhileEscaped('End', 1000);
        h.recordProgrammaticWrite(500, 'place');
        h.scrollEl.scrollTop = 500;
        h.scrollEl.dispatchEvent(new Event('scroll'));
        await pastWindow();
        landAt(h, 0, 1400);

        expect(h.state.escaped).toBe(true);
      });

      it('a PageDown that lands short of the bottom is cleared', async () => {
        // A viewport is 500 px; the browser's page step is shorter.
        const h = keyedDownWhileEscaped('PageDown', 2000);
        await pastWindow();
        landAt(h, 1760, 640);
        landAt(h, 1563, 837);
        // No input: a find-in-page or focus scroll reaches the end.
        landAt(h, 0, 2400);

        expect(h.state.escaped).toBe(true);
      });

      it('a PageDown that reaches the bottom re-sticks', async () => {
        const h = keyedDownWhileEscaped('PageDown', 300);
        await pastWindow();
        landAt(h, 150, 550);
        landAt(h, 0, 700);

        expect(h.state.escaped).toBe(false);
      });
    });

    it('a key gesture is spent by its first scroll event, wherever it lands', async () => {
      const h = build();
      h.state.escaped = true;
      h.state.distanceFromBottom = 100;
      h.scrollEl.scrollTop = 400;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      key(h.scrollEl, 'ArrowDown');
      landAt(h, 60, 440);
      await pastWindow();
      landAt(h, 0, 500);

      expect(h.state.escaped).toBe(true);
    });
  });

  it('does not re-stick without down intent', () => {
    const h = build();
    h.state.escaped = true;
    h.scrollEl.scrollTop = 400;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    h.state.distanceFromBottom = 0;
    h.scrollEl.scrollTop = 500;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.state.escaped).toBe(true);
  });

  it('an ambiguous post-stall shift scroll does not re-stick', () => {
    const h = build();
    h.state.escaped = true;
    h.scrollEl.scrollTop = 400;
    h.scrollEl.dispatchEvent(new Event('scroll'));
    wheel(h.scrollEl, { deltaY: 100 });

    h.state.ambiguousNext = true;
    h.state.distanceFromBottom = 0;
    h.scrollEl.scrollTop = 500;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.state.escaped).toBe(true);
  });
});

describe('gesture sessions, Space/Shift+Space, and readerScrollActive', () => {
  function attachNestedScroller(parent: HTMLElement, initialTop: number) {
    const nested = document.createElement('div');
    const state = { scrollTop: initialTop, scrollHeight: 800, clientHeight: 200 };
    Object.defineProperty(nested, 'scrollTop', {
      configurable: true,
      get: () => state.scrollTop,
      set: (v: number) => { state.scrollTop = v; },
    });
    Object.defineProperty(nested, 'scrollHeight', { configurable: true, get: () => state.scrollHeight });
    Object.defineProperty(nested, 'clientHeight', { configurable: true, get: () => state.clientHeight });
    parent.appendChild(nested);
    const unregister = registerNestedScroller(nested);
    return { nested, state, unregister };
  }

  it('keeps nested ownership when a gesture hits the nested top edge and rubber-bands negative', () => {
    const h = build();
    h.state.knownTop = 1000;
    h.scrollEl.scrollTop = 1000;
    const { nested, state, unregister } = attachNestedScroller(h.child, 120);
    try {
      // Mid-gesture wheel up inside nested box
      wheel(nested, { deltaY: -40 });
      expect(h.state.escaped).toBe(false);
      // Nested hits 0 and rubber-bands negative in WKWebView while outer stays frozen at 1000
      state.scrollTop = 0;
      wheel(nested, { deltaY: -40 });
      expect(h.state.escaped).toBe(false);
      state.scrollTop = -25;
      wheel(nested, { deltaY: -40 });
      expect(h.state.escaped).toBe(false);
      expect(h.onAttributedReaderInput).not.toHaveBeenCalled();
    } finally {
      unregister();
    }
  });

  it('flips nested-owned gesture to outer when outer actually moves (wheel before scroll)', () => {
    const h = build();
    h.state.knownTop = 1000;
    h.scrollEl.scrollTop = 1000;
    const { nested, unregister } = attachNestedScroller(h.child, 20);
    try {
      wheel(nested, { deltaY: -40 });
      expect(h.state.escaped).toBe(false);

      // Browser chained to outer anyway
      h.scrollEl.scrollTop = 960;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.state.escaped).toBe(true);
      expect(h.onAttributedReaderInput).toHaveBeenCalledWith({ source: 'wheel', direction: -1 });
    } finally {
      unregister();
    }
  });

  it('coalesces follow requests and retires them on placement or detach', async () => {
    const h = build();
    h.state.knownTop = 1000;
    function contest(top: number) {
      h.scrollEl.scrollTop = top;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.intent.followBlock()).toBe('pending-travel');
      expect(h.intent.followBlock()).toBe('pending-travel');
    }

    contest(960);
    await elapse(0);
    expect(h.followBottom).toHaveBeenCalledOnce();
    expect(h.intent.followBlock()).toBeNull();

    contest(920);
    h.recordProgrammaticWrite(1000, 'place');
    await elapse(0);
    expect(h.followBottom).toHaveBeenCalledOnce();

    contest(900);
    h.intent.detach();
    h.intent.attach(h.scrollEl);
    expect(h.intent.followBlock()).toBeNull();
    await elapse(0);
    expect(h.followBottom).toHaveBeenCalledOnce();
  });

  it('keeps a chained scroll attributable through a shift and cancels deferred follow on input', async () => {
    const h = build();
    h.state.knownTop = 1000;
    const { nested, unregister } = attachNestedScroller(h.child, 20);
    try {
      h.scrollEl.scrollTop = 960;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.intent.followBlock()).toBe('pending-travel');
      h.intent.noteProgrammaticWrite(980, 'shift');
      h.scrollEl.scrollTop = 980;
      h.state.knownTop = 980;
      wheel(nested, { deltaY: -40 });
      expect(h.state.escaped).toBe(true);
      await elapse(200);
      expect(h.followBottom).not.toHaveBeenCalled();
    } finally {
      unregister();
    }
  });

  it('flips nested-owned gesture to outer regardless of WebKit scroll-before-wheel ordering', () => {
    const h = build();
    h.state.knownTop = 1000;
    h.scrollEl.scrollTop = 1000;
    const { nested, unregister } = attachNestedScroller(h.child, 20);
    try {
      // Outer scroll arrives BEFORE the wheel event over the nested box
      h.scrollEl.scrollTop = 960;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.state.escaped).toBe(false);

      wheel(nested, { deltaY: -40 });
      expect(h.state.escaped).toBe(true);
      expect(h.onAttributedReaderInput).toHaveBeenCalledWith({ source: 'wheel', direction: -1 });
    } finally {
      unregister();
    }
  });

  it('handles Space and Shift+Space on the scroller while ignoring interactive controls and defaultPrevented', () => {
    const h = build();
    const btn = document.createElement('button');
    h.child.appendChild(btn);

    // Space/Shift+Space on a button does not scroll or escape
    key(btn, ' ', { shiftKey: true });
    expect(h.state.escaped).toBe(false);

    // defaultPrevented key does not escape
    const prevented = new KeyboardEvent('keydown', { bubbles: true, cancelable: true, key: ' ', shiftKey: true });
    prevented.preventDefault();
    h.scrollEl.dispatchEvent(prevented);
    expect(h.state.escaped).toBe(false);

    // Shift+Space on the scroller escapes upward
    key(h.scrollEl, ' ', { shiftKey: true });
    expect(h.state.escaped).toBe(true);

    // Space downward arms down-landing with viewport travel and re-sticks at bottom
    h.state.distanceFromBottom = 300;
    h.state.knownTop = 400;
    h.scrollEl.scrollTop = 400;
    key(h.scrollEl, ' ');
    h.state.distanceFromBottom = 0;
    h.scrollEl.scrollTop = 700;
    h.scrollEl.dispatchEvent(new Event('scroll'));
    expect(h.state.escaped).toBe(false);
  });

  it('tracks readerScrollActive and notifies onReaderQuiescent after the idle tail', async () => {
    const h = build();
    expect(h.intent.readerScrollActive()).toBe(false);

    wheel(h.scrollEl, { deltaY: -40 });
    expect(h.intent.readerScrollActive()).toBe(true);
    expect(h.onReaderQuiescent).not.toHaveBeenCalled();

    await elapse(200);
    expect(h.intent.readerScrollActive()).toBe(false);
    expect(h.onReaderQuiescent).toHaveBeenCalledOnce();
  });

  it('keeps nested touch ownership across edge contact without escaping or arming readerScrollActive', () => {
    const h = build();
    h.state.knownTop = 1000;
    h.scrollEl.scrollTop = 1000;
    const { nested, state, unregister } = attachNestedScroller(h.child, 10);
    try {
      // A bare tap does not arm readerScrollActive.
      touch(h.child, 'touchstart', 200);
      expect(h.intent.readerScrollActive()).toBe(false);
      touch(h.child, 'touchend', 200);

      // Continuous vertical drag inside nested clip starting with 10px room.
      touch(nested, 'touchstart', 200);
      touch(nested, 'touchmove', 210); // dy = +10 -> consumed by nested
      expect(h.state.escaped).toBe(false);
      expect(h.intent.readerScrollActive()).toBe(false);

      // Nested hits 0 while outer stays stationary at 1000.
      state.scrollTop = 0;
      touch(nested, 'touchmove', 230); // dy = +20 in same touch session
      expect(h.state.escaped).toBe(false);
      expect(h.onAttributedReaderInput).not.toHaveBeenCalled();
      expect(h.intent.readerScrollActive()).toBe(false);

      touch(nested, 'touchend', 230);
    } finally {
      unregister();
    }
  });

  it('re-sticks on a late exact-budget landing onto shownEnd after streaming moved the bottom', async () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 100;
    h.state.knownTop = 400;
    h.scrollEl.scrollTop = 400;

    // 100px wheel aims at shownEnd = 500.
    wheel(h.scrollEl, { deltaY: 100 });
    await elapse(300); // past the 250ms recent-down-intent window

    // Streaming moved true bottom to 600, while scroll lands at aimed-at 500
    // (spending the exact 100px travel budget).
    h.state.distanceFromBottom = 100;
    h.scrollEl.scrollTop = 500;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    expect(h.state.escaped).toBe(false);
    expect(h.state.isAtBottom).toBe(true);
    expect(h.followBottom).toHaveBeenCalledOnce();
  });

  it('routes selection autoscroll escape through onAttributedReaderInput and readerScrollActive', () => {
    const h = build();
    h.state.knownTop = 400;
    h.scrollEl.scrollTop = 400;

    document.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, buttons: 1, pointerType: 'mouse' }));
    const fakeRange = { commonAncestorContainer: h.scrollEl } as unknown as Range;
    const selSpy = vi.spyOn(window, 'getSelection').mockReturnValue({
      rangeCount: 1,
      getRangeAt: () => fakeRange,
    } as unknown as Selection);
    try {
      h.scrollEl.scrollTop = 320;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.state.escaped).toBe(true);
      expect(h.onAttributedReaderInput).toHaveBeenCalledWith({ source: 'pointer', direction: -1 });
      expect(h.intent.readerScrollActive()).toBe(true);
    } finally {
      selSpy.mockRestore();
      document.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, buttons: 0, pointerType: 'mouse' }));
    }
  });
});

describe('restore consent', () => {
  it('armRestoreSnap escapes defensively and arms consent, in that order', () => {
    const h = build();

    h.intent.armRestoreSnap();

    expect(h.state.escaped).toBe(true);
    expect(h.intent.restoreConsentArmed()).toBe(true);
  });

  it('a user escape invalidates pending consent', () => {
    const h = build();
    h.intent.armRestoreSnap();

    wheel(h.scrollEl, { deltaY: -10 });

    expect(h.intent.restoreConsentArmed()).toBe(false);
  });

  it('a down intent invalidates pending consent', () => {
    const h = build();
    h.intent.armRestoreSnap();

    wheel(h.scrollEl, { deltaY: 10 });

    expect(h.intent.restoreConsentArmed()).toBe(false);
  });

  it('survives detach — attach() detaches up front, and that must not wipe consent', () => {
    const h = build();
    h.intent.armRestoreSnap();

    h.intent.detach();

    expect(h.intent.restoreConsentArmed()).toBe(true);
  });
});

describe('detach', () => {
  it('stops interpreting events', () => {
    const h = build();

    h.intent.detach();
    wheel(h.scrollEl, { deltaY: -10 });

    expect(h.state.escaped).toBe(false);
  });

  it('clears the down-intent window and any drag session', () => {
    const h = build();
    h.state.escaped = true;
    wheel(h.scrollEl, { deltaY: 10 });

    h.intent.detach();

    expect(h.intent.debugState().recentDownIntentActive).toBe(false);
    expect(h.intent.debugState().scrollbarDragSessionActive).toBe(false);
  });
});

describe('listener and timer ownership', () => {
  // The DOM listeners each phase holds, as `target type [passive] [capture]`,
  // read from a spy that trackLiveListeners installed.
  function added(target: EventTarget, name: string): string[] {
    return vi.mocked(target.addEventListener).mock.calls.map(([type, , options]) => {
      const o = typeof options === 'object' ? options : { capture: options };
      return `${name} ${type}${o?.passive ? ' passive' : ''}${o?.capture ? ' capture' : ''}`;
    });
  }

  function withScrollbarGutter(h: Harness): void {
    Object.defineProperty(h.scrollEl, 'offsetWidth', { configurable: true, get: () => 110 });
    Object.defineProperty(h.scrollEl, 'clientWidth', { configurable: true, get: () => 100 });
    Object.defineProperty(h.scrollEl, 'getBoundingClientRect', {
      configurable: true,
      value: () => ({ left: 0, right: 110, top: 0, bottom: 500, width: 110, height: 500 }),
    });
  }

  // The trace's batched file write arms a timer of its own; these tests
  // count the intent's.
  beforeEach(() => {
    setUiRenderTraceEnabled(false);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('attach adds each listener with its options, and detach removes every one', () => {
    const h = build();
    h.intent.detach();
    const tracker = trackLiveListeners(h.scrollEl, document, window);

    h.intent.attach(h.scrollEl);

    expect([...added(h.scrollEl, 'el'), ...added(document, 'document'), ...added(window, 'window')]).toEqual([
      'el wheel passive',
      'el scroll passive capture',
      'el pointerdown passive',
      'el keydown',
      'el touchstart passive',
      'el touchmove passive',
      'el touchend passive',
      'el touchcancel passive',
      'el dragstart capture',
      'document visibilitychange',
    ]);
    expect(tracker.live()).toBe(10);
    h.intent.detach();
    expect(tracker.live()).toBe(0);
    tracker.restore();
  });

  it('attach after detach handles each wheel once', () => {
    const h = build();
    h.intent.detach();
    h.intent.attach(h.scrollEl);

    wheel(h.scrollEl, { deltaY: -10 });

    expect(h.onAttributedReaderInput).toHaveBeenCalledTimes(1);
  });

  it('attaching to another scroller releases the previous one', () => {
    const h = build();
    h.intent.detach();
    const previous = document.createElement('div');
    const tracker = trackLiveListeners(previous, h.scrollEl, document);
    h.intent.attach(previous);

    h.intent.attach(h.scrollEl);

    expect(tracker.live()).toBe(10);
    wheel(previous, { deltaY: -10 });
    expect(h.onAttributedReaderInput).not.toHaveBeenCalled();
    h.intent.detach();
    expect(tracker.live()).toBe(0);
    tracker.restore();
  });

  it.each(['pointerup', 'pointercancel', 'blur', 'failsafe', 'detach'] as const)(
    'a scrollbar drag session holds capture listeners and a failsafe until %s releases them',
    async (end) => {
      const h = build();
      withScrollbarGutter(h);
      const tracker = trackLiveListeners(document, window);

      pointerDown(h.scrollEl, { clientX: 105 });

      expect([...added(document, 'document'), ...added(window, 'window')]).toEqual([
        'document pointerup capture',
        'document pointercancel capture',
        'window blur capture',
      ]);
      expect(h.intent.debugState().scrollbarDragSessionActive).toBe(true);
      if (end === 'pointerup' || end === 'pointercancel') document.dispatchEvent(new Event(end));
      else if (end === 'blur') window.dispatchEvent(new Event('blur'));
      else if (end === 'failsafe') await elapse(SCROLLBAR_DRAG_SESSION_FAILSAFE_MS);
      else h.intent.detach();

      expect(h.intent.debugState().scrollbarDragSessionActive).toBe(false);
      expect(tracker.live()).toBe(0);
      if (end === 'detach') expect(vi.getTimerCount()).toBe(0);
      tracker.restore();
    },
  );

  it('the failsafe does not end a session that started after it was armed', async () => {
    const h = build();
    withScrollbarGutter(h);
    pointerDown(h.scrollEl, { clientX: 105 });
    await elapse(SCROLLBAR_DRAG_SESSION_FAILSAFE_MS - 1);
    document.dispatchEvent(new Event('pointerup'));
    pointerDown(h.scrollEl, { clientX: 105 });

    await elapse(SCROLLBAR_DRAG_SESSION_FAILSAFE_MS - 1);

    expect(h.intent.debugState().scrollbarDragSessionActive).toBe(true);
  });

  it('detach leaves no timer armed', async () => {
    const h = build();
    h.state.escaped = true;
    withScrollbarGutter(h);
    wheel(h.scrollEl, { deltaY: 10 });
    h.intent.noteOverlayScrollbarMove(4);
    pointerDown(h.scrollEl, { clientX: 105 });
    expect(vi.getTimerCount()).toBeGreaterThan(0);

    h.intent.detach();

    expect(vi.getTimerCount()).toBe(0);
  });

  // Each test starts from the store's reset, which releases the listeners
  // and the install latch together, so this also proves the reset runs.
  it('the first intent installs the page selection listeners, once', () => {
    const tracker = trackLiveListeners(document, window);

    const h = build();
    createScrollIntent(h.deps);

    expect([...added(document, 'document'), ...added(window, 'window')].filter((l) => !l.includes('visibilitychange'))).toEqual([
      'document pointerdown capture',
      'document pointermove capture',
      'document pointerup capture',
      'document pointercancel capture',
      'document dragstart capture',
      'window blur',
    ]);
    h.intent.detach();
    expect(tracker.live()).toBe(6);
    tracker.restore();
  });

  it('overlay scrollbar hooks still settle the reader after the idle tail while detached', async () => {
    const h = build();
    h.intent.detach();
    h.onReaderQuiescent.mockClear();

    h.intent.noteOverlayScrollbarStart();
    h.intent.noteOverlayScrollbarMove(-5);
    h.intent.noteOverlayScrollbarEnd(false);
    expect(h.onReaderQuiescent).not.toHaveBeenCalled();
    await elapse(READER_SCROLL_IDLE_MS);

    expect(h.onReaderQuiescent).toHaveBeenCalledTimes(1);
  });
});

describe('selection tracking: primary button state', () => {
  // `isSelectingInside` needs a held primary button AND a selection whose
  // range shares ancestry with the scroller. The selection half is stubbed;
  // these pin the button half, which is READ from `event.buttons` on pointer
  // events rather than latched from mousedown/mouseup. The latch stuck on a
  // native drag-and-drop (mousedown, then no mouseup or click) and paused
  // every spring until the next click (bug-report-20260903T221457Z).
  const pointer = (type: string, init: PointerEventInit) =>
    document.dispatchEvent(new PointerEvent(type, { bubbles: true, pointerType: 'mouse', ...init }));

  function stubSelectionInside(scrollEl: HTMLElement): void {
    const range = { commonAncestorContainer: scrollEl } as unknown as Range;
    vi.spyOn(window, 'getSelection').mockReturnValue({
      rangeCount: 1,
      getRangeAt: () => range,
    } as unknown as Selection);
  }

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('a held primary button with a selection crossing the scroller is selecting', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);

    pointer('pointerdown', { buttons: 1 });

    expect(isSelectingInside(h.scrollEl)).toBe(true);
  });

  it('no button held is never selecting, whatever the selection says', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);

    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });

  it('a release clears it', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);
    pointer('pointerdown', { buttons: 1 });

    pointer('pointerup', { buttons: 0 });

    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });

  it('a native drag starting clears it, because no release will follow', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);
    pointer('pointerdown', { buttons: 1 });

    document.dispatchEvent(new Event('dragstart', { bubbles: true }));

    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });

  it('a pointer move reporting the button up clears it (a release that never arrived)', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);
    pointer('pointerdown', { buttons: 1 });

    pointer('pointermove', { buttons: 0 });

    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });

  // A drag starting inside the scroller from anything but an explicit
  // draggable is vetoed: selected timeline text has no drop target in the
  // app, and picking it up handed the browser process a drag session the
  // page could not end. The veto keeps the button held for selection.
  describe('dragstart inside the scroller', () => {
    // happy-dom's DragEvent carries no button bitmask; a real one is a
    // MouseEvent, and that is the shape the handler reads.
    const dragstart = (target: Element, init: MouseEventInit = {}) => {
      const e = new MouseEvent('dragstart', { bubbles: true, cancelable: true, buttons: 1, ...init });
      target.dispatchEvent(e);
      return e;
    };

    it('from timeline content is canceled and leaves the button held', () => {
      const h = build();
      stubSelectionInside(h.scrollEl);
      pointer('pointerdown', { buttons: 1 });

      const e = dragstart(h.child);

      expect(e.defaultPrevented).toBe(true);
      expect(isSelectingInside(h.scrollEl)).toBe(true);
    });

    it('from an explicit draggable inside the scroller is left alone', () => {
      const h = build();
      stubSelectionInside(h.scrollEl);
      pointer('pointerdown', { buttons: 1 });
      const handle = document.createElement('div');
      handle.setAttribute('draggable', 'true');
      const grip = document.createElement('span');
      handle.append(grip);
      h.scrollEl.append(handle);

      const e = dragstart(grip);

      expect(e.defaultPrevented).toBe(false);
      expect(isSelectingInside(h.scrollEl)).toBe(false);
    });

    it('outside the scroller is left alone', () => {
      build();
      const outside = document.createElement('div');
      document.body.append(outside);
      try {
        const e = dragstart(outside);
        expect(e.defaultPrevented).toBe(false);
      } finally {
        outside.remove();
      }
    });

    it('is released with detach', () => {
      const h = build();
      h.intent.detach();

      const e = dragstart(h.child);

      expect(e.defaultPrevented).toBe(false);
    });
  });

  it('a pointer move reporting the button still down keeps it', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);
    pointer('pointerdown', { buttons: 1 });

    pointer('pointermove', { buttons: 1 });

    expect(isSelectingInside(h.scrollEl)).toBe(true);
  });

  it('a pointer cancel clears it', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);
    pointer('pointerdown', { buttons: 1 });

    pointer('pointercancel', { buttons: 0 });

    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });

  it('the window losing focus clears it', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);
    pointer('pointerdown', { buttons: 1 });

    window.dispatchEvent(new Event('blur'));

    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });

  it('a secondary or middle button is not a selection drag', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);

    pointer('pointerdown', { buttons: 2 });
    expect(isSelectingInside(h.scrollEl)).toBe(false);
    pointer('pointerdown', { buttons: 4 });
    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });

  it('a finger on the timeline is not a selection drag', () => {
    const h = build();
    stubSelectionInside(h.scrollEl);

    pointer('pointerdown', { buttons: 1, pointerType: 'touch' });

    expect(isSelectingInside(h.scrollEl)).toBe(false);
  });
});

describe('nested wheel peek does not swallow subsequent scroll event', () => {
  it('detects outer movement during nested wheel via peekScrollTop without mutating knownTop', () => {
    const h = build();
    h.state.knownTop = 500;
    h.scrollEl.scrollTop = 500;
    const nested = document.createElement('div');
    Object.defineProperty(nested, 'scrollHeight', { configurable: true, value: 400 });
    Object.defineProperty(nested, 'clientHeight', { configurable: true, value: 100 });
    nested.scrollTop = 50;
    h.scrollEl.appendChild(nested);
    const unregister = registerNestedScroller(nested);
    try {
      // Outer scroller moved upward before its scroll event dispatched.
      h.scrollEl.scrollTop = 440;
      wheel(nested, { deltaY: -40 });

      // Wheel escaped via correlated outer move, but did NOT mutate ledger knownTop.
      expect(h.state.escaped).toBe(true);
      expect(h.state.knownTop).toBe(500);
      expect(h.onObservedScrollMove).not.toHaveBeenCalled();

      // When the real scroll event arrives, handleScroll still sees the -60px move.
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.state.knownTop).toBe(440);
      expect(h.onObservedScrollMove).toHaveBeenCalledTimes(1);
    } finally {
      unregister();
    }
  });
});

describe('re-stick requires arrival, not proximity', () => {
  // Pinned at the bottom of a 2000px scroller with a 500px viewport.
  function pinnedAtBottom(): Harness {
    const h = build();
    h.state.distanceFromBottom = 0;
    h.state.knownTop = 1500;
    h.scrollEl.scrollTop = 1500;
    return h;
  }

  function scrollTo(h: Harness, top: number): void {
    h.state.distanceFromBottom = 1500 - top;
    h.scrollEl.scrollTop = top;
    h.scrollEl.dispatchEvent(new Event('scroll'));
  }

  it('a slight trackpad scroll up from the bottom stays escaped through a same-frame pre-commit rebound', () => {
    const h = pinnedAtBottom();
    // Upward wheel fires while main-thread scrollTop still reads maxScroll.
    wheel(h.scrollEl, { deltaY: -3 });
    expect(h.state.escaped).toBe(true);
    // Micro-rebound arrives before the queued upward scroll event commits.
    wheel(h.scrollEl, { deltaY: 1 });
    expect(h.state.escaped, 'pre-commit micro-rebound must not take immediate clamped re-stick').toBe(true);
    // The coalesced upward scroll event then lands short of the clamp.
    scrollTo(h, 1498);
    expect(h.state.escaped).toBe(true);
    expect(h.state.isAtBottom).toBe(false);
  });

  it('a deliberate downward wheel larger than an uncommitted upward wheel still re-sticks while clamped', () => {
    const h = pinnedAtBottom();
    wheel(h.scrollEl, { deltaY: -3 });
    expect(h.state.escaped).toBe(true);
    wheel(h.scrollEl, { deltaY: 10 });
    expect(h.state.escaped).toBe(false);
    expect(h.state.isAtBottom).toBe(true);
  });

  it('a slight trackpad scroll up from the bottom stays escaped through a one-pixel rebound', () => {
    const h = pinnedAtBottom();
    wheel(h.scrollEl, { deltaY: -3 });
    scrollTo(h, 1497);
    expect(h.state.escaped).toBe(true);

    // The finger lifts: one +1 delta, then its scroll event.
    wheel(h.scrollEl, { deltaY: 1 });
    expect(h.state.escaped, 'a down input short of the clamp is not a return').toBe(true);
    scrollTo(h, 1498);
    expect(h.state.escaped, 'a landing short of the clamp is not a return').toBe(true);
    expect(h.state.isAtBottom).toBe(false);
  });

  it('a rebound that lands inside the landing band from just outside it stays escaped', () => {
    const h = pinnedAtBottom();
    wheel(h.scrollEl, { deltaY: -6 });
    scrollTo(h, 1494);

    wheel(h.scrollEl, { deltaY: 2 });
    scrollTo(h, 1496);

    expect(h.state.distanceFromBottom).toBeLessThanOrEqual(AUTO_FOLLOW_BOTTOM_EPSILON_PX);
    expect(h.state.escaped, 'travel that could not reach the bottom is not a return').toBe(true);
  });

  it('a down gesture that starts inside the landing band re-sticks once it reaches the clamp', () => {
    const h = pinnedAtBottom();
    wheel(h.scrollEl, { deltaY: -3 });
    scrollTo(h, 1497);

    wheel(h.scrollEl, { deltaY: 5 });
    scrollTo(h, 1500);

    expect(h.state.escaped).toBe(false);
    expect(h.state.isAtBottom).toBe(true);
  });

  it('a down input while already clamped at the bottom re-sticks with no scroll event', () => {
    const h = pinnedAtBottom();
    wheel(h.scrollEl, { deltaY: -3 });
    scrollTo(h, 1497);
    scrollTo(h, 1500);
    expect(h.state.escaped).toBe(true);

    wheel(h.scrollEl, { deltaY: 10 });

    expect(h.state.escaped).toBe(false);
  });

  it('a down gesture from outside the band keeps the landing tolerance for rounding and a moving bottom', () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 100;
    h.state.knownTop = 1400;
    h.scrollEl.scrollTop = 1400;
    wheel(h.scrollEl, { deltaY: 100 });

    scrollTo(h, 1500 - (AUTO_FOLLOW_BOTTOM_EPSILON_PX - 1));

    expect(h.state.escaped).toBe(false);
  });

  it('a small nudge after an earlier long gesture has ended must reach the clamp', async () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 100;
    h.state.knownTop = 1400;
    h.scrollEl.scrollTop = 1400;
    wheel(h.scrollEl, { deltaY: 94 });
    scrollTo(h, 1494);
    expect(h.state.escaped, 'stopping short of the band is not a return').toBe(true);
    await elapse(300); // past the 250ms recent-down-intent window

    wheel(h.scrollEl, { deltaY: 2 });
    scrollTo(h, 1496);

    expect(h.state.escaped, 'the ended gesture lends no travel to the next').toBe(true);
  });

  it('a landing delivered after the down window keeps the tolerance its gesture asked for', async () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 10;
    h.state.knownTop = 1490;
    h.scrollEl.scrollTop = 1490;
    wheel(h.scrollEl, { deltaY: 8 });
    await elapse(300); // past the 250ms recent-down-intent window

    // The scroll spends the whole budget, which ends the gesture's aim.
    scrollTo(h, 1498);

    expect(h.state.escaped).toBe(false);
  });

  it('a touch reversal of a pixel and a half is not a return, however far a fling could carry', () => {
    const h = pinnedAtBottom();
    touch(h.child, 'touchstart', 100);
    touch(h.child, 'touchmove', 104);
    scrollTo(h, 1496);
    expect(h.state.escaped).toBe(true);

    // The finger lifts with a small reversal; the scroller lands nearby.
    touch(h.child, 'touchmove', 102.5);
    scrollTo(h, 1497);

    expect(h.state.distanceFromBottom).toBeLessThanOrEqual(AUTO_FOLLOW_BOTTOM_EPSILON_PX);
    expect(h.state.escaped).toBe(true);
  });

  it('a touch drag that asks for more than the band may land within it', () => {
    const h = build();
    h.state.escaped = true;
    h.state.distanceFromBottom = 100;
    h.state.knownTop = 1400;
    h.scrollEl.scrollTop = 1400;
    touch(h.child, 'touchstart', 300);
    touch(h.child, 'touchmove', 270);

    scrollTo(h, 1500 - (AUTO_FOLLOW_BOTTOM_EPSILON_PX - 1));

    expect(h.state.escaped).toBe(false);
  });
});

describe('touch drag accumulation', () => {
  it('a slow drag of sub-pixel steps escapes once its travel adds up', () => {
    const h = build();
    touch(h.scrollEl, 'touchstart', 100);
    for (let i = 1; i <= 20; i++) touch(h.scrollEl, 'touchmove', 100 + i * 0.5);

    expect(h.state.escaped).toBe(true);
  });

  it('a slow upward drag while escaped records down intent', () => {
    const h = build();
    h.state.escaped = true;
    touch(h.scrollEl, 'touchstart', 100);
    for (let i = 1; i <= 20; i++) touch(h.scrollEl, 'touchmove', 100 - i * 0.5);

    expect(h.intent.debugState().recentDownIntentActive).toBe(true);
  });

  it('touchend settles an upward nested touch drag whose outer move already landed without wedging touchActive', async () => {
    const h = build();
    h.state.knownTop = 500;
    h.scrollEl.scrollTop = 500;
    const nested = document.createElement('div');
    Object.defineProperty(nested, 'scrollHeight', { configurable: true, value: 400 });
    Object.defineProperty(nested, 'clientHeight', { configurable: true, value: 100 });
    nested.scrollTop = 50;
    h.scrollEl.appendChild(nested);
    const unregister = registerNestedScroller(nested);
    try {
      touch(nested, 'touchstart', 100);
      touch(nested, 'touchmove', 120);
      expect(h.state.escaped).toBe(false);

      // Outer scroller moved upward before touchend, without its scroll event firing yet.
      h.scrollEl.scrollTop = 460;
      touch(nested, 'touchend', 120);
      expect(h.state.escaped, 'touchend settles correlated upward outer move').toBe(true);

      await elapse(250);
      expect(h.intent.readerScrollActive(), 'touchend must not leave touchActive wedged').toBe(false);
    } finally {
      unregister();
    }
  });

  it('a queued chained outer scroll arriving right after touchend transfers a nested touch session and escapes', async () => {
    const h = build();
    h.state.knownTop = 500;
    h.scrollEl.scrollTop = 500;
    const nested = document.createElement('div');
    Object.defineProperty(nested, 'scrollHeight', { configurable: true, value: 400 });
    Object.defineProperty(nested, 'clientHeight', { configurable: true, value: 100 });
    nested.scrollTop = 50;
    h.scrollEl.appendChild(nested);
    const unregister = registerNestedScroller(nested);
    try {
      touch(nested, 'touchstart', 100);
      touch(nested, 'touchmove', 120);
      touch(nested, 'touchend', 120);
      expect(h.state.escaped).toBe(false);

      // Queued chained outer scroll arrives right after touchend.
      h.scrollEl.scrollTop = 460;
      h.scrollEl.dispatchEvent(new Event('scroll'));
      expect(h.state.escaped, 'post-touchend chained outer scroll escapes').toBe(true);

      await elapse(250);
      expect(h.intent.readerScrollActive(), 'post-touchend takeover must not re-latch touchActive').toBe(false);
    } finally {
      unregister();
    }
  });

  it('non-scrollable viewport never escapes on touch, keyboard, wheel, or pointer input', () => {
    const h = build();
    Object.defineProperty(h.scrollEl, 'scrollHeight', { configurable: true, value: 500 });
    Object.defineProperty(h.scrollEl, 'clientHeight', { configurable: true, value: 500 });
    h.state.distanceFromBottom = 0;

    // Wheel up
    wheel(h.child, { deltaY: -40 });
    expect(h.state.escaped, 'wheel up on short viewport must not escape').toBe(false);
    expect(h.onAttributedReaderInput).toHaveBeenLastCalledWith({ source: 'wheel', direction: -1 });

    // Touch drag down (scrolls content up)
    touch(h.child, 'touchstart', 100);
    touch(h.child, 'touchmove', 140);
    touch(h.child, 'touchend', 140);
    expect(h.state.escaped, 'touch drag on short viewport must not escape').toBe(false);
    expect(h.onAttributedReaderInput).toHaveBeenLastCalledWith({ source: 'touch', direction: -1 });

    // Keyboard upward navigation
    for (const k of ['ArrowUp', 'PageUp', 'Home']) {
      key(h.scrollEl, k);
      expect(h.state.escaped, `${k} on short viewport must not escape`).toBe(false);
      expect(h.onAttributedReaderInput).toHaveBeenLastCalledWith({ source: 'key', direction: -1 });
    }
    h.scrollEl.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', shiftKey: true, bubbles: true }));
    expect(h.state.escaped, 'Shift+Space on short viewport must not escape').toBe(false);
    expect(h.onAttributedReaderInput).toHaveBeenLastCalledWith({ source: 'key', direction: -1 });

    // Pointer middle-click / scrollbar gutter
    h.scrollEl.dispatchEvent(new MouseEvent('pointerdown', { button: 1, bubbles: true }));
    expect(h.state.escaped, 'pointerdown on short viewport must not escape').toBe(false);
  });

  it('nested touch on a non-scrollable outer viewport does not escape even on touchend', () => {
    const h = build();
    Object.defineProperty(h.scrollEl, 'scrollHeight', { configurable: true, value: 500 });
    Object.defineProperty(h.scrollEl, 'clientHeight', { configurable: true, value: 500 });
    h.state.knownTop = 0;
    const nested = document.createElement('div');
    Object.defineProperty(nested, 'scrollHeight', { configurable: true, value: 400 });
    Object.defineProperty(nested, 'clientHeight', { configurable: true, value: 100 });
    nested.scrollTop = 50;
    h.scrollEl.appendChild(nested);
    const unregister = registerNestedScroller(nested);
    try {
      touch(nested, 'touchstart', 100);
      touch(nested, 'touchmove', 130);
      touch(nested, 'touchend', 130);
      expect(h.state.escaped).toBe(false);
    } finally {
      unregister();
    }
  });

  it('already-escaped upward wheel and touch skip live distanceFromBottom reads and protect shrink-clamp rebounds', () => {
    const h = build();
    h.state.knownTop = 200;
    h.scrollEl.scrollTop = 200;
    h.state.escaped = true;
    h.state.distanceFromBottom = 300;
    const distSpy = vi.spyOn(h.deps, 'distanceFromBottom');

    wheel(h.child, { deltaY: -30 });
    wheel(h.child, { deltaY: -30 });
    touch(h.child, 'touchstart', 100);
    touch(h.child, 'touchmove', 130);
    touch(h.child, 'touchmove', 160);
    touch(h.child, 'touchend', 160);
    expect(distSpy).not.toHaveBeenCalled();

    // Commit a scroll away from bottom (clearing prior debt), then shrink live
    // range to clamp at bottom BEFORE dispatching -3 with scroll held, then +1:
    // the unconditional upward debt must still block premature clamped re-stick.
    h.scrollEl.scrollTop = 180;
    h.scrollEl.dispatchEvent(new Event('scroll'));
    h.state.distanceFromBottom = 0;
    distSpy.mockClear();
    wheel(h.child, { deltaY: -3 });
    expect(distSpy).not.toHaveBeenCalled();
    wheel(h.child, { deltaY: 1 });
    expect(h.state.escaped, 'uncommitted upward travel guards shrink-clamp rebound').toBe(true);
  });
});
