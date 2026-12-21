// Activity-run auto-collapse against a real layout engine: the zero-motion
// proof. The unit suites verify the registry hold, the geometry predicate,
// and the gate's refusals — what only a real browser can verify is the claim
// the whole design stands on: releasing a held-open run moves NOTHING the
// reader can see, whether the run's row is still mounted (row-observer
// compensation) or long unmounted (estimate swap + the anchored
// transaction's restore).
import { tick } from 'svelte';
import { describe, expect, it } from 'vitest';
// Real production cascade: the clip's cap and every row height come from
// app.css, and eligibility distances are measured against them.
import '../../../app.css';
import { makeItem } from '../../../test/helpers/chat';
import { makeSettings } from '../../../test/helpers/settings';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { raf, waitFor, wheelIntent } from '../../../test/helpers/browserFrames';
import { updateSettingsPatch } from '../../stores/settings.svelte';
import {
  distanceToBottom,
  mountTimeline,
  setupTimelineHarness,
  userScrollTo,
  waitForQuietBottom,
  type MountedTimeline,
  type QuietBottomOptions,
} from '../../../test/helpers/timelineBrowserHarness';
import type { Item } from '../../types/models';

setupTimelineHarness();

const QUIET_BOTTOM: QuietBottomOptions = { epsilonPx: 2, stableFrames: 12, frameBudget: 480 };
/** Enough rows to overflow the clip's cap, so collapsing removes real height. */
const RUN_ROWS = 20;
/** Rects are fractional (fonts, borders, DPR). */
const DRIFT_PX = 1;

function tool(id: string, index: number, threadId: string): Item {
  return makeItem({
    id,
    threadId,
    itemIndex: index,
    kind: 'tool_call',
    toolName: 'Bash',
    summary: `Bash: inspect fixture ${id}`,
    createdAt: index,
    updatedAt: index,
  });
}

function prose(id: string, index: number, threadId: string, tall = false): Item {
  const lead = `Reply ${id}: prose breaks the rail, so the run before it can never grow again.`;
  const summary = tall
    ? [
        lead,
        `The gate measures distance from the tail in content space, so filler like this is what pushes a settled run past a viewport of scrollback — paragraph two of reply ${id} exists purely to take up honest rendered height.`,
        `And a third paragraph, because the fixture needs each of these rows to cost real pixels against the production cascade rather than a one-line estimate — reply ${id} closes here.`,
      ].join('\n\n')
    : lead;
  return makeItem({
    id,
    threadId,
    itemIndex: index,
    summary,
    createdAt: index,
    updatedAt: index,
  });
}

/** Shadow the readonly browser visibility accessor for one lifecycle case. */
async function withVisibilityState(
  run: (setVisibility: (state: DocumentVisibilityState) => void) => Promise<void>,
): Promise<void> {
  const ownDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
  let state: DocumentVisibilityState = 'visible';
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    get: () => state,
  });
  const setVisibility = (next: DocumentVisibilityState): void => {
    state = next;
    document.dispatchEvent(new Event('visibilitychange'));
  };
  try {
    await run(setVisibility);
  } finally {
    if (ownDescriptor) Object.defineProperty(document, 'visibilityState', ownDescriptor);
    else delete (document as unknown as Record<string, unknown>).visibilityState;
  }
}

describe('activity run — auto-collapse off-screen', () => {
  const THREAD_ID = 'thread-run-autocollapse';

  // Two runs: a finished one — the reference for what a header-only run
  // measures — and the live one under test, separated by prose.
  const REFERENCE_ROWS = 3;
  const FIRST_RUN_INDEX = REFERENCE_ROWS + 1;
  const AFTER_RUN_INDEX = FIRST_RUN_INDEX + RUN_ROWS;

  function items(): Item[] {
    const built: Item[] = [];
    for (let i = 0; i < REFERENCE_ROWS; i += 1) built.push(tool(`b${i}`, i, THREAD_ID));
    built.push(prose('p0', REFERENCE_ROWS, THREAD_ID));
    for (let i = 0; i < RUN_ROWS; i += 1) {
      built.push(tool(`a${i}`, FIRST_RUN_INDEX + i, THREAD_ID));
    }
    return built;
  }

  function clip(scrollEl: HTMLElement): HTMLElement | null {
    return scrollEl.querySelector('[data-testid="activity-run-clip"]');
  }

  function runEl(scrollEl: HTMLElement, runId: string): HTMLElement | null {
    return scrollEl.querySelector(`[data-run-id="${runId}"]`);
  }

  async function mountHeldOpenSettledRun(): Promise<
    MountedTimeline & { runId: string; lastProse: Item }
  > {
    // The harness installs GetSettings only; changing one needs the write
    // side too, and a missing mock means the default silently stands — a
    // header-only run and a vacuous suite.
    setBindingMock('UpdateSettings', async (patch: unknown) =>
      makeSettings(patch as Parameters<typeof makeSettings>[0]));
    // ONE patch, not two: the mock answers with defaults + patch, so a
    // second call would hand back a settings object with the first key
    // reset. The engagement blockers below are diff-card overrides, and an
    // override only exists as the negation of the current default — pinning
    // collapseDiffPreviews on makes `true` the reader deviation the gate
    // must respect and `false` the write that retires it. No diff card
    // renders in this fixture, so that setting costs no geometry.
    await updateSettingsPatch({ collapseDiffPreviews: true });
    const mountedTimeline = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    const { pane, scrollEl } = mountedTimeline;
    // Expanded default, live run: open clip, exactly one (the reference run
    // is header-only). If this renders header-only, everything below is
    // vacuous.
    expect(scrollEl.querySelectorAll('[data-testid="activity-run-clip"]')).toHaveLength(1);
    const subject = clip(scrollEl)!.closest('[data-run-id]') as HTMLElement;
    const runId = subject.dataset.runId!;
    expect(subject.dataset.live).toBe('true');

    // Every append below goes through `applyProviderItemUpserts`, the
    // wire's entry point: it is the one upsert path that arms the
    // structural spring, and an arm is what retires the controller's
    // cold-load settle window. `pane.upsertItem` merges without arming,
    // so its growth inside that window sync-pins as a load correction
    // and the glide these tests measure never happens.
    // Prose settles the run. The old behavior closed the clip here; the new
    // one holds it open — nobody has moved on yet.
    const lastProse = prose('p1', AFTER_RUN_INDEX, THREAD_ID);
    pane.applyProviderItemUpserts([lastProse]);
    await waitForQuietBottom(scrollEl, 'settle after closing prose', QUIET_BOTTOM);
    expect(subject.dataset.live).toBe('false');
    expect(subject.dataset.collapsed).toBe('false');
    expect(clip(scrollEl)).not.toBeNull();
    return { ...mountedTimeline, runId, lastProse };
  }

  /** Append `count` prose rows after the run and settle back to the bottom. */
  async function growTail(
    mounted: MountedTimeline,
    count: number,
    tall: boolean,
  ): Promise<Item> {
    let last: Item | undefined;
    for (let i = 0; i < count; i += 1) {
      last = prose(`t${i}`, AFTER_RUN_INDEX + 1 + i, THREAD_ID, tall);
      mounted.pane.applyProviderItemUpserts([last]);
    }
    await waitForQuietBottom(mounted.scrollEl, 'tail growth settle', QUIET_BOTTOM);
    return last!;
  }

  /**
   * Record the anchor row's viewport position, fire `trigger`, then keep
   * sampling every frame until `done` has held for ten frames. The
   * zero-motion assertions run over exactly this record — the first sample
   * predates the trigger, so a jump on the trigger's own flush cannot hide.
   */
  async function sampleTopsUntil(
    anchorEl: () => HTMLElement,
    trigger: () => void,
    done: () => boolean,
    label: string,
  ): Promise<number[]> {
    const tops: number[] = [anchorEl().getBoundingClientRect().top];
    trigger();
    let doneFrames = 0;
    for (let i = 0; i < 300 && doneFrames < 10; i += 1) {
      await raf();
      tops.push(anchorEl().getBoundingClientRect().top);
      if (done()) doneFrames += 1;
    }
    if (doneFrames === 0) throw new Error(`timed out sampling: ${label}`);
    return tops;
  }

  function expectNoFrameMotion(tops: number[]): void {
    for (let i = 1; i < tops.length; i += 1) {
      expect(Math.abs(tops[i] - tops[i - 1])).toBeLessThanOrEqual(DRIFT_PX);
    }
    expect(Math.abs(tops[tops.length - 1] - tops[0])).toBeLessThanOrEqual(DRIFT_PX);
  }

  it('collapses a mounted off-screen run without moving the reader a pixel', async () => {
    const mounted = await mountHeldOpenSettledRun();
    const { pane, scrollEl, runId } = mounted;
    // An engagement blocker, so the release fires when THIS test says so —
    // not mid-glide during the growth below, where the spring's own motion
    // would drown the measurement. `true` is the deviation only because the
    // harness pins collapseDiffPreviews on; writing the default back is what
    // clears the entry (see liveDiffOverride).
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', true);

    // Enough scrollback to be eligible (~1000px, past the viewport and the
    // tail-distance threshold), little enough that the run's row stays well
    // inside the virtualizer's 1800px buffer: this is the mounted-row
    // compensation path.
    const lastProse = await growTail(mounted, 6, true);
    const subject = runEl(scrollEl, runId);
    expect(subject).not.toBeNull();
    // Off-screen above, and still open: engagement blocked the release
    // through the real trigger cascade.
    expect(subject!.getBoundingClientRect().bottom).toBeLessThan(
      scrollEl.getBoundingClientRect().top,
    );
    expect(subject!.dataset.collapsed).toBe('false');

    // Deliver the end of scrolling with no change in geometry. Only
    // the quiet pass it schedules can release the run.
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', false);
    const anchor = () =>
      scrollEl.querySelector(`[data-item-id="${lastProse.id}"]`) as HTMLElement;
    const tops = await sampleTopsUntil(
      anchor,
      () => scrollEl.dispatchEvent(new Event('scrollend')),
      () => runEl(scrollEl, runId)?.dataset.collapsed === 'true',
      'mounted run to auto-collapse',
    );

    expectNoFrameMotion(tops);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);
    expect(clip(scrollEl)).toBeNull();
    // The end state is indistinguishable from a run that was never open —
    // priced against the reference run in the same fixture, because the
    // run's own box adds a line of its own either way.
    const reference = scrollEl.querySelector(
      '[data-testid="activity-run"]',
    ) as HTMLElement;
    expect(reference.dataset.runId).not.toBe(runId);
    expect(
      Math.abs(
        runEl(scrollEl, runId)!.getBoundingClientRect().height
          - reference.getBoundingClientRect().height,
      ),
    ).toBeLessThanOrEqual(DRIFT_PX);
  });

  it('keeps a live clip scroll local when a tool arrives before its scroll event', async () => {
    const { host, pane, scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    host.style.height = '160px';
    await waitForQuietBottom(scrollEl, 'short pane', QUIET_BOTTOM);
    const inner = clip(scrollEl)!;
    const run = inner.closest<HTMLElement>('[data-run-id]')!;
    expect(run.dataset.live).toBe('true');
    expect(inner.scrollTop).toBeGreaterThan(40);
    await userScrollTo(scrollEl, scrollEl.scrollTop - 50, 2);
    const view = scrollEl.getBoundingClientRect();
    const hit = document.elementFromPoint(view.left + view.width / 2, view.top + 1)!;
    expect(hit.closest('[data-run-child]')).not.toBeNull();
    const before = run.getBoundingClientRect();
    const outerTop = scrollEl.scrollTop;
    const innerTop = inner.scrollTop;

    inner.scrollTop -= 40;
    pane.applyProviderItemUpserts([tool('extra', AFTER_RUN_INDEX, THREAD_ID)]);
    await tick();
    await tick();
    expect(inner.querySelector('[data-run-key$=":extra"]')).not.toBeNull();
    expect(inner.scrollTop).toBe(innerTop - 40);
    expect(run.getBoundingClientRect().height).toBe(before.height);
    expect(run.getBoundingClientRect().top).toBe(before.top);
    expect(scrollEl.scrollTop).toBe(outerTop);
    await raf();
    await raf();
    expect(run.getBoundingClientRect().top).toBe(before.top);
    expect(scrollEl.scrollTop).toBe(outerTop);
  });

  it('keeps the first wheel step when a run folds above a streaming reply before scrollend', async () => {
    const { pane, scrollEl, runId } = await mountHeldOpenSettledRun();
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', true);
    const reply = {
      ...prose('report', AFTER_RUN_INDEX + 1, THREAD_ID),
      status: 'streaming' as const,
      summary: Array.from({ length: 44 }, (_, i) => `${i + 1}. Report entry ${i}`).join('\n'),
    };
    pane.applyProviderItemUpserts([reply]);
    await waitForQuietBottom(scrollEl, 'streaming report', QUIET_BOTTOM);
    const run = runEl(scrollEl, runId)!;
    expect(run.getBoundingClientRect().bottom).toBeLessThan(scrollEl.getBoundingClientRect().top);
    const line = scrollEl.querySelector('[data-item-id="report"] li:nth-child(32)')!;
    const start = line.getBoundingClientRect().top;
    const height = scrollEl.scrollHeight;

    // The fold has been requested, but its resize can arrive between
    // the first wheel movement and the browser ending the gesture.
    const hold = (event: Event) => event.stopImmediatePropagation();
    scrollEl.addEventListener('scrollend', hold, true);
    try {
      pane.setDiffCardExpanded('a5', 'src/blocker.ts', false);
      pane.activityRuns.releaseOpenedLive([runId]);
      wheelIntent(scrollEl, -120);
      scrollEl.scrollTop -= 120;
      scrollEl.dispatchEvent(new Event('scroll'));
      await waitFor(() => run.dataset.collapsed === 'true', 'run to fold');
      await raf();
      await raf();
      expect(line.getBoundingClientRect().top - start).toBeCloseTo(120, 0);
    } finally {
      scrollEl.removeEventListener('scrollend', hold, true);
    }
    scrollEl.dispatchEvent(new Event('scrollend'));
    await raf();
    expect(scrollEl.scrollHeight).toBeLessThan(height - 120);
    expect(line.getBoundingClientRect().top - start).toBeCloseTo(120, 0);
  });

  it('collapses an unmounted run purely in estimate space, still moving nothing', async () => {
    const mounted = await mountHeldOpenSettledRun();
    const { pane, scrollEl, runId } = mounted;
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', true);

    // Tall scrollback: the run's row leaves the virtualizer's buffer
    // entirely, so its collapse can only be an engine-side estimate change —
    // the path with no ResizeObserver to catch a mistake.
    const lastProse = await growTail(mounted, 14, true);
    expect(runEl(scrollEl, runId)).toBeNull();
    expect(pane.activityRuns.openedLiveRunIds()).toContain(runId);

    // Same scroll-end trigger as the mounted test: no geometry may change,
    // so the release below is attributable to the gate alone.
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', false);
    const anchor = () =>
      scrollEl.querySelector(`[data-item-id="${lastProse.id}"]`) as HTMLElement;
    const tops = await sampleTopsUntil(
      anchor,
      () => scrollEl.dispatchEvent(new Event('scrollend')),
      () => pane.activityRuns.openedLiveRunIds().length === 0,
      'unmounted run to auto-collapse',
    );

    expectNoFrameMotion(tops);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);

    // Scrolling back up finds a chip, not a reopened clip.
    await userScrollTo(scrollEl, 0);
    await waitFor(
      () => runEl(scrollEl, runId) !== null,
      'released run to remount as a chip',
    );
    expect(runEl(scrollEl, runId)!.dataset.collapsed).toBe('true');
    expect(clip(scrollEl)).toBeNull();
  });

  it('defers a release that becomes eligible mid-glide until the spring settles', async () => {
    const mounted = await mountHeldOpenSettledRun();
    const { pane, scrollEl, runId } = mounted;

    // One unwaited burst: the appends arm the structural spring and the
    // viewport glides down ~a thousand pixels — and that same growth is
    // what pushes the held run past the tail-distance threshold. The
    // gate's structural passes land while the glide is still running; a
    // release from one of them would reach `restoreBottomEdge` as a
    // direct write and snap the animation. The gate must stand down until
    // the settle's scrollend instead.
    for (let i = 0; i < 6; i += 1) {
      pane.applyProviderItemUpserts([prose(`t${i}`, AFTER_RUN_INDEX + 1 + i, THREAD_ID, true)]);
    }

    // Sample every frame until the hold is gone AND the viewport has been
    // at rest on the bottom for ten frames (or the budget runs out).
    const samples: { distance: number; held: boolean }[] = [];
    let quietFrames = 0;
    for (let i = 0; i < 600 && quietFrames < 10; i += 1) {
      await raf();
      const held = pane.activityRuns.openedLiveRunIds().length > 0;
      const distance = distanceToBottom(scrollEl);
      samples.push({ distance, held });
      if (!held && distance <= QUIET_BOTTOM.epsilonPx) quietFrames += 1;
      else quietFrames = 0;
    }
    expect(quietFrames).toBe(10);

    // The glide really happened — the burst was not absorbed in a single
    // frame — and no frame ever observed the hold released while the
    // viewport was still in flight. A release seen mid-flight is exactly
    // the animation-to-snap regression this test guards.
    expect(samples.some((s) => s.distance > QUIET_BOTTOM.epsilonPx)).toBe(true);
    for (const sample of samples) {
      if (!sample.held) {
        expect(sample.distance).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);
      }
    }
    expect(runEl(scrollEl, runId)!.dataset.collapsed).toBe('true');
  });

  it('does not auto-collapse while hidden or before fresh resume geometry', async () => {
    const mounted = await mountHeldOpenSettledRun();
    const { pane, scrollEl, runId } = mounted;
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', true);

    // Park the run fully above the bottom-pinned viewport and beyond the
    // tail-distance threshold, but keep it held so visibility controls the
    // exact release edge below.
    const lastProse = await growTail(mounted, 6, true);
    expect(runEl(scrollEl, runId)!.getBoundingClientRect().bottom).toBeLessThan(
      scrollEl.getBoundingClientRect().top,
    );
    expect(pane.activityRuns.openedLiveRunIds()).toContain(runId);

    await withVisibilityState(async (setVisibility) => {
      setVisibility('hidden');
      pane.setDiffCardExpanded('a5', 'src/blocker.ts', false);
      // The cached geometry says "eligible". Hidden lifecycle state must win
      // even after the quiet scheduler's rate bound and old recheck windows.
      scrollEl.dispatchEvent(new Event('scrollend'));
      for (let i = 0; i < 30; i += 1) await raf();
      expect(pane.activityRuns.openedLiveRunIds()).toContain(runId);
      expect(runEl(scrollEl, runId)!.dataset.collapsed).toBe('false');

      setVisibility('visible');
      // Visibility alone is not geometry evidence. The run stays open until
      // the virtualizer publishes a post-flush sample from the visible page.
      for (let i = 0; i < 12; i += 1) await raf();
      expect(pane.activityRuns.openedLiveRunIds()).toContain(runId);

      // Grow one existing row. Its ResizeObserver delivery is the fresh
      // visible geometry sample that clears the barrier and schedules the
      // gate; the ordinary glide stand-down still applies until growth rests.
      pane.applyProviderItemUpserts([{
        ...lastProse,
        summary: `${lastProse.summary}\n\nFresh visible geometry after resume.`,
        updatedAt: lastProse.updatedAt + 1,
      }]);
      await waitForQuietBottom(scrollEl, 'post-resume geometry settle', QUIET_BOTTOM);
      await waitFor(
        () => !pane.activityRuns.openedLiveRunIds().includes(runId),
        'post-resume auto-collapse release',
      );
      expect(runEl(scrollEl, runId)!.dataset.collapsed).toBe('true');
    });
  });

  it('the restore a release leaves behind never yanks the glide that follows', async () => {
    // A release's bottom restore goes through scrollToIndex, whose pending
    // convergence outlives the transaction by settle windows of real time.
    // The completion-shaped sequence — release at the quiet moment, a new
    // glide right after (next turn, stragglers), a late re-measure above
    // the viewport (highlight spans, images) — used to make that stale
    // navigation re-fire its absolute target mid-glide: the viewport
    // visibly snapped back, then the spring re-chased. The takeover guard
    // in the virtualizer cancels the navigation the moment the glide moves
    // the viewport, so the re-measure lands as pure compensation.
    const mounted = await mountHeldOpenSettledRun();
    const { pane, scrollEl, runId } = mounted;
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', true);
    await growTail(mounted, 6, true);
    pane.setDiffCardExpanded('a5', 'src/blocker.ts', false);
    scrollEl.dispatchEvent(new Event('scrollend'));
    await waitFor(
      () => runEl(scrollEl, runId)?.dataset.collapsed === 'true',
      'release',
    );

    // Immediately inside the restore's settle window: the next glide.
    pane.applyProviderItemUpserts([prose('g0', AFTER_RUN_INDEX + 20, THREAD_ID, true)]);
    pane.applyProviderItemUpserts([prose('g1', AFTER_RUN_INDEX + 21, THREAD_ID, true)]);

    // Track what the reader sees: the incoming row's viewport-relative
    // top. A glide only ever walks it UP the screen; compensation for
    // above-viewport growth never moves it; only a stale write can shove
    // it back down.
    const paneTop = scrollEl.getBoundingClientRect().top;
    const rectTops: number[] = [];
    let quietFrames = 0;
    for (let i = 0; i < 600 && quietFrames < 10; i += 1) {
      await raf();
      const el = scrollEl.querySelector('[data-item-id="g1"]') as HTMLElement | null;
      if (el) rectTops.push(el.getBoundingClientRect().top - paneTop);
      if (i === 3) {
        // Mid-glide, a row far above the viewport re-measures taller —
        // the late-typesetting shape that moves the stale target.
        pane.applyProviderItemUpserts([
          makeItem({
            id: 't0',
            threadId: THREAD_ID,
            itemIndex: AFTER_RUN_INDEX + 1,
            summary: Array.from(
              { length: 8 },
              (_, p) =>
                `Late-measured paragraph ${p}: enough wrapped text that the row genuinely grows against the production cascade when the re-measure lands.`,
            ).join('\n\n'),
            createdAt: AFTER_RUN_INDEX + 1,
            updatedAt: 99999,
          }),
        ]);
      }
      if (distanceToBottom(scrollEl) <= QUIET_BOTTOM.epsilonPx) quietFrames += 1;
      else quietFrames = 0;
    }
    expect(quietFrames).toBe(10);

    // The glide really ran, and no frame ever moved the incoming row DOWN
    // the screen — the yank's only possible signature.
    expect(rectTops.length).toBeGreaterThan(10);
    const deltas = rectTops.slice(1).map((top, i) => top - rectTops[i]);
    expect(deltas.some((d) => d < -5)).toBe(true);
    for (const delta of deltas) {
      expect(delta).toBeLessThanOrEqual(DRIFT_PX);
    }
  });

  it('never collapses a run the reader is looking at, and waits for them to leave', async () => {
    const mounted = await mountHeldOpenSettledRun();
    const { pane, scrollEl, runId } = mounted;

    // The reader scrolls up to the run BEFORE it is eligible, then the tail
    // grows past the threshold underneath them. Every trigger fires; the
    // gate must refuse while any part of the run is on screen.
    await userScrollTo(scrollEl, 0);
    const subject = runEl(scrollEl, runId)!;
    expect(subject.getBoundingClientRect().bottom).toBeGreaterThan(
      scrollEl.getBoundingClientRect().top,
    );

    for (let i = 0; i < 10; i += 1) {
      pane.applyProviderItemUpserts([prose(`t${i}`, AFTER_RUN_INDEX + 1 + i, THREAD_ID, true)]);
    }
    // Quiet, but NOT at the bottom: the reader is parked on the run, and an
    // escaped controller must not be scrolled by the growth.
    for (let i = 0; i < 30; i += 1) await raf();
    expect(runEl(scrollEl, runId)!.dataset.collapsed).toBe('false');
    expect(pane.activityRuns.openedLiveRunIds()).toContain(runId);

    // The scroll end alone must release the run once the reader leaves it.
    await userScrollTo(scrollEl, scrollEl.scrollHeight);
    await waitForQuietBottom(scrollEl, 'return to bottom', QUIET_BOTTOM);
    await waitFor(
      () => pane.activityRuns.openedLiveRunIds().length === 0,
      'release after the reader moves on',
    );
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);
  });

  it('keeps viewport pinned at bottom across live-default setting toggles', async () => {
    setBindingMock('UpdateSettings', async (patch: unknown) =>
      makeSettings(patch as Parameters<typeof makeSettings>[0]));
    await updateSettingsPatch({ activityRunLiveDefault: 'collapsed' });
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);

    // Always-collapsed: even the live tail run renders header-only with no hold.
    expect(scrollEl.querySelectorAll('[data-testid="activity-run-clip"]')).toHaveLength(0);
    expect(pane.activityRuns.openedLiveRunIds()).toEqual([]);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);

    // Switching to expanded opens the active tail run and keeps bottom pinned.
    await updateSettingsPatch({ activityRunLiveDefault: 'expanded' });
    await waitFor(
      () => scrollEl.querySelectorAll('[data-testid="activity-run-clip"]').length === 1,
      'tail run opens when switching to expanded',
    );
    await waitForQuietBottom(scrollEl, 'bottom stays pinned after live run opens', QUIET_BOTTOM);
    expect(pane.activityRuns.openedLiveRunIds()).toHaveLength(1);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);

    // Prose settles it (still held open), then switching back to collapsed closes it, drops the hold,
    // and keeps the bottom pinned without stranding the viewport.
    pane.applyProviderItemUpserts([prose('mid-prose', AFTER_RUN_INDEX, THREAD_ID, true)]);
    await waitForQuietBottom(scrollEl, 'settled under hold', QUIET_BOTTOM);
    expect(scrollEl.querySelectorAll('[data-testid="activity-run-clip"]')).toHaveLength(1);

    await updateSettingsPatch({ activityRunLiveDefault: 'collapsed' });
    await waitFor(
      () => scrollEl.querySelectorAll('[data-testid="activity-run-clip"]').length === 0,
      'held-open run closes when switching to collapsed',
    );
    await waitForQuietBottom(scrollEl, 'bottom stays pinned after live run closes', QUIET_BOTTOM);
    expect(pane.activityRuns.openedLiveRunIds()).toEqual([]);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);

    // Switching back to expanded does not reopen the displaced run or move the viewport.
    await updateSettingsPatch({ activityRunLiveDefault: 'expanded' });
    await raf();
    await raf();
    expect(scrollEl.querySelectorAll('[data-testid="activity-run-clip"]')).toHaveLength(0);
    expect(pane.activityRuns.openedLiveRunIds()).toEqual([]);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(QUIET_BOTTOM.epsilonPx);
  });
});
