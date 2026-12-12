import { describe, expect, it, vi } from 'vitest';
import { createScrollLedger as createLedger, readbackEpsilon } from './ledger';
import { sampleScrollPosition } from './position';
import { SpringMotion } from './motion';
import { createWriteChokepoint } from './chokepoint';
import { ScrollGrid } from './grid';

const UNIT_GRID = new ScrollGrid(1);

function sample(position: number) {
  return sampleScrollPosition(position, 0, position, UNIT_GRID);
}

function createScrollLedger(options: { cacheBottomTarget?: boolean } = {}) {
  return createLedger({ scrollGrid: () => UNIT_GRID, ...options });
}

function makeScroller(initial: {
  scrollHeight: number;
  clientHeight: number;
  scrollTop: number;
  quantize?: boolean;
}) {
  const el = document.createElement('div');
  const state = {
    scrollHeight: initial.scrollHeight,
    clientHeight: initial.clientHeight,
    scrollTop: initial.scrollTop,
    heightReads: 0,
    clientReads: 0,
  };
  Object.defineProperty(el, 'scrollHeight', {
    configurable: true,
    get: () => {
      state.heightReads += 1;
      return state.scrollHeight;
    },
  });
  Object.defineProperty(el, 'clientHeight', {
    configurable: true,
    get: () => {
      state.clientReads += 1;
      return state.clientHeight;
    },
  });
  Object.defineProperty(el, 'scrollTop', {
    configurable: true,
    get: () => state.scrollTop,
    set: (v: number) => {
      const clamped = Math.max(0, Math.min(v, state.scrollHeight - state.clientHeight));
      state.scrollTop = initial.quantize ? Math.round(clamped) : clamped;
    },
  });
  Object.defineProperty(el, 'scrollBy', {
    configurable: true,
    value: (arg: ScrollToOptions | number, y?: number) => {
      const top = typeof arg === 'number' ? (y ?? 0) : (arg?.top ?? 0);
      el.scrollTop = el.scrollTop + top;
    },
  });
  return { el, state };
}

describe('createScrollLedger', () => {
  it('decodes the real macOS WKWebView post-stall scrollBy(+1500) trace without false jumps', () => {
    // Replays the exact empirical WKWebView ScrollingTree trace:
    //   1. scrollBy(+1500) from 19435 -> sync readback 20935 (unackedShift = +1500)
    //   2. Pre-commit ScrollingTree event arrives at 19350 (-85 px reader motion)
    //   3. Pre-commit ScrollingTree event arrives at 19000 (-350 px reader motion)
    //   4. Post-commit ScrollingTree event arrives at 20445 (19000 + 1500 - 55)
    const { el, state } = makeScroller({ scrollHeight: 30000, clientHeight: 600, scrollTop: 19435 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(19435);

    const write = ledger.writeShift(el, 1500);
    expect(write.after).toBe(20935);
    expect(ledger.knownTop()).toBe(20935);
    expect(ledger.unackedShift()).toBe(1500);

    // Pre-commit event 1: raw 19350 (before +1500 committed)
    state.scrollTop = 19350;
    const obs1 = ledger.observe(19350, el, UNIT_GRID);
    expect(obs1.kind).toBe('moved');
    if (obs1.kind === 'moved') {
      expect(obs1.delta).toBe(-85);
      expect(obs1.top).toBe(20850);
      // Upward at every commit boundary of the pending +1500: the direction is proven.
      expect(obs1.ambiguousShift).toBe(false);
    }

    // Pre-commit event 2: raw 19000 (still before +1500 committed)
    state.scrollTop = 19000;
    const obs2 = ledger.observe(19000, el, UNIT_GRID);
    expect(obs2.kind).toBe('moved');
    if (obs2.kind === 'moved') {
      expect(obs2.delta).toBe(-350);
      expect(obs2.top).toBe(20500);
      expect(obs2.ambiguousShift).toBe(false);
    }

    // Post-commit event: raw 20445 (+1500 committed + -55 px reader motion)
    state.scrollTop = 20445;
    const obs3 = ledger.observe(20445, el, UNIT_GRID);
    expect(obs3.kind).toBe('moved');
    if (obs3.kind === 'moved') {
      expect(obs3.delta).toBe(-55);
      expect(obs3.top).toBe(20445);
      expect(obs3.ambiguousShift).toBe(true);
    }
    expect(ledger.unackedShift()).toBe(0);
    expect(ledger.knownTop()).toBe(20445);
    expect(ledger.clampSeq()).toBe(0);
  });

  it('acknowledges partial multi-shift commits without rewinding knownTop or clearing the pending tail', () => {
    const { el, state } = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(1000);

    ledger.writeShift(el, 120);
    ledger.writeShift(el, 80);
    expect(ledger.knownTop()).toBe(1200);
    expect(ledger.unackedShift()).toBe(200);

    // First shift (+120) commits while +80 is still pending: liveTopForMutation and observe
    // must both resolve 1120 to committed coordinate 1200, and keep +80 pending.
    state.scrollTop = 1120;
    expect(ledger.liveTopForMutation(el)).toBe(1200);
    const first = ledger.observe(1120, el, UNIT_GRID);
    expect(first.kind).toBe('authored');
    expect(ledger.knownTop()).toBe(1200);
    expect(ledger.unackedShift()).toBe(80);
    expect(ledger.liveTopForMutation(el)).toBe(1200);

    // Second shift (+80) commits at 1200: exact authored match, retires remaining +80.
    state.scrollTop = 1200;
    const second = ledger.observe(1200, el, UNIT_GRID);
    expect(second.kind).toBe('authored');
    expect(ledger.knownTop()).toBe(1200);
    expect(ledger.unackedShift()).toBe(0);
  });

  it('retains the pending tail when a partial multi-shift commit coalesces with small compositor travel', () => {
    const { el, state } = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(1000);

    ledger.writeShift(el, 120);
    ledger.writeShift(el, 80);

    // First shift (+120) commits coalesced with -2px upward travel -> 1118.
    // Both liveTopForMutation and observe resolve to 1198 while retaining the +80 tail.
    state.scrollTop = 1118;
    expect(ledger.liveTopForMutation(el)).toBe(1198);
    const first = ledger.observe(1118, el, UNIT_GRID);
    expect(first.kind).toBe('moved');
    if (first.kind === 'moved') {
      expect(first.delta).toBe(-2);
      expect(first.top).toBe(1198);
      expect(first.ambiguousShift).toBe(true);
    }
    expect(ledger.unackedShift()).toBe(80);
    expect(ledger.liveTopForMutation(el)).toBe(1198);

    // Remaining +80 shift commits at 1198: exact authored match (never +80 reader travel).
    state.scrollTop = 1198;
    const second = ledger.observe(1198, el, UNIT_GRID);
    expect(second.kind).toBe('authored');
    expect(ledger.knownTop()).toBe(1198);
    expect(ledger.unackedShift()).toBe(0);
  });

  it('decodes opposing-sign zero-net pending shifts (-120 then +120) including old-coordinate duplicates', () => {
    const { el, state } = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(1000);

    ledger.writeShift(el, -120);
    ledger.writeShift(el, 120);
    expect(ledger.knownTop()).toBe(1000);
    expect(ledger.unackedShift()).toBe(0);

    // Pre-commit duplicate at 1000 must NOT clear the pending opposing pair.
    state.scrollTop = 1000;
    expect(ledger.observe(1000, el, UNIT_GRID).kind).toBe('authored');

    // First shift (-120) commits at 880: both liveTopForMutation and observe resolve to 1000
    // and retain the pending +120 tail.
    state.scrollTop = 880;
    expect(ledger.liveTopForMutation(el)).toBe(1000);
    const first = ledger.observe(880, el, UNIT_GRID);
    expect(first.kind).toBe('authored');
    expect(ledger.knownTop()).toBe(1000);
    expect(ledger.unackedShift()).toBe(120);
    expect(ledger.liveTopForMutation(el)).toBe(1000);

    // Second shift (+120) commits at 1000: retires remaining +120 as authored.
    state.scrollTop = 1000;
    const second = ledger.observe(1000, el, UNIT_GRID);
    expect(second.kind).toBe('authored');
    expect(ledger.knownTop()).toBe(1000);
    expect(ledger.unackedShift()).toBe(0);
  });

  it('reconciles a real shrink clamp during an unacked shift without losing clampSeq or mark total', () => {
    const { el, state } = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 980 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(980);

    // Coordinate shift +20 moves 980 -> 1000 (unackedShift = +20).
    ledger.writeShift(el, 20);
    expect(ledger.knownTop()).toBe(1000);
    expect(ledger.unackedShift()).toBe(20);

    // Queue a -20 compensation (capture mark before shrink), then real maxScroll shrinks 1000 -> 990.
    const mark = ledger.captureShiftMark();
    state.scrollHeight = 1590;
    state.scrollTop = 990;
    const clampObs = ledger.observe(990, el, UNIT_GRID);
    expect(clampObs.kind).toBe('clamp');
    expect(ledger.clampSeq()).toBe(1);
    expect(ledger.knownTop()).toBe(990);
    expect(ledger.unackedShift()).toBe(0);

    // Reader coasts upward 990 -> 980 before the -20 compensation runs: only -10 remains -> 970.
    state.scrollTop = 980;
    expect(ledger.observe(980, el, UNIT_GRID).kind).toBe('moved');
    const result = ledger.writeShift(el, -20, 1000, { clampMark: mark });
    expect(result.clampedByBrowser).toBe(-10);
    expect(result.sentDelta).toBe(-10);
    expect(result.after).toBe(970);
  });

  it('only sets initialized on the first observation from null, not on pre-commit duplicates', () => {
    const { el, state } = makeScroller({ scrollHeight: 30000, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    const first = ledger.observe(1000, el, UNIT_GRID);
    expect(first.kind).toBe('authored');
    if (first.kind === 'authored') expect(first.initialized).toBe(true);

    ledger.writeShift(el, 1500);
    state.scrollTop = 1000;
    const dup = ledger.observe(1000, el, UNIT_GRID);
    expect(dup.kind).toBe('authored');
    if (dup.kind === 'authored') expect(dup.initialized).toBeUndefined();
  });

  it('deducts a witnessed shrink clamp after captureShiftMark even when upward motion lands before negative writeShift', () => {
    const { el, state } = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 1000);
    const mark = ledger.captureShiftMark();

    // Range shrinks maxScroll 1000 -> 950; browser clamps scrollTop to 950 and observe witnesses it.
    state.scrollHeight = 1550;
    state.scrollTop = 950;
    const clampObs = ledger.observe(950, el, UNIT_GRID);
    expect(clampObs.kind).toBe('clamp');
    expect(ledger.clampSeq()).toBe(1);

    // Reader coasts upward 950 -> 940 before the -100 compensation delivers.
    state.scrollTop = 940;
    const moveObs = ledger.observe(940, el, UNIT_GRID);
    expect(moveObs.kind).toBe('moved');

    // Only -50 of the -100 compensation remains after the witnessed -50 clamp -> 940 - 50 = 890.
    const result = ledger.writeShift(el, -100, 1000, { clampMark: mark });
    expect(result.clampedByBrowser).toBe(-50);
    expect(result.sentDelta).toBe(-50);
    expect(result.after).toBe(890);
    expect(state.scrollTop).toBe(890);
  });

  it('keeps committed knownTop when a zero-travel pre-commit sample arrives before motion and commit', () => {
    const { el, state } = makeScroller({ scrollHeight: 30000, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(1000);

    ledger.writeShift(el, 1500);
    expect(ledger.knownTop()).toBe(2500);
    expect(ledger.unackedShift()).toBe(1500);

    // Zero-travel pre-commit sample at old coordinate 1000 must NOT roll knownTop back to 1000.
    state.scrollTop = 1000;
    const dup = ledger.observe(1000, el, UNIT_GRID);
    expect(dup.kind).toBe('authored');
    expect(ledger.knownTop()).toBe(2500);
    expect(ledger.unackedShift()).toBe(1500);

    // Next pre-commit sample at 990 (-10 px reader motion)
    state.scrollTop = 990;
    const preMove = ledger.observe(990, el, UNIT_GRID);
    expect(preMove.kind).toBe('moved');
    if (preMove.kind === 'moved') {
      expect(preMove.delta).toBe(-10);
      expect(preMove.top).toBe(2490);
      // -10 before the +1500 commits and -1510 after it: upward either way.
      expect(preMove.ambiguousShift).toBe(false);
    }

    // Commit sample at 2490 matches committed knownTop exactly (0 travel, retires unackedShift).
    state.scrollTop = 2490;
    const commit = ledger.observe(2490, el, UNIT_GRID);
    expect(commit.kind).toBe('authored');
    expect(ledger.knownTop()).toBe(2490);
    expect(ledger.unackedShift()).toBe(0);
  });

  it('decodes coalesced post-commit shift + reader travel as unambiguous movement', () => {
    const { el, state } = makeScroller({ scrollHeight: 1100, clientHeight: 600, scrollTop: 400 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(400);

    // Above-viewport +100 shift moves maxScroll 500 -> 600 and knownTop 400 -> 500.
    state.scrollHeight = 1200;
    ledger.writeShift(el, 100);
    expect(ledger.knownTop()).toBe(500);
    expect(ledger.unackedShift()).toBe(100);

    // First scroll event coalesces commit + reader's +100 down scroll to 600.
    state.scrollTop = 600;
    const obs = ledger.observe(600, el, UNIT_GRID);
    expect(obs.kind).toBe('moved');
    if (obs.kind === 'moved') {
      expect(obs.delta).toBe(100);
      expect(obs.top).toBe(600);
      expect(obs.distFromBottom).toBe(0);
      expect(obs.ambiguousShift).toBe(false);
    }
    expect(ledger.unackedShift()).toBe(0);
  });

  it('does not deduct browser clamp when the reader is strictly above maxScroll during a range shrink', () => {
    const { el, state } = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 900 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(900);

    // Range shrinks maxScroll 1000 -> 950, but reader is already at 900 (< 950),
    // so the browser did NOT clamp scrollTop. Full -100 shift must apply -> 800.
    state.scrollHeight = 1550;
    const result = ledger.writeShift(el, -100, 1000);
    expect(result.clampedByBrowser).toBe(0);
    expect(result.sentDelta).toBe(-100);
    expect(result.after).toBe(800);
    expect(state.scrollTop).toBe(800);
  });

  it('resolves liveTopForMutation to live DOM scrollTop when no shift is unacked', () => {
    const { el, state } = makeScroller({ scrollHeight: 3000, clientHeight: 600, scrollTop: 900 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(900);

    // Pending native motion before its scroll event: live DOM moved to 1100.
    state.scrollTop = 1100;
    expect(ledger.liveTopForMutation(el)).toBe(1100);
  });

  it('classifies macOS elastic rubber-band overscroll as elastic without tripping clampSeq', () => {
    const { el, state } = makeScroller({ scrollHeight: 30000, clientHeight: 600, scrollTop: 29400 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 29400);

    // Bottom elastic bounce past maxScroll = 29400
    for (const raw of [29415, 29408]) {
      state.scrollTop = raw;
      const obs = ledger.observe(raw, el, UNIT_GRID);
      expect(obs.kind).toBe('elastic');
      expect(ledger.knownTop()).toBe(29400);
      expect(ledger.clampSeq()).toBe(0);
    }
    state.scrollTop = 29400;
    expect(ledger.observe(29400, el, UNIT_GRID).kind).toBe('authored');
    expect(ledger.clampSeq()).toBe(0);

    // Top elastic bounce below 0
    ledger.claimPosition(el, 0);
    state.scrollTop = -18;
    const topObs = ledger.observe(-18, el, UNIT_GRID);
    expect(topObs.kind).toBe('elastic');
    expect(ledger.knownTop()).toBe(0);
    expect(ledger.clampSeq()).toBe(0);
  });

  it('subtracts browser shrink-clamp absorption from negative shifts without double-subtracting', () => {
    const { el, state } = makeScroller({ scrollHeight: 1000, clientHeight: 600, scrollTop: 400 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 400);

    // -66 px collapse above + 26 px append at tail = -40 px net; browser clamps 400 -> 360.
    state.scrollHeight = 960;
    state.scrollTop = 360;
    const result = ledger.writeShift(el, -66);
    expect(result.clampedByBrowser).toBe(-40);
    expect(result.sentDelta).toBe(-26);
    expect(result.after).toBe(334);
    expect(result.actualDelta).toBe(-66);
    expect(state.scrollTop).toBe(334);
  });

  it('does not swallow 1 px movement at 8,000,000 px offsets', () => {
    const { el, state } = makeScroller({
      scrollHeight: 8_000_600,
      clientHeight: 600,
      scrollTop: 8_000_000,
    });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 8_000_000);

    expect(readbackEpsilon(UNIT_GRID)).toBeLessThan(0.76);
    state.scrollTop = 7_999_999;
    const obs = ledger.observe(7_999_999, el, UNIT_GRID);
    expect(obs.kind).toBe('moved');
    if (obs.kind === 'moved') {
      expect(obs.delta).toBe(-1);
    }
  });

  it('takes the zero-DOM-read fast path when rawTop matches knownTop', () => {
    const { el, state } = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 500 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 500, 1400);
    state.heightReads = 0;
    state.clientReads = 0;

    const obs = ledger.observe(500, el, UNIT_GRID);
    expect(obs).toEqual({ kind: 'authored', top: 500, delta: 0 });
    expect(state.heightReads).toBe(0);
    expect(state.clientReads).toBe(0);
  });

  it('increments clampSeq monotonically on real range shrink and never decrements', () => {
    const { el, state } = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 1400 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 1400);
    expect(ledger.clampSeq()).toBe(0);

    state.scrollHeight = 1600; // maxScroll = 1000
    state.scrollTop = 1000;
    const obs = ledger.observe(1000, el, UNIT_GRID);
    expect(obs.kind).toBe('clamp');
    expect(ledger.clampSeq()).toBe(1);
    expect(ledger.knownTop()).toBe(1000);

    // Subsequent write does not erase clampSeq.
    ledger.claimPosition(el, 1000);
    expect(ledger.clampSeq()).toBe(1);
  });

  it('retireUnacked resyncs knownTop and clears pending shift on quiescence', () => {
    const { el, state } = makeScroller({ scrollHeight: 4000, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(1000);
    ledger.writeShift(el, 400);
    expect(ledger.unackedShift()).toBe(400);

    state.scrollTop = 1380;
    ledger.retireUnacked(el);
    expect(ledger.unackedShift()).toBe(0);
    expect(ledger.knownTop()).toBe(1380);
  });

  it('uses scrollBy for writeShift and direct scrollTop assignment for claimPosition, ending relative epochs cleanly so post-placement reader travel is never inverted or swallowed', () => {
    const { el, state } = makeScroller({ scrollHeight: 4000, clientHeight: 600, scrollTop: 500 });
    const spy = vi.spyOn(el, 'scrollBy');
    const ledger = createScrollLedger();
    ledger.seedIfUnset(500);

    // Without a pending shift, claimPosition leaves unackedShift at 0.
    ledger.claimPosition(el, 500, 3400);
    expect(spy).toHaveBeenCalledTimes(0);
    expect(ledger.unackedShift()).toBe(0);

    // Shift +120 (500 -> 620), then absolute placement at 640.
    ledger.writeShift(el, 120);
    expect(spy).toHaveBeenCalledTimes(1);
    expect(spy).toHaveBeenCalledWith({ top: 120, behavior: 'instant' });

    ledger.claimPosition(el, 640, 3400);
    expect(spy).toHaveBeenCalledTimes(1);
    expect(el.scrollTop).toBe(640);
    expect(ledger.unackedShift()).toBe(0);

    // Genuine -20px reader scroll back to the intermediate shift offset (620)
    // must be reported as unambiguous upward travel, never swallowed.
    state.scrollTop = 620;
    const toIntermediate = ledger.classify(620, el, UNIT_GRID);
    expect(toIntermediate.kind).toBe('moved');
    if (toIntermediate.kind === 'moved') {
      expect(toIntermediate.delta).toBe(-20);
      expect(toIntermediate.top).toBe(620);
      expect(toIntermediate.ambiguousShift).toBe(false);
    }
    const observedIntermediate = ledger.observe(620, el, UNIT_GRID);
    expect(observedIntermediate.kind).toBe('moved');
    if (observedIntermediate.kind === 'moved') {
      expect(observedIntermediate.delta).toBe(-20);
      expect(observedIntermediate.top).toBe(620);
      expect(observedIntermediate.ambiguousShift).toBe(false);
    }
    expect(ledger.knownTop()).toBe(620);

    // Repeat with -12px reader scroll to 628: must report -12px (never +8px).
    ledger.claimPosition(el, 500, 3400);
    ledger.writeShift(el, 120);
    ledger.claimPosition(el, 640, 3400);
    state.scrollTop = 628;
    const readerMove = ledger.observe(628, el, UNIT_GRID);
    expect(readerMove.kind).toBe('moved');
    if (readerMove.kind === 'moved') {
      expect(readerMove.delta).toBe(-12);
      expect(readerMove.top).toBe(628);
      expect(readerMove.ambiguousShift).toBe(false);
    }
    expect(ledger.knownTop()).toBe(628);
  });

  it('preserves concurrent unobserved reader travel across writeShift without inverting sign or stalling knownTop when opposing deltas cancel', () => {
    // Case A: pre-shift event (420) coalesced, first observation is post-write (520).
    // Even though |travel| = 80 > delta/2 = 50, liveTopForMutation must report 520 (not 620)
    // and observe(520) must report -80px unambiguous upward travel (not +20px downward).
    const { el, state } = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 500 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(500);

    state.scrollTop = 420;
    const shift = ledger.writeShift(el, 100);
    expect(shift.before).toBe(420);
    expect(shift.after).toBe(520);
    expect(ledger.knownTop()).toBe(520);
    expect(ledger.liveTopForMutation(el)).toBe(520);

    const postObs = ledger.observe(520, el, UNIT_GRID);
    expect(postObs.kind).toBe('moved');
    if (postObs.kind === 'moved') {
      expect(postObs.delta).toBe(-80);
      expect(postObs.top).toBe(520);
      expect(postObs.ambiguousShift).toBe(false);
    }
    expect(ledger.knownTop()).toBe(520);
    expect(ledger.unackedShift()).toBe(0);

    // Case B: pre-shift event (450) arrives before post-write event (550).
    const b = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 500 });
    const ledgerB = createScrollLedger();
    ledgerB.seedIfUnset(500);

    b.state.scrollTop = 450;
    ledgerB.writeShift(b.el, 100);
    expect(ledgerB.knownTop()).toBe(550);

    b.state.scrollTop = 450;
    const preObs = ledgerB.observe(450, b.el, UNIT_GRID);
    expect(preObs.kind).toBe('moved');
    if (preObs.kind === 'moved') {
      expect(preObs.delta).toBe(-50);
      expect(preObs.top).toBe(550);
      expect(preObs.ambiguousShift).toBe(false);
    }

    b.state.scrollTop = 550;
    const postObsB = ledgerB.observe(550, b.el, UNIT_GRID);
    expect(postObsB.kind).toBe('authored');
    expect(ledgerB.knownTop()).toBe(550);
    expect(ledgerB.unackedShift()).toBe(0);

    // Case C: pre-shift -80 (500 -> 420), writeShift(+100) -> 520, then post-shift +80 -> 600.
    // The two reader deltas cancel to zero net travel, but classify(600) and observe(600)
    // must still report and commit the real viewport position 600 (never leave knownTop at 520).
    const c = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 500 });
    const ledgerC = createScrollLedger();
    ledgerC.seedIfUnset(500);

    c.state.scrollTop = 420;
    ledgerC.writeShift(c.el, 100);
    expect(ledgerC.knownTop()).toBe(520);

    c.state.scrollTop = 600;
    const peekC = ledgerC.classify(600, c.el, UNIT_GRID);
    expect(peekC.kind).toBe('authored');
    expect(peekC.top).toBe(600);
    expect(ledgerC.knownTop()).toBe(520); // classify stays read-only

    const obsC = ledgerC.observe(600, c.el, UNIT_GRID);
    expect(obsC.kind).toBe('authored');
    expect(obsC.top).toBe(600);
    expect(ledgerC.knownTop()).toBe(600);
    expect(ledgerC.unackedShift()).toBe(0);

    // Case D: two consecutive shifts with reversing unobserved reader travel between them:
    // 500 -> 470 (-30), writeShift(+100) -> 570, 570 -> 620 (+50), writeShift(+100) -> 720.
    // First observation at 720 must report net +20px downward travel (not stale -30px upward).
    const d = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 500 });
    const ledgerD = createScrollLedger();
    ledgerD.seedIfUnset(500);

    d.state.scrollTop = 470;
    ledgerD.writeShift(d.el, 100);
    expect(ledgerD.knownTop()).toBe(570);

    d.state.scrollTop = 620;
    ledgerD.writeShift(d.el, 100);
    expect(ledgerD.knownTop()).toBe(720);

    const obsD = ledgerD.observe(720, d.el, UNIT_GRID);
    expect(obsD.kind).toBe('moved');
    if (obsD.kind === 'moved') {
      expect(obsD.delta).toBe(20);
      expect(obsD.top).toBe(720);
      expect(obsD.ambiguousShift).toBe(false);
    }
    expect(ledgerD.knownTop()).toBe(720);
    expect(ledgerD.unackedShift()).toBe(0);
  });

  it('classify inspects movement without mutating knownTop, unackedShift, or clampSeq', () => {
    const { el, state } = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 1000);

    state.scrollTop = 940;
    const peek = ledger.classify(940, el, UNIT_GRID);
    expect(peek.kind).toBe('moved');
    if (peek.kind === 'moved') {
      expect(peek.delta).toBe(-60);
      expect(peek.top).toBe(940);
    }
    // Ledger state must be untouched so the real scroll event still observes the -60px move.
    expect(ledger.knownTop()).toBe(1000);
    expect(ledger.clampSeq()).toBe(0);

    const committed = ledger.observe(940, el, UNIT_GRID);
    expect(committed.kind).toBe('moved');
    if (committed.kind === 'moved') {
      expect(committed.delta).toBe(-60);
    }
    expect(ledger.knownTop()).toBe(940);
  });

  it('shields decision reads from macOS elastic rubber-band while preserving content collapse overshoot', () => {
    const { el, state } = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 1000 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 1000);

    // Bottom rubber-band past unchanged maxScroll=1000: decision read stays bounded at 1000.
    state.scrollTop = 1025;
    expect(ledger.readBottomGeometry(el)).toEqual({
      target: 1000,
      scrollTop: 1000,
      distFromBottom: 0,
      clamped: false,
    });
    expect(ledger.currentTop(el, false)).toBe(1000);
    expect(ledger.clampSeq()).toBe(0);

    // Top rubber-band below 0: decision read stays bounded at 0.
    ledger.claimPosition(el, 0);
    state.scrollTop = -24;
    expect(ledger.readBottomGeometry(el).scrollTop).toBe(0);
    expect(ledger.liveTopForMutation(el)).toBe(0);

    // Content shrink beneath knownTop=1000 (un-clamped overshoot): preserved so overshoot guards fire.
    ledger.claimPosition(el, 1000);
    state.scrollHeight = 1400; // maxScroll = 800 < knownTop (1000)
    expect(ledger.readBottomGeometry(el).scrollTop).toBe(1000);
  });

  it('ignores pre-mark shrink clamps even when preTop sits above the later maxScroll', () => {
    const { el, state } = makeScroller({ scrollHeight: 1650, clientHeight: 600, scrollTop: 1050 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 1050);

    // Old tail shrink clamps 1050 -> 950 (-100 witnessed before the mark).
    state.scrollHeight = 1550;
    state.scrollTop = 950;
    expect(ledger.observe(950, el, UNIT_GRID).kind).toBe('clamp');

    // Content regrows to maxScroll=1050, reader returns to 1050, and virtualizer captures mark.
    state.scrollHeight = 1650;
    state.scrollTop = 1050;
    expect(ledger.observe(1050, el, UNIT_GRID).kind).toBe('moved');
    const mark = ledger.captureShiftMark();

    // Reader moves up to 940 while maxScroll is still 1050, then an above-viewport -100 shrink
    // lowers maxScroll to 950 (browser clamped 0 because 940 < 950).
    state.scrollTop = 940;
    expect(ledger.observe(940, el, UNIT_GRID).kind).toBe('moved');
    state.scrollHeight = 1550;

    // With mark scoping, witnessedClamp === 0 -> full -100 applies (940 -> 840).
    // Ignoring the mark would falsely deduct the old -100 clamp (preTop=1050 > 950) and stay at 940.
    const result = ledger.writeShift(el, -100, 1050, { clampMark: mark });
    expect(result.clampedByBrowser).toBe(0);
    expect(result.sentDelta).toBe(-100);
    expect(result.after).toBe(840);
    expect(state.scrollTop).toBe(840);
  });

  it('rounds external bottom targets using CSSOM integer height and viewport so fractional viewports match live maxScroll', () => {
    const { el } = makeScroller({ scrollHeight: 4484, clientHeight: 825, scrollTop: 0 });
    const ledger = createScrollLedger({ cacheBottomTarget: true });
    ledger.seedIfUnset(0);

    // Both height (4483.71875 -> 4484) and viewport (825.46875 -> 825) are fractional:
    // Math.round(height - viewport) would yield 3658, whereas Math.round(height) - Math.round(viewport) yields 3659.
    ledger.cacheExternalBottomTarget(4483.71875, 825.46875);
    expect(ledger.targetScrollTop(el, false)).toBe(3659);
    expect(ledger.contentGeometryForSample(el, 4483.71875, 825.46875)).toEqual({
      target: 3659,
      scrollTop: 0,
    });
  });

  describe('follow unobserved upward travel guard', () => {
    it('refuses unobserved non-clamp upward travel without mutating DOM or ledger state, leaving observe() intact', () => {
      const { el, state } = makeScroller({ scrollHeight: 5900, clientHeight: 600, scrollTop: 5300 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 5300, 5300);

      // Native upward scroll moves DOM before the scroll event reaches observe().
      state.scrollTop = 5100;
      const refused = ledger.pinBottom(el, 5340);
      expect(refused).toEqual({ written: false, liveTop: 5100, travel: -200 });
      expect(state.scrollTop).toBe(5100);
      expect(ledger.knownTop()).toBe(5300);
      expect(ledger.unackedShift()).toBe(0);

      // The pending scroll event still reports the full -200 movement to intent.
      const obs = ledger.observe(5100, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.top).toBe(5100);
        expect(obs.delta).toBe(-200);
        expect(obs.ambiguousShift).toBe(false);
      }
    });

    it('the follow yield and observe() agree: travel proven upward under a pending shift is unambiguous to both', () => {
      const { el, state } = makeScroller({ scrollHeight: 5900, clientHeight: 600, scrollTop: 5300 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 5000, 5300);
      // A row above grew: a +20 shift is authored and its scroll event has not arrived.
      ledger.writeShift(el, 20);
      expect(ledger.knownTop()).toBe(5020);

      // The reader moved the scroller up 60 before that event: one coalesced sample.
      // Before the shift commits it reads -40, after it -60; upward either way.
      state.scrollTop = 4960;
      const refused = ledger.pinBottom(el, 5300);
      expect(refused.written).toBe(false);
      const peek = ledger.classify(4960, el, UNIT_GRID);
      expect(peek).toMatchObject({ kind: 'moved', ambiguousShift: false });
      const obs = ledger.observe(4960, el, UNIT_GRID);
      expect(obs).toMatchObject({ kind: 'moved', ambiguousShift: false });
      if (obs.kind === 'moved') expect(obs.delta).toBeLessThan(0);

      // A sample the pending shift explains exactly (it has not committed yet) is
      // not travel, so the follow write goes through.
      ledger.writeShift(el, 30);
      state.scrollTop = 4960;
      expect(ledger.pinBottom(el, 5300).written).toBe(true);
    });

    it('refuses follow writes when upward travel is carried in pendingPreShiftTravel after a shift', () => {
      const { el, state } = makeScroller({ scrollHeight: 5900, clientHeight: 600, scrollTop: 5300 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 5300, 5300);

      // Unobserved -200 upward move followed by a +100 shift lands DOM at 5200 === knownTop.
      state.scrollTop = 5100;
      ledger.writeShift(el, 100);
      expect(state.scrollTop).toBe(5200);
      expect(ledger.knownTop()).toBe(5200);

      const refused = ledger.pinBottom(el, 5300);
      expect(refused).toEqual({ written: false, liveTop: 5200, travel: -200 });
      expect(state.scrollTop).toBe(5200);
      expect(ledger.unackedShift()).toBe(100);

      // Pending -200 travel is still preserved for observe().
      const obs = ledger.observe(5200, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.delta).toBe(-200);
        expect(obs.ambiguousShift).toBe(false);
      }
    });

    it('refuses follow writes when an ambiguous shift epoch still proves strictly upward net travel across every commit boundary', () => {
      const { el, state } = makeScroller({ scrollHeight: 4000, clientHeight: 600, scrollTop: 1000 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 1000, 3400);

      // Native scroll 1000 -> 800, then +100 shift lands at 900 with pendingPreShiftTravel = -200.
      state.scrollTop = 800;
      ledger.writeShift(el, 100);
      expect(state.scrollTop).toBe(900);

      // Raw sample at 880 gives -120 (shift pending) or -220 (shift committed): ambiguous magnitude,
      // but guaranteed upward sign across every commit boundary -> follow refuses AND
      // observe() reports unambiguous upward travel so nested-to-outer escape still fires.
      state.scrollTop = 880;
      const refused = ledger.pinBottom(el, 3400);
      expect(refused).toEqual({ written: false, liveTop: 880, travel: -220 });
      expect(state.scrollTop).toBe(880);
      expect(ledger.knownTop()).toBe(900);
      expect(ledger.unackedShift()).toBe(100);

      const obs = ledger.observe(880, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.delta).toBe(-220);
        expect(obs.ambiguousShift).toBe(false);
      }

      // Same proof when the raw sample sits closer to the pre-commit epoch (raw 310 from 500->300->+100):
      // pending gives -190 and committed gives -290, so both prove upward travel.
      const b = makeScroller({ scrollHeight: 4000, clientHeight: 600, scrollTop: 500 });
      const ledgerB = createScrollLedger();
      ledgerB.claimPosition(b.el, 500, 3400);
      b.state.scrollTop = 300;
      ledgerB.writeShift(b.el, 100);
      b.state.scrollTop = 310;
      expect(ledgerB.pinBottom(b.el, 600).written).toBe(false);
      const obsB = ledgerB.observe(310, b.el, UNIT_GRID);
      expect(obsB.kind).toBe('moved');
      if (obsB.kind === 'moved') {
        expect(obsB.delta).toBe(-190);
        expect(obsB.ambiguousShift).toBe(false);
      }
    });

    it('refuses follow writes at a newly clamped offset when prior upward travel is already recorded', () => {
      const { el, state } = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 500 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 500, 1000);

      // 500 -> 480 -> +100 -> 580 (records -20 pending upward travel).
      state.scrollTop = 480;
      ledger.writeShift(el, 100);
      const mark = ledger.captureShiftMark();

      // Range shrinks to maxScroll=530 clamping DOM to 530 before observe/writeShift.
      state.scrollHeight = 1130;
      state.scrollTop = 530;
      expect(ledger.pinBottom(el, 530)).toEqual({
        written: false,
        liveTop: 530,
        travel: -20,
      });
      // Neither the clamp nor the -20 upward travel was laundered.
      const second = ledger.writeShift(el, -100, 580, { clampMark: mark });
      expect(second.clampedByBrowser).toBe(-50);
      expect(second.after).toBe(480);
      expect(ledger.pinBottom(el, 530).written).toBe(false);
    });

    it('preserves proven upward travel across a second relative shift on an ambiguous epoch', () => {
      const { el, state } = makeScroller({ scrollHeight: 4000, clientHeight: 600, scrollTop: 500 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 500, 3400);

      // Native scroll 500 -> 300, +100 shift lands at 400 with pending -200, then raw sample 380
      // (guaranteed upward: -120 or -220) followed by another +50 shift before observe().
      state.scrollTop = 300;
      ledger.writeShift(el, 100);
      state.scrollTop = 380;
      ledger.writeShift(el, 50);
      expect(state.scrollTop).toBe(430);

      expect(ledger.pinBottom(el, 650)).toEqual({
        written: false,
        liveTop: 430,
        travel: -120,
      });
      const obs = ledger.observe(430, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.delta).toBe(-120);
        expect(obs.ambiguousShift).toBe(false);
      }
    });

    it('writes normally for equal, null knownTop, shrink clamp, elastic edges, pending/ambiguous shifts, sub-epsilon jitter, and downward travel', () => {
      // null knownTop
      const a = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 100 });
      const ledgerA = createScrollLedger();
      expect(ledgerA.pinBottom(a.el, 1400).written).toBe(true);
      expect(a.state.scrollTop).toBe(1400);

      // equal position
      a.state.scrollHeight = 2100;
      expect(ledgerA.pinBottom(a.el, 1500).written).toBe(true);
      expect(a.state.scrollTop).toBe(1500);

      // shrink clamp (knownTop 1500 > new maxScroll 1200, DOM clamped at 1200)
      a.state.scrollHeight = 1800;
      a.state.scrollTop = 1200;
      expect(ledgerA.pinBottom(a.el, 1200).written).toBe(true);

      // bottom elastic bounce
      a.state.scrollTop = 1218;
      expect(ledgerA.pinBottom(a.el, 1200).written).toBe(true);

      // top elastic bounce
      const topCase = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 0 });
      const ledgerTop = createScrollLedger();
      ledgerTop.claimPosition(topCase.el, 0, 1400);
      topCase.state.scrollTop = -16;
      expect(ledgerTop.writeFrame(topCase.el, sample(50), 1400, UNIT_GRID).written).toBe(true);
      expect(topCase.state.scrollTop).toBe(50);

      // pre-commit / ambiguous shift sample at pre-shift offset
      const shiftCase = makeScroller({ scrollHeight: 3000, clientHeight: 600, scrollTop: 1000 });
      const ledgerShift = createScrollLedger();
      ledgerShift.claimPosition(shiftCase.el, 1000, 2400);
      ledgerShift.writeShift(shiftCase.el, 200);
      shiftCase.state.scrollTop = 1000;
      expect(ledgerShift.writeFrame(shiftCase.el, sample(1250), 2400, UNIT_GRID).written).toBe(true);
      expect(shiftCase.state.scrollTop).toBe(1250);

      // sub-epsilon jitter (-0.25 px)
      shiftCase.state.scrollTop = 1249.75;
      expect(ledgerShift.writeFrame(shiftCase.el, sample(1300), 2400, UNIT_GRID).written).toBe(true);
      expect(shiftCase.state.scrollTop).toBe(1300);

      // downward unobserved travel (+40 px)
      shiftCase.state.scrollTop = 1340;
      expect(ledgerShift.writeFrame(shiftCase.el, sample(1400), 2400, UNIT_GRID).written).toBe(true);
      expect(shiftCase.state.scrollTop).toBe(1400);
    });
  });

  describe('writeShift fresh preTop vs stale priorKnown (ScrollShiftMark)', () => {
    it('uses fresh preTop over stale priorKnown when an unwitnessed shrink clamp follows unobserved upward travel', () => {
      const { el, state } = makeScroller({ scrollHeight: 5900, clientHeight: 600, scrollTop: 5300 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 5300, 5300);

      // Reader scrolls up 200px (5300 -> 5100) before the scroll event reaches observe().
      state.scrollTop = 5100;
      // Virtualizer syncs preTop=5100 and captures mark pre-flush while maxScroll is still 5300.
      const preTop = ledger.liveTopForMutation(el);
      expect(preTop).toBe(5100);
      const mark = ledger.captureShiftMark();

      // Spacer shrinks -956px (maxScroll 5300 -> 4344); browser clamps 5100 -> 4344 (-756px).
      state.scrollHeight = 4944;
      state.scrollTop = 4344;

      const result = ledger.writeShift(el, -956, preTop, { clampMark: mark });
      expect(result.clampedByBrowser).toBe(-756);
      expect(result.sentDelta).toBe(-200);
      expect(result.after).toBe(4144);
      expect(state.scrollTop).toBe(4144);

      // Subsequent scroll event at 4144 still delivers the reader's -200 move to intent.
      const obs = ledger.observe(4144, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.top).toBe(4144);
        expect(obs.delta).toBe(-200);
        expect(obs.distFromBottom).toBe(200);
        expect(obs.ambiguousShift).toBe(false);
      }
    });

    it('still lands at preTop + delta when a shrink clamp is witnessed between mark and writeShift', () => {
      const { el, state } = makeScroller({ scrollHeight: 5900, clientHeight: 600, scrollTop: 5300 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 5300, 5300);

      state.scrollTop = 5100;
      const preTop = ledger.liveTopForMutation(el);
      const mark = ledger.captureShiftMark();

      state.scrollHeight = 4944;
      state.scrollTop = 4344;
      expect(ledger.observe(4344, el, UNIT_GRID).kind).toBe('clamp');

      const result = ledger.writeShift(el, -956, preTop, { clampMark: mark });
      expect(result.clampedByBrowser).toBe(-756);
      expect(result.sentDelta).toBe(-200);
      expect(result.after).toBe(4144);
      expect(state.scrollTop).toBe(4144);

      // The -200 pre-clamp upward travel swallowed by reconcileClamp is recovered:
      // follow writes still refuse and the next observe() delivers moved(-200).
      expect(ledger.pinBottom(el, 4344)).toEqual({
        written: false,
        liveTop: 4144,
        travel: -200,
      });
      const obs = ledger.observe(4144, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.delta).toBe(-200);
        expect(obs.ambiguousShift).toBe(false);
      }
    });

    it('preserves pre-shrink upward travel when the range shrinks to exactly preTop (zero browser clamp)', () => {
      const { el, state } = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 1000 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 1000, 1000);

      // Reader scrolls up 1000 -> 950; preTop=950 and mark are captured before shrink.
      state.scrollTop = 950;
      const preTop = ledger.liveTopForMutation(el);
      const mark = ledger.captureShiftMark();

      // Range shrinks to maxScroll=950 (browser clamps 0px); -100 shift lands at 850.
      state.scrollHeight = 1550;
      const result = ledger.writeShift(el, -100, preTop, { clampMark: mark });
      expect(result.clampedByBrowser).toBe(0);
      expect(result.sentDelta).toBe(-100);
      expect(result.after).toBe(850);
      expect(state.scrollTop).toBe(850);

      // Follow writes must refuse and observe(850) must still deliver moved(-50).
      expect(ledger.pinBottom(el, 950)).toEqual({
        written: false,
        liveTop: 850,
        travel: -50,
      });
      const obs = ledger.observe(850, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.delta).toBe(-50);
        expect(obs.ambiguousShift).toBe(false);
      }
    });

    it('preserves pending upward travel across consecutive opposite shifts when the second clamps', () => {
      const { el, state } = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 500 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 500, 1000);

      // Native scroll 500 -> 480, then +100 shift lands at 580 with pendingPreShiftTravel = -20.
      state.scrollTop = 480;
      ledger.writeShift(el, 100);
      expect(state.scrollTop).toBe(580);

      // Queue marked -100 shift at preTop=580; range shrinks to maxScroll=530 clamping 580 -> 530.
      const mark = ledger.captureShiftMark();
      state.scrollHeight = 1130;
      state.scrollTop = 530;
      const second = ledger.writeShift(el, -100, 580, { clampMark: mark });
      expect(second.clampedByBrowser).toBe(-50);
      expect(second.sentDelta).toBe(-50);
      expect(second.after).toBe(480);
      expect(state.scrollTop).toBe(480);

      // Recorded -20 upward travel must survive: follow refuses and observe(480) reports moved(-20).
      expect(ledger.pinBottom(el, 530)).toEqual({
        written: false,
        liveTop: 480,
        travel: -20,
      });
      const obs = ledger.observe(480, el, UNIT_GRID);
      expect(obs.kind).toBe('moved');
      if (obs.kind === 'moved') {
        expect(obs.delta).toBe(-20);
        expect(obs.ambiguousShift).toBe(false);
      }

      // Same trace when observe(530) witnesses the -50 clamp BEFORE the marked -100 shift:
      // before observe(530), follow refuses; observe(530) witnesses the clamp AND delivers
      // moved(-20) once while consuming pendingPreShiftTravel so later follow writes do not wedge.
      const b = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 500 });
      const ledgerB = createScrollLedger();
      ledgerB.claimPosition(b.el, 500, 1000);
      b.state.scrollTop = 480;
      ledgerB.writeShift(b.el, 100);
      const markB = ledgerB.captureShiftMark();
      b.state.scrollHeight = 1130;
      b.state.scrollTop = 530;
      expect(ledgerB.pinBottom(b.el, 530)).toEqual({
        written: false,
        liveTop: 530,
        travel: -20,
      });
      const clampObsB = ledgerB.observe(530, b.el, UNIT_GRID);
      expect(ledgerB.clampSeq()).toBe(1);
      expect(clampObsB.kind).toBe('moved');
      if (clampObsB.kind === 'moved') {
        expect(clampObsB.top).toBe(530);
        expect(clampObsB.delta).toBe(-20);
        expect(clampObsB.ambiguousShift).toBe(false);
      }
      const secondB = ledgerB.writeShift(b.el, -100, 580, { clampMark: markB });
      expect(secondB.clampedByBrowser).toBe(-50);
      expect(secondB.sentDelta).toBe(-50);
      expect(secondB.after).toBe(480);
      expect(ledgerB.observe(480, b.el, UNIT_GRID).kind).toBe('authored');
      // Follow writes are not wedged after the coalesced clamp scroll event was observed.
      b.state.scrollHeight = 1200;
      expect(ledgerB.pinBottom(b.el, 600).written).toBe(true);
      expect(b.state.scrollTop).toBe(600);
    });

    it('drains pending upward travel on a coalesced clamp scroll event so bottom follow never wedges', () => {
      // Case 1: unattributed move 500->480, +100 shift -> 580, tail shrink clamps to 530,
      // coalesced scroll event at 530 arrives, then tail grows to 600, 650, 700, 1000.
      const a = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 500 });
      const ledgerA = createScrollLedger();
      ledgerA.claimPosition(a.el, 500, 1000);
      a.state.scrollTop = 480;
      ledgerA.writeShift(a.el, 100);
      a.state.scrollHeight = 1130;
      a.state.scrollTop = 530;

      // Before the coalesced scroll event arrives, follow refuses.
      expect(ledgerA.pinBottom(a.el, 530)).toEqual({
        written: false,
        liveTop: 530,
        travel: -20,
      });

      // Coalesced scroll event witnesses the clamp and delivers moved(-20) once.
      const obsA = ledgerA.observe(530, a.el, UNIT_GRID);
      expect(ledgerA.clampSeq()).toBe(1);
      expect(obsA).toMatchObject({ kind: 'moved', top: 530, delta: -20, ambiguousShift: false });

      // Subsequent growth must follow cleanly without wedging.
      for (const target of [600, 650, 700, 1000]) {
        a.state.scrollHeight = target + 600;
        const res = ledgerA.pinBottom(a.el, target);
        expect(res.written).toBe(true);
        expect(a.state.scrollTop).toBe(target);
      }

      // Case 2: a marked -50 compensation fully absorbed by the -50 clamp (sentDelta=0)
      // must not re-wedge follow whether it runs before or after observe(530).
      const b = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 500 });
      const ledgerB = createScrollLedger();
      ledgerB.claimPosition(b.el, 500, 1000);
      b.state.scrollTop = 480;
      ledgerB.writeShift(b.el, 100);
      const markB = ledgerB.captureShiftMark();
      b.state.scrollHeight = 1130;
      b.state.scrollTop = 530;
      const absorbed = ledgerB.writeShift(b.el, -50, 580, { clampMark: markB });
      expect(absorbed.sentDelta).toBe(0);
      const obsB = ledgerB.observe(530, b.el, UNIT_GRID);
      expect(obsB).toMatchObject({ kind: 'moved', top: 530, delta: -20, ambiguousShift: false });
      b.state.scrollHeight = 1200;
      expect(ledgerB.pinBottom(b.el, 600).written).toBe(true);
      expect(b.state.scrollTop).toBe(600);

      // Case 3: witnessed clamp from stale mark followed by a fully absorbed shift (sentDelta=0)
      // must not strand staleWitnessedGap into pendingPreShiftTravel.
      const c = makeScroller({ scrollHeight: 5900, clientHeight: 600, scrollTop: 5300 });
      const ledgerC = createScrollLedger();
      ledgerC.claimPosition(c.el, 5300, 5300);
      c.state.scrollTop = 5100;
      const preTopC = ledgerC.liveTopForMutation(c.el);
      const markC = ledgerC.captureShiftMark();
      c.state.scrollHeight = 4944;
      c.state.scrollTop = 4344;
      expect(ledgerC.observe(4344, c.el, UNIT_GRID).kind).toBe('clamp');
      const absorbedC = ledgerC.writeShift(c.el, -756, preTopC, { clampMark: markC });
      expect(absorbedC.sentDelta).toBe(0);
      c.state.scrollHeight = 5600;
      expect(ledgerC.pinBottom(c.el, 5000).written).toBe(true);
      expect(c.state.scrollTop).toBe(5000);

      // Case 3b: fractional remaining (-50.25 after -50 effective clamp) whose DOM
      // readback stays unchanged under 1px quantization OR carried +0.25 subpixel residual
      // must not strand staleWitnessedGap into pendingPreShiftTravel.
      const cFrac = makeScroller({
        scrollHeight: 1600,
        clientHeight: 600,
        scrollTop: 1000,
        quantize: true,
      });
      const ledgerCFrac = createScrollLedger();
      ledgerCFrac.claimPosition(cFrac.el, 1000, 1000);
      cFrac.state.scrollTop = 950;
      const preTopCFrac = ledgerCFrac.liveTopForMutation(cFrac.el);
      const markCFrac = ledgerCFrac.captureShiftMark();
      cFrac.state.scrollHeight = 1500;
      cFrac.state.scrollTop = 900;
      expect(ledgerCFrac.observe(900, cFrac.el, UNIT_GRID).kind).toBe('clamp');
      const fracRes = ledgerCFrac.writeShift(cFrac.el, -50.25, preTopCFrac, {
        clampMark: markCFrac,
      });
      expect(fracRes.sentDelta).toBe(-0.25);
      expect(fracRes.after).toBe(900);
      for (const target of [950, 1000, 1050]) {
        cFrac.state.scrollHeight = target + 600;
        expect(ledgerCFrac.pinBottom(cFrac.el, target).written).toBe(true);
        expect(cFrac.state.scrollTop).toBe(target);
      }

      const cCarry = makeScroller({
        scrollHeight: 1700,
        clientHeight: 600,
        scrollTop: 990,
        quantize: true,
      });
      const ledgerCCarry = createScrollLedger();
      ledgerCCarry.claimPosition(cCarry.el, 990, 1100);
      // Seed +0.25 carried subpixel residual away from maxScroll via +10.25 shift -> quantized DOM lands at 1000.
      ledgerCCarry.writeShift(cCarry.el, 10.25);
      expect(ledgerCCarry.observe(1000, cCarry.el, UNIT_GRID).kind).toBe('authored');
      cCarry.state.scrollTop = 950;
      const preTopCCarry = ledgerCCarry.liveTopForMutation(cCarry.el);
      const markCCarry = ledgerCCarry.captureShiftMark();
      cCarry.state.scrollHeight = 1500;
      cCarry.state.scrollTop = 900;
      expect(ledgerCCarry.observe(900, cCarry.el, UNIT_GRID).kind).toBe('clamp');
      const carryRes = ledgerCCarry.writeShift(cCarry.el, -50.25, preTopCCarry, {
        clampMark: markCCarry,
      });
      expect(carryRes.sentDelta).toBe(0);
      expect(carryRes.after).toBe(900);
      for (const target of [950, 1000, 1050]) {
        cCarry.state.scrollHeight = target + 600;
        expect(ledgerCCarry.pinBottom(cCarry.el, target).written).toBe(true);
        expect(cCarry.state.scrollTop).toBe(target);
      }

      // Case 4: downward pendingPreShiftTravel before a shrink clamp still reports kind='clamp'
      // (never moved(+delta) at distFromBottom=0) whether observed directly or after readBottomGeometry.
      const d = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 500 });
      const ledgerD = createScrollLedger();
      ledgerD.claimPosition(d.el, 500, 1000);
      d.state.scrollTop = 520;
      ledgerD.writeShift(d.el, 100);
      d.state.scrollHeight = 1130;
      d.state.scrollTop = 530;
      expect(ledgerD.observe(530, d.el, UNIT_GRID).kind).toBe('clamp');

      const e = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 500 });
      const ledgerE = createScrollLedger();
      ledgerE.claimPosition(e.el, 500, 1000);
      e.state.scrollTop = 520;
      ledgerE.writeShift(e.el, 100);
      e.state.scrollHeight = 1130;
      e.state.scrollTop = 530;
      expect(ledgerE.readBottomGeometry(e.el).clamped).toBe(true);
      expect(ledgerE.observe(530, e.el, UNIT_GRID).kind).toBe('authored');
    });

    it('deducts full witnessed clamp when knownTop advanced before clamp or tail regrew before shift delivery', () => {
      // Case A: mark at 1000, reader advances to 1050, shrink witnesses -100 clamp to 950.
      const a = makeScroller({ scrollHeight: 1650, clientHeight: 600, scrollTop: 1000 });
      const ledgerA = createScrollLedger();
      ledgerA.claimPosition(a.el, 1000, 1050);
      const markA = ledgerA.captureShiftMark();
      a.state.scrollTop = 1050;
      expect(ledgerA.observe(1050, a.el, UNIT_GRID).kind).toBe('moved');
      a.state.scrollHeight = 1550;
      a.state.scrollTop = 950;
      expect(ledgerA.observe(950, a.el, UNIT_GRID).kind).toBe('clamp');
      const resA = ledgerA.writeShift(a.el, -100, 1000, { clampMark: markA });
      expect(resA.clampedByBrowser).toBe(-100);
      expect(resA.sentDelta).toBe(0);
      expect(resA.after).toBe(950);
      expect(a.state.scrollTop).toBe(950);

      // Case B: mark at 1000, shrink witnesses -100 clamp to 900, then tail append restores maxScroll=1000.
      const b = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 1000 });
      const ledgerB = createScrollLedger();
      ledgerB.claimPosition(b.el, 1000, 1000);
      const markB = ledgerB.captureShiftMark();
      b.state.scrollHeight = 1500;
      b.state.scrollTop = 900;
      expect(ledgerB.observe(900, b.el, UNIT_GRID).kind).toBe('clamp');
      b.state.scrollHeight = 1600; // tail append regrows maxScroll back to 1000
      const resB = ledgerB.writeShift(b.el, -100, 1000, { clampMark: markB });
      expect(resB.clampedByBrowser).toBe(-100);
      expect(resB.sentDelta).toBe(0);
      expect(resB.after).toBe(900);
      expect(b.state.scrollTop).toBe(900);

      // Case C: stale known=1000, fresh preTop=950, shrink witnesses -100 clamp to 900,
      // THEN reader coasts 900 -> 880 before delivery -> must still deduct only -50 and land at 830.
      const c = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 1000 });
      const ledgerC = createScrollLedger();
      ledgerC.claimPosition(c.el, 1000, 1000);
      c.state.scrollTop = 950;
      const markC = ledgerC.captureShiftMark();
      c.state.scrollHeight = 1500;
      c.state.scrollTop = 900;
      expect(ledgerC.observe(900, c.el, UNIT_GRID).kind).toBe('clamp');
      c.state.scrollTop = 880;
      expect(ledgerC.observe(880, c.el, UNIT_GRID).kind).toBe('moved');
      const resC = ledgerC.writeShift(c.el, -100, 950, { clampMark: markC });
      expect(resC.clampedByBrowser).toBe(-50);
      expect(resC.sentDelta).toBe(-50);
      expect(resC.after).toBe(830);
      expect(c.state.scrollTop).toBe(830);

      // Case D: stale known=950, fresh preTop=1000, shrink witnesses -50 clamp to 900
      // (browser actually absorbed -100 from 1000 -> 900) -> must deduct -100 and stay at 900.
      const d = makeScroller({ scrollHeight: 1600, clientHeight: 600, scrollTop: 950 });
      const ledgerD = createScrollLedger();
      ledgerD.claimPosition(d.el, 950, 1000);
      d.state.scrollTop = 1000;
      const markD = ledgerD.captureShiftMark();
      d.state.scrollHeight = 1500;
      d.state.scrollTop = 900;
      expect(ledgerD.observe(900, d.el, UNIT_GRID).kind).toBe('clamp');
      const resD = ledgerD.writeShift(d.el, -100, 1000, { clampMark: markD });
      expect(resD.clampedByBrowser).toBe(-100);
      expect(resD.sentDelta).toBe(0);
      expect(resD.after).toBe(900);
      expect(d.state.scrollTop).toBe(900);
    });

    it('uses priorKnown instead of stale preTop when knownTop advanced into the new range after captureShiftMark', () => {
      const { el, state } = makeScroller({ scrollHeight: 1650, clientHeight: 600, scrollTop: 1000 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 1000, 1050);

      const mark = ledger.captureShiftMark();
      // Reader scrolls up 1000 -> 950 and observe() commits AFTER mark while maxScroll is still 1050.
      state.scrollTop = 950;
      expect(ledger.observe(950, el, UNIT_GRID).kind).toBe('moved');

      // Above-viewport -100 shrink lowers maxScroll to 950 without moving DOM (0 browser clamp).
      state.scrollHeight = 1550;
      const result = ledger.writeShift(el, -100, 1000, { clampMark: mark });
      expect(result.clampedByBrowser).toBe(0);
      expect(result.sentDelta).toBe(-100);
      expect(result.after).toBe(850);
      expect(state.scrollTop).toBe(850);
    });

    it('uses priorKnown when knownTop genuinely advanced after captureShiftMark and sits above new maxScroll', () => {
      const { el, state } = makeScroller({ scrollHeight: 1650, clientHeight: 600, scrollTop: 1000 });
      const ledger = createScrollLedger();
      ledger.claimPosition(el, 1000, 1050);

      const mark = ledger.captureShiftMark();
      // Reader scrolls down 1000 -> 1050 and observe() commits it AFTER mark.
      state.scrollTop = 1050;
      expect(ledger.observe(1050, el, UNIT_GRID).kind).toBe('moved');

      // Spacer shrinks -100 (maxScroll 1050 -> 950); browser clamps 1050 -> 950 (-100).
      state.scrollHeight = 1550;
      state.scrollTop = 950;
      const result = ledger.writeShift(el, -100, 1000, { clampMark: mark });
      expect(result.clampedByBrowser).toBe(-100);
      expect(result.sentDelta).toBe(0);
      expect(result.after).toBe(950);
      expect(state.scrollTop).toBe(950);
    });
  });
});

describe('createWriteChokepoint C3 and typed write-class enforcement', () => {
  it('declines follow when escaped, while allowing shifts and placements', () => {
    const { el } = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 400 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(400);
    let escaped = true;
    const chokepoint = createWriteChokepoint({
      getScrollEl: () => el,
      ledger,
      scrollTopIsAtTarget: (target) => Math.abs(el.scrollTop - target) <= 1,
      setIsNearBottomFromDistance: () => {},
      noteProgrammaticWrite: () => {},
      followBlock: () => escaped ? 'escaped' : null,
      traceState: () => ({
        isAtBottomState: false,
        escapedFromLockState: escaped,
        pauseDepth: 0,
        isNearBottomState: false,
      }),
    });

    // Compile-time caller-class separation: placement callers cannot enter
    // follow and follow callers cannot enter claimPosition/writeShift.
    if (false as boolean) {
      // @ts-expect-error forceStick is a placement caller, not a follow caller
      chokepoint.pinBottom('forceStick', 1400);
      // @ts-expect-error spring.tick is a follow caller, not a placement caller
      chokepoint.claimPosition('spring.tick', 1400, 1400);
      // @ts-expect-error a raw coordinate cannot substitute for a spring sample
      chokepoint.writeFrame('spring.tick', 420, 1400, UNIT_GRID);
      // @ts-expect-error a frame cannot pin the bottom
      chokepoint.pinBottom('spring.tick', 1400);
      // @ts-expect-error spring.tick is not a shift caller
      chokepoint.writeShift('spring.tick', 40, 400);
    }

    expect(chokepoint.writeFrame('spring.tick', sample(420), 1400, UNIT_GRID)).toEqual({
      status: 'declined', reason: 'escaped',
    });
    expect(chokepoint.pinBottom('contentRO.positiveDelta', 1400)).toEqual({
      status: 'declined', reason: 'escaped',
    });
    expect(el.scrollTop).toBe(400);
    expect(chokepoint.writeShift('engine.compensation', 50, 400)).toBeDefined();
    chokepoint.writeVirtualTarget(300);
    expect(el.scrollTop).toBe(300);
    chokepoint.claimPosition('overlayScrollbar', 250);
    expect(el.scrollTop).toBe(250);

    // Once un-escaped, follow callers succeed normally.
    escaped = false;
    expect(chokepoint.writeFrame('spring.tick', sample(270), 1400, UNIT_GRID)).toEqual({
      status: 'applied',
      kind: 'follow',
      top: 270,
      actualDelta: 20,
    });
  });

  it('declines follow writes in production mode while escaped and on unobserved upward travel without side effects', () => {
    const { el, state } = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 1400 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 1400, 1400);
    let escaped = true;
    const nearBottomUpdates: number[] = [];
    const writeNotes: Array<{ top: number; kind: string }> = [];
    const chokepoint = createWriteChokepoint({
      getScrollEl: () => el,
      ledger,
      scrollTopIsAtTarget: (target) => Math.abs(el.scrollTop - target) <= 1,
      setIsNearBottomFromDistance: (dist) => nearBottomUpdates.push(dist),
      noteProgrammaticWrite: (top, kind) => writeNotes.push({ top, kind }),
      followBlock: () => escaped ? 'escaped' : null,
      traceState: () => ({
        isAtBottomState: !escaped,
        escapedFromLockState: escaped,
        pauseDepth: 0,
        isNearBottomState: !escaped,
      }),
    });

    // Production C3: decline silently without touching DOM or observers.
    expect(chokepoint.writeFrame('spring.tick', sample(1400), 1400, UNIT_GRID)).toEqual({
      status: 'declined',
      reason: 'escaped',
    });
    expect(nearBottomUpdates).toEqual([]);
    expect(writeNotes).toEqual([]);

    // Unobserved upward travel while still sticky: decline without touching DOM,
    // ledger, near-bottom, or arrivalReadback.
    escaped = false;
    state.scrollTop = 1200;
    expect(chokepoint.writeFrame('spring.tick', sample(1400), 1400, UNIT_GRID)).toEqual({
      status: 'declined',
      reason: 'pending-travel',
    });
    expect(chokepoint.arrivalReadback.writeExact('spring.arrive', 1400)).toEqual({
      status: 'declined',
      reason: 'pending-travel',
    });
    expect(state.scrollTop).toBe(1200);
    expect(ledger.knownTop()).toBe(1400);
    expect(nearBottomUpdates).toEqual([]);
    expect(writeNotes).toEqual([]);
    expect(chokepoint.arrivalReadback.matches(1400, 1400)).toBe(false);
  });

  it('classifies incremental spring ticks as follow and one-shot bottom placements as place', () => {
    const { el } = makeScroller({ scrollHeight: 2000, clientHeight: 600, scrollTop: 400 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(400);
    const kinds: string[] = [];
    const chokepoint = createWriteChokepoint({
      getScrollEl: () => el,
      ledger,
      scrollTopIsAtTarget: (target) => Math.abs(el.scrollTop - target) <= 1,
      setIsNearBottomFromDistance: () => {},
      noteProgrammaticWrite: (_top, kind) => kinds.push(kind),
      followBlock: () => null,
      traceState: () => ({
        isAtBottomState: true,
        escapedFromLockState: false,
        pauseDepth: 0,
        isNearBottomState: false,
      }),
    });

    chokepoint.writeFrame('spring.tick', sample(450), 1400, UNIT_GRID);
    chokepoint.arrivalReadback.writeExact('spring.arrive', 1400);
    chokepoint.pinBottom('contentRO.positiveDelta', 1400);
    chokepoint.pinBottom('pauseAutoScroll.release', 1400);
    chokepoint.pinBottom('reconnect.catchup', 1400);
    chokepoint.writeShift('engine.compensation', 40, 1400);
    chokepoint.claimPosition('overlayScrollbar', 1200);

    expect(kinds).toEqual(['follow', 'follow', 'place', 'place', 'place', 'shift', 'reader']);
  });
});

/**
 * Two-position async scrolling fake modeling macOS WKWebView's main thread and
 * UIProcess RemoteScrollingTree:
 * - At shell scale WebKit floors the DOM position, but the layer rounds
 *   the requested delta independently. Only a DOM move queues an update.
 * - `scrollTop = value` sets `mainTop` synchronously and queues an absolute
 *   `Programmatic(value)` that overwrites `treeTop` on commit (erasing any
 *   un-synced `userScrollOnTree` travel).
 */
function createAsyncScrollingTreeSurface(initial: {
  scrollHeight: number;
  clientHeight: number;
  scrollTop: number;
}) {
  const el = document.createElement('div');
  const pending: Array<{ kind: 'relative'; delta: number } | { kind: 'absolute'; value: number }> = [];
  const surface = {
    el,
    mainTop: initial.scrollTop,
    treeTop: initial.scrollTop,
    scrollHeight: initial.scrollHeight,
    clientHeight: initial.clientHeight,
    absoluteWrites: 0,
    relativeWrites: 0,
    userScrollOnTree(delta: number) {
      const max = Math.max(0, surface.scrollHeight - surface.clientHeight);
      surface.treeTop = Math.max(0, Math.min(max, surface.treeTop + delta));
    },
    commitPendingToTree() {
      const max = Math.max(0, surface.scrollHeight - surface.clientHeight);
      for (const op of pending.splice(0)) {
        const raw = op.kind === 'relative' ? surface.treeTop + op.delta : op.value;
        surface.treeTop = Math.max(0, Math.min(max, raw));
      }
      surface.mainTop = surface.treeTop;
    },
  };
  const clampMain = (v: number): number => {
    const max = Math.max(0, surface.scrollHeight - surface.clientHeight);
    return Math.max(0, Math.min(max, Math.floor(v)));
  };
  Object.defineProperty(el, 'scrollHeight', { configurable: true, get: () => surface.scrollHeight });
  Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => surface.clientHeight });
  Object.defineProperty(el, 'scrollTop', {
    configurable: true,
    get: () => surface.mainTop,
    set: (v: number) => {
      surface.absoluteWrites += 1;
      const landed = clampMain(v);
      surface.mainTop = landed;
      pending.push({ kind: 'absolute', value: landed });
    },
  });
  Object.defineProperty(el, 'scrollBy', {
    configurable: true,
    value: (arg: ScrollToOptions | number, y?: number) => {
      const top = typeof arg === 'number' ? (y ?? 0) : (arg?.top ?? 0);
      surface.relativeWrites += 1;
      const before = surface.mainTop;
      const landed = clampMain(before + top);
      surface.mainTop = landed;
      if (landed !== before) pending.push({ kind: 'relative', delta: Math.round(top) });
    },
  });
  return surface;
}

describe('async RemoteScrollingTree relative transport and regression pins', () => {
  const floorGrid = new ScrollGrid(1, 0, 'floor');

  it('keeps each native spring step aligned with direct placement through retargets and reversals', () => {
    const grid = floorGrid;
    const surface = createAsyncScrollingTreeSurface({ scrollHeight: 6000, clientHeight: 600, scrollTop: 3000 });
    const ledger = createLedger({ scrollGrid: () => grid });
    ledger.seedIfUnset(3000);
    const motion = new SpringMotion();
    const direct = new SpringMotion();
    let expected = 3000;
    for (let frame = 0; frame < 120; frame++) {
      const target = frame < 60 ? 3200 + frame : 2900;
      expected = direct.step(expected, target, 1, grid, (_, position) => position);
      motion.step(surface.mainTop, target, 1, grid, (_, position) => {
        const result = ledger.writeFrame(surface.el, position, target, grid);
        if (!result.written) throw new Error('unexpected yield');
        return result.after;
      });
      expect(surface.mainTop).toBe(expected);
      surface.commitPendingToTree();
      expect(surface.treeTop, `native position at frame ${frame}`).toBe(expected);
    }
    expect(surface.absoluteWrites).toBe(0);
    expect(surface.relativeWrites).toBeGreaterThan(60);
  });

  it('keeps fractional virtualizer placements and accumulated shifts aligned through a swipe', () => {
    const surface = createAsyncScrollingTreeSurface({ scrollHeight: 6000, clientHeight: 600, scrollTop: 3000 });
    const ledger = createLedger({ scrollGrid: () => floorGrid });
    ledger.seedIfUnset(3000);
    const { el } = surface;
    expect(ledger.writeVirtualTarget(el, 3002.75, 5400).after).toBe(3002);
    surface.commitPendingToTree();
    expect(surface.treeTop).toBe(3002);
    expect(ledger.writeShift(el, -1.25).sentDelta).toBe(-2);
    expect(ledger.writeShift(el, 0.125).sentDelta).toBe(0);
    expect(ledger.writeShift(el, 0.125).sentDelta).toBe(1);
    expect(surface.mainTop).toBe(3001);

    surface.userScrollOnTree(-450);
    expect(ledger.pinBottom(el, 3002.5).written).toBe(true);
    surface.commitPendingToTree();
    expect(surface.treeTop).toBe(2552);
    expect(ledger.pinBottom(el, 3003.5).written).toBe(false);
    expect(surface.absoluteWrites).toBe(0);
  });

  it('follow composes relatively on the scrolling tree and never erases unobserved upward reader travel', () => {
    const surface = createAsyncScrollingTreeSurface({
      scrollHeight: 6000,
      clientHeight: 600,
      scrollTop: 5000,
    });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(5000);

    // Reader swipes up -450 px on the compositor scrolling tree while the main thread
    // is stalled in a streaming frame (main thread still reads 5000).
    surface.userScrollOnTree(-450);
    expect(surface.treeTop).toBe(4550);
    expect(surface.mainTop).toBe(5000);

    // Streaming appends +25 px; spring issues a follow write to 5025 before the
    // tree's swipe reaches the main thread.
    surface.scrollHeight = 6025;
    const follow = ledger.writeFrame(surface.el, sample(5025), 5425, UNIT_GRID);
    expect(follow.written).toBe(true);
    expect(surface.absoluteWrites).toBe(0);
    expect(surface.relativeWrites).toBe(1);

    // Commit pending updates from main thread to the scrolling tree:
    // the tree composes the +25 follow delta with the -450 swipe instead of snapping
    // back to 5025 (losing 450 px of reader travel).
    surface.commitPendingToTree();
    expect(surface.treeTop).toBe(4575);
    expect(surface.mainTop).toBe(4575);
  });

  it('virtualizer.scrollTarget uses relative transport through chokepoint without an absolute scrollTop write', () => {
    const surface = createAsyncScrollingTreeSurface({
      scrollHeight: 6000,
      clientHeight: 600,
      scrollTop: 4000,
    });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(4000);
    const chokepoint = createWriteChokepoint({
      getScrollEl: () => surface.el,
      ledger,
      scrollTopIsAtTarget: (target) => Math.abs(surface.el.scrollTop - target) <= 1,
      setIsNearBottomFromDistance: () => {},
      noteProgrammaticWrite: () => {},
      followBlock: () => 'escaped',
      traceState: () => ({
        isAtBottomState: false,
        escapedFromLockState: true,
        pauseDepth: 0,
        isNearBottomState: false,
      }),
    });

    surface.userScrollOnTree(-300);
    chokepoint.writeVirtualTarget(4050);
    expect(surface.mainTop).toBe(4050);
    expect(surface.absoluteWrites).toBe(0);
    expect(surface.relativeWrites).toBe(1);

    surface.commitPendingToTree();
    expect(surface.treeTop).toBe(3750);
    expect(surface.mainTop).toBe(3750);

    // Explicit reader/restore placements stay on absolute transport.
    surface.userScrollOnTree(-200);
    chokepoint.claimPosition('forceStick', 5400, 5400);
    expect(surface.mainTop).toBe(5400);
    expect(surface.absoluteWrites).toBe(1);
    surface.commitPendingToTree();
    expect(surface.treeTop).toBe(5400);
  });

  it('handles bottom and top rubber-band overscroll accurately in relative follow and placement writes', () => {
    const { el, state } = makeScroller({ scrollHeight: 5000, clientHeight: 600, scrollTop: 4400 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 4400, 4400);

    // Bottom overscroll (+20 px past maxScroll 4400): follow(4400) lands at 4400
    // and keeps knownTop === 4400 so the next tick never scrolls upward.
    state.scrollTop = 4420;
    const first = ledger.pinBottom(el, 4400);
    expect(first.written).toBe(true);
    expect(state.scrollTop).toBe(4400);
    expect(ledger.knownTop()).toBe(4400);

    state.scrollHeight = 5002;
    const next = ledger.pinBottom(el, 4402);
    expect(next.written).toBe(true);
    expect(state.scrollTop).toBe(4402);
    expect(ledger.knownTop()).toBe(4402);

    // Top overscroll (-30 px above 0): relative placement to 200 lands DOM and knownTop at 200.
    state.scrollTop = -30;
    const topRes = ledger.writeVirtualTarget(el, 200, 4402);
    expect(state.scrollTop).toBe(200);
    expect(topRes.after).toBe(200);
    expect(ledger.knownTop()).toBe(200);
  });

  it('clears pending shift on follow so a -3 px upward nudge after shift + follow yields unambiguously', () => {
    const { el, state } = makeScroller({ scrollHeight: 3000, clientHeight: 600, scrollTop: 2000 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(2000);

    // Above-viewport shift precedes a follow write in the same frame (#467).
    ledger.writeShift(el, 40);
    expect(ledger.unackedShift()).toBe(40);
    const follow = ledger.writeFrame(el, sample(2060), 2400, UNIT_GRID);
    expect(follow.written).toBe(true);
    expect(state.scrollTop).toBe(2060);
    expect(ledger.unackedShift()).toBe(0);

    // Reader nudges up 3 px immediately after: guard must yield and observe() must be unambiguous.
    state.scrollTop = 2057;
    const blocked = ledger.writeFrame(el, sample(2080), 2400, UNIT_GRID);
    expect(blocked.written).toBe(false);
    expect(state.scrollTop).toBe(2057);

    const obs = ledger.observe(2057, el, UNIT_GRID);
    expect(obs.kind).toBe('moved');
    if (obs.kind === 'moved') {
      expect(obs.delta).toBe(-3);
      expect(obs.ambiguousShift).toBe(false);
    }
  });

  it('bounds knownTop against DOM while scrolling up against repeated above-viewport row growth', () => {
    const { el, state } = makeScroller({ scrollHeight: 12000, clientHeight: 600, scrollTop: 6000 });
    const ledger = createScrollLedger();
    ledger.claimPosition(el, 6000, 11400);

    for (let frame = 0; frame < 60; frame += 1) {
      state.scrollHeight += 24;
      ledger.writeShift(el, 24);
      state.scrollTop -= 20;
      ledger.observe(state.scrollTop, el, UNIT_GRID);
    }

    expect(Math.abs((ledger.knownTop() ?? 0) - state.scrollTop)).toBeLessThanOrEqual(24);
    expect(Math.abs((ledger.liveTopForMutation(el) ?? 0) - state.scrollTop)).toBeLessThanOrEqual(24);
  });

  it('performs zero scrollHeight/clientHeight layout reads across steady-state follow and observe cycles', () => {
    const { el, state } = makeScroller({ scrollHeight: 4000, clientHeight: 600, scrollTop: 3000 });
    const ledger = createScrollLedger();
    ledger.seedIfUnset(3000);
    state.heightReads = 0;
    state.clientReads = 0;

    for (let i = 1; i <= 30; i += 1) {
      const target = 3000 + i * 10;
      const maxScroll = 3400 + i * 10;
      state.scrollHeight = 4000 + i * 10;
      const res = ledger.writeFrame(el, sample(target), maxScroll, UNIT_GRID);
      expect(res.written).toBe(true);
      const obs = ledger.observe(state.scrollTop, el, UNIT_GRID);
      expect(obs.kind).toBe('authored');
    }

    expect(state.heightReads).toBe(0);
    expect(state.clientReads).toBe(0);
  });
});
