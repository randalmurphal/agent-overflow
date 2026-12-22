import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import { tick } from 'svelte';
import { updateSetting } from '../../stores/settings.svelte';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { buildPane, makeItem, makeThread } from '../../../test/helpers/chat';
import { windowDigest } from '../../stores/threadWindowDigest';
import type { ActivityRunStub } from '../../../../bindings/agent-overflow/internal/store/models';
import { makeSettings } from '../../../test/helpers/settings';
import { registerNestedScroller } from '../../utils/scroll/wheelAttribution';
import { ACTIVITY_RUN_CAP_CSS } from '../../utils/activityRunClip';
import { __setSmoothingClockForTest } from '../../stores/thread.svelte';
import { getToasts } from '../../stores/toast.svelte';
import { DisconnectedError } from '../../transport/wsClient';
import { FakeSmoothingClock } from '../../../test/helpers/smoothingClock';
import type { Item, Thread } from '../../types/models';
import MessageTimeline from './MessageTimeline.svelte';

/**
 * Prose closes a run: the next activity row starts a new one, so the run can
 * never grow again. A run that arrives ALREADY settled follows the defaults
 * outright — it was never resolved open-because-live, so it carries no hold —
 * which is what makes this the fixture for the header-only state.
 */
function finished(items: Item[]): Item[] {
  return [
    ...items,
    makeItem({
      id: 'done',
      itemIndex: items.length,
      kind: 'assistant_text',
      summary: 'done',
    }),
  ];
}

function tool(id: string, index: number, overrides: Partial<Item> = {}): Item {
  return makeItem({
    id,
    itemIndex: index,
    kind: 'tool_call',
    toolName: 'Bash',
    summary: `Bash: ${id}`,
    ...overrides,
  });
}

async function renderRun(items: Item[], provider: Thread['provider'] = 'claude') {
  const pane = await buildPane(makeThread({ provider }), items);
  return { ...render(MessageTimeline, { props: { pane } }), pane };
}

/**
 * A page that shipped only `shipped` of a run whose members are
 * `t${from}..t${to}`: the rest are on the server, described by the stub
 * beside the rows. The server answer for a member fetch is built the same
 * way, from the span the pane holds after the rows land.
 */
function runStub(from: number, to: number, shipped: [number, number]): ActivityRunStub {
  const unshipped = (a: number, b: number) =>
    Array.from({ length: Math.max(0, b - a + 1) }, (_, i) => ({ id: `t${a + i}`, rev: 0 }));
  return {
    firstItemId: `t${from}`,
    lastItemId: `t${to}`,
    firstTurnIndex: 0,
    firstItemIndex: from,
    lastTurnIndex: 0,
    lastItemIndex: to,
    memberCount: to - from + 1,
    loadedFirstItemId: `t${shipped[0]}`,
    loadedLastItemId: `t${shipped[1]}`,
    unshippedBefore: shipped[0] - from,
    unshippedAfter: to - shipped[1],
    unshippedDigest: windowDigest([
      ...unshipped(from, shipped[0] - 1),
      ...unshipped(shipped[1] + 1, to),
    ]),
    unshippedGroups: [],
    unshippedPairedLaunchIds: [],
    shippedSupersededLaunchIds: [],
    unshippedFailed: false,
    runningBefore: null,
    runningAfter: null,
  };
}

async function renderStubbedRun(items: Item[], stub: ActivityRunStub) {
  const pane = await buildPane(makeThread(), items, 'main', [stub]);
  return { ...render(MessageTimeline, { props: { pane } }), pane };
}

/** A member fetch the test resolves by hand, so the pending state is observable. */
function deferredMembers() {
  let resolve!: (answer: { items: Item[]; stub: ActivityRunStub }) => void;
  const answer = new Promise<{ items: Item[]; stub: ActivityRunStub }>((r) => { resolve = r; });
  const call = vi.fn(async (..._args: unknown[]) => answer);
  setBindingMock('ListActivityRunMembers', call);
  return { call, resolve };
}

/**
 * happy-dom lays nothing out, so a clip states the geometry the scroll-driven
 * paths read back. Every one of them asks the same three numbers, which is why
 * they travel together: a scrollTop with no scrollHeight beside it describes a
 * surface that cannot scroll, and the triggers would correctly refuse it.
 */
function stampScroll(
  clip: HTMLElement,
  metrics: { scrollTop: number; clientHeight: number; scrollHeight: number },
): void {
  for (const [key, value] of Object.entries(metrics)) {
    Object.defineProperty(clip, key, { value, configurable: true, writable: true });
  }
}

/**
 * Drains the scroll-to-item flow: the request effect, `loadUntilItem`, and
 * the reveal tick between pointing the run at the item and scrolling to it.
 * The macrotask boundary is what clears the awaits inside it.
 */
async function flushJump(): Promise<void> {
  await tick();
  await new Promise((resolve) => setTimeout(resolve, 0));
  await tick();
}

describe('<ActivityRun>', () => {
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => makeSettings());
    setBindingMock('UpdateSettings', async (patch: unknown) =>
      makeSettings(patch as Parameters<typeof makeSettings>[0]));
    await loadSettings();
  });

  describe('expanded state', () => {
    it('renders its rows inside one capped clip', async () => {
      const { getByTestId, getAllByTestId } = await renderRun([
        tool('t0', 0),
        tool('t1', 1),
        tool('t2', 2),
      ]);

      const clip = getByTestId('activity-run-clip');
      expect(clip.style.maxHeight).toBe(ACTIVITY_RUN_CAP_CSS);
      // overflow-x hidden is load-bearing: a horizontal bar at run level
      // would consume HEIGHT and shift every row below it.
      expect(clip.className).toContain('overflow-y-auto');
      expect(clip.className).toContain('overflow-x-hidden');
      expect(getAllByTestId('command-output-row')).toHaveLength(3);
      expect(getByTestId('activity-run').getAttribute('data-collapsed')).toBe('false');
    });

    it('mounts only the tail window and offers the rest behind a boundary', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const { getByTestId, getAllByTestId, queryByTestId } = await renderRun(
        Array.from({ length: 14 }, (_, i) => tool(`t${i}`, i)),
      );

      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      expect(getByTestId('activity-run-earlier').textContent).toContain('4 earlier');
      // The window starts on the tail, so nothing is ever hidden below it.
      expect(queryByTestId('activity-run-later')).toBeNull();

      await fireEvent.click(getByTestId('activity-run-earlier'));
      await tick();

      expect(getAllByTestId('command-output-row')).toHaveLength(14);
      // Nothing left to reach for, so the boundary retires.
      expect(queryByTestId('activity-run-earlier')).toBeNull();
    });

    it('pages the earlier chunk in on scrolling to the top of the window', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const { getByTestId, getAllByTestId, queryByTestId } = await renderRun(
        Array.from({ length: 14 }, (_, i) => tool(`t${i}`, i)),
      );
      const clip = getByTestId('activity-run-clip');

      stampScroll(clip, { scrollTop: 0, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: -120 });
      await fireEvent.scroll(clip);
      await tick();

      // Browsing back through a long run is one continuous scroll; reaching
      // the top must not put a button between the reader and the next rows.
      expect(getAllByTestId('command-output-row')).toHaveLength(14);
      expect(queryByTestId('activity-run-earlier')).toBeNull();
    });

    it('does not page on a position the run wrote itself', async () => {
      // The run writes its own position on mount, after a prepend, and on a
      // jump — and each write dispatches a `scroll` event. Reading those as
      // the reader arriving at the top is how expanding a run used to page
      // backwards through its history and strand the reader up there: the
      // mount write aims at `scrollHeight`, but nothing inside is measured
      // yet, so it lands in the trigger zone. Intent is the gesture, never the
      // geometry it produced.
      await updateSetting('activityRunWindowRows', 10);
      const { getByTestId, getAllByTestId } = await renderRun(
        Array.from({ length: 14 }, (_, i) => tool(`t${i}`, i)),
      );
      const clip = getByTestId('activity-run-clip');

      stampScroll(clip, { scrollTop: 0, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.scroll(clip);
      await tick();

      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      expect(getByTestId('activity-run-earlier').textContent).toContain('4 earlier');
    });

    it('stops trusting a gesture once the run answers it', async () => {
      // The arming has to be consumed by the paging it caused, or one wheel
      // would license every later self-written position — including the
      // compensation write the paging itself performs.
      await updateSetting('activityRunWindowRows', 10);
      // One chunk past the window still leaves rows hidden above, so there is
      // a second page for an unarmed scroll to wrongly pull in.
      const { getByTestId, getAllByTestId } = await renderRun(
        Array.from({ length: 40 }, (_, i) => tool(`t${i}`, i)),
      );
      const clip = getByTestId('activity-run-clip');

      stampScroll(clip, { scrollTop: 0, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: -120 });
      await fireEvent.scroll(clip);
      await tick();
      expect(getAllByTestId('command-output-row')).toHaveLength(35);

      // No new gesture: the rest stays behind the boundary.
      await fireEvent.scroll(clip);
      await tick();
      expect(getAllByTestId('command-output-row')).toHaveLength(35);
      expect(getByTestId('activity-run-earlier').textContent).toContain('5 earlier');
    });

    it('leaves the window alone while the reader is mid-scroll', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const { getByTestId, getAllByTestId } = await renderRun(
        Array.from({ length: 14 }, (_, i) => tool(`t${i}`, i)),
      );
      const clip = getByTestId('activity-run-clip');

      stampScroll(clip, { scrollTop: 900, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.scroll(clip);
      await tick();

      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      expect(getByTestId('activity-run-earlier').textContent).toContain('4 earlier');
    });

    it('holds the window a reader never scrolled, whatever the setting', async () => {
      // A window that fits under the cap rests at a scrollTop inside the
      // trigger zone. Paging in there would ignore the setting entirely.
      await updateSetting('activityRunWindowRows', 10);
      const { getByTestId, getAllByTestId } = await renderRun(
        Array.from({ length: 14 }, (_, i) => tool(`t${i}`, i)),
      );
      const clip = getByTestId('activity-run-clip');

      stampScroll(clip, { scrollTop: 0, clientHeight: 300, scrollHeight: 300 });
      await fireEvent.scroll(clip);
      await tick();

      expect(getAllByTestId('command-output-row')).toHaveLength(10);
    });

    it('fades the top edge only while activity is passing under it', async () => {
      const { getByTestId } = await renderRun([tool('t0', 0), tool('t1', 1)]);
      const clip = getByTestId('activity-run-clip');
      const fade = getByTestId('activity-run-top-fade');

      // Resting at its first row there is nothing above to dissolve, and
      // tinting that row would just make it look dimmer than the rest.
      expect(fade.getAttribute('data-faded')).toBe('false');
      expect(fade.className).toContain('opacity-0');

      // The gesture is what licenses the scroll handler to read geometry at
      // all — an unarmed scroll event is one of the run's own writes, whose
      // fade is stated at the write (2026-08-26, the 165Hz frame-drop
      // attribution).
      stampScroll(clip, { scrollTop: 120, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: 120 });
      await fireEvent.scroll(clip);

      expect(fade.getAttribute('data-faded')).toBe('true');
      expect(fade.className).not.toContain('opacity-0');
    });

    it('counts unshipped earlier members in the boundary and fetches them on demand', async () => {
      // The page shipped the run's last ten members; five more are on the
      // server, described by the stub. The boundary counts them as if they
      // were loaded, and its click fetches BEFORE the loaded span.
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 10 }, (_, i) => tool(`t${i + 5}`, i + 5));
      const { getByTestId, getAllByTestId, queryByTestId } = await renderStubbedRun(
        shipped, runStub(0, 14, [5, 14]),
      );
      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      expect(getByTestId('activity-run-earlier').textContent).toContain('5 earlier');

      const members = deferredMembers();
      await fireEvent.click(getByTestId('activity-run-earlier'));
      await tick();
      expect(members.call).toHaveBeenCalledOnce();
      expect(members.call.mock.calls[0][1]).toMatchObject({
        runFirstItemId: 't0',
        loadedFirstItemId: 't5',
        loadedLastItemId: 't14',
        direction: 'before',
        limit: 25,
      });
      // The boundary says what it is doing while the round trip is out.
      expect(getByTestId('activity-run-earlier').textContent).toContain('Loading earlier');

      members.resolve({
        items: Array.from({ length: 5 }, (_, i) => tool(`t${i}`, i)),
        stub: runStub(0, 14, [0, 14]),
      });
      await flushJump();

      // The fetched rows mounted above the window it kept, and with nothing
      // left on either side the boundary retires.
      expect(getAllByTestId('command-output-row')).toHaveLength(15);
      expect(queryByTestId('activity-run-earlier')).toBeNull();
    });

    it('fetches the rest of a chunk when fewer than a chunk is loaded above the window', async () => {
      // The pane holds t36..t89 (54 members) and the window shows the newest
      // 30, so 24 loaded rows sit above it and t0..t35 are on the server. A
      // click grows by a whole chunk: it fetches the one row it is short and
      // mounts it with the 24 loaded ones, not the 24 alone.
      await updateSetting('activityRunWindowRows', 30);
      const shipped = Array.from({ length: 54 }, (_, i) => tool(`t${i + 36}`, i + 36));
      const { getByTestId, getAllByTestId } = await renderStubbedRun(
        shipped, runStub(0, 89, [36, 89]),
      );
      expect(getAllByTestId('command-output-row')).toHaveLength(30);
      expect(getByTestId('activity-run-earlier').textContent).toContain('60 earlier');

      const members = deferredMembers();
      await fireEvent.click(getByTestId('activity-run-earlier'));
      await tick();
      expect(members.call).toHaveBeenCalledOnce();
      expect(members.call.mock.calls[0][1]).toMatchObject({
        loadedFirstItemId: 't36',
        direction: 'before',
        limit: 1,
      });

      members.resolve({ items: [tool('t35', 35)], stub: runStub(0, 89, [35, 89]) });
      await flushJump();

      expect(getAllByTestId('command-output-row')).toHaveLength(55);
      expect(getByTestId('activity-run-earlier').textContent).toContain('35 earlier');
    });

    it('honors an earlier read when a live append advances the following window', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 10 }, (_, i) => tool(`t${i + 25}`, i + 25));
      const { getByTestId, getAllByTestId, pane } = await renderStubbedRun(shipped, runStub(0, 34, [25, 34]));
      const members = deferredMembers();
      await fireEvent.click(getByTestId('activity-run-earlier'));
      pane.upsertItem(tool('t35', 35));
      await tick();
      expect(getAllByTestId('command-output-row').at(-1)?.textContent).toContain('t35');
      members.resolve({
        items: Array.from({ length: 25 }, (_, i) => tool(`t${i}`, i)),
        stub: runStub(0, 35, [0, 35]),
      });
      await flushJump();
      expect(getAllByTestId('command-output-row')).toHaveLength(35);
      expect(pane.getItemById('t0')).toBeDefined();
    });

    it('mounts the loaded rows above the window when the shortfall fetch fails', async () => {
      await updateSetting('activityRunWindowRows', 30);
      const shipped = Array.from({ length: 34 }, (_, i) => tool(`t${i + 56}`, i + 56));
      const { getByTestId, getAllByTestId } = await renderStubbedRun(
        shipped, runStub(0, 89, [56, 89]),
      );
      expect(getAllByTestId('command-output-row')).toHaveLength(30);

      const call = vi.fn(async () => { throw new Error('computer offline'); });
      setBindingMock('ListActivityRunMembers', call);
      await fireEvent.click(getByTestId('activity-run-earlier'));
      await flushJump();
      expect(call).toHaveBeenCalledOnce();

      // The four loaded rows still mount; the server's 56 stay behind the boundary.
      expect(getAllByTestId('command-output-row')).toHaveLength(34);
      expect(getByTestId('activity-run-earlier').textContent).toContain('56 earlier');
    });

    it('does not grow the window over a fetch that produced nothing', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 10 }, (_, i) => tool(`t${i + 5}`, i + 5));
      const { getByTestId, getAllByTestId } = await renderStubbedRun(
        shipped, runStub(0, 14, [5, 14]),
      );
      const members = deferredMembers();
      await fireEvent.click(getByTestId('activity-run-earlier'));
      members.resolve({ items: [], stub: runStub(0, 14, [5, 14]) });
      await flushJump();

      // The boundary reads as it did; the reader's next gesture asks again.
      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      expect(getByTestId('activity-run-earlier').textContent).toContain('5 earlier');
    });

    it('pages past the loaded end on downward input and holds the head through the response', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 15 }, (_, i) => tool(`t${i}`, i));
      const { getByTestId, getAllByTestId, pane } = await renderStubbedRun(shipped, runStub(0, 64, [0, 14]));
      pane.requestScrollToItem('t0');
      await flushJump();
      const clip = getByTestId('activity-run-clip');
      const id = getByTestId('activity-run').dataset.runId!;
      const members = deferredMembers();
      stampScroll(clip, { scrollTop: 1200, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.scroll(clip);
      // happy-dom's WheelEvent does not carry modifier keys.
      const pinch = new WheelEvent('wheel', { deltaY: 40, bubbles: true });
      Object.defineProperty(pinch, 'ctrlKey', { value: true });
      clip.dispatchEvent(pinch);
      expect(members.call).not.toHaveBeenCalled();

      // Already clamped. There is no scroll event after the wheel.
      await fireEvent.wheel(clip, { deltaY: 40 });
      expect(members.call).toHaveBeenCalledOnce();
      await fireEvent.wheel(clip, { deltaY: 40 });
      await fireEvent.click(getByTestId('activity-run-later'));
      expect(members.call).toHaveBeenCalledOnce();
      expect(members.call.mock.calls[0][1]).toMatchObject({ direction: 'after', limit: 20 });
      expect(pane.activityRuns.windowAnchor(id)).toBe('t0');
      members.resolve({
        items: Array.from({ length: 20 }, (_, i) => tool(`t${i + 15}`, i + 15)),
        stub: runStub(0, 64, [0, 34]),
      });
      await flushJump();
      await fireEvent.scroll(clip);
      expect(getAllByTestId('command-output-row')).toHaveLength(35);
      expect(getByTestId('activity-run-later').textContent).toContain('30 later');
      expect(members.call).toHaveBeenCalledOnce();
    });

    it.each(['clamp', 'landing', 'fractional clamp'])('keeps the head on a %s when the next chunk is local but the tail is remote', async (arrival) => {
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 45 }, (_, i) => tool(`t${i}`, i));
      const { getByTestId, getAllByTestId, pane, container } = await renderStubbedRun(shipped, runStub(0, 59, [0, 44]));
      pane.requestScrollToItem('t0');
      await flushJump();
      const clip = getByTestId('activity-run-clip');
      const members = deferredMembers();
      const scrollTop = arrival === 'clamp' ? 1200 : arrival === 'landing' ? 1000 : 1198.6;
      stampScroll(clip, { scrollTop, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: 200 });
      if (arrival === 'landing') {
        // A substantial gesture can re-stick within four pixels.
        clip.scrollTop = 1197;
        await fireEvent.scroll(clip);
      }
      await tick();
      expect(getAllByTestId('command-output-row')).toHaveLength(35);
      expect(container.querySelector('[data-item-id="t0"]')).not.toBeNull();
      expect(getByTestId('activity-run-later').textContent).toContain('25 later');
      expect(members.call).not.toHaveBeenCalled();
    });

    it('retries an empty later read only on fresh input, including a touch at the clamp', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 10 }, (_, i) => tool(`t${i}`, i));
      const stub = runStub(0, 34, [0, 9]);
      const { getByTestId, getAllByTestId } = await renderStubbedRun(shipped, stub);
      const clip = getByTestId('activity-run-clip');
      const members = deferredMembers();
      stampScroll(clip, { scrollTop: 1200, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: 40 });
      expect(members.call).toHaveBeenCalledOnce();
      members.resolve({ items: [], stub });
      await flushJump();
      await fireEvent.scroll(clip);
      expect(members.call).toHaveBeenCalledOnce();
      expect(getAllByTestId('command-output-row')).toHaveLength(10);

      const retry = deferredMembers();
      for (const [type, clientY] of [['touchstart', 90], ['touchmove', 40]] as const) {
        const event = new Event(type, { bubbles: true });
        Object.defineProperty(event, 'touches', { value: [{ clientX: 40, clientY }] });
        clip.dispatchEvent(event);
      }
      await tick();
      expect(retry.call).toHaveBeenCalledOnce();
      retry.resolve({
        items: Array.from({ length: 25 }, (_, i) => tool(`t${i + 10}`, i + 10)),
        stub: runStub(0, 34, [0, 34]),
      });
      await flushJump();
      expect(getAllByTestId('command-output-row')).toHaveLength(35);
    });

    it('leaves a non-scrolling clip to the boundary button', async () => {
      const { getByTestId } = await renderStubbedRun([tool('t0', 0)], runStub(0, 24, [0, 0]));
      const clip = getByTestId('activity-run-clip');
      stampScroll(clip, { scrollTop: 0, clientHeight: 120, scrollHeight: 120 });
      const members = deferredMembers();
      await fireEvent.wheel(clip, { deltaY: 100 });
      expect(members.call).not.toHaveBeenCalled();
      await fireEvent.click(getByTestId('activity-run-later'));
      expect(members.call).toHaveBeenCalledOnce();
      members.resolve({ items: [], stub: runStub(0, 24, [0, 0]) });
      await flushJump();
    });

    it.each([false, true])('retires a later page on collapse and reopen (request again: %s)', async (again) => {
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 10 }, (_, i) => tool(`t${i}`, i));
      const { getByTestId, pane } = await renderStubbedRun(shipped, runStub(0, 34, [0, 9]));
      const members = deferredMembers();
      await fireEvent.click(getByTestId('activity-run-later'));
      expect(members.call).toHaveBeenCalledOnce();
      await fireEvent.click(getByTestId('activity-run-header'));
      await fireEvent.click(getByTestId('activity-run-header'));
      const next = deferredMembers();
      if (again) await fireEvent.click(getByTestId('activity-run-later'));
      expect(next.call).not.toHaveBeenCalled();
      members.resolve({
        items: Array.from({ length: 25 }, (_, i) => tool(`t${i + 10}`, i + 10)),
        stub: runStub(0, 34, [0, 34]),
      });
      await flushJump();
      expect(pane.getItemById('t34')).toBeUndefined();
      if (again) {
        expect(next.call).toHaveBeenCalledOnce();
        next.resolve({ items: [], stub: runStub(0, 34, [0, 9]) });
        await flushJump();
      }
      expect(getByTestId('activity-run-later').textContent).toContain('25 later');
    });

    it('pins the window to its head before fetching later members below it', async () => {
      // The page shipped the run's first ten members and the tail is on the
      // server. A tail-following window would slide down onto the fetched
      // rows and carry the reader along, so the later edge pins the window
      // to its head first, fetches AFTER the loaded span, then grows down.
      await updateSetting('activityRunWindowRows', 10);
      const shipped = Array.from({ length: 10 }, (_, i) => tool(`t${i}`, i));
      const { getByTestId, getAllByTestId, queryByTestId } = await renderStubbedRun(
        shipped, runStub(0, 14, [0, 9]),
      );
      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      expect(getByTestId('activity-run-later').textContent).toContain('5 later');

      const members = deferredMembers();
      await fireEvent.click(getByTestId('activity-run-later'));
      await tick();
      expect(members.call.mock.calls[0][1]).toMatchObject({
        runFirstItemId: 't0',
        loadedFirstItemId: 't0',
        loadedLastItemId: 't9',
        direction: 'after',
        limit: 25,
      });
      expect(getByTestId('activity-run-later').textContent).toContain('Loading later');

      members.resolve({
        items: Array.from({ length: 5 }, (_, i) => tool(`t${i + 10}`, i + 10)),
        stub: runStub(0, 14, [0, 14]),
      });
      await flushJump();

      // Had the window stayed in tail mode it would have slid onto t5..t14
      // and the grow would have left five rows behind an earlier boundary.
      expect(getAllByTestId('command-output-row')).toHaveLength(15);
      expect(getAllByTestId('command-output-row')[0].textContent).toContain('t0');
      expect(queryByTestId('activity-run-earlier')).toBeNull();
      expect(queryByTestId('activity-run-later')).toBeNull();
    });

    it('has no boundary when the whole run fits the window', async () => {
      const { queryByTestId } = await renderRun([tool('t0', 0), tool('t1', 1)]);

      expect(queryByTestId('activity-run-earlier')).toBeNull();
    });

    it('is live when it holds the timeline tail', async () => {
      const { getByTestId } = await renderRun([tool('t0', 0), tool('t1', 1)]);

      expect(getByTestId('activity-run').dataset.live).toBe('true');
    });

    it('is not live when prose closed it, even as the last run in the list', async () => {
      // Prose after a run closes it: the next activity row starts a NEW run,
      // so this one can never grow again. A settled turn usually ends
      // `[…, activity_run, assistant_text]`, so scanning back past the prose
      // would hand nearly every thread's last run a spring, an observer set,
      // and intent listeners it can never use.
      const { getByTestId } = await renderRun([
        tool('t0', 0),
        tool('t1', 1),
        makeItem({ id: 'p0', itemIndex: 2, kind: 'assistant_text', summary: 'done' }),
      ]);

      expect(getByTestId('activity-run').dataset.live).toBe('false');
    });
  });

  describe('collapsing', () => {
    it('keeps its header while expanded, and collapses from it', async () => {
      // The header is the run's own control in BOTH directions. It used to
      // render only while collapsed, so expanding a run removed the very thing
      // the reader had just clicked and left the invisible rail strip as the
      // only way back.
      const { getByTestId, queryByTestId } = await renderRun(
        finished([tool('t0', 0), tool('t1', 1)]),
      );
      const header = getByTestId('activity-run-header');
      expect(getByTestId('activity-run').dataset.collapsed).toBe('true');

      await fireEvent.click(header);
      await tick();

      expect(getByTestId('activity-run').dataset.collapsed).toBe('false');
      // Present while open, and saying so — the chevron and the screen reader
      // read the same attribute.
      expect(getByTestId('activity-run-header')).toBe(header);
      expect(header.getAttribute('aria-expanded')).toBe('true');
      expect(header.getAttribute('aria-label')).toContain('Collapse');

      await fireEvent.click(header);
      await tick();

      expect(getByTestId('activity-run').dataset.collapsed).toBe('true');
      expect(queryByTestId('activity-run-clip')).toBeNull();
      // Same element, still there, now offering the other direction.
      expect(getByTestId('activity-run-header')).toBe(header);
      expect(header.getAttribute('aria-expanded')).toBe('false');
      expect(header.getAttribute('aria-label')).toContain('Expand');
    });

    it('collapses from the rail and expands from the header', async () => {
      // Finished, so collapsing means header ONLY. A run still holding the tail
      // keeps its clip under the header — see "still working" below.
      const { getByTestId, queryByTestId } = await renderRun(
        finished([tool('t0', 0), tool('t1', 1)]),
      );
      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();

      await fireEvent.click(getByTestId('activity-run-rail'));
      await tick();

      expect(queryByTestId('activity-run-clip')).toBeNull();
      expect(getByTestId('activity-run').getAttribute('data-collapsed')).toBe('true');
      expect(queryByTestId('command-output-row')).toBeNull();

      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();

      expect(getByTestId('activity-run-clip')).toBeInTheDocument();
      expect(getByTestId('activity-run').getAttribute('data-collapsed')).toBe('false');
    });

    it('collapses from the rail inside the viewport-bottom transaction', async () => {
      // The rail is a height change the reader asked for, so it opens upward
      // over the rows above rather than moving the rows below them. Which way
      // it lands is real geometry (activityRunScroll.browser.test.ts); that the
      // rail routes through the transaction at all is asserted here.
      const { getByTestId, pane } = await renderRun([tool('t0', 0), tool('t1', 1)]);
      const controller = pane.scrollController;
      if (!controller?.preserveViewportBottom) throw new Error('timeline published no controller');
      const held = vi.spyOn(controller, 'preserveViewportBottom');

      await fireEvent.click(getByTestId('activity-run-rail'));
      await tick();

      expect(held).toHaveBeenCalledTimes(1);
      expect(getByTestId('activity-run').getAttribute('data-collapsed')).toBe('true');
    });

    it('keeps no reading position across a collapse', async () => {
      // Collapsing replaced the inside of the run, so there is nothing left to
      // restore and the clip takes the never-scrolled path — its newest row,
      // which is the reason the run is on screen at all. That the write lands
      // at the bottom needs real geometry; happy-dom reports zero for both
      // sides of it, so the landing is asserted in
      // activityRunScroll.browser.test.ts and the state is asserted here.
      const { getByTestId, pane } = await renderRun(
        Array.from({ length: 14 }, (_, i) => tool(`t${i}`, i)),
      );
      const clip = getByTestId('activity-run-clip');
      const id = getByTestId('activity-run').getAttribute('data-run-id') ?? '';
      stampScroll(clip, { scrollTop: 120, clientHeight: 300, scrollHeight: 1500 });
      // The wheel is the license: only a reader-owned scroll frame archives a
      // position (an unarmed scroll event is one of the run's own writes).
      await fireEvent.wheel(clip, { deltaY: 120 });
      await fireEvent.scroll(clip);
      expect(pane.activityRuns.scrollSnapshot(id)).not.toBeNull();

      await fireEvent.click(getByTestId('activity-run-rail'));
      await tick();

      expect(pane.activityRuns.scrollSnapshot(id)).toBeNull();

      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();

      // And the reopened clip did not record one on the way back in either.
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();
      expect(pane.activityRuns.scrollSnapshot(id)).toBeNull();
    });

    it('names the clip it controls, scoped to the pane', async () => {
      const { getByTestId } = await renderRun([tool('t0', 0), tool('t1', 1)]);

      const target = getByTestId('activity-run-clip').id;
      // Pane-scoped, because run ids are minted per registry: every pane's
      // first run is `r1`, so an unscoped id collides across panes even on
      // different threads.
      expect(target).toContain('-main-');
      expect(getByTestId('activity-run-header').getAttribute('aria-controls')).toBe(target);

      await fireEvent.click(getByTestId('activity-run-rail'));
      await tick();

      // The header outlives the clip, and must still point at it. Both halves
      // build the id from one derived value, because a `controls` that names a
      // string nothing emits fails silently — it looks right and announces
      // nothing.
      expect(getByTestId('activity-run-header').getAttribute('aria-controls')).toBe(target);
    });

    it('keeps the rail out of the accessibility tree', async () => {
      // It duplicates the header, and an invisible duplicate is a phantom tab
      // stop (a focus ring on a transparent 16px strip) plus the run's state
      // announced twice from two buttons naming one region. Pointer-only: the
      // whole block reads as one thing, so clicking its edge should still fold
      // it. Both attributes, because hiding a focusable element is its own
      // defect.
      const { getByTestId } = await renderRun([tool('t0', 0), tool('t1', 1)]);
      const rail = getByTestId('activity-run-rail');

      expect(rail.getAttribute('aria-hidden')).toBe('true');
      expect(rail.getAttribute('tabindex')).toBe('-1');
      // And no second `aria-expanded` for the same region.
      expect(rail.hasAttribute('aria-expanded')).toBe(false);
      expect(rail.hasAttribute('aria-controls')).toBe(false);

      await fireEvent.click(rail);
      await tick();

      expect(getByTestId('activity-run').dataset.collapsed).toBe('true');
    });

    it('starts historical runs collapsed under the default expanded mode', async () => {
      const { getByTestId, queryByTestId } = await renderRun(finished([tool('t0', 0)]));

      expect(queryByTestId('activity-run-clip')).toBeNull();
      expect(getByTestId('activity-run-header')).toBeInTheDocument();
    });

    it('renders open while it is still working under expanded mode', async () => {
      // Under expanded mode (the default), historical runs start collapsed
      // while a live run nobody has answered for renders open and stays open
      // past its settle until the timeline's gate collapses it off-screen
      // (timelineActivityRunAutoCollapse.ts).
      //
      // And it renders open HONESTLY: the header reports expanded, because a
      // chevron claiming collapsed over a clip full of streaming rows describes
      // neither what is on screen nor what the next click will do.
      const { getByTestId } = await renderRun([tool('t0', 0), tool('t1', 1)]);

      expect(getByTestId('activity-run').dataset.live).toBe('true');
      expect(getByTestId('activity-run').dataset.collapsed).toBe('false');
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();
      expect(getByTestId('activity-run-header').getAttribute('aria-expanded')).toBe('true');
    });

    it('keeps live runs closed under collapsed mode while keeping header indicators and click-to-open', async () => {
      await updateSetting('activityRunLiveDefault', 'collapsed');
      const { getByTestId, queryByTestId } = await renderRun([
        tool('t0', 0, { status: 'errored' }),
        tool('t1', 1, { toolName: 'Grep', status: 'running' }),
      ]);

      expect(getByTestId('activity-run').dataset.live).toBe('true');
      expect(getByTestId('activity-run').dataset.collapsed).toBe('true');
      expect(queryByTestId('activity-run-clip')).toBeNull();
      expect(getByTestId('activity-run-header').getAttribute('aria-expanded')).toBe('false');
      expect(getByTestId('activity-run-header-counts').textContent?.trim()).toBe('1 Bash, 1 Grep');
      expect(getByTestId('activity-run-header-failure')).toBeInTheDocument();
      expect(getByTestId('activity-run-header-running').textContent).toContain('Grep');

      // Clicking opens the live run even in always-collapsed mode.
      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();

      expect(getByTestId('activity-run').dataset.collapsed).toBe('false');
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();
    });

    it('collapses a live run when asked, without waiting for it to finish', async () => {
      // The click is an answer about THIS run, and it beats the liveness that
      // decides for runs nobody has answered for. Previously liveness won, so
      // the clip stayed and the only thing the click moved was the chevron —
      // the reader collapsed the run they were watching and nothing closed.
      const { getByTestId, queryByTestId } = await renderRun([tool('t0', 0), tool('t1', 1)]);
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();

      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();

      expect(queryByTestId('activity-run-clip')).toBeNull();
      expect(getByTestId('activity-run').dataset.collapsed).toBe('true');
      // Still the live run — it just is not showing its work any more.
      expect(getByTestId('activity-run').dataset.live).toBe('true');

      // And back, from the same header.
      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();

      expect(getByTestId('activity-run-clip')).toBeInTheDocument();
    });

    it('keeps its clip when it finishes, until the gate releases it', async () => {
      // Settling is not what closes a run any more — snapping shut on the
      // settle frame removed a viewport of content in front of whoever was
      // watching it stream, and the fold animation that used to soften the
      // snap was rejected too. The run stays open under its recorded
      // open-because-live hold; the timeline's gate releases that hold once
      // the run is provably out of sight, and only then does it collapse —
      // instantly, because by then nobody can see it happen.
      const { getByTestId, queryByTestId, pane } = await renderRun([
        tool('t0', 0),
        tool('t1', 1),
      ]);
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();
      const runId = getByTestId('activity-run').dataset.runId!;

      pane.upsertItem(makeItem({
        id: 'p0',
        itemIndex: 2,
        kind: 'assistant_text',
        summary: 'done',
      }));
      await tick();
      await tick();

      expect(getByTestId('activity-run').dataset.live).toBe('false');
      expect(getByTestId('activity-run').dataset.collapsed).toBe('false');
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();

      // What the gate does when the run is out of sight and untouched.
      pane.activityRuns.releaseOpenedLive([runId]);
      await tick();

      expect(queryByTestId('activity-run-clip')).toBeNull();
      expect(getByTestId('activity-run').dataset.collapsed).toBe('true');
      expect(getByTestId('activity-run-header')).toBeInTheDocument();
    });

    it('collapses a settled held-open run instantly when asked', async () => {
      // The hold exists to avoid moving things under the reader; a click IS
      // the reader, so it beats the hold the same way it beats liveness.
      const { getByTestId, queryByTestId, pane } = await renderRun([
        tool('t0', 0),
        tool('t1', 1),
      ]);
      pane.upsertItem(makeItem({
        id: 'p0',
        itemIndex: 2,
        kind: 'assistant_text',
        summary: 'done',
      }));
      await tick();
      await tick();
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();

      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();

      expect(queryByTestId('activity-run-clip')).toBeNull();
      expect(getByTestId('activity-run').dataset.collapsed).toBe('true');
    });

    it('records an escaped reader for the gate to respect', async () => {
      // The row no longer decides when a finished run closes — but it is the
      // only thing that can KNOW the reader scrolled up inside the clip, and
      // the gate reads that fact from the registry snapshot after the rows
      // are long unmounted. Losing this write would let the gate collapse a
      // run over the exact reader the engagement rule exists to protect.
      const { getByTestId, pane } = await renderRun(
        Array.from({ length: 14 }, (_, i) => tool(`t${i}`, i)),
      );
      const clip = getByTestId('activity-run-clip');
      const runId = getByTestId('activity-run').dataset.runId!;

      // A gesture that leaves the clip's newest row: the reader is now in it.
      stampScroll(clip, { scrollTop: 600, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: -120 });
      await fireEvent.scroll(clip);
      await tick();

      expect(pane.activityRuns.scrollSnapshot(runId)?.escaped).toBe(true);

      // Returning to the newest row hands the follow back — and with it, the
      // gate's permission.
      stampScroll(clip, { scrollTop: 1200, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: 120 });
      await fireEvent.scroll(clip);
      await tick();

      expect(pane.activityRuns.scrollSnapshot(runId)?.escaped).toBe(false);
    });

    it('folds the rail strip with the clip, keeping the run marker', async () => {
      // The border and its hit strip span the CLIP only — a collapsed run has
      // no edge left to click, and the header is the whole run then. The
      // `data-rail` marker stays in both states: it names what the row IS
      // (grouped rail activity, which is how the timeline suites identify a
      // run), not what is currently drawn.
      const { getByTestId, queryByTestId } = await renderRun([tool('t0', 0)]);
      const run = () => getByTestId('activity-run');

      expect(run().getAttribute('data-rail')).toBe('true');
      await fireEvent.click(getByTestId('activity-run-rail'));
      await tick();
      expect(run().getAttribute('data-rail')).toBe('true');
      expect(queryByTestId('activity-run-rail')).toBeNull();

      await fireEvent.click(getByTestId('activity-run-header'));
      await tick();
      expect(queryByTestId('activity-run-rail')).not.toBeNull();
    });
  });

  describe('header summary', () => {
    async function collapsed(items: Item[], provider: Thread['provider'] = 'claude') {
      await updateSetting('activityRunLiveDefault', 'collapsed');
      return renderRun(items, provider);
    }

    it('keeps a background-terminal interaction inside its command run', async () => {
      const { getAllByTestId, getByTestId } = await renderRun([
        makeItem({
          id: 'interacted:pid-42:0:0',
          itemIndex: 0,
          kind: 'terminal_interaction',
          summary: 'Interacted with background terminal',
          meta: JSON.stringify({ process_id: 'pid-42', has_stdin: true }),
        }),
        makeItem({
          id: 'complete:command-1',
          itemIndex: 1,
          kind: 'tool_completion',
          toolName: 'command_execution',
          completionOf: 'command-1',
          summary: 'python3 -m http.server 4179 --bind 127.0.0.1',
        }),
      ], 'codex');

      const activityRun = getByTestId('activity-run');
      expect(getAllByTestId('message-timeline-node')).toHaveLength(1);
      expect(activityRun.contains(getByTestId('terminal-interaction-row'))).toBe(true);
      expect(activityRun.contains(getByTestId('command-output-row'))).toBe(true);
      expect(getByTestId('activity-run-header-counts').textContent).toContain('Wait');
      expect(getByTestId('activity-run-header-counts').textContent).toContain('Bash');
    });

    it('tallies per tool name', async () => {
      const { getByTestId } = await collapsed([
        tool('t0', 0),
        tool('t1', 1),
        tool('t2', 2, { toolName: 'Read', summary: 'Read: a.ts' }),
      ]);

      expect(getByTestId('activity-run-header-counts').textContent?.trim())
        .toBe('2 Bash, 1 Read');
    });

    it('uses capitalized Codex aliases, including nameless terminal waits', async () => {
      const { getByTestId } = await collapsed([
        tool('command-1', 0, { toolName: 'command_execution' }),
        tool('command-2', 1, { toolName: 'command_execution' }),
        tool('edit-1', 2, { toolName: 'file_change' }),
        makeItem({
          id: 'terminal-wait',
          itemIndex: 3,
          kind: 'terminal_interaction',
          summary: 'Waited for background terminal',
          meta: JSON.stringify({ has_stdin: false }),
        }),
      ], 'codex');

      expect(getByTestId('activity-run-header-counts').textContent?.trim())
        .toBe('2 Bash, 1 Edit, 1 Wait');
      expect(
        getByTestId('activity-run-header-counts')
          .querySelector('[data-tool-term="Wait"]')?.className,
      ).toBe('text-ico-clock');
    });

    it('tints each tool name with that tool\'s own icon hue', async () => {
      const { getByTestId } = await collapsed([
        tool('t0', 0),
        tool('t1', 1, { toolName: 'Read', summary: 'Read: a.ts' }),
        makeItem({ id: 't2', itemIndex: 2, kind: 'thinking', summary: 'pondering' }),
      ]);
      const counts = getByTestId('activity-run-header-counts');
      const hue = (label: string) =>
        counts.querySelector(`[data-tool-term="${label}"]`)?.className;

      // The same `--ico-*` tokens the expanded run's icons carry, so the line
      // reads as the block it stands for rather than a grey tally.
      expect(hue('Bash')).toBe('text-ico-terminal');
      expect(hue('Read')).toBe('text-ico-eye');
      // Reasoning has no tool name to classify — it is named by kind.
      expect(hue('thinking')).toBe('text-ico-brain');
      // The counts themselves stay muted: the colour says WHICH tool.
      expect(counts.className).toContain('text-fg-muted');
      expect(counts.textContent?.trim()).toBe('1 Bash, 1 Read, 1 thinking');
    });

    it('leaves an unknown tool the ordinary text colour', async () => {
      // `generic` resolves to the secondary text token, so a tool this build
      // does not know reads as plain text instead of borrowing a hue that
      // means something else.
      const { getByTestId } = await collapsed([
        tool('t0', 0, { toolName: 'DefinitelyNotAKnownTool' }),
      ]);

      expect(
        getByTestId('activity-run-header-counts')
          .querySelector('[data-tool-term]')?.className,
      ).toBe('text-ico-generic');
    });

    it('surfaces a failure it would otherwise hide', async () => {
      const { getByTestId, queryByTestId } = await collapsed([
        tool('t0', 0, { status: 'errored' }),
        tool('t1', 1),
      ]);

      expect(queryByTestId('activity-run-header-failure')).not.toBeNull();
      expect(getByTestId('activity-run-header-failure').querySelector('[data-state="error"]'))
        .not.toBeNull();
    });

    it('names what is still running', async () => {
      const { getByTestId } = await collapsed([
        tool('t0', 0),
        tool('t1', 1, { toolName: 'Grep', status: 'running' }),
      ]);

      expect(getByTestId('activity-run-header-running').textContent).toContain('Grep');
    });

    it('does not claim a child tool is running after its enclosing agent settled without a result', async () => {
      await updateSetting('activityRunLiveDefault', 'collapsed');
      const sourcePane = await buildPane(undefined, [tool('t0', 0, { status: 'running' })]);
      const settledTurns = new Proxy(sourcePane.timelineTurns, {
        get(target, property, receiver) {
          if (property === 'activeKey') return null;
          return Reflect.get(target, property, receiver);
        },
      });
      const pane = new Proxy(sourcePane, {
        get(target, property, receiver) {
          if (property === 'agentScopeRootId') return 'agent-launch';
          if (property === 'timelineTurns') return settledTurns;
          return Reflect.get(target, property, receiver);
        },
      });

      const { getByTestId, queryByTestId } = render(MessageTimeline, { props: { pane } });

      expect(getByTestId('activity-run-header-counts').textContent).toContain('1 Bash');
      expect(queryByTestId('activity-run-header-running')).toBeNull();
    });

    it('says nothing about failure or progress on a clean settled run', async () => {
      const { queryByTestId } = await collapsed([tool('t0', 0)]);

      expect(queryByTestId('activity-run-header-failure')).toBeNull();
      expect(queryByTestId('activity-run-header-running')).toBeNull();
    });

    it('settles both headers for a detached agent and toggles its completion run once per click', async () => {
      const launch = makeItem({
        id: 'agent-launch',
        itemIndex: 0,
        kind: 'tool_call',
        toolName: 'Agent',
        status: 'running',
        isBackground: true,
        summary: 'Agent: investigate',
        meta: JSON.stringify({
          toolName: 'Agent',
          input: { description: 'investigate' },
        }),
      });
      const completion = makeItem({
        id: 'complete:agent-launch',
        itemIndex: 2,
        kind: 'tool_completion',
        toolName: 'Agent',
        status: 'completed',
        isBackground: true,
        completionOf: launch.id,
        summary: 'Agent: investigate',
      });
      const { getAllByTestId, queryAllByTestId } = await renderRun([
        launch,
        makeItem({
          id: 'between',
          itemIndex: 1,
          kind: 'assistant_text',
          summary: 'Main agent continued while the child worked.',
        }),
        completion,
        makeItem({
          id: 'thinking-after',
          itemIndex: 3,
          kind: 'thinking',
          summary: 'Writing up the result.',
        }),
      ]);

      const completionHeader = getAllByTestId('activity-run-header').find((header) =>
        header.textContent?.includes('1 Agent, 1 thinking'));
      expect(completionHeader).toBeDefined();
      expect(queryAllByTestId('activity-run-header-running')).toHaveLength(0);
      expect(completionHeader?.getAttribute('aria-expanded')).toBe('true');

      await fireEvent.click(completionHeader!);
      await tick();

      const collapsedHeader = getAllByTestId('activity-run-header').find((header) =>
        header.textContent?.includes('1 Agent, 1 thinking'));
      expect(collapsedHeader).toBe(completionHeader);
      expect(collapsedHeader?.getAttribute('aria-expanded')).toBe('false');

      await fireEvent.click(collapsedHeader!);
      await tick();

      const expandedHeader = getAllByTestId('activity-run-header').find((header) =>
        header.textContent?.includes('1 Agent, 1 thinking'));
      expect(expandedHeader).toBe(completionHeader);
      expect(expandedHeader?.getAttribute('aria-expanded')).toBe('true');
    });

    it('recounts from live items as the run streams', async () => {
      await updateSetting('activityRunLiveDefault', 'collapsed');
      const pane = await buildPane(undefined, [tool('t0', 0, { status: 'running' })]);
      const { getByTestId, queryByTestId } = render(MessageTimeline, { props: { pane } });

      expect(getByTestId('activity-run-header-running').textContent).toContain('Bash');

      pane.upsertItem(tool('t0', 0, { status: 'completed', updatedAt: Date.now() + 1 }));
      await tick();

      expect(getByTestId('activity-run-header-counts').textContent?.trim()).toBe('1 Bash');
      expect(queryByTestId('activity-run-header-running')).toBeNull();
    });

    it('recounts when a member settles through an in-place row write', async () => {
      // The other write path into a run member. `upsertItem` above lands a
      // whole row through the batch merge; a wire status patch replaces the
      // row in place, at the same chokepoint the ~50Hz smoother uses. The
      // header's signature is a counter now, so BOTH have to bump it — a
      // signature that only the batch path fed would leave a run streaming
      // "Bash" forever after its last tool finished.
      await updateSetting('activityRunLiveDefault', 'collapsed');
      const pane = await buildPane(undefined, [tool('t0', 0, { status: 'running' })]);
      const { getByTestId, queryByTestId } = render(MessageTimeline, { props: { pane } });
      expect(getByTestId('activity-run-header-running').textContent).toContain('Bash');

      pane.applyItemPatch({
        threadId: 'thread-1', itemId: 't0', kind: 'tool_call',
        patch: { rev: 0, status: 'errored', updatedAt: Date.now() + 1 },
      });
      await tick();

      expect(queryByTestId('activity-run-header-running')).toBeNull();
      expect(getByTestId('activity-run-header-failure')).toBeInTheDocument();
    });

    it('leaves the header alone while a member\'s content grows', async () => {
      // The negative half: a member's summary text growing is what the
      // reveal tick does thousands of times a turn, and it changes nothing
      // the header shows. Pinned at the DOM because that is the contract;
      // `activityRunSummaryFieldsChanged` pins the mechanism.
      await updateSetting('activityRunLiveDefault', 'collapsed');
      const pane = await buildPane(undefined, [tool('t0', 0, { status: 'running' })]);
      const { getByTestId } = render(MessageTimeline, { props: { pane } });
      const before = getByTestId('activity-run-header-running').textContent;

      pane.applyItemPatch({
        threadId: 'thread-1', itemId: 't0', kind: 'tool_call',
        patch: { rev: 0, summary: 'Bash: ls -la /very/long/path', updatedAt: Date.now() + 1 },
      });
      await tick();

      expect(pane.getItemById('t0')?.summary).toContain('/very/long/path');
      expect(getByTestId('activity-run-header-running').textContent).toBe(before);
    });
  });

  describe('jumping to an item inside a run', () => {
    const LONG_RUN = Array.from({ length: 40 }, (_, i) => tool(`t${i}`, i));

    async function jumpTo(itemId: string, items = LONG_RUN) {
      await updateSetting('activityRunWindowRows', 10);
      const pane = await buildPane(undefined, items);
      const view = render(MessageTimeline, { props: { pane } });
      pane.requestScrollToItem(itemId);
      await flushJump();
      return { ...view, pane };
    }

    it('relocates the window around the target, with context either side', async () => {
      const { container, getByTestId } = await jumpTo('t20');

      expect(container.querySelector('[data-item-id="t20"]')).not.toBeNull();
      // Half a window above the hit, so the reader sees what led to it.
      expect(container.querySelector('[data-item-id="t15"]')).not.toBeNull();
      expect(container.querySelector('[data-item-id="t14"]')).toBeNull();
      // Still the same size: a jump moves the window, it does not grow it.
      expect(container.querySelectorAll('[data-testid="command-output-row"]'))
        .toHaveLength(10);
      expect(getByTestId('activity-run-earlier').textContent).toContain('15 earlier');
      expect(getByTestId('activity-run-later').textContent).toContain('15 later');
    });

    it('expands a run whose header could not show the hit', async () => {
      await updateSetting('activityRunLiveDefault', 'collapsed');
      const { getByTestId, container } = await jumpTo('t20');

      // The header stays — it always does — but it now reports an OPEN run,
      // which is the only thing that can put the hit on screen.
      expect(getByTestId('activity-run-header').getAttribute('aria-expanded')).toBe('true');
      expect(getByTestId('activity-run-clip')).toBeInTheDocument();
      expect(container.querySelector('[data-item-id="t20"]')).not.toBeNull();
    });

    it('leaves the window alone when the target is already mounted', async () => {
      const { getByTestId, queryByTestId } = await jumpTo('t39');

      expect(getByTestId('activity-run-earlier').textContent).toContain('30 earlier');
      expect(queryByTestId('activity-run-later')).toBeNull();
    });

    it('holds the jumped-to window while activity arrives, until the reader scrolls back down', async () => {
      const { getByTestId, queryByTestId, container, pane } = await jumpTo('t20');

      await fireEvent.click(getByTestId('activity-run-later'));
      await tick();
      expect(queryByTestId('activity-run-later')).toBeNull();

      pane.upsertItem(tool('t41', 41));
      await tick();

      // A jump escapes bottom-follow deliberately, so the window stops
      // following the tail: new activity collects behind the boundary instead
      // of sliding the rows the reader jumped to up the clip.
      expect(container.querySelector('[data-item-id="t41"]')).toBeNull();
      expect(getByTestId('activity-run-later').textContent).toContain('1 later');
      expect(container.querySelector('[data-item-id="t15"]')).not.toBeNull();

      // Scrolling back down inside the clip re-sticks the controller, which
      // releases the window — the other half of the rule, and the half that
      // would otherwise strand a live run behind a boundary forever.
      //
      // The clip's overflow is stubbed the way OverlayScrollbar.test.ts stubs
      // its scroller: real element, real listeners, measured values supplied.
      // happy-dom reports zero geometry, and the intent machine correctly
      // ignores a wheel on a surface that cannot scroll.
      const clip = getByTestId('activity-run-clip');
      Object.defineProperty(clip, 'clientHeight', { get: () => 400, configurable: true });
      Object.defineProperty(clip, 'scrollHeight', { get: () => 1000, configurable: true });
      clip.scrollTop = 600; // its bottom
      await fireEvent.wheel(clip, { deltaY: 120 });
      await tick();

      expect(container.querySelector('[data-item-id="t41"]')).not.toBeNull();
      expect(queryByTestId('activity-run-later')).toBeNull();
    });

    it('catches up to a loaded live tail in one step without expanding the window', async () => {
      const { getByTestId, getAllByTestId, queryByTestId, container } = await jumpTo('t0');
      const clip = getByTestId('activity-run-clip');
      expect(getByTestId('activity-run-later').textContent).toContain('30 later');
      stampScroll(clip, { scrollTop: 1200, clientHeight: 300, scrollHeight: 1500 });
      await fireEvent.wheel(clip, { deltaY: 40 });
      await tick();
      expect(queryByTestId('activity-run-later')).toBeNull();
      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      expect(container.querySelector('[data-item-id="t39"]')).not.toBeNull();
    });

    it('pages a pinned historical run once per downward request', async () => {
      const rows = Array.from({ length: 80 }, (_, i) => tool(`t${i}`, i));
      const { getByTestId, getAllByTestId } = await jumpTo('t20', [
        ...rows, makeItem({ id: 'p0', itemIndex: 80, kind: 'assistant_text', summary: 'done' }),
      ]);
      const clip = getByTestId('activity-run-clip');
      stampScroll(clip, { scrollTop: 1200, clientHeight: 300, scrollHeight: 1500 });
      const child = getAllByTestId('command-output-row')[0];
      const release = registerNestedScroller(child, () => true);
      try {
        await fireEvent.wheel(child, { deltaY: 120 });
        expect(getAllByTestId('command-output-row')).toHaveLength(10);
      } finally {
        release();
      }
      await fireEvent.wheel(clip, { deltaY: -400 });
      clip.scrollTop = 800;
      await fireEvent.scroll(clip);
      await fireEvent.wheel(clip, { deltaY: 460 });
      expect(getAllByTestId('command-output-row')).toHaveLength(10);
      clip.scrollTop = 1200;
      await fireEvent.scroll(clip);
      await fireEvent.scroll(clip);
      expect(getAllByTestId('command-output-row')).toHaveLength(35);
      expect(getByTestId('activity-run-later').textContent).toContain('30 later');
      await fireEvent.keyDown(clip, { key: 'End' });
      expect(getAllByTestId('command-output-row')).toHaveLength(60);
      expect(getByTestId('activity-run-later').textContent).toContain('5 later');
    });

    it('holds a historical run\'s window when it becomes the live one', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const pane = await buildPane(undefined, [
        ...LONG_RUN,
        makeItem({ id: 'p0', itemIndex: 40, kind: 'assistant_text', summary: 'done' }),
      ]);
      const { container, getByTestId } = render(MessageTimeline, {
        props: { pane },
      });
      pane.requestScrollToItem('t20');
      await flushJump();

      // Prose closed this run, so the jump pinned its window with no
      // controller to record the escape on.
      expect(getByTestId('activity-run').dataset.live).toBe('false');
      expect(container.querySelector('[data-item-id="t20"]')).not.toBeNull();

      // The prose leaves — an interrupt reverts it, a queued item is
      // withdrawn — and the run it closed is now the timeline's tail, so it
      // gets a controller. A fresh controller says "not escaped", and taking
      // that at face value would release the pin and drop the reader at the
      // run's tail without them touching anything.
      pane.removeItemById('p0', pane.threadId!);
      await tick();

      expect(getByTestId('activity-run').dataset.live).toBe('true');
      expect(container.querySelector('[data-item-id="t20"]')).not.toBeNull();
      expect(container.querySelector('[data-item-id="t15"]')).not.toBeNull();
      expect(getByTestId('activity-run-later').textContent).toContain('15 later');
      expect(getByTestId('activity-run-header').getAttribute('aria-expanded')).toBe('true');
    });
  });

  describe('controller lifetime', () => {
    it('keeps the controller while closing prose is still behind the reveal gate', async () => {
      // THE 2026-08-19 in-run jump. `live` ends the moment closing prose
      // exists on the wire — mid-stream from where the reader sits — and the
      // controller's lifetime used to key on it: the spring was torn down
      // under a still-streaming thinking tail, its glide cancelled in place,
      // and the settle observer snapped the remainder in one frame on the
      // next delta. The lifetime keys on TAIL-ness now: the reader can still
      // see this run streaming, so it keeps its physics until the displacing
      // node actually reveals.
      const clock = new FakeSmoothingClock();
      __setSmoothingClockForTest(clock);
      try {
        const pane = await buildPane(makeThread(), [
          makeItem({ id: 'user:0', kind: 'user_text', role: 'user', summary: 'go', turnIndex: 0, itemIndex: 0 }),
        ]);
        pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: Date.now() });
        pane.upsertItem(tool('t0', 1, { turnIndex: 0, status: 'completed' }));
        // A thinking row streams with a smoother backlog…
        pane.upsertItem(makeItem({
          id: 'think:0:2', kind: 'thinking', role: 'assistant', status: 'streaming',
          turnIndex: 0, itemIndex: 2, summary: '', payloadId: 'p', updatedAt: 1,
        }));
        pane.applyItemDelta({
          threadId: pane.threadId!, itemId: 'think:0:2', kind: 'thinking',
          delta: 'word '.repeat(40), updatedAt: 2,
        });
        // …and the closing prose arrives on the wire behind the gate.
        pane.upsertItem(makeItem({
          id: 'prose:0:3', kind: 'assistant_text', role: 'assistant', status: 'streaming',
          turnIndex: 0, itemIndex: 3, summary: 'closing prose', updatedAt: 3,
        }));

        const { getByTestId } = render(MessageTimeline, { props: { pane } });
        await tick();

        const run = getByTestId('activity-run');
        const clip = getByTestId('activity-run-clip');
        // The wire has raced ahead — the run is no longer live — but the
        // reader is still watching it stream, so the controller stays.
        expect(run.dataset.live).toBe('false');
        expect(clip.dataset.scrollOwner).toBe('controller');

        // Drain the gate; the prose reveals and displaces the run ON SCREEN.
        // Only now does the settle half take over.
        pane.applyItemPatch({ threadId: pane.threadId!, itemId: 'think:0:2', kind: 'thinking',
          patch: { rev: 0, status: 'completed', updatedAt: 4 } });
        for (let i = 0; i < 200 && pane.revealBoundary !== null; i++) clock.tickFrame(16);
        // A failure below must blame the fix, not an undrained fixture.
        expect(pane.revealBoundary).toBeNull();
        await tick();

        expect(getByTestId('activity-run-clip').dataset.scrollOwner).toBe('settle');
      } finally {
        __setSmoothingClockForTest(undefined);
      }
    });

    it('a new tail run takes the controller from the displaced one', async () => {
      // Two runs on screen: prose displaced the first, a fresh tool started
      // the second. Exactly one clip may own physics — the displaced run on
      // its settle half, the tail run on its controller.
      const pane = await buildPane(makeThread(), [
        makeItem({ id: 'user:0', kind: 'user_text', role: 'user', summary: 'go', turnIndex: 0, itemIndex: 0 }),
      ]);
      pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: Date.now() });
      pane.upsertItem(tool('t0', 1, { turnIndex: 0, status: 'completed' }));
      const { getAllByTestId } = render(MessageTimeline, { props: { pane } });
      await tick();

      pane.upsertItem(makeItem({
        id: 'prose:0:2', kind: 'assistant_text', role: 'assistant', status: 'completed',
        turnIndex: 0, itemIndex: 2, summary: 'closing prose', updatedAt: 2,
      }));
      pane.upsertItem(tool('t1', 3, { turnIndex: 0, status: 'streaming' }));
      await tick();

      const clips = getAllByTestId('activity-run-clip');
      expect(clips).toHaveLength(2);
      expect(clips[0].dataset.scrollOwner).toBe('settle');
      expect(clips[1].dataset.scrollOwner).toBe('controller');
    });
  });
  // Each execution completion needs its own rendering and expansion identity.
  describe('repeated completion deliveries for one launch', () => {
    function spawn(id: string, index: number): Item {
      return makeItem({
        id,
        itemIndex: index,
        kind: 'tool_call',
        toolName: 'collab_agent',
        isBackground: true,
        status: 'completed',
        summary: 'spawn',
        meta: JSON.stringify({ toolName: 'collab_agent', input: { tool: 'spawn_agent' } }),
      });
    }

    function delivery(launchId: string, hash: string, index: number): Item {
      return makeItem({
        id: `complete:${launchId}:delivery:${hash}`,
        itemIndex: index,
        kind: 'tool_completion',
        toolName: 'collab_agent',
        isBackground: true,
        status: 'completed',
        completionOf: launchId,
        summary: `delivery ${hash}`,
      });
    }

    it('renders three execution completions as independent cards', async () => {
      await updateSetting('activityRunWindowRows', 20);
      const { container, getAllByTestId } = await renderRun([
        spawn('spawn-1', 0),
        delivery('spawn-1', 'aaa', 1),
        delivery('spawn-1', 'bbb', 2),
        delivery('spawn-1', 'ccc', 3),
      ], 'codex');

      // Reaching this line at all is most of the claim: the render would
      // throw on a duplicate key before any assertion ran.
      expect(container.querySelectorAll('[data-run-child]')).toHaveLength(4);
      expect(getAllByTestId('subagent-group')).toHaveLength(3);
      const keys = [...container.querySelectorAll('[data-run-child]')]
        .map((el) => el.getAttribute('data-run-child'));
      expect(new Set(keys).size).toBe(keys.length);
    });
  });

  describe('collapsed 1-shipped run expansion and auto-fill', () => {
    function oneShippedStub(first: string, last: string, count: number): ActivityRunStub {
      return {
        firstItemId: first,
        lastItemId: last,
        firstTurnIndex: 0,
        firstItemIndex: 0,
        lastTurnIndex: 0,
        lastItemIndex: count - 1,
        memberCount: count,
        loadedFirstItemId: last,
        loadedLastItemId: last,
        unshippedBefore: count - 1,
        unshippedAfter: 0,
        unshippedDigest: windowDigest(Array.from({ length: count - 1 }, (_, i) => ({ id: `t${i}`, rev: 0 }))),
        unshippedGroups: count > 1 ? [{ kind: 'tool_call', toolName: 'Bash', mcp: '', rows: count - 1 }] : [],
        unshippedPairedLaunchIds: [],
        shippedSupersededLaunchIds: [],
        unshippedFailed: false,
        runningBefore: null,
        runningAfter: null,
      };
    }

    it('renders the newest shipped member immediately on expand, auto-fills earlier members, and does not prefetch on pointerdown', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const t0 = tool('t0', 0);
      const t1 = tool('t1', 1);
      const t2 = tool('t2', 2);
      const memberCall = vi.fn().mockResolvedValueOnce({
        items: [t0, t1],
        stub: {
          ...oneShippedStub('t0', 't2', 3),
          loadedFirstItemId: 't0',
          loadedLastItemId: 't2',
          unshippedBefore: 0,
          unshippedDigest: windowDigest([]),
          unshippedGroups: [],
        },
      });
      setBindingMock('ListActivityRunMembers', memberCall);

      const prose = makeItem({ id: 'p0', itemIndex: 5, kind: 'assistant_text', summary: 'after' });
      const stubBounds = { oldest: { turnIndex: 0, itemIndex: 0 }, newest: { turnIndex: 0, itemIndex: 5 } };
      const pane = await buildPane(makeThread(), [t2, prose]);
      pane.activityRuns.syncRunSpans([t2, prose], [oneShippedStub('t0', 't2', 3)], stubBounds, { authoritative: true });
      const { getByTestId, container, unmount } = render(MessageTimeline, { props: { pane } });
      await tick();

      const header = getByTestId('activity-run-header');
      // No prefetch on pointerdown (mouse, touch, or right-click).
      await fireEvent.pointerDown(header, { pointerType: 'mouse', button: 0 });
      await fireEvent.pointerDown(header, { pointerType: 'touch', button: 0 });
      await fireEvent.pointerDown(header, { pointerType: 'mouse', button: 2 });
      expect(memberCall).not.toHaveBeenCalled();

      // Clicking opens immediately with t2 already mounted and auto-fills t0, t1 once.
      await fireEvent.click(header);
      await vi.waitFor(() => expect(memberCall).toHaveBeenCalledTimes(1));
      expect(memberCall.mock.calls[0][1]).toMatchObject({ direction: 'before', limit: 9 });
      await vi.waitFor(() => expect(container.querySelectorAll('[data-run-child]')).toHaveLength(3));
      unmount();
    });

    it('suppresses passive offline toasts on automatic expand fill, does not re-arm on later projection passes, and keeps explicit earlier boundary retry + toast', async () => {
      await updateSetting('activityRunWindowRows', 10);
      const t0 = tool('t0', 0);
      const t1 = tool('t1', 1);
      const memberCall = vi.fn()
        .mockRejectedValueOnce(new DisconnectedError('offline'))
        .mockRejectedValueOnce(new Error('server failure'))
        .mockResolvedValueOnce({
          items: [t0],
          stub: {
            ...oneShippedStub('t0', 't1', 2),
            loadedFirstItemId: 't0',
            loadedLastItemId: 't1',
            unshippedBefore: 0,
            unshippedDigest: windowDigest([]),
            unshippedGroups: [],
          },
        });
      setBindingMock('ListActivityRunMembers', memberCall);

      const prose = makeItem({ id: 'p0', itemIndex: 5, kind: 'assistant_text', summary: 'after' });
      const stubBounds = { oldest: { turnIndex: 0, itemIndex: 0 }, newest: { turnIndex: 0, itemIndex: 5 } };
      const pane = await buildPane(makeThread(), [t1, prose]);
      pane.activityRuns.syncRunSpans([t1, prose], [oneShippedStub('t0', 't1', 2)], stubBounds, { authoritative: true });
      const { getByTestId, container, unmount } = render(MessageTimeline, { props: { pane } });
      await tick();

      const toastsBeforeAuto = getToasts().length;
      await fireEvent.click(getByTestId('activity-run-header'));
      await vi.waitFor(() => expect(memberCall).toHaveBeenCalledTimes(1));
      // Passive offline failure on automatic fill must NOT raise an error toast.
      expect(getToasts().length).toBe(toastsBeforeAuto);
      // Even after offline failure, the 1 shipped row + "earlier" boundary stay mounted (never blank).
      expect(container.querySelectorAll('[data-run-child]')).toHaveLength(1);
      const boundary = getByTestId('activity-run-earlier') as HTMLButtonElement;
      await vi.waitFor(() => expect(boundary.disabled).toBe(false));

      // A later structural projection pass while open & unfilled must NOT re-trigger auto-fill.
      pane.applyProviderItemUpserts([makeItem({ id: 'p1', itemIndex: 6, kind: 'assistant_text', summary: 'more' })]);
      await tick();
      expect(memberCall).toHaveBeenCalledTimes(1);

      // Explicit click on "earlier" boundary DOES toast on failure, then recovers cleanly on retry.
      await fireEvent.click(boundary);
      await vi.waitFor(() => expect(memberCall).toHaveBeenCalledTimes(2));
      await vi.waitFor(() => expect(getToasts().length).toBeGreaterThan(toastsBeforeAuto));
      await vi.waitFor(() => expect(boundary.disabled).toBe(false));

      await fireEvent.click(boundary);
      await vi.waitFor(() => expect(memberCall).toHaveBeenCalledTimes(3));
      await vi.waitFor(() => expect(container.querySelectorAll('[data-run-child]')).toHaveLength(2));
      unmount();

      // A 1-member historical run expands completely offline with 0 RPCs.
      const zeroCall = setBindingMock('ListActivityRunMembers', vi.fn());
      const solo = tool('solo', 0);
      const paneSolo = await buildPane(makeThread(), [solo, prose]);
      const viewSolo = render(MessageTimeline, { props: { pane: paneSolo } });
      await tick();
      await fireEvent.click(viewSolo.getByTestId('activity-run-header'));
      await tick();
      expect(zeroCall).not.toHaveBeenCalled();
      expect(viewSolo.container.querySelectorAll('[data-run-child]')).toHaveLength(1);
      viewSolo.unmount();
    });

    it('shows the lone Monitor notice line when a covered bell is suppressed in the same collapsed run', async () => {
      const bashItem = makeItem({
        id: 'b0', turnIndex: 1, itemIndex: 0, kind: 'tool_call', toolName: 'Bash', status: 'completed',
        meta: JSON.stringify({ task_id: 'task-live-bell' }),
      });
      const tailStub: ActivityRunStub = {
        ...oneShippedStub('b0', 'b0', 1),
        firstTurnIndex: 1, firstItemIndex: 0, lastTurnIndex: 1, lastItemIndex: 0,
        unshippedCoveredTasks: { 'task-live-bell': 'b0' },
      };
      const u0 = makeItem({ id: 'u0', turnIndex: 0, itemIndex: 0, kind: 'user_text', role: 'user', summary: 'go' });
      const monitorNotice = makeItem({
        id: 'mw1', turnIndex: 2, itemIndex: 1, kind: 'notification', toolName: 'task_notification', role: 'system',
        status: 'completed', summary: 'Monitor: build passed cleanly',
        meta: JSON.stringify({ task_id: 'task-mon', watch_task: true }),
      });
      const coveredBellAfterProse = makeItem({
        id: 'bell2', turnIndex: 2, itemIndex: 0, kind: 'notification', toolName: 'task_notification', role: 'system',
        status: 'completed', summary: 'bg done',
        meta: JSON.stringify({ task_id: 'task-live-bell' }),
      });
      const proseBetween = makeItem({ id: 'a1', turnIndex: 1, itemIndex: 5, kind: 'assistant_text', summary: 'middle prose' });
      const proseAfter = makeItem({ id: 'a2', turnIndex: 2, itemIndex: 5, kind: 'assistant_text', summary: 'after prose' });
      const pane2 = await buildPane(makeThread(), [u0, bashItem, proseBetween, coveredBellAfterProse, monitorNotice, proseAfter]);
      pane2.activityRuns.syncRunSpans(
        [u0, bashItem, proseBetween, coveredBellAfterProse, monitorNotice, proseAfter],
        [tailStub],
        { oldest: { turnIndex: 0, itemIndex: 0 }, newest: { turnIndex: 2, itemIndex: 5 } },
        { authoritative: true },
      );
      const view2 = render(MessageTimeline, { props: { pane: pane2 } });
      await tick();
      const headers = view2.getAllByTestId('activity-run-header');
      // Second run header shows the lone Monitor notice line, NOT "1 notification".
      expect(headers[1].textContent).toContain('Monitor: build passed cleanly');
      expect(headers[1].textContent).not.toContain('1 notification');
      view2.unmount();
    });

    it('preserves r2 expandable run after cross-prose byte-trimmed page prepends older covering bash b1', async () => {
      const b1 = makeItem({
        id: 'b1', turnIndex: 0, itemIndex: 0, kind: 'tool_call', toolName: 'Bash', status: 'completed',
        summary: 'run bg', meta: JSON.stringify({ task_id: 'task-cross-proj' }),
      });
      const a0 = makeItem({ id: 'a0', turnIndex: 0, itemIndex: 1, kind: 'assistant_text', summary: 'middle prose' });
      const r2 = makeItem({ id: 'r2', turnIndex: 0, itemIndex: 2, kind: 'tool_call', toolName: 'Read', status: 'completed', summary: 'Read file.ts' });
      const n2 = makeItem({
        id: 'n2', turnIndex: 0, itemIndex: 3, kind: 'notification', toolName: 'task_notification', role: 'system',
        status: 'completed', summary: 'done', meta: JSON.stringify({ task_id: 'task-cross-proj' }),
      });
      const a1 = makeItem({ id: 'a1', turnIndex: 0, itemIndex: 4, kind: 'assistant_text', summary: 'final' });
      // Initial tight-byte page dropped [r2, n2] whole so a1 alone shipped with hasMoreOlder=true;
      // loadOlder strictly before a1 brings in [b1, a0, r2, n2].
      const pane = await buildPane(makeThread(), [a1]);
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [a1],
        oldestCursor: { turnIndex: 0, itemIndex: 4, itemId: 'a1' },
        newestCursor: { turnIndex: 0, itemIndex: 4, itemId: 'a1' },
        oldestTurnIndex: 0, newestTurnIndex: 0,
        hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
        runs: [],
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [b1, a0, r2, n2],
        oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'b1' },
        newestCursor: { turnIndex: 0, itemIndex: 3, itemId: 'n2' },
        oldestTurnIndex: 0, newestTurnIndex: 0,
        hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
        runs: [],
      }));
      await pane.switchThread(makeThread());
      const { getAllByTestId, unmount } = render(MessageTimeline, { props: { pane } });
      await tick();
      expect((await pane.loadOlder()).status).toBe('loaded');
      await tick();
      // b1 suppresses n2, while r2 remains visible in its own expandable activity run header.
      const headers = getAllByTestId('activity-run-header');
      expect(headers).toHaveLength(2);
      expect(headers[1].textContent).toContain('Read');
      unmount();
    });

    it('exposes visible retry controls in MessageTimeline after failed split-revert recovery with p0 retained, with synchronous replacement, and with no survivors', async () => {
      const { applyUserMessageReverted } = await import('../../stores/eventsMessageRevert');
      const { ActivityRunStub } = await import('../../../../bindings/agent-overflow/internal/store/models');
      const threadId = 't-ui-split-retry';
      const p0 = makeItem({ id: 'p0', threadId, turnIndex: 0, itemIndex: 0, kind: 'assistant_text', summary: 'kept prose', rev: 1 });
      const r0 = makeItem({ id: 'r0', threadId, turnIndex: 0, itemIndex: 1, kind: 'tool_call', toolName: 'Bash', summary: 'surviving cmd', rev: 2 });
      const r2 = makeItem({ id: 'r2', threadId, turnIndex: 0, itemIndex: 3, kind: 'tool_call', toolName: 'Bash', summary: 'cut cmd', rev: 4 });
      const repl = makeItem({ id: 'repl', threadId, turnIndex: 0, itemIndex: 4, kind: 'user_text', role: 'user', summary: 'edited prompt', rev: 5 });
      const splitStub = new ActivityRunStub({
        ...oneShippedStub('r0', 'r2', 3),
        firstTurnIndex: 0, firstItemIndex: 1, lastTurnIndex: 0, lastItemIndex: 3,
      });

      // 1. p0 retained + synchronous replacement -> failed recovery leaves visible "Jump to latest" control.
      const pane1 = await buildPane(makeThread({ id: threadId }), [p0, r2]);
      setBindingMock('ListActivityRunMembers', async () => ({ items: [], stub: splitStub }));
      pane1.activityRuns.syncRunSpans([p0, r2], [splitStub], { oldest: { turnIndex: 0, itemIndex: 0 }, newest: { turnIndex: 0, itemIndex: 3 } }, { authoritative: true });
      let rejectTail1!: (err: Error) => void;
      let calls1 = 0;
      setBindingMock('ListThreadSliceAround', async () => {
        calls1 += 1;
        if (calls1 === 1) return new Promise((_res, rej) => { rejectTail1 = rej; });
        return {
          items: [p0, r0, repl],
          oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'p0' },
          newestCursor: { turnIndex: 0, itemIndex: 4, itemId: 'repl' },
          oldestTurnIndex: 0, newestTurnIndex: 0,
          hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
          runs: [],
        };
      });
      const view1 = render(MessageTimeline, { props: { pane: pane1 } });
      await tick();
      try {
        applyUserMessageReverted({
          threadId,
          userItemId: 'r2',
          turnIndex: 0,
          keptAnchorTurnItemIds: ['p0', 'r0'],
          replacement: repl,
          historyRev: 99,
        } as never);
        await vi.waitFor(() => expect(rejectTail1).toBeTypeOf('function'));
        rejectTail1(new Error('offline'));
        const jumpBtn = await vi.waitFor(() => {
          const btn = view1.getByTestId('jump-to-latest-messages') as HTMLButtonElement;
          expect(btn.disabled).toBe(false);
          return btn;
        });
        await fireEvent.click(jumpBtn);
        await vi.waitFor(() => expect(pane1.items.map((it) => it.id)).toEqual(['p0', 'r0', 'repl']));
      } finally {
        view1.unmount();
      }

      // 2. No shipped survivors + previously complete history -> failed recovery exposes visible "Retry" button.
      const threadId2 = 't-ui-split-empty';
      const r0b = makeItem({ id: 'r0b', threadId: threadId2, turnIndex: 0, itemIndex: 0, kind: 'tool_call', toolName: 'Bash', summary: 'solo survivor', rev: 1 });
      const r2b = makeItem({ id: 'r2b', threadId: threadId2, turnIndex: 0, itemIndex: 2, kind: 'tool_call', toolName: 'Bash', summary: 'cut anchor', rev: 3 });
      const stub2 = new ActivityRunStub({
        ...oneShippedStub('r0b', 'r2b', 3),
        firstTurnIndex: 0, firstItemIndex: 0, lastTurnIndex: 0, lastItemIndex: 2,
      });
      const pane2 = await buildPane(makeThread({ id: threadId2 }), [r2b]);
      setBindingMock('ListActivityRunMembers', async () => ({ items: [], stub: stub2 }));
      pane2.activityRuns.syncRunSpans([r2b], [stub2], { oldest: { turnIndex: 0, itemIndex: 0 }, newest: { turnIndex: 0, itemIndex: 2 } }, { authoritative: true });
      let rejectTail2!: (err: Error) => void;
      let calls2 = 0;
      setBindingMock('ListThreadSliceAround', async () => {
        calls2 += 1;
        if (calls2 === 1) return new Promise((_res, rej) => { rejectTail2 = rej; });
        return {
          items: [r0b],
          oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'r0b' },
          newestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'r0b' },
          oldestTurnIndex: 0, newestTurnIndex: 0,
          hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
          runs: [],
        };
      });
      const view2 = render(MessageTimeline, { props: { pane: pane2 } });
      await tick();
      try {
        pane2.removeRevertedItems(0, ['r0b']);
        await vi.waitFor(() => expect(rejectTail2).toBeTypeOf('function'));
        rejectTail2(new Error('offline'));
        await tick();
        const retryBtn = await vi.waitFor(() => view2.getByRole('button', { name: 'Retry' }));
        await fireEvent.click(retryBtn);
        await vi.waitFor(() => expect(pane2.items.map((it) => it.id)).toEqual(['r0b']));
      } finally {
        view2.unmount();
      }
    });

    it('keeps uncovered notification u2 visible after prepending b1 suppresses covered bell n1 in a cross-prose all-bell run', async () => {
      const threadId = 't-all-bell-prepend';
      const b1 = makeItem({
        id: 'ab-b1', threadId, turnIndex: 0, itemIndex: 0, kind: 'tool_call', toolName: 'Bash',
        status: 'completed', summary: 'run task1', meta: JSON.stringify({ task_id: 'task1' }), rev: 1,
      });
      const a0 = makeItem({ id: 'ab-a0', threadId, turnIndex: 0, itemIndex: 1, kind: 'assistant_text', summary: 'middle prose', rev: 1 });
      const u2 = makeItem({
        id: 'ab-u2', threadId, turnIndex: 0, itemIndex: 2, kind: 'notification', toolName: 'task_notification',
        status: 'completed', summary: 'uncovered task2 notice', meta: JSON.stringify({ task_id: 'task2' }), rev: 1,
      });
      const n1 = makeItem({
        id: 'ab-n1', threadId, turnIndex: 0, itemIndex: 3, kind: 'notification', toolName: 'task_notification',
        status: 'completed', summary: 'covered task1 bell', meta: JSON.stringify({ task_id: 'task1' }), rev: 1,
      });
      const a1 = makeItem({ id: 'ab-a1', threadId, turnIndex: 0, itemIndex: 4, kind: 'assistant_text', summary: 'tail prose', rev: 1 });

      // Anchored byte-trimmed page kept the full all-bell pair [u2, n1] alongside tail a1.
      const pane = await buildPane(makeThread({ id: threadId }), [u2, n1, a1]);
      setBindingMock('ListThreadSliceAround', async () => ({
        items: [u2, n1, a1],
        oldestCursor: { turnIndex: 0, itemIndex: 2, itemId: 'ab-u2' },
        newestCursor: { turnIndex: 0, itemIndex: 4, itemId: 'ab-a1' },
        oldestTurnIndex: 0, newestTurnIndex: 0,
        hasMore: true, hasMoreOlder: true, hasMoreNewer: false,
        runs: [],
      }));
      setBindingMock('ListItemsBeforeCursor', async () => ({
        items: [b1, a0],
        oldestCursor: { turnIndex: 0, itemIndex: 0, itemId: 'ab-b1' },
        newestCursor: { turnIndex: 0, itemIndex: 1, itemId: 'ab-a0' },
        oldestTurnIndex: 0, newestTurnIndex: 0,
        hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
        runs: [],
      }));
      await pane.switchThread(makeThread({ id: threadId }));

      const view = render(MessageTimeline, { props: { pane } });
      await tick();
      try {
        await pane.loadOlder();
        await tick();
        // Covered bell n1 is suppressed once b1 arrives, while uncovered u2 stays rendered directly.
        expect(view.container.textContent).toContain('uncovered task2 notice');
        expect(view.container.textContent).not.toContain('covered task1 bell');
      } finally {
        view.unmount();
      }
    });
  });
});
