// The viewport fill (timelinePaging.ts) pages a window too short to scroll
// into an auto-load zone. Its quiet pass reruns on every scheduler lap
// (a started load counts as a geometry change, timelineQuietWork.ts), on
// every new row and on every scroll end. A page that failed must not go out
// again from the same edge until that edge moves, the rule auto-load
// follows; otherwise a failing backend gets the same request, and the reader
// the same error toast, about ten times a second.
import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { mount, unmount } from 'svelte';
import MessageTimeline from './MessageTimeline.svelte';
import { createThreadPane, type ThreadPane } from '../../stores/thread.svelte';
import { cursorFromItem } from '../../stores/threadItems';
import type { Item } from '../../types/models';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { installPaneMocks, makeItem, makeThread } from '../../../test/helpers/chat';
import { setupTimelineHarness } from '../../../test/helpers/timelineBrowserHarness';
import { raf, waitFor } from '../../../test/helpers/browserFrames';

setupTimelineHarness();

const THREAD_ID = 'fill-failure';
const VIEWPORT_H_PX = 600;
// Before the fix the request went out again about every 100ms; a scroll end
// lands about 150ms after the last scroll event.
const REPEAT_WINDOW_MS = 1500;

const hosts: { app: object; host: HTMLElement }[] = [];
afterEach(() => {
  for (const { app, host } of hosts.splice(0)) {
    unmount(app);
    host.remove();
  }
});

function row(turnIndex: number): Item {
  return makeItem({
    id: `row-${turnIndex}`,
    threadId: THREAD_ID,
    turnIndex,
    itemIndex: 0,
    summary: `Row ${turnIndex}. ` + 'A paragraph long enough to wrap over several lines of the timeline. '.repeat(4),
  });
}

type Edge = 'older' | 'newer';

// Six rows fit between the auto-load zones. A longer window must
// wait for travel to an edge, even if it opens at the end of a page.
async function openWindow(edge: Edge, pending?: Promise<object>, count = 6) {
  const items = Array.from({ length: count }, (_, i) => row(10 + i));
  installPaneMocks(items);
  setBindingMock('ListThreadSliceAround', async () => ({
    items,
    oldestCursor: cursorFromItem(items[0]),
    newestCursor: cursorFromItem(items.at(-1)!),
    oldestTurnIndex: 10,
    newestTurnIndex: items.at(-1)!.turnIndex,
    hasMore: true,
    hasMoreOlder: edge === 'older',
    hasMoreNewer: edge === 'newer',
    runs: [],
  }));
  // Every page at the edge fails until the test says otherwise.
  let answer: (() => object) | null = null;
  const method = edge === 'older' ? 'ListItemsBeforeCursor' : 'ListItemsAfterCursor';
  const pages = setBindingMock(method, async () => {
    if (pending) return pending;
    if (!answer) throw new Error(`${edge} page failed`);
    return answer();
  });
  const pane: ThreadPane = createThreadPane({ paneId: 'main' });
  await pane.switchThread(makeThread({ id: THREAD_ID }));
  const host = document.createElement('div');
  host.style.cssText = `position: fixed; top: 0; left: 0; width: 800px; height: ${VIEWPORT_H_PX}px; background: #111;`;
  document.body.appendChild(host);
  hosts.push({ app: mount(MessageTimeline, { target: host, props: { pane } }), host });
  await waitFor(() => host.querySelector('[data-testid="message-timeline-scroll"]') !== null, 'scroll container');
  const scrollEl = host.querySelector('[data-testid="message-timeline-scroll"]') as HTMLElement;
  return {
    pane, host, scrollEl, pages,
    answerWith(page: () => object) { answer = page; },
  };
}

async function settles(predicate: () => boolean, ms: number): Promise<boolean> {
  const deadline = performance.now() + ms;
  while (performance.now() < deadline) {
    if (predicate()) return true;
    await raf();
  }
  return predicate();
}

it('does not page from a restore or follow write, then pages from native travel', async () => {
  const { scrollEl, pages } = await openWindow('newer', undefined, 30);
  await waitFor(() => {
    const range = scrollEl.scrollHeight - scrollEl.clientHeight;
    return range > 1600 && range - scrollEl.scrollTop <= 1;
  }, 'opened at the loaded end of a long window');
  await raf();
  await raf();
  expect(pages).not.toHaveBeenCalled();

  // An actual move in the trigger zone is enough, including momentum
  // without a preceding wheel event.
  scrollEl.scrollTop -= 50;
  await waitFor(() => pages.mock.calls.length === 1, 'page at the newest edge');
});

it('holds a reader through a prepend even if they move while the page is pending', async () => {
  let finish!: () => void;
  const page = new Promise<object>((resolve) => {
    finish = () => resolve({ items: [row(8), row(9)], hasMore: false, hasMoreOlder: false, hasMoreNewer: false });
  });
  const { pane, scrollEl } = await openWindow('older', page);
  await waitFor(() => pane.loadingOlder, 'pending older page');
  scrollEl.dispatchEvent(new WheelEvent('wheel', { bubbles: true, deltaY: -100 }));
  scrollEl.scrollTop -= 100;
  await raf();
  const anchor = scrollEl.querySelector<HTMLElement>('[data-item-id="row-12"]')!;
  const before = anchor.getBoundingClientRect().top;
  finish();
  await waitFor(() => !pane.loadingOlder, 'history loaded');
  await raf();
  await raf();
  expect(scrollEl.querySelector('[data-item-id="row-8"]')).not.toBeNull();
  expect(Math.abs(anchor.getBoundingClientRect().top - before)).toBeLessThanOrEqual(1);
});

it('keeps following across a viewport resize while the older page is pending', async () => {
  let finish!: () => void;
  const page = new Promise<object>((resolve) => {
    finish = () => resolve({ items: [row(9)], hasMore: false, hasMoreOlder: false, hasMoreNewer: false });
  });
  const { pane, scrollEl, host } = await openWindow('older', page);
  const gap = () => scrollEl.scrollHeight - scrollEl.clientHeight - scrollEl.scrollTop;
  try {
    await waitFor(() => pane.loadingOlder, 'pending older page');
    expect(gap()).toBeLessThanOrEqual(1);
    const before = scrollEl.clientHeight;
    host.style.height = `${VIEWPORT_H_PX - 140}px`;
    await waitFor(() => scrollEl.clientHeight === before - 140, 'viewport resize');
    await raf();
    await raf();
    expect(gap()).toBeLessThanOrEqual(1);
  } finally {
    finish();
  }
  await waitFor(() => !pane.loadingOlder, 'history loaded');
  await raf();
  expect(gap()).toBeLessThanOrEqual(1);
});

describe('a viewport fill whose page failed', () => {
  it.each([
    ['older', 'by itself'],
    ['newer', 'by itself'],
    ['older', 'on a new row'],
    ['older', 'on a scroll end'],
    ['newer', 'on a scroll end'],
  ] as const)('does not send the %s page again %s until that edge moves', async (edge, trigger) => {
    const t = await openWindow(edge);
    const loading = () => (edge === 'older' ? t.pane.loadingOlder : t.pane.loadingNewer);
    await waitFor(() => t.pages.mock.calls.length === 1 && !loading(), 'the fill to send its first page and fail');
    // The geometry this case is about: scrollable, and too short for the
    // auto-load zones.
    expect(t.scrollEl.scrollHeight).toBeGreaterThan(t.scrollEl.clientHeight);
    expect(t.scrollEl.scrollHeight).toBeLessThan(t.scrollEl.clientHeight + 1600);

    if (trigger === 'on a new row') {
      t.pane.applyProviderItemUpserts([row(16)]);
      await waitFor(() => t.pane.items.some((item) => item.id === 'row-16'), 'the new row');
    } else if (trigger === 'on a scroll end') {
      t.scrollEl.scrollTop = Math.max(0, t.scrollEl.scrollTop - 120);
    }
    expect(await settles(() => t.pages.mock.calls.length > 1, REPEAT_WINDOW_MS), 'the failed page went out again').toBe(false);

    // Once the edge moves, the fill pages it again: the explicit button
    // lands a page, and the fill's next pass asks for the one after it.
    const pageAfter = (turnIndex: number) => ({
      items: [row(turnIndex)],
      hasMore: true,
      hasMoreOlder: edge === 'older',
      hasMoreNewer: edge === 'newer',
    });
    let next = edge === 'older' ? 9 : 17;
    t.answerWith(() => pageAfter(edge === 'older' ? next-- : next++));
    (t.host.querySelector(`[data-testid="load-${edge}-messages"]`) as HTMLElement).click();
    await waitFor(() => t.pages.mock.calls.length >= 3, 'the fill to page the moved edge');
  });
});
