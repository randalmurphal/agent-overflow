import { describe, expect, it } from 'vitest';
import { makeHarness, type Harness, installSpringHarness } from '../../../test/helpers/springHarness';
import { observeDisplayFrameStepMs } from './cadence';
import { createAnimationFrameBatcher } from '../animationFrameBatcher';
import { setDocumentResumeAtForTest } from './documentResume';

const { frame, displacements, now, advanceClock, pendingRafCount } = installSpringHarness();

function firstFrameDisplacement(h: Harness, target: number, dt: number, animationTs?: number): number {
  h.setTarget(target);
  h.spring.markTargetChanged();
  h.spring.start();
  const before = h.getScrollTop();
  frame(dt, animationTs);
  return h.getScrollTop() - before;
}

describe('spring frame ownership', () => {
  it('retires a detached element and allows the next attachment to start a fresh chase', () => {
    const h = makeHarness();
    h.setTarget(300);
    h.setAttached(false);
    h.spring.start();
    frame();
    expect(h.spring.isActive()).toBe(false);
    expect(h.writes).toHaveLength(0);

    h.setAttached(true);
    h.spring.start();
    frame();
    expect(h.spring.isActive()).toBe(true);
    expect(h.getScrollTop()).toBeGreaterThan(0);
    h.setAttached(false);
    frame();
    expect(h.spring.isActive()).toBe(false);
    expect(h.velocity()).toBe(0);
    h.setAttached(true);
    h.spring.start();
    frame();
    expect(h.spring.isActive()).toBe(true);
  });

  it('coalesces concurrent pane chases onto one native animation frame', () => {
    const left = makeHarness();
    const right = makeHarness();
    left.setTarget(300);
    right.setTarget(450);
    left.spring.markTargetChanged();
    right.spring.markTargetChanged();

    left.spring.start();
    right.spring.start();

    expect(pendingRafCount()).toBe(1);
    frame();
    expect(left.getScrollTop()).toBeGreaterThan(0);
    expect(right.getScrollTop()).toBeGreaterThan(0);
    expect(pendingRafCount()).toBe(1);
  });
});

describe('spring velocity cap', () => {
  it('bounds per-frame displacement on a large chase instead of a distance-proportional zoom', () => {
    const h = makeHarness();
    h.setTarget(900);
    h.spring.markTargetChanged();
    h.spring.start();

    const moves = displacements(h, 90);
    // Uncapped, a 900px chase peaks near ~0.12·D ≈ 100px/frame. The cap
    // holds every frame to SPRING_MAX_VELOCITY_PX_PER_FRAME (27) — small
    // epsilon for the fractional-step integration.
    for (const move of moves) {
      expect(move).toBeLessThanOrEqual(27.5);
    }
    // The slew ramp spools floor→cap over ~29 frames; the chase then
    // genuinely cruises AT the cap and still gets there.
    expect(Math.max(...moves)).toBeGreaterThan(26.5);
    expect(h.getScrollTop()).toBeGreaterThan(850);
  });

  it('bounds a stalled frame to a single step instead of paying the whole gap', () => {
    const h = makeHarness();
    h.setTarget(900);
    h.spring.markTargetChanged();
    h.spring.start();
    for (let i = 0; i < 35; i++) frame(); // spool past the slew ramp to capped cruise

    const before = h.getScrollTop();
    frame(100); // stall: dtFrames = 6, clamped to SPRING_MAX_CATCHUP_STEPS (1)
    const move = h.getScrollTop() - before;
    // ONE capped step: the resume tick advances no further than an
    // ordinary cruising frame, so a stall can never present as a jump.
    // Stalls are routine on WebKit (2026-08-05 measurement: 6–7 per chase), and
    // the lost time is recovered by the spring's distance term over the
    // following frames, not paid off in this write.
    expect(move).toBeLessThanOrEqual(27.5);
    // Still real motion — a stall must not stall the chase.
    expect(move).toBeGreaterThan(20);
  });

  it('caps downward (shrink-follow) chases symmetrically', () => {
    const h = makeHarness();
    h.setTarget(900);
    h.spring.markTargetChanged();
    h.spring.start();
    for (let i = 0; i < 70; i++) frame();
    expect(h.getScrollTop()).toBeGreaterThan(850);

    // Content shrinks far below the current position mid-follow.
    h.setTarget(100);
    h.spring.markTargetChanged();
    const moves = displacements(h, 40);
    for (const move of moves) {
      expect(move).toBeGreaterThanOrEqual(-27.5);
    }
  });
});

describe('resume snap', () => {
  function catchupSnaps(h: Harness): { caller: string; value: number }[] {
    return h.writes.filter((write) => write.caller === 'spring.catchupSnap');
  }

  it('a live >viewport structural mount NEVER snaps — full bounded glide (hard requirement)', () => {
    const h = makeHarness({ clientHeight: 600 });
    // A huge diff card mounts in one frame mid-follow: rAF is ticking
    // normally and the document never went hidden. Distance alone must
    // not be read as a stall.
    h.setTarget(5000);
    h.spring.markTargetChanged();
    h.spring.start();

    const moves = displacements(h, 200);
    expect(catchupSnaps(h)).toHaveLength(0);
    for (const move of moves) {
      expect(move).toBeLessThanOrEqual(27.5);
    }
    expect(h.getScrollTop()).toBeGreaterThan(4700);
  });

  it('snaps the whole backlog when the tick carries a real rAF stall gap', () => {
    const h = makeHarness({ clientHeight: 600 });
    h.setTarget(300);
    h.spring.markTargetChanged();
    h.spring.start();
    frame();
    frame(); // chase established; lastTickAt is live

    // Occlusion: rAF frozen for 5s while content grew far past the
    // viewport. The first resumed tick carries the whole gap; nothing in
    // the backlog was watched, so nothing of it animates.
    h.setTarget(6000);
    h.spring.markTargetChanged();
    frame(5000);

    const snaps = catchupSnaps(h);
    expect(snaps).toHaveLength(1);
    expect(snaps[0].value).toBe(6000); // the full target — zero residual glide
    expect(h.getScrollTop()).toBe(6000);
    // Nothing left to chase: the frames after the snap hold still.
    const moves = displacements(h, 10);
    for (const move of moves) {
      expect(Math.abs(move)).toBeLessThanOrEqual(1);
    }
  });

  it('growth arriving after the snap ramps up as a cold onset, not carried cruise', () => {
    const h = makeHarness({ clientHeight: 600 });
    h.setTarget(300);
    h.spring.markTargetChanged();
    h.spring.start();
    frame();
    frame();
    h.setTarget(6000);
    h.spring.markTargetChanged();
    frame(5000); // snap lands at 6000, velocity reset to standstill

    // Live content resumes: the next growth is ordinary follow and must
    // start from the acceleration ramp, not inherit cap speed.
    h.setTarget(6400);
    h.spring.markTargetChanged();
    const moves = displacements(h, 3);
    expect(Math.abs(moves[0])).toBeLessThan(10);
  });

  it('snaps a fresh chase started shortly after the document resumed visibility', () => {
    const h = makeHarness({ clientHeight: 600 });
    // visibilitychange → visible fired just now (text smoothers snapped
    // to the wire, creating the backlog); the chase starts fresh with no
    // prior tick to carry the rAF gap.
    setDocumentResumeAtForTest(now());
    h.setTarget(5000);
    h.spring.markTargetChanged();
    h.spring.start();

    frame();
    expect(catchupSnaps(h)[0]?.value).toBe(5000);
    expect(h.getScrollTop()).toBe(5000);

    // One-shot per resume: a subsequent live structural mount within 2s glides.
    h.setTarget(5400);
    h.spring.markTargetChanged();
    frame();
    expect(catchupSnaps(h)).toHaveLength(1);
    expect(h.getScrollTop()).toBeLessThan(5400);
  });

  it('does not snap live content within 2s after a managed catch-up consumed the resume', () => {
    const h = makeHarness({ clientHeight: 600 });
    setDocumentResumeAtForTest(now());
    h.spring.consumeDocumentResume();
    h.setTarget(400);
    h.spring.markTargetChanged();
    h.spring.start();
    frame();
    expect(catchupSnaps(h)).toHaveLength(0);
    expect(h.getScrollTop()).toBeGreaterThan(0);
    expect(h.getScrollTop()).toBeLessThan(400);
  });

  it('stops snapping a fresh chase once the resume window has passed', () => {
    // The resume snap treats every fresh >viewport chase within
    // RESUME_CLAMP_WINDOW_MS (2000ms) of a visibilitychange→visible as
    // tab-return backlog and places it instantly — a deliberate tradeoff
    // that also snaps a legitimate large structural mount (big diff
    // card) landing in that window. This pins the window's EDGE: past
    // 2000ms the same chase is a real mount again and must glide from
    // its true start with no cut.
    const h = makeHarness({ clientHeight: 600 });
    setDocumentResumeAtForTest(now());
    advanceClock(2001); // idle past the window, no spring running
    h.setTarget(5000);
    h.spring.markTargetChanged();
    h.spring.start();
    frame();
    expect(catchupSnaps(h)).toHaveLength(0);
  });

  it('never engages on a short few-line backlog even under a stall gap', () => {
    const h = makeHarness({ clientHeight: 600 });
    h.setTarget(40);
    h.spring.markTargetChanged();
    h.spring.start();
    frame();

    // Remaining distance (~110px) is below min(160px, 25% of 600px = 150px),
    // so it glides smoothly instead of snapping.
    h.setTarget(120);
    h.spring.markTargetChanged();
    frame(5000);
    for (let i = 0; i < 60; i++) frame();
    expect(catchupSnaps(h)).toHaveLength(0);
    expect(h.getScrollTop()).toBeGreaterThan(100);
  });

  it('snaps a shrink-follow backlog symmetrically', () => {
    const h = makeHarness({ clientHeight: 600 });
    h.setTarget(900);
    h.spring.markTargetChanged();
    h.spring.start();
    for (let i = 0; i < 70; i++) frame();
    expect(h.getScrollTop()).toBeGreaterThan(850);

    // Content collapses far above the current position while rAF was
    // frozen (stall gap on the resumed tick).
    h.setTarget(100);
    h.spring.markTargetChanged();
    frame(5000);
    expect(catchupSnaps(h)[0]?.value).toBe(100);
    expect(h.getScrollTop()).toBe(100);
  });

  it('stays inert when the viewport is unmeasured (clientHeight 0)', () => {
    const h = makeHarness();
    h.setTarget(300);
    h.spring.markTargetChanged();
    h.spring.start();
    frame();

    h.setTarget(5000);
    h.spring.markTargetChanged();
    frame(5000);
    for (let i = 0; i < 8; i++) frame();
    expect(catchupSnaps(h)).toHaveLength(0);
    // Old behavior preserved: bounded glide from the original position.
    expect(h.getScrollTop()).toBeLessThan(600);
  });
});

describe('momentum carry across catch-up', () => {
  // Force a mid-chase catch-up with a known above-floor remnant: chase a
  // distant target for a few frames, then move the target to exactly the
  // current position (content shrank to where the viewport is). The next
  // tick runs the caught-up branch with the remnant velocity intact.
  function catchUpWithRemnant(h: Harness, chaseTarget: number, buildFrames: number): void {
    h.setTarget(chaseTarget);
    h.spring.markTargetChanged();
    h.spring.start();
    for (let i = 0; i < buildFrames; i++) frame();
    h.setTarget(h.getScrollTop());
    h.spring.markTargetChanged();
    frame(); // caught-up tick — carry rule applies here
  }

  it('clamps an above-ceiling remnant to the carry ceiling instead of zeroing it (no dead stop)', () => {
    const h = makeHarness();
    // ~20 frames into a 300px chase the slew ramp has the velocity well
    // above the ceiling (4).
    catchUpWithRemnant(h, 300, 20);

    // Next line-sized growth: the carried remnant (clamped to 4, one
    // parked-frame decay → ~3.57) integrates well above the decel
    // envelope, which shapes the first frame to 0.09·20 = 1.8. A cold
    // start (the old zeroing) would enter at the floor-based slew ramp
    // (~1.10, asserted below) — carry is what keeps the next quantum
    // measurably in motion.
    h.setTarget(h.getTarget() + 20);
    h.spring.markTargetChanged();
    frame();
    const firstFrameVelocity = h.velocity();
    expect(firstFrameVelocity).toBeGreaterThan(1.7);
    expect(firstFrameVelocity).toBeLessThan(1.9);
  });

  it('sheds all momentum once the retain window has lapsed', () => {
    const h = makeHarness();
    catchUpWithRemnant(h, 300, 20);
    // Idle past the retain window (350ms) with no target changes; the
    // spring settles (sentinel under 'spring' mode keeps it alive).
    for (let i = 0; i < 30; i++) frame();

    // A fresh growth after the gap starts cold — no carried velocity.
    // A cold start's first frame is the floor-based slew ramp: the
    // 60Hz phase-lock floor (1.0) × the ramp factor (1.10) ≈ 1.10,
    // clearly below the envelope-clamped carried-momentum value (1.8)
    // asserted above.
    h.setTarget(h.getTarget() + 20);
    h.spring.markTargetChanged();
    frame();
    const firstFrameVelocity = h.velocity();
    expect(firstFrameVelocity).toBeGreaterThan(1.05);
    expect(firstFrameVelocity).toBeLessThan(1.2);
  });
});

describe('spring sentinel hold', () => {
  it('does not force synchronous DOM geometry reads while parked in sentinel hold', () => {
    const h = makeHarness({ clientHeight: 600 });
    h.setTarget(120);
    h.spring.markTargetChanged();
    h.spring.start();
    for (let i = 0; i < 60; i++) frame();
    expect(h.getScrollTop()).toBe(120);
    expect(h.spring.isActive()).toBe(true);

    // Park past the retain window into sentinel hold and run 40 idle ticks.
    const readsBefore = h.forcedGeometryReads();
    for (let i = 0; i < 40; i++) frame();
    expect(h.spring.isActive()).toBe(true);
    expect(h.forcedGeometryReads()).toBe(readsBefore);
  });

  it('closes a 1px fractional gap on arrival but glides smoothly instead of snapping when live DOM grew >1px before RO', () => {
    // 1. Live DOM is +1px past the cached target at sentinel entry: closes the 1px rounding gap.
    const rounding = makeHarness({ clientHeight: 600 });
    rounding.setTarget(40);
    rounding.spring.markTargetChanged();
    rounding.spring.start();
    // Set the unobserved live DOM target before arrival + retain-window expiry triggers sentinel entry.
    rounding.setUnobservedLiveTarget(41);
    for (let i = 0; i < 90; i++) frame();
    expect(rounding.getScrollTop()).toBe(41);
    expect(rounding.writes.at(-1)).toEqual({ caller: 'spring.arrive', value: 41 });

    // 2. Live DOM grew +26px (new row mounted before RO fired) right at sentinel entry:
    //    must NOT snap via `spring.arrive`; must glide across the 26px across multiple frames.
    const growth = makeHarness({ clientHeight: 600 });
    growth.setTarget(40);
    growth.spring.markTargetChanged();
    growth.spring.start();
    // Advance until right as the spring reaches 40 (still before forced arrival read).
    for (let i = 0; i < 90 && growth.getScrollTop() < 39.5; i++) frame();
    expect(growth.forcedGeometryReads()).toBe(0);
    growth.writes.length = 0;
    growth.setUnobservedLiveTarget(66);
    for (let i = 0; i < 90; i++) frame();
    expect(growth.getScrollTop()).toBe(66);
    expect(growth.writes.find((w) => w.caller === 'spring.arrive' && w.value === 66)).toBeUndefined();
    expect(growth.writes.filter((w) => w.caller === 'spring.tick').length).toBeGreaterThan(3);
  });
});

describe('spring display cadence seeding', () => {
  it('seeds frame 1 of a subsequent 240Hz chase from learned display cadence instead of leaping 4x', () => {
    const h = makeHarness();
    const dt240 = 1000 / 240;
    // Warm the display cadence EMA on a 240Hz chase until it settles cleanly.
    h.setTarget(100);
    h.spring.markTargetChanged();
    h.spring.start();
    h.setLiveContentActive(false);
    for (let i = 0; i < 480 && h.spring.isActive(); i++) frame(dt240);
    expect(h.spring.isActive()).toBe(false);
    expect(h.getScrollTop()).toBe(100);

    // Start a fresh chase after the prior one ended: frame 1 must advance a
    // 240Hz fraction (~0.25x of a 60Hz frame, <= 0.45px), not a full 60Hz leap (~1.1px).
    const frame1Move = firstFrameDisplacement(h, 140, dt240);
    expect(frame1Move).toBeGreaterThan(0.15);
    expect(frame1Move).toBeLessThan(0.45);
  });

  it('steps an untrained cold spring at 240Hz cadence on frame 1 instead of leaping 16.67ms', () => {
    const frame1Move = firstFrameDisplacement(makeHarness(), 40, 1000 / 240);
    expect(frame1Move).toBeGreaterThan(0.15);
    expect(frame1Move).toBeLessThan(0.45);
  });

  it('seeds a newly mounted spring from shared observed 240Hz display cadence', () => {
    const dt240 = 1000 / 240;
    for (let i = 0; i < 6; i++) observeDisplayFrameStepMs(dt240);

    // Even if frame 1 arrives with zero elapsed clock delta from start(),
    // the shared observed cadence keeps frame 1 at 240Hz scale.
    const frame1Move = firstFrameDisplacement(makeHarness(), 40, 0);
    expect(frame1Move).toBeGreaterThan(0.15);
    expect(frame1Move).toBeLessThan(0.45);
  });

  it('updates a parked 60Hz spring to 240Hz cadence after another animation establishes a monitor change', () => {
    const dt60 = 1000 / 60;
    const dt240 = 1000 / 240;

    // Spring A trains on 60Hz and parks.
    const a = makeHarness();
    a.setTarget(80);
    a.spring.markTargetChanged();
    a.spring.start();
    a.setLiveContentActive(false);
    for (let i = 0; i < 120 && a.spring.isActive(); i++) frame(dt60);
    expect(a.spring.isActive()).toBe(false);

    // Window moves to 240Hz; Spring B runs and establishes 240Hz shared cadence.
    const b = makeHarness();
    b.setTarget(40);
    b.spring.markTargetChanged();
    b.spring.start();
    for (let i = 0; i < 10; i++) frame(dt240);
    b.spring.cancel();

    // Parked Spring A wakes on the 240Hz monitor: frame 1 must step at 240Hz
    // scale instead of reusing its stale 60Hz local estimate.
    const frame1Move = firstFrameDisplacement(a, 120, 0);
    expect(frame1Move).toBeGreaterThan(0.15);
    expect(frame1Move).toBeLessThan(0.45);

    // Move back to 60Hz via Spring B; Spring A adopts 60Hz on its next wake.
    b.setTarget(120);
    b.spring.markTargetChanged();
    b.spring.start();
    for (let i = 0; i < 10; i++) frame(dt60);
    b.spring.cancel();

    a.spring.cancel();
    expect(firstFrameDisplacement(a, 200, 0)).toBeGreaterThan(0.8);
  });

  it('does not let one missed frame across three concurrent springs trigger a 60Hz cadence switch', () => {
    const dt240 = 1000 / 240;
    const dt60 = 1000 / 60;

    // Three springs run simultaneously on a 240Hz display.
    const springs = [makeHarness(), makeHarness(), makeHarness()];
    for (const h of springs) {
      h.setTarget(400);
      h.spring.markTargetChanged();
      h.spring.start();
    }
    for (let i = 0; i < 8; i++) frame(dt240);

    // One delayed 16.67ms frame shared by all three springs must record a
    // single frame observation (1 vote), not 3 votes that snap cadence to 60Hz.
    frame(dt60);
    frame(dt240);

    for (const h of springs) h.spring.cancel();

    const frame1Move = firstFrameDisplacement(makeHarness(), 40, 0);
    expect(frame1Move).toBeGreaterThan(0.15);
    expect(frame1Move).toBeLessThan(0.45);
  });

  it('ignores spaced one-shot batcher flushes so they cannot drag a 240Hz estimate down to 60Hz', () => {
    const dt240 = 1000 / 240;
    const dt60 = 1000 / 60;

    // Train shared cadence to 240Hz with a continuous spring, then stop.
    const trainer = makeHarness();
    trainer.setTarget(400);
    trainer.spring.markTargetChanged();
    trainer.spring.start();
    for (let i = 0; i < 8; i++) frame(dt240);
    trainer.spring.cancel();

    // Issue three one-shot batcher callbacks (like item-event flushes) spaced
    // 16.67ms apart with no continuous rAF chain between them.
    const oneShot = createAnimationFrameBatcher('item-event-flush');
    for (let i = 0; i < 3; i++) {
      oneShot.request(() => {});
      frame(dt60);
    }

    // Next spring frame 1 must still seed at 240Hz scale, not 60Hz.
    const frame1Move = firstFrameDisplacement(makeHarness(), 40, 0);
    expect(frame1Move).toBeGreaterThan(0.15);
    expect(frame1Move).toBeLessThan(0.45);
  });

  it('bounds untrained frame 1 by wall elapsed time when presentation timestamp equals start time', () => {
    const startTs = now();
    // Wall clock advances 4.17ms while presentation timestamp equals startTs.
    const frame1Move = firstFrameDisplacement(makeHarness(), 40, 1000 / 240, startTs);
    expect(frame1Move).toBeGreaterThan(0.15);
    expect(frame1Move).toBeLessThan(0.45);
  });

  it('bounds frame 1 to at most one 60Hz step after a slow ~49ms mount frame polluted shared cadence', () => {
    observeDisplayFrameStepMs(49, 49);
    // Baseline: a 60Hz frame 1 on a 40px target moves ~1.1px; an uncapped 49ms
    // shared period would leap multiple frames on frame 1.
    const move = firstFrameDisplacement(makeHarness(), 40, 1000 / 60);
    expect(move).toBeLessThan(1.3);
  });
});
