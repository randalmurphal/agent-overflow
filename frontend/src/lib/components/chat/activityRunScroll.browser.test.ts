// The two places an activity run writes its own `scrollTop`, against a real
// layout engine: prepend compensation when the reader mounts an earlier chunk,
// and the jump that centers an item the reader searched for.
//
// Both are pure geometry, so happy-dom cannot see either — every rect there is
// zero, which makes "the reading position held" and "the target is in view"
// vacuously true. The unit suite (ActivityRun.test.ts) asserts which rows are
// in the DOM; this file asserts where they ended up on screen.
//
// Runs the REAL MessageTimeline over a real pane (real windowing, real
// ResizeObserver timing, real fonts) through the shared harness, because both
// behaviors are reached the way a user reaches them: a click on the boundary,
// and `pane.requestScrollToItem` from search / review / the jump tray.
import { describe, expect, it, onTestFinished } from 'vitest';
// Real production cascade: the clip's cap, the rail indent, and row heights
// all come from app.css, and every number below is measured against them.
import '../../../app.css';
import { tick } from 'svelte';
import { makeItem } from '../../../test/helpers/chat';
import { expectReaderThumb } from '../../../test/helpers/listScrollbar';
import { holdGestureClock, raf, waitFor, wheelIntent } from '../../../test/helpers/browserFrames';
import {
  expandActivityRuns,
  mountTimeline,
  setupTimelineHarness,
  userScrollTo,
  type QuietBottomOptions,
} from '../../../test/helpers/timelineBrowserHarness';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { ACTIVITY_RUN_WINDOW_ROWS_DEFAULT as WINDOW_ROWS } from '../../utils/activityRunWindow';
import type { Item } from '../../types/models';
import type { ActivityRunStub } from '../../../../bindings/agent-overflow/internal/store/models';
import { windowDigest } from '../../stores/threadWindowDigest';

setupTimelineHarness();


// The mount settle only has to reach a quiet bottom; 2px absorbs
// fractional-DPR rounding, matching the other outcome suites.
const QUIET_BOTTOM: QuietBottomOptions = { epsilonPx: 2, stableFrames: 12, frameBudget: 480 };

// One row past the window plus a chunk would page twice; this pages once and
// leaves the boundary retiring, which is also the unit suite's shape.
const RUN_ROWS = WINDOW_ROWS + 10;
// Rects are fractional (fonts, borders, DPR). A failure here is the whole
// prepend delta — hundreds of px — so a pixel of tolerance costs nothing.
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

function prose(id: string, index: number, threadId: string): Item {
  return makeItem({
    id,
    threadId,
    itemIndex: index,
    summary: `Reply ${id}: prose breaks the rail, so the activity on either side of it is a separate run.`,
    createdAt: index,
    updatedAt: index,
  });
}

function runRow(clip: Element, itemId: string): HTMLElement {
  const found = clip.querySelector(`[data-item-id="${itemId}"]`);
  if (!(found instanceof HTMLElement)) throw new Error(`row ${itemId} is not mounted`);
  return found;
}

/** Row top relative to the clip's viewport — what the reader actually sees. */
function offsetInClip(clip: HTMLElement, itemId: string): number {
  return runRow(clip, itemId).getBoundingClientRect().top - clip.getBoundingClientRect().top;
}

function isFullyVisible(clip: HTMLElement, itemId: string): boolean {
  const row = runRow(clip, itemId).getBoundingClientRect();
  const view = clip.getBoundingClientRect();
  return row.top >= view.top - DRIFT_PX && row.bottom <= view.bottom + DRIFT_PX;
}

describe('activity run — prepend compensation', () => {
  // A HISTORICAL run, deliberately: only the last run gets a scroll
  // controller, so this isolates the compensation arithmetic from the spring.
  // The live run's own jump path is covered below, where the write states its
  // escape explicitly.
  const THREAD_ID = 'thread-run-prepend';
  function items(): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    for (let i = 0; i < RUN_ROWS; i += 1) built.push(tool(`a${i}`, i + 1, THREAD_ID));
    built.push(prose('p1', RUN_ROWS + 1, THREAD_ID));
    built.push(tool('b0', RUN_ROWS + 2, THREAD_ID));
    return built;
  }

  it.each(['tail', 'prior scroll', 'prior scroll and click', 'travel before wheel'])(
    'counts a wheel step once when loading earlier rows (%s)', async (from) => {
      const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
      await expandActivityRuns(scrollEl);
      const clip = scrollEl.querySelector<HTMLElement>('[data-testid="activity-run-clip"]')!;
      const content = clip.firstElementChild as HTMLElement;
      const move = (top: number) => {
        clip.scrollTop = top;
        clip.dispatchEvent(new Event('scroll'));
      };

      if (from === 'prior scroll' || from === 'prior scroll and click') {
        // The browser can scroll a focused control into view before the
        // gesture. No paging is armed, but that movement is already over.
        move(130);
        clip.dispatchEvent(new Event('scrollend'));
      }
      if (from === 'prior scroll and click') clip.dispatchEvent(new PointerEvent('pointerdown'));
      const start = clip.scrollTop;
      expect(start).toBeGreaterThan(96);
      if (from === 'travel before wheel') clip.scrollTop = 70;
      wheelIntent(clip, 10 - start);
      move(70);
      await tick();
      expect(clip.querySelector('[data-item-id="a0"]')).not.toBeNull();
      // Let mountEarlier measure the newly mounted rows before the next step.
      await tick();
      expect(clip.scrollTop).toBe(70);
      const growth = -parseFloat(content.style.marginTop);
      expect(growth).toBeGreaterThan(0);
      move(40);
      expect(clip.scrollTop).toBe(40);
      move(10);
      expect(clip.scrollTop).toBe(10 + growth);
      expect(content.style.marginTop).toBe('');
      // Restoring the range changes the margin without resizing the content.
      await tick();
      await expectReaderThumb(clip);
    },
  );

  it('can jump to a prepended row before the wheel has finished', async () => {
    const { scrollEl, pane } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await expandActivityRuns(scrollEl);
    const clip = scrollEl.querySelector<HTMLElement>('[data-testid="activity-run-clip"]')!;
    const content = clip.firstElementChild as HTMLElement;
    expect(clip.querySelector('[data-item-id="a0"]')).toBeNull();
    wheelIntent(clip, -clip.scrollTop);
    clip.scrollTop = 70;
    clip.dispatchEvent(new Event('scroll'));
    await tick();
    await tick();
    expect(parseFloat(content.style.marginTop)).toBeLessThan(0);
    expect(isFullyVisible(clip, 'a0')).toBe(false);

    pane.requestScrollToItem('a0');
    await waitFor(() => isFullyVisible(clip, 'a0'), 'jump into the restored range');
    expect(content.style.marginTop).toBe('');
  });

  // Driven by the scroll trigger rather than the boundary button, because in
  // real geometry that is the only way a scrollable run gets here: the
  // boundary sits at the very top of the content, so it becomes visible only
  // once the reader is inside the trigger runway. The button is the affordance
  // for the case the trigger deliberately refuses — a window whose rows all
  // fit under the cap, which never scrolls and shows its boundary outright.
  it('holds the reading position when an earlier chunk mounts', async () => {
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await expandActivityRuns(scrollEl);
    const runs = scrollEl.querySelectorAll('[data-testid="activity-run"]');
    expect(runs).toHaveLength(2);
    const clip = runs[0].querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    const content = clip.firstElementChild as HTMLElement;
    const paint = getComputedStyle(content);
    expect(paint.willChange).toBe('auto');
    expect(paint.transform).toBe('none');
    expect(paint.translate).toBe('none');
    expect(paint.rotate).toBe('none');
    expect(paint.scale).toBe('none');

    // Vacuity guard: with the cap not engaged there is no scroll position to
    // hold, and the compensation would clamp to zero either way.
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);

    // The reader scrolls to the run's head, which IS the trigger — a
    // scrollable run pages its next chunk in rather than making them ask.
    // The wheel is not decoration: paging arms on the gesture, so that a
    // position the run wrote itself can never be read as the reader arriving.
    wheelIntent(clip, -120);
    clip.scrollTop = 0;
    // Measured synchronously, before the next rendering step dispatches the
    // scroll event that starts the mount.
    const anchor = `a${RUN_ROWS - WINDOW_ROWS}`;
    const anchorBefore = offsetInClip(clip, anchor);
    const heightBefore = clip.scrollHeight;
    const clipHeightBefore = clip.clientHeight;
    const outerBefore = scrollEl.scrollTop;
    const outerHeightBefore = scrollEl.scrollHeight;

    await raf();
    await tick();
    await raf();

    // The rows really did arrive above the anchor — without this the drift
    // assertion below would pass on a no-op.
    expect(clip.querySelector('[data-item-id="a0"]')).not.toBeNull();
    const grew = clip.scrollHeight - heightBefore;
    expect(grew).toBeGreaterThan(0);
    // WebKit has no `overflow-anchor`, so the compensation is the whole
    // mechanism: scrollTop absorbs exactly what was prepended.
    expect(clip.scrollTop).toBe(grew);
    expect(Math.abs(offsetInClip(clip, anchor) - anchorBefore)).toBeLessThanOrEqual(DRIFT_PX);

    // And the cap means the timeline outside the run does not move either:
    // ten more rows of DOM, same row height, same page.
    expect(clip.clientHeight).toBe(clipHeightBefore);
    expect(scrollEl.scrollHeight).toBe(outerHeightBefore);
    expect(scrollEl.scrollTop).toBe(outerBefore);
  });

  it('reopens a collapsed run on its newest row', async () => {
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await expandActivityRuns(scrollEl);
    const run = scrollEl.querySelectorAll('[data-testid="activity-run"]')[0] as HTMLElement;
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;

    // Vacuity guard: with the cap not engaged, top and bottom are the same
    // position and every assertion below would hold either way.
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);

    // The reader scrolls up inside the run, then collapses it.
    clip.scrollTop = 0;
    await raf();
    (run.querySelector('[data-testid="activity-run-rail"]') as HTMLElement).click();
    await tick();
    await raf();
    expect(run.querySelector('[data-testid="activity-run-clip"]')).toBeNull();

    (run.querySelector('[data-testid="activity-run-header"]') as HTMLElement).click();
    await tick();
    await raf();

    // The offset they were reading at is gone with the clip it belonged to,
    // so the run opens where a never-scrolled one does — its newest activity.
    const reopened = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    expect(reopened.scrollHeight).toBeGreaterThan(reopened.clientHeight);
    expect(reopened.scrollHeight - reopened.scrollTop - reopened.clientHeight)
      .toBeLessThanOrEqual(DRIFT_PX);
  });

  it('stays on the newest row as the run grows under it', async () => {
    // The position write happens once, when the clip mounts — but the rows
    // inside are not done then: payload bodies resolve, spans land, a leased
    // expansion remounts open. Without the settle observer the clip keeps the
    // offset it was given and every one of those leaves the reader partway up
    // a run they just opened, which is what expanding several at once showed.
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await expandActivityRuns(scrollEl);
    const run = scrollEl.querySelectorAll('[data-testid="activity-run"]')[0] as HTMLElement;
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    const content = clip.firstElementChild as HTMLElement;
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);

    // Growth from inside the clip, the way a settling row produces it — not a
    // scroll, so nothing but the observer can notice it.
    const grown = document.createElement('div');
    grown.style.height = '400px';
    content.appendChild(grown);
    // Two frames: the observer delivers before the next rAF, and the write it
    // makes needs the one after to be readable as a settled position.
    await raf();
    await raf();

    expect(clip.scrollHeight - clip.scrollTop - clip.clientHeight)
      .toBeLessThanOrEqual(DRIFT_PX);

    // And a reader who is NOT at the bottom keeps their place through the same
    // growth — following is for the position where it is what they are looking
    // at, not a rule about the run.
    //
    // Mid-run rather than the top, so the position under test is unambiguously
    // a reading position: the top doubles as the paging trigger's zone.
    //
    // The wheel is what makes this a READER leaving the last row. Growth alone
    // moves the bottom away from the clip every time a row resolves, so a run
    // that read "not at the bottom any more" off the geometry would abandon the
    // follow on the first one — the bug this observer exists to fix.
    const mid = Math.round((clip.scrollHeight - clip.clientHeight) / 2);
    expect(mid).toBeGreaterThan(0);
    wheelIntent(clip, -120);
    clip.scrollTop = mid;
    await raf();
    const second = document.createElement('div');
    second.style.height = '400px';
    content.appendChild(second);
    await raf();
    await raf();

    expect(clip.scrollTop).toBe(mid);
  });

  it('keeps following through a Ctrl + wheel, which zooms rather than scrolls', async () => {
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await expandActivityRuns(scrollEl);
    const run = scrollEl.querySelectorAll('[data-testid="activity-run"]')[0] as HTMLElement;
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    const content = clip.firstElementChild as HTMLElement;
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);
    expect(clip.scrollHeight - clip.scrollTop - clip.clientHeight).toBeLessThanOrEqual(DRIFT_PX);

    // The zoom's reflow moves the clip's position; the reader did not.
    clip.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, ctrlKey: true, bubbles: true }));
    clip.scrollTop = Math.round((clip.scrollHeight - clip.clientHeight) / 2);
    await raf();
    const grown = document.createElement('div');
    grown.style.height = '400px';
    content.appendChild(grown);
    await raf();
    await raf();

    expect(clip.scrollHeight - clip.scrollTop - clip.clientHeight).toBeLessThanOrEqual(DRIFT_PX);
  });
});

describe('activity run paging across the loaded span', () => {
  // The page shipped the run's newest window and a stub counting the rest, so
  // the earlier boundary fetches before it mounts. The fetched rows land at
  // the head of the run's loaded span, which re-indexes every mounted row
  // without moving one of them. The TAIL run, so the controller is there to
  // be misled.
  const THREAD_ID = 'thread-run-fetch-earlier';
  const UNSHIPPED = 25;
  const MEMBERS = UNSHIPPED + WINDOW_ROWS;
  const member = (i: number) => tool(`a${i}`, i + 1, THREAD_ID);
  const members = (from: number, to: number) =>
    Array.from({ length: to - from }, (_, i) => member(from + i));

  function stub(loadedFrom: number): ActivityRunStub {
    return {
      firstItemId: 'a0',
      lastItemId: `a${MEMBERS - 1}`,
      firstTurnIndex: 0,
      firstItemIndex: 1,
      lastTurnIndex: 0,
      lastItemIndex: MEMBERS,
      memberCount: MEMBERS,
      loadedFirstItemId: `a${loadedFrom}`,
      loadedLastItemId: `a${MEMBERS - 1}`,
      unshippedBefore: loadedFrom,
      unshippedAfter: 0,
      unshippedDigest: windowDigest(
        Array.from({ length: loadedFrom }, (_, i) => ({ id: `a${i}`, rev: 0 })),
      ),
      unshippedGroups: [],
      unshippedPairedLaunchIds: [],
      shippedSupersededLaunchIds: [],
      unshippedFailed: false,
      runningBefore: null,
      runningAfter: null,
    };
  }

  /** Macrotask turns until `predicate` holds: frames may be held, so no rAF. */
  async function settleTasks(predicate: () => boolean, label: string): Promise<void> {
    for (let i = 0; i < 200; i += 1) {
      if (predicate()) return;
      await new Promise((resolve) => setTimeout(resolve, 0));
    }
    throw new Error(`timed out waiting for: ${label}`);
  }

  async function mountFetchable() {
    const { pane, scrollEl } = await mountTimeline(
      THREAD_ID,
      [prose('p0', 0, THREAD_ID), ...members(UNSHIPPED, MEMBERS)],
      QUIET_BOTTOM,
      undefined,
      [stub(UNSHIPPED)],
    );
    const run = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    expect(clip.dataset.scrollOwner).toBe('controller');
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);
    const boundary = run.querySelector('[data-testid="activity-run-earlier"]') as HTMLElement;
    expect(boundary.textContent).toContain(`${UNSHIPPED} earlier`);
    let resolveMembers: ((answer: { items: Item[]; stub: ActivityRunStub }) => void) | undefined;
    setBindingMock('ListActivityRunMembers', () =>
      new Promise((resolve) => { resolveMembers = resolve; }));
    const fetchOut = () => resolveMembers !== undefined;
    // Answers the fetch once it is out, then waits for the chunk to mount.
    const answerFetch = async () => {
      await settleTasks(fetchOut, 'the member fetch');
      resolveMembers!({ items: members(0, UNSHIPPED), stub: stub(0) });
      await settleTasks(() => clip.querySelector('[data-item-id="a0"]') !== null, 'the chunk to mount');
      for (let i = 0; i < 4; i += 1) await new Promise((resolve) => setTimeout(resolve, 0));
    };
    return { pane, clip, boundary, answerFetch, fetchOut };
  }

  it.each(['controller', 'settle'])('waits out a rebound at the clamp before paging with %s', async (owner) => {
    const loaded = MEMBERS - 1;
    const { pane, scrollEl } = await mountTimeline(
      THREAD_ID, [prose('p0', 0, THREAD_ID), ...members(0, loaded)], QUIET_BOTTOM, undefined,
      [{ ...stub(0), loadedLastItemId: `a${loaded - 1}`, unshippedAfter: 1,
        unshippedDigest: windowDigest([{ id: `a${loaded}`, rev: 0 }]) }],
    );
    if (owner === 'settle') {
      pane.applyProviderItemUpserts([prose('p1', MEMBERS + 1, THREAD_ID)]);
      await tick();
      await raf();
    }
    const clip = scrollEl.querySelector<HTMLElement>('[data-testid="activity-run-clip"]')!;
    expect(clip.dataset.scrollOwner).toBe(owner);
    pane.requestScrollToItem('a0');
    await waitFor(() => !!clip.querySelector('[data-item-id="a0"]'), 'jump to the first member');
    await raf();
    let reads = 0;
    setBindingMock('ListActivityRunMembers', async () => {
      reads++;
      return { items: members(loaded, MEMBERS), stub: stub(0) };
    });
    clip.scrollTop = clip.scrollHeight;
    await raf();
    expect(clip.scrollTop).toBeGreaterThan(0);
    wheelIntent(clip, -80);
    wheelIntent(clip, 1);
    await tick();
    expect(reads).toBe(0);
    expect(clip.querySelectorAll('[data-run-child]')).toHaveLength(WINDOW_ROWS);
    wheelIntent(clip, 120);
    await waitFor(() => clip.querySelectorAll('[data-run-child]').length === MEMBERS, 'one later page');
    expect(reads).toBe(1);
    expect(clip.querySelector('[data-item-id="a0"]')).not.toBeNull();
  });

  it('lands a following reader in one step, with frames held across the fetch', async () => {
    const { pane, clip, boundary, answerFetch } = await mountFetchable();
    const bottomGap = () => clip.scrollHeight - clip.scrollTop - clip.clientHeight;

    // Focus exposes the boundary without a reading gesture. The prepend
    // must keep following the newest row when the chunk mounts.
    boundary.focus();
    await raf();
    await raf();
    expect(bottomGap()).toBeGreaterThan(DRIFT_PX);
    const topBefore = clip.scrollTop;
    const heightBefore = clip.scrollHeight;

    // The geometry the prepend compensation measures from, read where it
    // reads it: after the fetch has landed and before the window grows.
    let atGrow: { top: number; height: number } | null = null;
    const runs = pane.activityRuns;
    const setMountWindow = runs.setMountWindow;
    runs.setMountWindow = (...args) => {
      atGrow ??= { top: clip.scrollTop, height: clip.scrollHeight };
      return setMountWindow(...args);
    };
    onTestFinished(() => { runs.setMountWindow = setMountWindow; });

    // A machine too busy to run a frame across the round trip and the mount:
    // held frames stand in for the ones it has not rendered yet.
    const nativeRequest = window.requestAnimationFrame;
    const nativeCancel = window.cancelAnimationFrame;
    const held = new Map<number, FrameRequestCallback>();
    let nextFrame = 1;
    const releaseFrames = () => {
      window.requestAnimationFrame = nativeRequest;
      window.cancelAnimationFrame = nativeCancel;
      for (const callback of held.values()) nativeRequest(callback);
      held.clear();
    };
    onTestFinished(releaseFrames);
    window.requestAnimationFrame = (callback) => {
      held.set(nextFrame, callback);
      return nextFrame++;
    };
    window.cancelAnimationFrame = (id) => {
      held.delete(id);
    };

    boundary.click();
    await answerFetch();
    // The fetch moved nothing the reader sees: the window grows from where
    // the reader left it.
    expect(atGrow).toEqual({ top: topBefore, height: heightBefore });
    expect(clip.scrollHeight).toBeGreaterThan(heightBefore);

    // At the bottom on every frame once frames run. A head compensation
    // misread from the re-indexed window starts a follow glide instead, which
    // shows the reader the run's whole height going by.
    releaseFrames();
    const gaps: number[] = [Math.round(bottomGap())];
    for (let i = 0; i < 60; i += 1) {
      await raf();
      gaps.push(Math.round(bottomGap()));
    }
    expect(gaps.filter((gap) => gap > DRIFT_PX)).toEqual([]);
  });

  it('yields to travel after the earlier button was activated, even before the wheel arrives', async () => {
    const { clip, boundary, answerFetch, fetchOut } = await mountFetchable();
    boundary.click();
    await settleTasks(fetchOut, 'the member fetch');
    const clock = holdGestureClock();
    clip.scrollTop -= 90;
    await clock.frames(1);
    const anchor = clip.querySelector(`[data-item-id="a${MEMBERS - 1}"]`) as HTMLElement;
    const before = anchor.getBoundingClientRect().top;
    await answerFetch();
    await clock.frames(1);
    expect(anchor.isConnected).toBe(true);
    expect(Math.abs(anchor.getBoundingClientRect().top - before)).toBeLessThanOrEqual(DRIFT_PX);
    wheelIntent(clip, -90);
    clock.release();
    await raf();
    expect(Math.abs(anchor.getBoundingClientRect().top - before)).toBeLessThanOrEqual(DRIFT_PX);
  });

  it('keeps the rows of a reader who scrolls on while the fetch is out', async () => {
    const { clip, answerFetch, fetchOut } = await mountFetchable();
    // The wheel is a reader leaving the tail, and the runway position it
    // reaches pages the chunk in.
    wheelIntent(clip, -120);
    clip.scrollTop = 40;
    await waitFor(fetchOut, 'the runway to page the chunk in');
    // They read on down while the round trip is out. The compensation holds
    // where they are when the rows land, not where the fetch began.
    wheelIntent(clip, 120);
    clip.scrollTop = 200;
    await raf();
    const anchor = `a${UNSHIPPED + 10}`;
    const anchorBefore = offsetInClip(clip, anchor);
    await answerFetch();
    await raf();
    await raf();

    expect(Math.abs(offsetInClip(clip, anchor) - anchorBefore)).toBeLessThanOrEqual(DRIFT_PX);
  });
});

describe('activity run — the tail window slides', () => {
  // The other edge of the arithmetic above. A tail-following window starts at
  // `children.length - rows`, so every appended row drops one from the head —
  // and where a prepend is compensated, that drop was not. The content shrinks
  // by the dropped row and grows by the new one, so there is almost no scroll
  // delta left for the spring to animate; instead every row the reader is
  // watching moves up by a row height in a single frame.
  //
  // Which is why a streaming run glides right up until it reaches
  // `activityRunWindowRows` members and then starts teleporting.
  const THREAD_ID = 'thread-run-slide';
  function items(): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    for (let i = 0; i < RUN_ROWS; i += 1) built.push(tool(`a${i}`, i + 1, THREAD_ID));
    return built;
  }

  it('holds the rows on screen and glides over each appended row', async () => {
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    const run = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
    // The LIVE run: the one whose growth the reader is watching arrive, and the
    // only one whose window slides.
    expect(run.dataset.live).toBe('true');
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    const bottomGap = () => clip.scrollHeight - clip.scrollTop - clip.clientHeight;
    // Vacuity guards: the window must already be past its head (or nothing
    // drops), and the clip must be scrollable (or nothing can displace).
    expect(run.querySelector('[data-testid="activity-run-earlier"]')).not.toBeNull();
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);
    expect(bottomGap()).toBeLessThanOrEqual(DRIFT_PX);

    const anchor = `a${RUN_ROWS - 1}`;
    const anchorBefore = offsetInClip(clip, anchor);

    pane.upsertItem(tool(`a${RUN_ROWS}`, RUN_ROWS + 1, THREAD_ID));
    // One flush, no frame: the spring runs on the next one, so this measures
    // the layout change itself rather than where the spring later put it.
    await tick();

    // The head really did drop — without this the assertion below passes on a
    // window that never moved.
    expect(clip.querySelector(`[data-item-id="a${RUN_ROWS - WINDOW_ROWS}"]`)).toBeNull();
    // The row the reader was looking at is still under their eye. Uncompensated
    // it has jumped up by the dropped row's height, and no spring covers it
    // because the content barely changed size.
    expect(Math.abs(offsetInClip(clip, anchor) - anchorBefore)).toBeLessThanOrEqual(DRIFT_PX);

    // The other half of the same fix, and the half the reader actually
    // reported. Holding the anchor is what removes the jump; it also opens a
    // gap at the clip's bottom exactly one row tall, and NOTHING in the
    // controller's own observers can see it — the content's total height barely
    // changed, so a delta-driven follow has nothing to chase and the run would
    // simply sit a row short of its newest activity, further short on every
    // append after that.
    //
    // The gap the compensation opened: a whole row, not a rounding error. This
    // is what proves the samples below are a glide over real distance.
    const opened = bottomGap();
    expect(opened).toBeGreaterThan(8);

    const gaps: number[] = [];
    for (let i = 0; i < 40 && (i === 0 || gaps[gaps.length - 1] > DRIFT_PX); i += 1) {
      await raf();
      gaps.push(bottomGap());
    }

    // Closed, and closed gradually. A snap would land the whole row in one
    // frame and produce no sample in between.
    expect(gaps[gaps.length - 1]).toBeLessThanOrEqual(DRIFT_PX);
    const partial = gaps.filter((gap) => gap > DRIFT_PX && gap < opened - DRIFT_PX);
    expect(partial.length).toBeGreaterThanOrEqual(2);
    // Monotone: the run only ever closes on its newest row. A gap that grew
    // mid-glide would mean a second writer is moving the clip.
    for (let i = 1; i < gaps.length; i += 1) {
      expect(gaps[i]).toBeLessThanOrEqual(gaps[i - 1] + DRIFT_PX);
    }
    expect(run.querySelector('[data-testid="activity-run-earlier"]')).not.toBeNull();

    // The compensation carries state across flushes — the head it last saw, and
    // the measurement it hands from the pre-flush half to the post-flush one. A
    // run streams dozens of rows, so the second append matters as much as the
    // first: a handoff left set, or a head left stale, shows up here and not in
    // a single-append test.
    const range = clip.scrollHeight;
    // A wheel down at the bottom can move the parent without scrolling
    // the clip. Follow still owns the clip and its full range.
    wheelIntent(clip, 80);
    for (let n = 1; n < 4; n += 1) {
      const anchor = `a${RUN_ROWS + n - 1}`;
      const anchorBefore = offsetInClip(clip, anchor);

      pane.upsertItem(tool(`a${RUN_ROWS + n}`, RUN_ROWS + n + 1, THREAD_ID));
      await tick();

      // Same two claims as above, on every row: nothing under the reader
      // moved, and there is a row's worth of glide left to run.
      expect(Math.abs(offsetInClip(clip, anchor) - anchorBefore)).toBeLessThanOrEqual(DRIFT_PX);
      expect(bottomGap()).toBeGreaterThan(8);
      await waitFor(() => bottomGap() <= DRIFT_PX, `append ${n} to finish gliding`);
      expect(Math.abs(clip.scrollHeight - range)).toBeLessThanOrEqual(DRIFT_PX);
      // The window really is still sliding this deep in — otherwise the later
      // iterations are just the append case, which the prepend suite covers.
      expect(run.querySelector('[data-testid="activity-run-earlier"]')).not.toBeNull();
    }
  });
});

describe('activity run — jump lands on the target', () => {
  const THREAD_ID = 'thread-run-jump';
  // Two windows long, and the target sits half a window past the run's head:
  // off-window (the tail window is the last WINDOW_ROWS rows) with room on both
  // sides, so the centering is unclamped. A target nearer the head is CORRECTLY
  // not centered — there is nothing above it to center against — which is a
  // property of the math, covered where the math lives.
  const JUMP_ROWS = WINDOW_ROWS * 2;
  const TARGET = `a${WINDOW_ROWS - 10}`;
  function items(): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    for (let i = 0; i < JUMP_ROWS; i += 1) built.push(tool(`a${i}`, i + 1, THREAD_ID));
    return built;
  }

  it('grows a historical window below the reader without moving either viewport', async () => {
    const { scrollEl, pane } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    pane.applyProviderItemUpserts([prose('p1', JUMP_ROWS + 1, THREAD_ID)]);
    await tick();
    await raf();
    pane.requestScrollToItem('a15');
    const clip = scrollEl.querySelector<HTMLElement>('[data-testid="activity-run-clip"]')!;
    await waitFor(() => !!clip.querySelector('[data-item-id="a15"]') && isFullyVisible(clip, 'a15'), 'jump to the first run window');
    await raf();
    expect(clip.querySelectorAll('[data-run-child]')).toHaveLength(WINDOW_ROWS);
    const outer = scrollEl.scrollTop;
    wheelIntent(clip, clip.scrollHeight);
    clip.scrollTop = clip.scrollHeight;
    const before = offsetInClip(clip, 'a29');
    expect(isFullyVisible(clip, 'a29')).toBe(true);
    await raf();
    await tick();
    await raf();
    expect(clip.querySelectorAll('[data-run-child]')).toHaveLength(WINDOW_ROWS + 25);
    expect(Math.abs(offsetInClip(clip, 'a29') - before)).toBeLessThanOrEqual(DRIFT_PX);
    expect(scrollEl.scrollTop).toBe(outer);
    expect(clip.querySelector('[data-testid="activity-run-later"]')?.textContent).toContain('5 later');
  });

  it.each(['live', 'settled'])('centers an offscreen item in a %s run and keeps it there', async (phase) => {
    const { scrollEl, pane } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    if (phase === 'settled') {
      pane.applyProviderItemUpserts([prose('p1', JUMP_ROWS + 1, THREAD_ID)]);
      await tick();
      await raf();
    }
    const clip = scrollEl.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    expect(clip.dataset.scrollOwner).toBe(phase === 'live' ? 'controller' : 'settle');
    clip.style.scrollBehavior = 'smooth';
    // Precondition: the target is genuinely off-window, so the jump has to
    // relocate the window AND scroll — not merely scroll.
    expect(clip.querySelector(`[data-item-id="${TARGET}"]`)).toBeNull();

    pane.requestScrollToItem(TARGET);
    await waitFor(
      () => clip.querySelector(`[data-item-id="${TARGET}"]`) !== null,
      'jump target to mount inside the run',
    );
    await raf();

    expect(isFullyVisible(clip, TARGET)).toBe(true);
    // Centered, not merely scrolled into view: the reader needs the rows that
    // led to the hit as much as the hit.
    const row = runRow(clip, TARGET).getBoundingClientRect();
    const rowCenter = (row.top + row.bottom) / 2 - clip.getBoundingClientRect().top;
    expect(Math.abs(rowCenter - clip.clientHeight / 2)).toBeLessThanOrEqual(4);

    // Neither the live spring nor a later resize may pull the reader back.
    for (let i = 0; i < 30; i += 1) await raf();
    expect(isFullyVisible(clip, TARGET)).toBe(true);
  });
});

describe('activity run — a jump keeps its target through a remount', () => {
  // A historical run whose rows all fit its window, so the jump neither moves
  // nor pins the window, and tall prose below it, so resting at the bottom
  // evicts it. The remount is the virtualizer's to make at any time; an
  // evicted row's teardown reads a detached clip, so the jump's position has
  // to be archived when it is written.
  const THREAD_ID = 'thread-run-jump-remount';
  const RUN_LEN = 20;
  const TARGET = 'a1';

  function items(): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    for (let i = 0; i < RUN_LEN; i += 1) built.push(tool(`a${i}`, i + 1, THREAD_ID));
    for (let i = 0; i < 20; i += 1) {
      built.push(makeItem({
        id: `r${i}`,
        threadId: THREAD_ID,
        itemIndex: RUN_LEN + 1 + i,
        summary: `Reply ${i}, paragraph one: enough prose that the row takes real height.\n\n`
          + 'Paragraph two keeps going so the scrollback exceeds the windowing buffers.\n\n'
          + 'Paragraph three exists purely for altitude.',
        createdAt: RUN_LEN + 1 + i,
        updatedAt: RUN_LEN + 1 + i,
      }));
    }
    return built;
  }

  const clipOf = (scrollEl: HTMLElement): HTMLElement | null =>
    scrollEl.querySelector('[data-testid="activity-run-clip"]');

  it('restores the jump\'s position, not the run\'s tail', async () => {
    const { scrollEl, pane } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await waitFor(() => clipOf(scrollEl) === null, 'run unmounted at the bottom');

    pane.requestScrollToItem(TARGET);
    await waitFor(() => {
      const clip = clipOf(scrollEl);
      return clip !== null && clip.querySelector(`[data-item-id="${TARGET}"]`) !== null
        && isFullyVisible(clip, TARGET);
    }, 'jump target visible inside the run');
    const clip = clipOf(scrollEl)!;
    // Vacuity: the run's tail does not show the target, so a remount that
    // follows the tail loses it.
    expect(clip.scrollHeight - clip.clientHeight - clip.scrollTop).toBeGreaterThan(100);

    await userScrollTo(scrollEl, scrollEl.scrollHeight);
    await waitFor(() => clipOf(scrollEl) === null, 'run evicted at the bottom');
    await userScrollTo(scrollEl, 0);
    await waitFor(() => clipOf(scrollEl) !== null, 'run remounts');
    const remounted = clipOf(scrollEl)!;
    expect(remounted).not.toBe(clip);
    for (let i = 0; i < 10; i += 1) await raf();
    expect(isFullyVisible(remounted, TARGET)).toBe(true);
  });
});

describe('activity run — a toggle opens upward', () => {
  // A run with prose BELOW it, so there is content whose position a collapse
  // or expand could disturb. The whole question this suite asks is which side
  // of the change absorbs it.
  const THREAD_ID = 'thread-run-toggle';
  // Scrollback ABOVE the run, and plenty: a collapse opens upward by taking
  // scrollTop back, and a run near the top of a short thread has nowhere to
  // take it from. That clamp is real (nothing can scroll above the first row)
  // but it is not what these assertions are about.
  const HEAD_PROSE = 12;
  const TAIL_PROSE = 8;
  function items(): Item[] {
    const built: Item[] = [];
    for (let i = 0; i < HEAD_PROSE; i += 1) built.push(prose(`h${i}`, i, THREAD_ID));
    for (let i = 0; i < RUN_ROWS; i += 1) {
      built.push(tool(`a${i}`, HEAD_PROSE + i, THREAD_ID));
    }
    for (let i = 0; i < TAIL_PROSE; i += 1) {
      built.push(prose(`t${i}`, HEAD_PROSE + RUN_ROWS + i, THREAD_ID));
    }
    return built;
  }

  function rowTop(scrollEl: HTMLElement, itemId: string): number {
    const row = scrollEl.querySelector(`[data-item-id="${itemId}"]`);
    if (!(row instanceof HTMLElement)) throw new Error(`row ${itemId} is not rendered`);
    return row.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top;
  }

  /** The toggle plus the frames its converging restore needs. The header,
   * not the rail strip: the strip folds with the clip, so it cannot expand
   * a collapsed run — the header is the control present in both states. */
  async function toggleHeader(run: HTMLElement): Promise<void> {
    (run.querySelector('[data-testid="activity-run-header"]') as HTMLElement).click();
    await tick();
    await raf();
    await raf();
    await raf();
  }

  it('holds the rows below a run still across collapse and expand', async () => {
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await expandActivityRuns(scrollEl);
    const run = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;

    // Put the run at the top of the viewport, so the prose after it fills the
    // rest and the anchor the transaction picks is genuinely BELOW the change.
    // A real reader scroll, wheel and all: a bare `scrollTop` write leaves the
    // controller sticky, and a sticky transaction correctly re-pins the bottom
    // instead of holding a row — which is the other half of this feature, and
    // tested as such below.
    await userScrollTo(
      scrollEl,
      scrollEl.scrollTop + run.getBoundingClientRect().top
        - scrollEl.getBoundingClientRect().top,
    );
    await raf();

    const runHeightBefore = run.getBoundingClientRect().height;
    const proseBefore = rowTop(scrollEl, 't0');
    expect(proseBefore).toBeGreaterThan(0);

    await toggleHeader(run);

    // Vacuity guard: the run really did shrink, by much more than the drift
    // this assertion tolerates. Without the anchor the prose would have risen
    // by exactly this much.
    const collapsedBy = runHeightBefore - run.getBoundingClientRect().height;
    expect(collapsedBy).toBeGreaterThan(100);
    expect(Math.abs(rowTop(scrollEl, 't0') - proseBefore)).toBeLessThanOrEqual(DRIFT_PX);

    await toggleHeader(run);

    // And expanding gives the height back above the reader rather than pushing
    // them down the page.
    expect(run.getBoundingClientRect().height).toBeCloseTo(runHeightBefore, 0);
    expect(Math.abs(rowTop(scrollEl, 't0') - proseBefore)).toBeLessThanOrEqual(DRIFT_PX);
  });

  it('stays pinned to the bottom through a run toggle, without a spring', async () => {
    // Mounting settles at the bottom, which is where the spring would otherwise
    // engage: the growth reaches the controller as "content grew while sticky"
    // and it animates across the whole delta. Two frames is far inside any
    // spring — reaching the bottom that fast IS the assertion.
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    await expandActivityRuns(scrollEl);
    const run = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
    const bottomGap = () => scrollEl.scrollHeight - scrollEl.scrollTop - scrollEl.clientHeight;
    expect(bottomGap()).toBeLessThanOrEqual(2);
    const heightBefore = scrollEl.scrollHeight;

    await toggleHeader(run);
    await raf();
    expect(scrollEl.scrollHeight).toBeLessThan(heightBefore);
    expect(bottomGap()).toBeLessThanOrEqual(2);

    await toggleHeader(run);
    await raf();
    expect(scrollEl.scrollHeight).toBeCloseTo(heightBefore, 0);
    expect(bottomGap()).toBeLessThanOrEqual(2);
  });
});

describe('activity run — a clamped mount restore is re-applied as content measures', () => {
  // The virtualizer remounts a run whose reader had scrolled inside it, and
  // the mount's restore write lands BEFORE the rows inside finish measuring —
  // markdown, payload bodies, and font metrics all land late in production.
  // The browser clamps the write toward 0, and an escaped run has no
  // controller or settle-follow to re-ask: it parked at its top, scrollable
  // with the fade off (the 2026-08-22 "no faded top edge" defect). The
  // restore observer must re-apply the armed target as the content grows.
  //
  // Late measurement is simulated by shrinking the run's thinking summaries
  // while the run is unmounted and restoring them after it remounts: same
  // signal path (the content ResizeObserver), deterministic heights.
  const THREAD_ID = 'thread-run-restore-hold';
  const LONG_THOUGHT = 'Considering the fixture layout in detail: the run needs interior height, '
    + 'so this reasoning row carries several clauses and wraps across multiple '
    + 'lines under the clip\'s narrow column, giving each row real height to lose.';
  const RUN_LEN = 20;
  const TAIL_PROSE = 20;

  function thinkingItem(id: string, index: number, summary: string, updatedAt = index): Item {
    return makeItem({
      id,
      threadId: THREAD_ID,
      itemIndex: index,
      kind: 'thinking',
      summary,
      createdAt: index,
      updatedAt,
    });
  }

  function items(): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    for (let i = 0; i < RUN_LEN; i += 1) {
      // Mostly thinking rows: their tail-clamped text is the height that can
      // shrink, and the clamp scenario needs the run to lose several hundred
      // px while unmounted.
      built.push(i % 10 === 0
        ? tool(`a${i}`, i + 1, THREAD_ID)
        : thinkingItem(`th${i}`, i + 1, LONG_THOUGHT));
    }
    for (let i = 0; i < TAIL_PROSE; i += 1) {
      // Tall rows: the run must end up past the virtualizer's above-viewport
      // buffer when the timeline rests at the bottom, or the return leg is
      // never a remount.
      built.push(makeItem({
        id: `r${i}`,
        threadId: THREAD_ID,
        itemIndex: RUN_LEN + 1 + i,
        summary: `Reply ${i}, paragraph one: enough prose that the row takes real height.\n\n`
          + 'Paragraph two keeps going so consecutive rows do not share one height bucket '
          + 'and the seeded scrollback genuinely exceeds the windowing buffers.\n\n'
          + 'Paragraph three exists purely for altitude.',
        createdAt: RUN_LEN + 1 + i,
        updatedAt: RUN_LEN + 1 + i,
      }));
    }
    return built;
  }

  const clipOf = (scrollEl: HTMLElement): HTMLElement | null =>
    scrollEl.querySelector('[data-testid="activity-run-clip"]');
  const fadeOf = (scrollEl: HTMLElement): HTMLElement | null =>
    scrollEl.querySelector('[data-testid="activity-run-top-fade"]');

  it('lands on the saved position once the rows have measured, fade on', async () => {
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);

    // The run sits at the head of a long thread; the mount lands at the
    // bottom, far below it. It must be OUT of the rendered window for the
    // return leg to be a real remount.
    await waitFor(() => scrollEl.querySelector('[data-testid="activity-run"]') === null, 'run unmounted at the bottom');

    // Up to the run, then open it the way a reader does.
    await userScrollTo(scrollEl, 0);
    await waitFor(() => scrollEl.querySelector('[data-testid="activity-run"]') !== null, 'run mounts on the way up');
    await expandActivityRuns(scrollEl);
    await waitFor(() => clipOf(scrollEl) !== null, 'run opens on the way up');
    const clip = clipOf(scrollEl)!;
    await waitFor(() => clip.scrollHeight > clip.clientHeight, 'clip scrollable');

    // The reader steps inside: a wheel gesture (intent) plus the position.
    wheelIntent(clip, -120);
    clip.scrollTop = Math.max(0, clip.scrollHeight - clip.clientHeight - 20);
    await raf();
    const target = clip.scrollTop;
    expect(target).toBeGreaterThan(250); // vacuity: deep enough that the shrink strands it

    // Away again, far enough that the run leaves the window.
    await userScrollTo(scrollEl, scrollEl.scrollHeight);
    await waitFor(() => clipOf(scrollEl) === null, 'run unmounts at the bottom');

    // While it is unmounted, its thinking rows lose their height — the
    // remount will measure SHORT, exactly like unresolved rows in production.
    for (let i = 0; i < RUN_LEN; i += 1) {
      if (i % 10 === 0) continue;
      pane.upsertItem(thinkingItem(`th${i}`, i + 1, 'hm', 1000 + i));
    }
    await tick();

    // Back up: the remount's restore write clamps against the short content.
    await userScrollTo(scrollEl, 0);
    await waitFor(() => clipOf(scrollEl) !== null, 'run remounts');
    const remounted = clipOf(scrollEl)!;
    await raf();
    // Vacuity guard: the clamp really happened — the saved position is not
    // reachable in the shrunken clip, or the whole scenario proved nothing.
    expect(remounted.scrollTop).toBeLessThan(target);

    // The rows measure in (grow back). The armed restore must follow the
    // growth to the saved position — this is the fix under test; before it,
    // the run parked wherever the clamp left it, scrollable with no fade.
    for (let i = 0; i < RUN_LEN; i += 1) {
      if (i % 10 === 0) continue;
      pane.upsertItem(thinkingItem(`th${i}`, i + 1, LONG_THOUGHT, 2000 + i));
    }
    await tick();
    const runEl = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
    const runId = runEl?.dataset.runId ?? '?';
    const state = (): string => {
      const snap = pane.activityRuns.scrollSnapshot(runId);
      return `st=${remounted.scrollTop} sh=${remounted.scrollHeight} ch=${remounted.clientHeight}`
        + ` snap=${JSON.stringify(snap)} target=${target}`;
    };
    try {
      await waitFor(
        () => Math.abs(remounted.scrollTop - target) <= 2,
        'restore re-applied to the saved position',
      );
    } catch {
      throw new Error(`restore not re-applied [${state()}]`);
    }
    expect(fadeOf(scrollEl)?.dataset.faded).toBe('true');
  });
});

describe('activity run — the top fade covers the clip\'s sub-pixel top edge', () => {
  // The clip's top lands on a fractional y in production (LayoutUnit sums of
  // the rows above), and browser clipping plus antialiasing can expose one
  // pixel row of content above the gradient, unfaded and strobing as rows
  // glide under it. Exact pixel output varies with browser layer state, so a
  // pixel assertion would be flaky. What can be pinned is the geometry that
  // makes it unreachable: the strip starts a pixel above the clip, no wrapper
  // clips that pixel back off, and the shortest run is taller than the strip.
  const THREAD_ID = 'thread-run-fade-edge';
  const FADE_PX = 24;
  const clipOf = (scrollEl: HTMLElement): HTMLElement => {
    const clip = scrollEl.querySelector('[data-testid="activity-run-clip"]');
    if (!(clip instanceof HTMLElement)) throw new Error('clip not mounted');
    return clip;
  };
  const fadeOf = (scrollEl: HTMLElement): HTMLElement => {
    const fade = scrollEl.querySelector('[data-testid="activity-run-top-fade"]');
    if (!(fade instanceof HTMLElement)) throw new Error('fade not mounted');
    return fade;
  };

  function runOf(rows: number): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    for (let i = 0; i < rows; i += 1) built.push(tool(`a${i}`, i + 1, THREAD_ID));
    return built;
  }

  it('starts one pixel above a capped clip and adds no height to the run', async () => {
    const { scrollEl } = await mountTimeline(THREAD_ID, runOf(RUN_ROWS), QUIET_BOTTOM);
    const clip = clipOf(scrollEl);
    const fade = fadeOf(scrollEl);
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight); // capped, so faded
    const c = clip.getBoundingClientRect();
    const f = fade.getBoundingClientRect();
    expect(f.top).toBeCloseTo(c.top - 1, 2);
    expect(f.bottom).toBeCloseTo(c.top + FADE_PX, 2);
    // Overlay only: the host is exactly the clip's box, so the overlay bar
    // beside it still measures the clip's height and nothing below moved.
    const host = clip.parentElement as HTMLElement;
    expect(host.getBoundingClientRect().height).toBeCloseTo(c.height, 2);
    // No ancestor between the strip and the row clips it: the extra pixel is
    // the whole fix, and an overflow clip at the clip's edge cuts it back off.
    for (let el = fade.parentElement; el && !el.hasAttribute('data-row-index'); el = el.parentElement) {
      const { overflowY, overflowX } = getComputedStyle(el);
      expect({ el: el.className, overflowY, overflowX }).toMatchObject({ overflowY: 'visible', overflowX: 'visible' });
    }
  });

  it('is shorter than the smallest run, so it never hangs past the clip', async () => {
    // The harness insists on real windowing, so the one-row run sits at the
    // head of enough tall prose that the mount lands below it.
    const built = runOf(1);
    // Clear the 1200px overscan above a 600px viewport even when the runner's
    // font metrics make each paragraph row shorter than its estimate.
    for (let i = 0; i < 64; i += 1) {
      built.push(makeItem({
        id: `r${i}`,
        threadId: THREAD_ID,
        itemIndex: 2 + i,
        summary: `Reply ${i}, paragraph one: enough prose that the row takes real height.\n\n`
          + 'Paragraph two keeps going so consecutive rows do not share one height bucket.\n\n'
          + 'Paragraph three exists purely for altitude.',
        createdAt: 2 + i,
        updatedAt: 2 + i,
      }));
    }
    const { scrollEl } = await mountTimeline(THREAD_ID, built, QUIET_BOTTOM);
    await userScrollTo(scrollEl, 0);
    await waitFor(() => scrollEl.querySelector('[data-testid="activity-run"]') !== null, 'run mounts at the top');
    await expandActivityRuns(scrollEl);
    await waitFor(() => scrollEl.querySelector('[data-testid="activity-run-clip"]') !== null, 'run opens at the top');
    const clip = clipOf(scrollEl);
    const fade = fadeOf(scrollEl);
    expect(clip.querySelectorAll('[data-run-child]')).toHaveLength(1);
    const c = clip.getBoundingClientRect();
    const f = fade.getBoundingClientRect();
    expect(f.top).toBeCloseTo(c.top - 1, 2);
    // The strip is unclipped, so this is the one thing keeping it inside the
    // run: a row shorter than the strip would need a bound added here.
    expect(f.bottom).toBeLessThanOrEqual(c.bottom);
  });
});

describe('activity run — collapsing an expanded body keeps the tail pinned', () => {
  const THREAD_ID = 'thread-run-collapse-pin';
  const THOUGHT = 'Deciding how the fixture should behave in detail: this reasoning row '
    + 'carries several full clauses so that, once expanded past its three-line clamp, '
    + 'the revealed body is far taller than the clamp it replaces. The delta between '
    + 'the expanded body and the clamp is exactly the cap lift under test, so the text '
    + 'keeps going for a few more lines of deliberate, unhurried reasoning about '
    + 'nothing in particular, purely to buy the run interior height it can lose again.';

  function items(): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    for (let i = 0; i < RUN_ROWS; i += 1) built.push(tool(`a${i}`, i + 1, THREAD_ID));
    built.push(makeItem({
      id: 'th-tail',
      threadId: THREAD_ID,
      itemIndex: RUN_ROWS + 1,
      kind: 'thinking',
      summary: THOUGHT,
      createdAt: RUN_ROWS + 1,
      updatedAt: RUN_ROWS + 1,
    }));
    built.push(tool('z-after', RUN_ROWS + 2, THREAD_ID));
    return built;
  }

  it('re-pins the live run to its bottom after a think collapse', async () => {
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    const run = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
    // The LIVE tail run: the one with a controller, whose geometry RO does
    // not bottom-hold — historical runs self-heal through their settle
    // follow, so asserting on one would pass without the fix.
    expect(run.dataset.live).toBe('true');
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    const bottomGap = () => clip.scrollHeight - clip.scrollTop - clip.clientHeight;
    // Vacuity guards: scrollable (or there is nothing to strand), resting at
    // its bottom (the state under test).
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);
    expect(bottomGap()).toBeLessThanOrEqual(DRIFT_PX);
    const capBefore = clip.clientHeight;

    (run.querySelector('[data-testid="thinking-toggle"]') as HTMLElement).click();
    // The expand grants the cap lift; the run must settle back on its
    // newest row before the collapse can be the thing under test.
    await waitFor(() => clip.clientHeight > capBefore + 8, 'cap to lift on expand');
    await waitFor(() => bottomGap() <= DRIFT_PX, 'expand to settle at the bottom');

    // The reader steps into the run and comes back to its bottom by wheel,
    // as a reader browsing a run does before toggling a body.
    wheelIntent(clip, -120);
    clip.scrollTop = Math.max(0, clip.scrollTop - 200);
    await raf();
    await raf();
    wheelIntent(clip, 120);
    clip.scrollTop = clip.scrollHeight - clip.clientHeight;
    await raf();
    await raf();
    await waitFor(() => bottomGap() <= DRIFT_PX, 'return to the run bottom');

    const toggle = run.querySelector('[data-testid="thinking-toggle"]') as HTMLElement;
    // A real click, not element.click(): the pointer press is what arms the
    // run's reader-gesture attribution before the collapse's clamp fires.
    toggle.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true }));
    toggle.dispatchEvent(new PointerEvent('pointerup', { bubbles: true }));
    toggle.click();
    await waitFor(() => clip.clientHeight <= capBefore + DRIFT_PX, 'cap to retract on collapse');
    // The strand is stable, not transient: without the re-pin the gap stays
    // a whole body tall forever, so a generous settle window cannot mask it.
    await waitFor(() => bottomGap() <= DRIFT_PX, 'collapse to keep the newest row');
    expect(bottomGap()).toBeLessThanOrEqual(DRIFT_PX);
  });

  it('re-pins when the clip viewport shrinks under a pinned run', async () => {
    // A viewport-only change reopens a gap without a content resize.
    const { scrollEl } = await mountTimeline(THREAD_ID, items(), QUIET_BOTTOM);
    const run = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
    expect(run.dataset.live).toBe('true');
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    const bottomGap = () => clip.scrollHeight - clip.scrollTop - clip.clientHeight;
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);
    expect(bottomGap()).toBeLessThanOrEqual(DRIFT_PX);

    clip.style.maxHeight = `${clip.clientHeight - 80}px`;
    await waitFor(() => bottomGap() <= DRIFT_PX, 'viewport shrink to re-pin the bottom');
    expect(bottomGap()).toBeLessThanOrEqual(DRIFT_PX);
  });
});

describe('activity run — a body toggle inside the clip paints once', () => {
  // The body's height and the cap it lifts (observeActivityRunExpansion →
  // the clip's max-height) must land in one paint. Landing the cap a frame
  // after the body let the clip pin or clamp its inner scrollTop against the
  // old cap, so the row the reader clicked moved by the body's height for
  // one frame and back: the expand flicker and the collapse "shimmy". The
  // same split repeated when a fetched payload landed in the open body.
  const THREAD_ID = 'thread-run-toggle-paints';
  const THOUGHT = 'Deciding how the fixture should behave in detail: this reasoning row '
    + 'carries several full clauses so that, once expanded past its three-line clamp, '
    + 'the revealed body is far taller than the clamp it replaces. The delta between '
    + 'the expanded body and the clamp is exactly the cap lift under test, so the text '
    + 'keeps going for a few more lines of deliberate, unhurried reasoning about '
    + 'nothing in particular, purely to buy the run interior height it can lose again.';
  const PAYLOAD = `${THOUGHT}\n\n${THOUGHT}\n\n${THOUGHT}`;
  // The fetch resolves after the expand's first paint, so the payload's
  // arrival is a second, separate change the cap has to follow.
  const PAYLOAD_DELAY_MS = 40;

  function items(tailRun: boolean): Item[] {
    const built: Item[] = [prose('p0', 0, THREAD_ID)];
    let index = 1;
    // Enough scrollback above the run that an escaped reader has room to
    // hold, and the run itself sits at a stable offset.
    for (let i = 0; i < 30; i += 1) {
      built.push(makeItem({
        id: `q${i}`,
        threadId: THREAD_ID,
        itemIndex: index,
        summary: `Filler ${i}\n\nsecond paragraph\n\nthird paragraph`,
        createdAt: index,
        updatedAt: index,
      }));
      index += 1;
    }
    for (let i = 0; i < 20; i += 1) built.push(tool(`a${i}`, index++, THREAD_ID));
    built.push(makeItem({
      id: 'th-mid',
      threadId: THREAD_ID,
      itemIndex: index++,
      kind: 'thinking',
      summary: THOUGHT,
      payloadId: 'pl-th-mid',
      status: 'completed',
      createdAt: index,
      updatedAt: index,
    }));
    for (let i = 0; i < 4; i += 1) built.push(tool(`b${i}`, index++, THREAD_ID));
    if (!tailRun) built.push(prose('p1', index++, THREAD_ID));
    return built;
  }

  /** Resolves after this frame has painted (a task queued from its rAF). */
  function afterPaint(): Promise<void> {
    return new Promise((resolve) => {
      requestAnimationFrame(() => {
        const channel = new MessageChannel();
        channel.port1.onmessage = () => resolve();
        channel.port2.postMessage(0);
      });
    });
  }

  /**
   * The clicked header's top after each of the next `frames` paints,
   * collapsed to its distinct consecutive values. A change that paints once
   * yields one value; a change that lands in two frames yields the transient
   * and then the settled value, which is exactly the motion under test.
   */
  async function paintedTops(scrollEl: HTMLElement, header: HTMLElement, frames: number): Promise<number[]> {
    const host = scrollEl.getBoundingClientRect().top;
    const tops: number[] = [];
    for (let f = 0; f < frames; f += 1) {
      await afterPaint();
      const top = Math.round((header.getBoundingClientRect().top - host) * 2) / 2;
      if (tops.length === 0 || tops[tops.length - 1] !== top) tops.push(top);
    }
    return tops;
  }

  async function mountWithPayload(tailRun: boolean) {
    setBindingMock('GetPayloadData', async () => {
      await new Promise((resolve) => setTimeout(resolve, PAYLOAD_DELAY_MS));
      return { data: PAYLOAD };
    });
    const { scrollEl } = await mountTimeline(THREAD_ID, items(tailRun), QUIET_BOTTOM);
    if (!tailRun) await expandActivityRuns(scrollEl);
    const runs = scrollEl.querySelectorAll('[data-testid="activity-run"]');
    const run = runs[runs.length - 1] as HTMLElement;
    const clip = run.querySelector('[data-testid="activity-run-clip"]') as HTMLElement;
    const toggle = run.querySelector('[data-testid="thinking-toggle"]') as HTMLElement;
    expect(clip.scrollHeight).toBeGreaterThan(clip.clientHeight);
    return { scrollEl, run, clip, toggle };
  }

  function click(toggle: HTMLElement): void {
    toggle.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true }));
    toggle.dispatchEvent(new PointerEvent('pointerup', { bubbles: true }));
    toggle.click();
  }

  it.each([true, false])('tracks a shorter sibling with a payload open (tail %s)', async (tail) => {
    const { clip, toggle } = await mountWithPayload(tail);
    const cap = clip.clientHeight;
    click(toggle);
    await waitFor(() => clip.clientHeight > cap + 100, 'the expanded payload');
    await afterPaint();
    await afterPaint();
    const end = () => clip.scrollHeight - clip.clientHeight;
    const initial = end();
    expect(clip.scrollTop).toBeCloseTo(initial, 0);
    const last = runRow(clip, 'b3').closest<HTMLElement>('[data-run-child]')!;
    last.style.display = 'none';
    await afterPaint();
    await afterPaint();
    expect(end()).toBeLessThan(initial - 10);
    expect(clip.scrollTop).toBeCloseTo(end(), 0);
    expect(Math.abs(runRow(clip, 'b2').getBoundingClientRect().bottom - clip.getBoundingClientRect().bottom)).toBeLessThan(10);

    // Keep the top fixed when the next row leaves. No scroll event can
    // refresh a thumb that missed the new range.
    wheelIntent(clip, -120);
    clip.scrollTop -= 120;
    await afterPaint();
    await expectReaderThumb(clip);
    const before = end();
    const reading = clip.scrollTop;
    runRow(clip, 'b2').closest<HTMLElement>('[data-run-child]')!.style.display = 'none';
    await afterPaint();
    await afterPaint();
    expect(end()).toBeLessThan(before - 10);
    expect(clip.scrollTop).toBe(reading);
    await expectReaderThumb(clip);
  });

  it('keeps the clicked header still for an escaped reader, through expand, payload and collapse', async () => {
    const { scrollEl, run, clip, toggle } = await mountWithPayload(false);
    expect(run.dataset.live).toBe('false');
    await userScrollTo(scrollEl, scrollEl.scrollTop - 200);
    await raf();
    await raf();
    const [before] = await paintedTops(scrollEl, toggle, 1);
    const capBefore = clip.clientHeight;

    click(toggle);
    // Expand, then the payload: two changes, each one paint, and neither
    // moves the header the reader is holding under the pointer.
    expect(await paintedTops(scrollEl, toggle, 12)).toEqual([before]);
    expect(clip.clientHeight).toBeGreaterThan(capBefore + 200);

    click(toggle);
    expect(await paintedTops(scrollEl, toggle, 12)).toEqual([before]);
    expect(clip.clientHeight).toBe(capBefore);
  });

  it('moves the header once per change for a bottom-held reader on the live run', async () => {
    const { scrollEl, run, toggle } = await mountWithPayload(true);
    expect(run.dataset.live).toBe('true');
    const [before] = await paintedTops(scrollEl, toggle, 1);

    click(toggle);
    // Bottom-follow keeps the pane's bottom, so the header climbs by what
    // opened: once for the expand and once for the payload. A value that
    // recurs is a paint that showed the body before its cap.
    const expandTops = await paintedTops(scrollEl, toggle, 12);
    expect(expandTops.length).toBeLessThanOrEqual(2);
    expect(new Set(expandTops).size).toBe(expandTops.length);
    for (const top of expandTops) expect(top).toBeLessThan(before);

    click(toggle);
    expect(await paintedTops(scrollEl, toggle, 12)).toEqual([before]);
  });
});
