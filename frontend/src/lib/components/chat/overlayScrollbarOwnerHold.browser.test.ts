// The pane scrollbar's activity fade must attribute scroll events to the
// READER, not to the owner's own choreography.
//
// The 2026-08-29 report: the bar is meant to stay hidden unless the reader
// scrolls, but it faded in at the bottom right as a glide ended. Mechanism:
// every `preserveViewportBottom` transaction (the auto-collapse gate's
// releases, run collapse, restore snaps) runs under a `pauseAutoScroll`
// lease, and the timeline keyed `ownerDrivenPosition` on `stick.isSticky` —
// which demands `pauseDepth === 0`. So the transaction's own bottom-restore
// write and the browser's shrink-clamp arrived at the bar as "not owner
// driven" and revealed it, exactly when the reader had touched nothing. The
// gate cannot run during a glide (autoScrollInFlight stand-down), which is
// why the flash landed at glide-end, alongside the collapse work's frame
// cost. The fix keys the fade on `positionOwnerDriven` (!escapedFromLock):
// the position is the owner's until an explicit reader escape, and escape
// arms on the input event itself, before its scroll event dispatches.
//
// Phases are ordered inside one mount because the positive control escapes
// the controller, which would pollute the owner-attribution phases.
import { describe, expect, it } from 'vitest';
import '../../../app.css';
import { __setWebKitEngineForTest } from './MessageTimeline.svelte';
import { installPaneMocks, makeItem, makeThread } from '../../../test/helpers/chat';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import {
  distanceToBottom,
  expandActivityRuns,
  mountTimeline,
  seedTimelineItems,
  setupTimelineHarness,
  userScrollTo,
  waitForQuietBottom,
  type QuietBottomOptions,
} from '../../../test/helpers/timelineBrowserHarness';
import type { Item } from '../../types/models';
import { projectTurnCompleted, projectTurnStarted } from '../../stores/threadStatuses.svelte';

setupTimelineHarness();

const THREAD_ID = 'owner-hold-scrollbar';
const QUIET: QuietBottomOptions = { epsilonPx: 2, stableFrames: 12, frameBudget: 480 };

const PROSE = {
  question: (i: number) => `Question ${i}: does the owner's own write ever reveal the bar?`,
  replyLead: (i: number) =>
    `Reply ${i} is ordinary prose so rendered heights vary and the pane genuinely scrolls.`,
  replyList: `- a point\n- another point\n- a third with \`inline code\``,
};

// A settled activity run NEAR the bottom but not AT the tail: a collapsed
// clip must shrink in-viewport content so the browser's clamp really fires
// a scroll event during the transaction's pause window.
function transcript(): Item[] {
  const items = seedTimelineItems(THREAD_ID, PROSE);
  const runTurn = items.length;
  for (let i = 0; i < 5; i++) {
    items.push(
      makeItem({
        id: `run-tool-${i}`,
        threadId: THREAD_ID,
        turnIndex: runTurn,
        itemIndex: i,
        kind: 'tool_call',
        toolName: 'Bash',
        status: 'completed',
        summary: `command ${i} with enough summary text to give the row height`,
      }),
    );
  }
  items.push(
    makeItem({
      id: 'tail-question',
      threadId: THREAD_ID,
      turnIndex: runTurn + 1,
      itemIndex: 0,
      kind: 'user_text',
      role: 'user',
      status: 'completed',
      summary: 'A trailing question so the run above is settled history, not the tail.',
    }),
    makeItem({
      id: 'tail-answer',
      threadId: THREAD_ID,
      turnIndex: runTurn + 2,
      itemIndex: 0,
      kind: 'assistant_text',
      role: 'assistant',
      status: 'completed',
      summary:
        'A trailing answer with two sentences of prose. It keeps the newest revealed node after the activity run.',
    }),
  );
  return items;
}

function paneBar(host: HTMLElement): HTMLElement {
  const el = host.querySelector('[aria-label="Scroll message history"]');
  if (!(el instanceof HTMLElement)) throw new Error('pane overlay scrollbar not mounted');
  return el;
}

// The fade is the class pair, not computed opacity: the 150ms transition
// would make a computed read racy while the class flip is the decision.
function hidden(track: HTMLElement): boolean {
  return track.classList.contains('opacity-0');
}

describe('overlay scrollbar owner-hold attribution', () => {
  it('owner transactions never reveal the bar; a reader gesture does', async () => {
    const { pane, scrollEl, host } = await mountTimeline(THREAD_ID, transcript(), QUIET);
    await expandActivityRuns(scrollEl, QUIET);
    const track = paneBar(host);

    // Precondition: the mount choreography (restore snap, warm-up settle)
    // is all owner writes — the bar must come up hidden.
    expect(hidden(track), 'bar must be hidden after mount settle').toBe(true);

    // Phase 1 — a bare pause lease. This is the deterministic shape of the
    // regression: at bottom, not escaped, lease held, a scroll event lands.
    // With the fade keyed on isSticky the lease alone flipped attribution.
    const controller = pane.scrollController;
    if (!controller) throw new Error('pane scroll controller not attached');
    const release = controller.pauseAutoScroll();
    try {
      scrollEl.dispatchEvent(new Event('scroll'));
      for (let frame = 0; frame < 6; frame++) {
        await raf();
        expect(hidden(track), `bar revealed under a pause lease (frame ${frame})`).toBe(true);
      }
    } finally {
      release();
    }

    // Phase 2 — the production transaction: collapsing the settled run shrinks
    // its clip inside the viewport, the browser clamps scrollTop, and the
    // transaction restores the bottom, all under its own lease.
    let scrollEvents = 0;
    const countScroll = (): void => {
      scrollEvents += 1;
    };
    scrollEl.addEventListener('scroll', countScroll);
    const revealedFrames: number[] = [];
    try {
      const header = scrollEl.querySelector<HTMLButtonElement>('[data-testid="activity-run"][data-collapsed="false"] [data-testid="activity-run-header"]');
      expect(header, 'expanded run header').not.toBeNull();
      header!.click();
      for (let frame = 0; frame < 30; frame++) {
        if (!hidden(track)) revealedFrames.push(frame);
        await raf();
      }
    } finally {
      scrollEl.removeEventListener('scroll', countScroll);
    }
    // Stimulus guard: a collapse that moved nothing would pass vacuously.
    expect(scrollEvents, 'the collapse must actually fire scroll events').toBeGreaterThan(0);
    expect(revealedFrames, 'bar revealed during an owner transaction').toEqual([]);
    await waitForQuietBottom(scrollEl, 'post-collapse settle', QUIET);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    // Phase 3 — positive control, last because it escapes: a real reader
    // gesture (wheel + scroll) must still reveal the bar, or the fix would
    // be indistinguishable from never showing it.
    await userScrollTo(scrollEl, Math.max(0, scrollEl.scrollTop - 600));
    await waitFor(() => !hidden(track), 'reader gesture must reveal the bar');
    expect(getComputedStyle(track).visibility).toBe('visible');

    // Compact screen swap contract: clearing `visibility: hidden` on reveal
    // must inherit from ancestors (never write `visibility: visible`), so an
    // off-screen host with `visibility: hidden` keeps the shown bar hidden.
    host.style.visibility = 'hidden';
    try {
      expect(getComputedStyle(track).visibility).toBe('hidden');
    } finally {
      host.style.visibility = '';
    }
  });

  it('drops the faded scrollbar track to visibility: hidden after fade-out to prevent Overlap compositing', async () => {
    const { host } = await mountTimeline(THREAD_ID, transcript(), QUIET);
    const track = paneBar(host);
    expect(hidden(track)).toBe(true);
    await waitFor(
      () => getComputedStyle(track).visibility === 'hidden',
      'faded scrollbar track must settle to visibility: hidden',
    );
  });

  it('keeps Chromium timelines at pane width behind overflow-x-clip and draws focus via viewport outline without ::after', async () => {
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, transcript(), QUIET);
    const viewport = scrollEl.parentElement!;
    const paneWidth = viewport.getBoundingClientRect().width;
    expect(viewport.dataset.testid).toBe('message-timeline-viewport');
    expect(getComputedStyle(viewport).overflowX).toBe('clip');
    expect(getComputedStyle(viewport).containerType).toBe('inline-size');
    expect(getComputedStyle(viewport, '::after').content).toBe('none');

    // Tall timeline (> 2200px) with active turn stays at pane width.
    expect(scrollEl.style.width).toBe('');
    projectTurnStarted(THREAD_ID, 'turn-tall', 99, Date.now());
    try {
      await raf();
      await raf();
      expect(scrollEl.style.width).toBe('');
    } finally {
      projectTurnCompleted(THREAD_ID, 'turn-tall');
    }

    // Short 2-item thread (< 2200px): on Chromium, Blink tiles unconditionally
    // so even an active turn must NOT widen the scroller to 2049px.
    const shortThreadId = 'short-stream-tile';
    const shortThread = makeThread({ id: shortThreadId });
    installPaneMocks([
      makeItem({
        id: 'short-q',
        threadId: shortThreadId,
        turnIndex: 0,
        itemIndex: 0,
        kind: 'user_text',
        role: 'user',
        status: 'completed',
        summary: 'Short question',
      }),
      makeItem({
        id: 'short-a',
        threadId: shortThreadId,
        turnIndex: 0,
        itemIndex: 1,
        kind: 'assistant_text',
        role: 'assistant',
        status: 'completed',
        summary: 'Short settled reply well below 2048px.',
      }),
    ]);
    setBindingMock('SwitchThread', async () => shortThread);
    await pane.switchThread(shortThread);
    await waitFor(() => scrollEl.scrollHeight < 2048, 'timeline shrunk below 2048px');

    projectTurnStarted(shortThreadId, 'turn-short', 1, Date.now());
    try {
      await raf();
      await raf();
      expect(scrollEl.style.width).toBe('');
      expect(scrollEl.getBoundingClientRect().width).toBeCloseTo(paneWidth, 0);
      const inner = scrollEl.firstElementChild as HTMLElement;
      expect(inner.getBoundingClientRect().width).toBeCloseTo(paneWidth, 0);
    } finally {
      projectTurnCompleted(shortThreadId, 'turn-short');
    }
  });

  it('widens only short streaming timelines past 2048px on WebKit behind overflow-x-clip and restores pane width on settle', async () => {
    __setWebKitEngineForTest(true);
    try {
      const { pane, scrollEl } = await mountTimeline(THREAD_ID, transcript(), QUIET);
      const viewport = scrollEl.parentElement!;
      const paneWidth = viewport.getBoundingClientRect().width;
      expect(getComputedStyle(viewport).overflowX).toBe('clip');
      expect(getComputedStyle(viewport).containerType).toBe('inline-size');

      // Tall timeline (> 2200px) with active turn stays at pane width because
      // WebKit already tiles vertically past 2048px.
      expect(scrollEl.style.width).toBe('');
      projectTurnStarted(THREAD_ID, 'turn-tall-wk', 99, Date.now());
      try {
        await raf();
        await raf();
        expect(scrollEl.style.width).toBe('');
      } finally {
        projectTurnCompleted(THREAD_ID, 'turn-tall-wk');
      }

      // Switch to a short 2-item thread (< 2200px).
      const shortThreadId = 'short-stream-tile-wk';
      const shortThread = makeThread({ id: shortThreadId });
      installPaneMocks([
        makeItem({
          id: 'short-wk-q',
          threadId: shortThreadId,
          turnIndex: 0,
          itemIndex: 0,
          kind: 'user_text',
          role: 'user',
          status: 'completed',
          summary: 'Short question',
        }),
        makeItem({
          id: 'short-wk-a',
          threadId: shortThreadId,
          turnIndex: 0,
          itemIndex: 1,
          kind: 'assistant_text',
          role: 'assistant',
          status: 'completed',
          summary: 'Short settled reply well below 2048px.',
        }),
      ]);
      setBindingMock('SwitchThread', async () => shortThread);
      await pane.switchThread(shortThread);
      await waitFor(() => scrollEl.scrollHeight < 2048, 'timeline shrunk below 2048px');

      // Idle short thread stays at pane width.
      expect(scrollEl.style.width).toBe('');
      expect(scrollEl.getBoundingClientRect().width).toBeCloseTo(paneWidth, 0);

      // Active turn on short thread widens scroller >= 2049px while 100cqw
      // keeps inner content pinned to pane width with zero horizontal scroll.
      projectTurnStarted(shortThreadId, 'turn-short-wk', 1, Date.now());
      try {
        await waitFor(
          () => scrollEl.getBoundingClientRect().width >= 2049,
          'short streaming timeline scroller must widen past WebKit 2048px tiling threshold',
        );
        const inner = scrollEl.firstElementChild as HTMLElement;
        expect(inner.getBoundingClientRect().width).toBeCloseTo(paneWidth, 0);
        expect(scrollEl.scrollWidth).toBeLessThanOrEqual(scrollEl.clientWidth + 1);
      } finally {
        projectTurnCompleted(shortThreadId, 'turn-short-wk');
      }

      // Settled after turn ends: returns to pane width.
      await waitFor(
        () => scrollEl.style.width === '',
        'short timeline must return to pane width after streaming completes',
      );
    } finally {
      __setWebKitEngineForTest(null);
    }
  });

  it('changes the WebKit tiling width outside the ResizeObserver delivery that decided it', async () => {
    __setWebKitEngineForTest(true);
    const loops: string[] = [];
    const onError = (event: ErrorEvent) => {
      if (!event.message.includes('ResizeObserver loop')) return;
      loops.push(event.message);
      event.preventDefault();
    };
    window.addEventListener('error', onError);
    const threadId = 'tiling-width-delivery';
    try {
      const { pane, scrollEl } = await mountTimeline(THREAD_ID, transcript(), QUIET);
      installPaneMocks([
        makeItem({ id: 'tw-q', threadId, turnIndex: 0, itemIndex: 0, kind: 'user_text', role: 'user', status: 'completed', summary: 'Short question' }),
      ]);
      const shortThread = makeThread({ id: threadId });
      setBindingMock('SwitchThread', async () => shortThread);
      await pane.switchThread(shortThread);
      await waitFor(() => scrollEl.scrollHeight < 2048, 'timeline shrunk below 2048px');
      projectTurnStarted(threadId, 'turn-tw', 1, Date.now());
      await waitFor(() => scrollEl.style.width !== '', 'short streaming timeline widens');
      // The appended row's measured height, which only its ResizeObserver
      // reports, takes the content past the tiling ceiling.
      pane.applyProviderItemUpserts([makeItem({
        id: 'tw-a', threadId, turnIndex: 1, itemIndex: 0, kind: 'assistant_text', role: 'assistant', status: 'completed',
        summary: Array.from({ length: 120 }, (_, i) => `Paragraph ${i} of a long reply.`).join('\n\n'),
      })]);
      await waitFor(() => scrollEl.scrollHeight > 2200, 'content passes the tiling ceiling');
      await waitFor(() => scrollEl.style.width === '', 'tall timeline returns to pane width');
      await raf();
      await raf();
      expect(loops).toEqual([]);
    } finally {
      window.removeEventListener('error', onError);
      projectTurnCompleted(threadId, 'turn-tw');
      __setWebKitEngineForTest(null);
    }
  });

  it('switching from a scrollable thread at scrollTop=0 to placeholder makes the scrollbar inert and blocks false escape', async () => {
    const { pane, scrollEl, host } = await mountTimeline(THREAD_ID, transcript(), QUIET);
    const track = paneBar(host);

    // Move the populated thread to scrollTop=0 so unmounting its virtualizer
    // shrinks scrollHeight without firing a browser scroll event.
    await userScrollTo(scrollEl, 0);
    await waitFor(() => track.dataset.visible === 'true', 'populated thread must show an active scrollbar');
    await waitFor(
      () => host.querySelector('[data-testid="scroll-to-bottom"]') !== null,
      'escaped populated thread must show the scroll-to-bottom chip',
    );

    // Transition thread -> placeholder (New thread).
    pane.clear();
    await waitFor(() => track.dataset.visible === 'false', 'empty placeholder must clear the scrollbar thumb');
    await waitFor(
      () => host.querySelector('[data-testid="scroll-to-bottom"]') === null,
      'empty placeholder must dismiss the scroll-to-bottom chip',
    );
    expect(track.classList.contains('pointer-events-none')).toBe(true);
    expect(host.querySelector('[data-testid="overlay-scrollbar-thumb"]')).toBeNull();

    // Upward wheel and PageUp on the empty greeting must not read stale
    // pre-unmount overflow, escape stick-to-bottom, or show the chip.
    scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, bubbles: true }));
    scrollEl.dispatchEvent(new KeyboardEvent('keydown', { key: 'PageUp', bubbles: true }));
    await raf();
    await raf();
    expect(track.dataset.visible).toBe('false');
    expect(host.querySelector('[data-testid="scroll-to-bottom"]')).toBeNull();
  });
});
