// Interleaving invariants for the scroll system
// (docs/architecture/scroll-arbitration-plan.md §4).
//
// The 2026-07/08 incident cluster was all TRANSITIONS: every state was
// individually fine, and each bug lived in the frame where one
// mechanism's write landed inside another mechanism's position program.
// So this suite does not encode scenarios — it runs the cartesian
// product of viewport operations × starting states and holds
// frame-level physics invariants across the drain that follows, so the
// next pairwise interaction becomes a failing test instead of a bug
// report.
//
// Per drained frame (op-time writes are exempt — an op may legitimately
// snap; the drain is where only programs may move the viewport):
//   1. Escaped viewports do not move. Nothing in the system may write
//      while the user has scrolled away.
//   2. Bounded motion: absent a declared snap write, no frame moves the
//      viewport more than the spring's bounded step
//      (velocity cap × catch-up steps).
//   3. Direction: while sticky, motion never runs opposite the chase
//      direction (toward the bottom target only).
//   4. Quiet convergence: a sticky viewport reaches the bottom target;
//      then liveness dies, the sentinel exits, and NOTHING moves the
//      viewport again — residual writers show up here.
//
// Write attribution comes from the uiRenderTrace chokepoint records:
// every programmatic write is traced with its caller (spring.tick is
// sampled ~1/12, but spring.tick is a bounded caller — only snap
// callers need to be seen, and those are always recorded).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { SEEDS, seededFraction } from '../../../test/helpers/seededRandom';
import {
  createUseStickToBottomController,
  type UseStickToBottomController,
} from './index.svelte';
import { SCROLL_WRITE_CALLER_META, type ScrollWriteCaller } from './types';
import { AUTO_FOLLOW_BOTTOM_EPSILON_PX } from './resolver';
import { SPRING_MAX_CATCHUP_STEPS, SPRING_MAX_VELOCITY_PX_PER_FRAME } from './motion';
import {
  clearUiRenderTrace,
  getUiRenderTraceRecords,
  setUiRenderTraceEnabled,
} from '../uiRenderTrace';
import { MockResizeObserver, stubGeometry, type Geometry } from './testGeometry';
import { createScrollLedger } from './ledger';
import type { ScrollGrid } from './grid';

// Callers whose writes are continuous-program motion, bounded by the
// spring's step envelope. Everything else appearing in a drained frame
// is a declared placement and exempts that frame from the motion checks
// (invariant 4 still catches a placement that lands after quiet).
// Derived from the exhaustive physics record so a NEW write caller
// cannot reach this suite unclassified — the union member without a
// record entry is a compile error in types.ts, and the classification
// decision happens in the change that adds the writer.
const BOUNDED_CALLERS = new Set<string>(
  (Object.keys(SCROLL_WRITE_CALLER_META) as ScrollWriteCaller[]).filter(
    (caller) => SCROLL_WRITE_CALLER_META[caller].physics === 'program',
  ),
);
const MAX_FRAME_STEP =
  SPRING_MAX_VELOCITY_PX_PER_FRAME * SPRING_MAX_CATCHUP_STEPS + 2;

// Callers that must NEVER fire during a drained frame in this harness.
// Every clamp this suite simulates happens synchronously inside an op,
// and its RO delivery resolves the recovery in the same pass — so a
// drain-frame oscillation snap means a guard fired WITHOUT fresh clamp
// evidence (the exact defect the provenance ledger exists to prevent,
// bug-report-20260801T213259Z). catchupSnap needs a ≥1s rAF gap and the
// drain ticks steady 16.67ms frames, so it too can only be a bug here.
const FORBIDDEN_DRAIN_CALLERS = new Set<string>([
  'spring.oscillationSnap',
  'contentRO.oscillationSnap',
  'spring.catchupSnap',
]);

const STATES = ['at-rest', 'mid-glide', 'sentinel-idle', 'escaped', 'paused'] as const;
type StartState = (typeof STATES)[number];

const OPS = [
  'append-growth',
  'dip-restore-clamp',
  'prune-transaction',
  'collapse-claim',
  'collapse-yield',
  'bare-lease',
  'composer-grow',
  'composer-shrink',
  'restore-snap',
  'user-escape',
  'unobserved-upward-move',
] as const;
type Op = (typeof OPS)[number];

describe('scroll interleavings — ops × states frame invariants', () => {
  let scrollEl: HTMLDivElement;
  let contentEl: HTMLDivElement;
  let geom: Geometry;
  let controller: UseStickToBottomController;
  let originalRO: typeof ResizeObserver | undefined;
  // liveContentActive stays true through state setup, the op, and the
  // convergence phase — including for the escaped state, where every
  // live-content path must STILL leave the viewport alone. The drain's
  // quiet phase flips it false to walk the sentinel out.
  let liveContent = true;

  // Frame pacing is a test dimension: the timing clocks this system
  // composes (350ms retain, 250ms structural window, 500ms liveness
  // hold) interact with real display cadences, and steady 16.67ms
  // frames would leave refresh-rate races untested. STEADY models
  // 60Hz; JITTERED alternates 120Hz and 30Hz gaps with a 250ms stall
  // every 16th frame — long enough to trigger the spring's bounded
  // catch-up burst, deliberately short of the ≥1s catchupSnap
  // discontinuity (which stays a forbidden caller here).
  type FrameProfile = (frameIndex: number) => number;
  const STEADY: FrameProfile = () => 16.67;
  const JITTERED: FrameProfile = (i) =>
    i % 16 === 15 ? 250 : i % 2 === 0 ? 8.33 : 33.34;

  let mockNow = 0;
  let frameProfile: FrameProfile = STEADY;
  let frameIndex = 0;
  function nextFrame(): Promise<void> {
    return new Promise<void>((resolve) =>
      requestAnimationFrame(() => {
        mockNow += frameProfile(frameIndex++);
        resolve();
      }),
    );
  }
  // The controller's timers run on fake setTimeout/setInterval (installed
  // in beforeEach), so a wait advances them instead of sleeping. rAF stays
  // real (happy-dom's setImmediate) and `mockNow` drives performance.now.
  async function waitMs(ms: number): Promise<void> {
    await vi.advanceTimersByTimeAsync(ms);
  }
  async function advanceUntil(predicate: () => boolean, maxFrames = 200): Promise<void> {
    for (let i = 0; i < maxFrames; i++) {
      if (predicate()) return;
      await nextFrame();
    }
    throw new Error(`advanceUntil: predicate not satisfied within ${maxFrames} frames`);
  }

  function getRO(): MockResizeObserver {
    const ro = MockResizeObserver.instances.at(-1);
    if (!ro) throw new Error('no ResizeObserver was created');
    return ro;
  }

  function fireWheel(el: HTMLElement, deltaY: number): void {
    el.dispatchEvent(new WheelEvent('wheel', { deltaY, bubbles: true }));
  }
  function fireScroll(el: HTMLElement): void {
    el.dispatchEvent(new Event('scroll'));
  }

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    MockResizeObserver.instances = [];
    originalRO = globalThis.ResizeObserver;
    (globalThis as unknown as { ResizeObserver: typeof MockResizeObserver }).ResizeObserver =
      MockResizeObserver;
    mockNow = 0;
    frameProfile = STEADY;
    frameIndex = 0;
    vi.spyOn(performance, 'now').mockImplementation(() => mockNow);

    scrollEl = document.createElement('div');
    contentEl = document.createElement('div');
    scrollEl.appendChild(contentEl);
    document.body.appendChild(scrollEl);

    // Room to grow, initial scrollTop exactly at bottom (target 400) so
    // isAtBottomState is true on attach — the shared baseline of the
    // spring-chase suite.
    geom = { scrollHeight: 1000, clientHeight: 600, scrollTop: 400, contentHeight: 800 };
    stubGeometry(scrollEl, contentEl, geom);

    liveContent = true;
    controller = createUseStickToBottomController({
      liveContentActive: () => liveContent,
    });
    controller.attach(scrollEl, contentEl);
  });

  afterEach(() => {
    controller.detach();
    setUiRenderTraceEnabled(false);
    clearUiRenderTrace();
    scrollEl.remove();
    if (originalRO) {
      (globalThis as unknown as { ResizeObserver: typeof ResizeObserver }).ResizeObserver =
        originalRO;
    }
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  function bottomTarget(): number {
    return Math.max(0, geom.scrollHeight - geom.clientHeight);
  }

  /** Content grows below the fold; the RO reports it. */
  function grow(px: number): void {
    geom.scrollHeight += px;
    geom.contentHeight += px;
    getRO().fire(contentEl, geom.contentHeight);
  }

  /** Content shrinks; the browser's native max-scroll clamp applies as
   * part of the same layout (synchronously, before the RO delivery —
   * the ordering the provenance ledger's witness relies on). */
  function shrink(px: number): void {
    geom.scrollHeight -= px;
    geom.contentHeight -= px;
    if (geom.scrollTop > bottomTarget()) geom.scrollTop = bottomTarget();
    getRO().fire(contentEl, geom.contentHeight);
  }

  /** The gate production transactions use before asking for the bottom:
   * the reader was holding bottom intent when the transaction began. */
  function holdingBottom(): boolean {
    return controller.isAtBottom && !controller.escapedFromLock;
  }

  async function enterState(state: StartState): Promise<(() => void) | undefined> {
    // Warm the measurement gate (QUIET_MS = 100ms of RO silence).
    getRO().fire(contentEl, geom.contentHeight);
    await waitMs(150);
    switch (state) {
      case 'at-rest':
        expect(controller.autoScrollInFlight()).toBe(false);
        return undefined;
      case 'mid-glide': {
        grow(150);
        await nextFrame();
        await nextFrame();
        expect(controller.autoScrollInFlight()).toBe(true);
        expect(geom.scrollTop).toBeGreaterThan(400);
        expect(geom.scrollTop).toBeLessThan(bottomTarget());
        return undefined;
      }
      case 'sentinel-idle': {
        grow(150);
        await advanceUntil(() => Math.abs(geom.scrollTop - bottomTarget()) <= 1);
        // Ride past the retain window; liveness keeps the sentinel
        // parked at the bottom with no motion.
        for (let i = 0; i < 25; i++) await nextFrame();
        expect(controller.autoScrollInFlight()).toBe(true);
        return undefined;
      }
      case 'escaped': {
        fireWheel(scrollEl, -100);
        // The browser applies the user's wheel; the scroll event is
        // untagged and classifies as user movement (ledger update).
        geom.scrollTop = 250;
        fireScroll(scrollEl);
        await waitMs(5);
        expect(controller.escapedFromLock).toBe(true);
        return undefined;
      }
      case 'paused':
        return controller.pauseAutoScroll();
    }
  }

  async function applyOp(op: Op): Promise<void> {
    switch (op) {
      case 'append-growth':
        grow(150);
        return;
      case 'dip-restore-clamp':
        // Content dips below the fold and returns within one pass: the
        // native clamp strands scrollTop; the regrow delivery decides
        // (glide, pin, or witnessed-clamp recovery snap).
        shrink(105);
        grow(105);
        return;
      case 'prune-transaction': {
        // The recent-window prune's shape: lease around the head
        // splice, an anchor-holding compensation whose displacement has
        // the exact numeric shape of a browser clamp (heights
        // unchanged, scrollTop moved), then the bottom restore. The
        // yield is DELIBERATELY ungated — requestBottom's own escape
        // gate must make a forgetful caller harmless, and invariant 1
        // (escaped viewports never move) proves it across every
        // escaped case.
        const release = controller.pauseAutoScroll();
        const target = Math.max(0, geom.scrollTop - 40);
        controller.applyEngineCompensation({ kind: 'head-splice', delta: -40, target });
        controller.requestBottom({ takeover: 'yield' });
        release();
        return;
      }
      case 'collapse-claim':
      case 'collapse-yield': {
        // Auto-collapse transaction: lease around a DOM collapse (the
        // browser may clamp), then the bottom restore — reader-asked
        // ('claim', gated like production: an escaped reader's toggle
        // anchors instead of claiming) or system-asked ('yield',
        // ungated on purpose — the API's escape gate is the safety).
        const release = controller.pauseAutoScroll();
        shrink(120);
        if (op === 'collapse-yield') {
          controller.requestBottom({ takeover: 'yield' });
        } else if (holdingBottom()) {
          controller.requestBottom({ takeover: 'claim' });
        }
        release();
        return;
      }
      case 'bare-lease':
        // A sub-frame lease with no body — the release repin alone.
        controller.pauseAutoScroll()();
        return;
      case 'composer-grow':
        // The composer growing shortens the viewport; the bottom target
        // moves down with no content arriving.
        geom.clientHeight -= 40;
        controller.observe('composer-geometry');
        return;
      case 'composer-shrink':
        // The composer shrinking lengthens the viewport; the browser
        // clamps a bottom-pinned scrollTop to the new, smaller max.
        geom.clientHeight += 40;
        if (geom.scrollTop > bottomTarget()) geom.scrollTop = bottomTarget();
        controller.observe('composer-geometry');
        return;
      case 'restore-snap':
        // A consent-armed restore (thread switch): declared snap.
        controller.armRestoreSnap();
        controller.forceStick({ reason: 'restore' });
        return;
      case 'user-escape':
        fireWheel(scrollEl, -100);
        return;
      case 'unobserved-upward-move': {
        // Native compositor upward move before the scroll event arrives: follow
        // ticks must yield without overwriting it, then the scroll event lands
        // and subsequent growth (when idle and still sticky) resumes following.
        const movedTop = Math.max(0, geom.scrollTop - 80);
        geom.scrollTop = movedTop;
        await nextFrame();
        await nextFrame();
        expect(geom.scrollTop).toBe(movedTop);
        fireScroll(scrollEl);
        if (!controller.escapedFromLock && !controller.autoScrollInFlight() && controller.isSticky) {
          grow(40);
        }
        return;
      }
    }
  }

  function writeCallersSince(seqWatermark: number): string[] {
    return getUiRenderTraceRecords()
      .filter((r) => r.seq > seqWatermark && r.label === 'scroll.write')
      .map((r) => (r.data as { caller: string }).caller);
  }
  function lastTraceSeq(): number {
    return getUiRenderTraceRecords().at(-1)?.seq ?? 0;
  }

  function checkFrame(prev: number, callers: string[], label: string): void {
    const cur = geom.scrollTop;
    const delta = cur - prev;
    const forbidden = callers.filter((c) => FORBIDDEN_DRAIN_CALLERS.has(c));
    expect(
      forbidden,
      `${label}: recovery snap fired during the drain with no fresh clamp`,
    ).toEqual([]);
    if (controller.escapedFromLock) {
      expect(
        delta,
        `${label}: escaped viewport moved ${delta}px (writes: ${callers.join(',') || 'none'})`,
      ).toBe(0);
      return;
    }
    if (callers.some((c) => !BOUNDED_CALLERS.has(c))) return;
    expect(
      Math.abs(delta),
      `${label}: frame step ${delta}px exceeds bounded motion (writes: ${callers.join(',') || 'none'})`,
    ).toBeLessThanOrEqual(MAX_FRAME_STEP);
    if (!controller.isSticky) return;
    const toTarget = bottomTarget() - prev;
    if (toTarget > 1) {
      expect(delta, `${label}: moved opposite a down-chase`).toBeGreaterThanOrEqual(-1);
    } else if (toTarget < -1) {
      expect(delta, `${label}: moved opposite an up-chase`).toBeLessThanOrEqual(1);
    } else {
      expect(Math.abs(delta), `${label}: moved while at target`).toBeLessThanOrEqual(1.5);
    }
  }

  async function drainAndAssert(opts: {
    releaseOuter: (() => void) | undefined;
    endsEscaped: boolean;
  }): Promise<void> {
    opts.releaseOuter?.();
    // The op (and any outer release repin) has fully applied; escape
    // state must already be final, and an escaped position may never
    // change again.
    expect(controller.escapedFromLock).toBe(opts.endsEscaped);
    const drainStartTop = geom.scrollTop;

    // Phase 1: converge under current liveness (8 consecutive still
    // frames = the program finished or never needed to run).
    let prev = geom.scrollTop;
    let still = 0;
    for (let frames = 0; still < 8; frames++) {
      if (frames > 300) throw new Error('phase 1: no stability within 300 frames');
      const mark = lastTraceSeq();
      await nextFrame();
      checkFrame(prev, writeCallersSince(mark), `phase1 frame ${frames}`);
      still = geom.scrollTop === prev ? still + 1 : 0;
      prev = geom.scrollTop;
    }
    if (!opts.endsEscaped) {
      expect(controller.isSticky).toBe(true);
      expect(Math.abs(geom.scrollTop - bottomTarget())).toBeLessThanOrEqual(1.5);
    }

    // Phase 2: liveness dies; the sentinel must exit without moving the
    // viewport beyond arrival correction.
    liveContent = false;
    for (let i = 0; i < 40; i++) {
      const mark = lastTraceSeq();
      await nextFrame();
      checkFrame(prev, writeCallersSince(mark), `phase2 frame ${i}`);
      prev = geom.scrollTop;
    }
    expect(controller.autoScrollInFlight()).toBe(false);

    // Phase 3: absolute stillness at quiet — residual writers fail here.
    const settled = geom.scrollTop;
    for (let i = 0; i < 20; i++) {
      await nextFrame();
      expect(
        geom.scrollTop,
        `phase3 frame ${i}: a residual writer moved a quiet viewport`,
      ).toBe(settled);
    }

    if (opts.endsEscaped) {
      expect(controller.escapedFromLock).toBe(true);
      expect(geom.scrollTop).toBe(drainStartTop);
    }
  }

  // Ops where user intent (or its consent-armed equivalent) may
  // legitimately retarget the viewport instantly, mid-program included.
  const CLAIMING_OPS = new Set<Op>(['collapse-claim', 'restore-snap', 'user-escape']);

  /**
   * Apply an op with the arbitration invariant checked at op time:
   * while the bottom-follow program is mid-trip, no system-initiated
   * write may land the viewport at the bottom target — the program
   * owns that arrival (a one-shot doing it is the glide-collapsing hop
   * of bug-report-20260801T214455Z). Native clamps move geometry
   * without an authored write, so trace records — not scrollTop
   * deltas — are the evidence.
   */
  async function applyOpChecked(op: Op, label: string): Promise<void> {
    const wasMidChase =
      controller.autoScrollInFlight() &&
      bottomTarget() - geom.scrollTop > MAX_FRAME_STEP;
    const opMark = lastTraceSeq();
    await applyOp(op);
    if (wasMidChase && !CLAIMING_OPS.has(op)) {
      const arrivalWrites = getUiRenderTraceRecords()
        .filter((r) => r.seq > opMark && r.label === 'scroll.write')
        .filter((r) => {
          const d = r.data as { caller: string; afterTop: number; maxTarget: number };
          return !BOUNDED_CALLERS.has(d.caller) && Math.abs(d.afterTop - d.maxTarget) <= 1;
        })
        .map((r) => (r.data as { caller: string }).caller);
      expect(
        arrivalWrites,
        `${label}: system op '${op}' instantly arrived at the bottom over a mid-flight glide`,
      ).toEqual([]);
    }
  }

  async function runSingleOpCase(state: StartState, op: Op): Promise<void> {
    const releaseOuter = await enterState(state);
    await applyOpChecked(op, `${op} from ${state}`);
    await drainAndAssert({
      releaseOuter,
      endsEscaped:
        op === 'user-escape' || (state === 'escaped' && op !== 'restore-snap'),
    });
  }

  const CASES = STATES.flatMap((state) => OPS.map((op) => ({ state, op })));

  it.each(CASES)('$op from $state', async ({ state, op }) => {
    await runSingleOpCase(state, op);
  });

  // The program-active states re-run under jittered frame pacing: the
  // retain/liveness/structural clocks race real display cadences, and a
  // guard that only holds at steady 60Hz is a latent 165Hz bug. The
  // still states gain nothing from jitter (their drains don't move).
  const PROGRAM_STATES = ['mid-glide', 'sentinel-idle'] as const satisfies readonly StartState[];
  const JITTER_CASES = PROGRAM_STATES.flatMap((state) => OPS.map((op) => ({ state, op })));

  it.each(JITTER_CASES)('$op from $state (jittered frames)', async ({ state, op }) => {
    frameProfile = JITTERED;
    await runSingleOpCase(state, op);
  });

  // Seeded op-SEQUENCE fuzz: the enumerated cases cover one op from
  // each state, but the incident cluster was op-adjacent-to-op
  // (collapse release racing an append). Deterministic seeds — a
  // failure names the seed and re-runs exactly. Escape intent is
  // simulated alongside (user-escape sets it, a consent-armed
  // restore-snap clears it; claims stay production-gated so an escaped
  // sequence keeps its escape) and verified against the controller at
  // drain start.
  const FUZZ_SEEDS = Array.from({ length: SEEDS }, (_, i) => ({ seed: i + 1 }));

  it.each(FUZZ_SEEDS)('random op sequence, seed $seed', async ({ seed }) => {
    const rng = seededFraction(seed);
    const pick = <T,>(arr: readonly T[]): T => arr[Math.floor(rng() * arr.length)];
    frameProfile = rng() < 0.5 ? STEADY : JITTERED;
    const state = pick(STATES);
    const releaseOuter = await enterState(state);
    let expectEscaped = state === 'escaped';
    const opCount = 2 + Math.floor(rng() * 3);
    const opsRun: Op[] = [];
    for (let i = 0; i < opCount; i++) {
      const op = pick(OPS);
      opsRun.push(op);
      const label = `seed ${seed} [${opsRun.join(' → ')}] op ${i}`;
      await applyOpChecked(op, label);
      if (op === 'user-escape') expectEscaped = true;
      if (op === 'restore-snap') expectEscaped = false;
      // Partial drain between ops — these frames are drained frames
      // and hold the same invariants (an op's fallout lands
      // synchronously; what runs here is program motion only).
      const gap = Math.floor(rng() * 7);
      let prev = geom.scrollTop;
      for (let j = 0; j < gap; j++) {
        const mark = lastTraceSeq();
        await nextFrame();
        checkFrame(prev, writeCallersSince(mark), `${label} interframe ${j}`);
        prev = geom.scrollTop;
      }
    }
    await drainAndAssert({ releaseOuter, endsEscaped: expectEscaped });
  });
  // A reader who scrolls up a little while output streams stays escaped,
  // whatever the system does next, until a down gesture of their own arrives
  // at the bottom. The generator weights small upward moves and short
  // rebounds, the shapes a trackpad makes when a reader stops, between
  // streaming growth, shrink clamps, elastic samples, engine compensations,
  // quiescence and the bottom restores quiet work issues. (A synthesized
  // scrollend reaches the timeline's quiet work, not this controller;
  // readerQuiescence.browser.test.ts covers that edge.)
  const REVERSAL_STEPS = [
    'grow', 'grow', 'rebound', 'rebound', 'shrink', 'elastic', 'compensate', 'idle', 'yield', 'lease', 'frames',
  ] as const;

  it.each(FUZZ_SEEDS)('a slight upward scroll stays escaped until a down gesture arrives, seed $seed', async ({ seed }) => {
    const rng = seededFraction(seed);
    const pick = <T,>(arr: readonly T[]): T => arr[Math.floor(rng() * arr.length)];
    frameProfile = rng() < 0.5 ? STEADY : JITTERED;
    await enterState(pick(['at-rest', 'mid-glide', 'sentinel-idle'] as const));
    await advanceUntil(() => Math.abs(geom.scrollTop - bottomTarget()) <= 1);

    const up = 1 + Math.floor(rng() * 6);
    fireWheel(scrollEl, -up);
    geom.scrollTop -= up;
    fireScroll(scrollEl);
    expect(controller.escapedFromLock).toBe(true);

    const followWrites = () => getUiRenderTraceRecords()
      .filter((r) => r.label === 'scroll.write')
      .map((r) => (r.data as { caller: ScrollWriteCaller }).caller)
      .filter((caller) => SCROLL_WRITE_CALLER_META[caller]?.followOnly);
    clearUiRenderTrace();
    const steps: string[] = [];
    const stepCount = 6 + Math.floor(rng() * 7);
    let reboundRequestedInWindowPx = 0;
    for (let i = 0; i < stepCount; i++) {
      const step = pick(REVERSAL_STEPS);
      steps.push(step);
      switch (step) {
        case 'grow':
          grow(10 + Math.floor(rng() * 50));
          break;
        case 'rebound': {
          // A down nudge whose landing stays short of the live gesture's
          // C4 landing tolerance (2px clamp margin until accumulated live-window
          // rebound travel exceeds AUTO_FOLLOW_BOTTOM_EPSILON_PX, then 5px).
          const room = bottomTarget() - geom.scrollTop;
          const candidate = 1 + Math.floor(rng() * 2);
          const minRemaining = reboundRequestedInWindowPx + candidate > AUTO_FOLLOW_BOTTOM_EPSILON_PX
            ? AUTO_FOLLOW_BOTTOM_EPSILON_PX + 1
            : 2;
          const nudge = Math.min(candidate, room - minRemaining);
          if (nudge < 1) break;
          reboundRequestedInWindowPx += nudge;
          fireWheel(scrollEl, nudge);
          geom.scrollTop += nudge;
          fireScroll(scrollEl);
          break;
        }
        case 'shrink': {
          // Content shrinks under the reader; the native clamp may carry
          // them to the bottom, which is not their arrival.
          // The clamp's scroll event precedes the resize observation, as a
          // frame's scroll steps precede its resize observations.
          const px = 5 + Math.floor(rng() * 40);
          geom.scrollHeight -= px;
          geom.contentHeight -= px;
          if (geom.scrollTop > bottomTarget()) {
            geom.scrollTop = bottomTarget();
            fireScroll(scrollEl);
          }
          getRO().fire(contentEl, geom.contentHeight);
          break;
        }
        case 'elastic': {
          // A momentum tail reports a sample past the bottom, then settles
          // where the reader was. No reader input is involved.
          const top = geom.scrollTop;
          geom.scrollTop = bottomTarget() + 2 + Math.floor(rng() * 10);
          fireScroll(scrollEl);
          geom.scrollTop = top;
          fireScroll(scrollEl);
          break;
        }
        case 'compensate': {
          // A row above the viewport re-measures; the engine holds the reader's row.
          const delta = 5 + Math.floor(rng() * 30);
          geom.scrollHeight += delta;
          geom.contentHeight += delta;
          controller.applyEngineCompensation({ kind: 'remeasure-above', delta, target: geom.scrollTop + delta });
          getRO().fire(contentEl, geom.contentHeight);
          break;
        }
        case 'idle':
          // Past the reader-idle tail: quiescence retires pending shifts.
          reboundRequestedInWindowPx = 0;
          mockNow += 250;
          await waitMs(250);
          break;
        case 'yield':
          controller.requestBottom({ takeover: 'yield' });
          break;
        case 'lease':
          controller.pauseAutoScroll()();
          break;
        case 'frames':
          for (let f = 0; f < 3; f++) await nextFrame();
          break;
      }
      const label = `seed ${seed} up ${up} [${steps.join(' → ')}]`;
      expect(controller.escapedFromLock, `${label}: escape was cleared without arrival`).toBe(true);
      expect(followWrites(), `${label}: a follow write moved an escaped reader`).toEqual([]);
    }

    // The reader's own down gesture reaches the bottom: follow resumes.
    fireWheel(scrollEl, bottomTarget() - geom.scrollTop + 50);
    geom.scrollTop = bottomTarget();
    fireScroll(scrollEl);
    expect(controller.escapedFromLock).toBe(false);
  });
});

describe('relative vs absolute ledger equivalence invariant', () => {
  const UNIT_GRID: ScrollGrid = { quantum: 1, writeOffset: 0, readbackError: 0 };

  function makePlainScroller(scrollHeight: number, clientHeight: number, scrollTop: number) {
    const el = document.createElement('div');
    const state = { scrollHeight, clientHeight, scrollTop };
    Object.defineProperty(el, 'scrollHeight', { configurable: true, get: () => state.scrollHeight });
    Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => state.clientHeight });
    Object.defineProperty(el, 'scrollTop', {
      configurable: true,
      get: () => state.scrollTop,
      set: (v: number) => {
        const max = Math.max(0, state.scrollHeight - state.clientHeight);
        state.scrollTop = Math.max(0, Math.min(max, v));
      },
    });
    Object.defineProperty(el, 'scrollBy', {
      configurable: true,
      value: (arg: ScrollToOptions | number, y?: number) => {
        const top = typeof arg === 'number' ? (y ?? 0) : (arg?.top ?? 0);
        el.scrollTop = state.scrollTop + top;
      },
    });
    return { el, state };
  }

  it.each(Array.from({ length: SEEDS }, (_, seed) => seed + 1))(
    'seed %i: relative writeFollow and relative writePlacement stay identical to absolute on plain scrollers',
    (seed) => {
      const rng = seededFraction(seed * 7919 + 17);
      const rel = makePlainScroller(10000, 600, 6000);
      const abs = makePlainScroller(10000, 600, 6000);
      const relLedger = createScrollLedger();
      const absLedger = createScrollLedger();
      relLedger.writePlacement(rel.el, 6000, 9400);
      absLedger.writePlacement(abs.el, 6000, 9400);

      for (let step = 0; step < 80; step += 1) {
        const roll = rng();
        const maxScroll = Math.max(0, rel.state.scrollHeight - rel.state.clientHeight);
        if (roll < 0.22) {
          // Reader travel (up or down).
          const delta = Math.floor((rng() - 0.5) * 320);
          const next = Math.max(0, Math.min(maxScroll, rel.state.scrollTop + delta));
          rel.state.scrollTop = next;
          abs.state.scrollTop = next;
        } else if (roll < 0.34) {
          // Bottom or top elastic rubber-band overscroll.
          const overscroll = rng() < 0.5
            ? maxScroll + 1 + Math.floor(rng() * 40)
            : -(1 + Math.floor(rng() * 40));
          rel.state.scrollTop = overscroll;
          abs.state.scrollTop = overscroll;
        } else if (roll < 0.52) {
          // Positive or negative above-viewport compensation shift.
          const delta = Math.floor((rng() - 0.45) * 400);
          const nextHeight = Math.max(700, rel.state.scrollHeight + delta);
          const actualDelta = nextHeight - rel.state.scrollHeight;
          const nextMax = nextHeight - rel.state.clientHeight;
          rel.state.scrollHeight = nextHeight;
          abs.state.scrollHeight = nextHeight;
          if (rel.state.scrollTop > nextMax) rel.state.scrollTop = nextMax;
          if (abs.state.scrollTop > nextMax) abs.state.scrollTop = nextMax;
          relLedger.writeShift(rel.el, actualDelta);
          absLedger.writeShift(abs.el, actualDelta);
        } else if (roll < 0.72) {
          // Autonomous follow write: relative transport vs absolute reference.
          const grow = Math.floor(rng() * 80);
          rel.state.scrollHeight += grow;
          abs.state.scrollHeight += grow;
          const nextMax = rel.state.scrollHeight - rel.state.clientHeight;
          const target = Math.min(nextMax, Math.max(0, Math.floor(rng() * (nextMax + 1))));
          const relRes = relLedger.writeFollow(rel.el, target, nextMax, UNIT_GRID);
          const absUnobserved = absLedger.detectUnobservedUpwardTravel(abs.el, UNIT_GRID);
          if (absUnobserved) {
            expect(relRes.written, `seed ${seed} step ${step} follow yield`).toBe(false);
          } else {
            expect(relRes.written, `seed ${seed} step ${step} follow write`).toBe(true);
            absLedger.writePlacement(abs.el, target, nextMax, 'absolute');
          }
        } else if (roll < 0.84) {
          // Relative non-follow placement (`virtualizer.scrollTarget`) vs absolute reference.
          const target = Math.floor(rng() * (maxScroll + 1));
          relLedger.writePlacement(rel.el, target, maxScroll, 'relative');
          absLedger.writePlacement(abs.el, target, maxScroll, 'absolute');
        } else {
          // Scroll event observation.
          const relObs = relLedger.observe(rel.state.scrollTop, rel.el, UNIT_GRID);
          const absObs = absLedger.observe(abs.state.scrollTop, abs.el, UNIT_GRID);
          expect(relObs, `seed ${seed} step ${step} observe`).toEqual(absObs);
        }

        const label = `seed ${seed} step ${step}`;
        expect(rel.state.scrollTop, `${label}: DOM scrollTop`).toBe(abs.state.scrollTop);
        expect(relLedger.knownTop(), `${label}: knownTop`).toBe(absLedger.knownTop());
        expect(relLedger.unackedShift(), `${label}: unackedShift`).toBe(absLedger.unackedShift());
        expect(relLedger.clampSeq(), `${label}: clampSeq`).toBe(absLedger.clampSeq());
        expect(relLedger.liveTopForMutation(rel.el), `${label}: liveTopForMutation`).toBe(
          absLedger.liveTopForMutation(abs.el),
        );
      }
    },
  );
});
