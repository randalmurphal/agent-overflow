// The Conversation feed's reading place in real Chromium, on a review
// pinned to a PR: an arrival above a scrolled reader, or a reply that
// grows a card above the viewport, leaves the card at the top of the
// section's viewport where it was, to the pixel, and the "N new" chip
// points up at the arrival and goes once it is scrolled to. A reader at
// the top with focus elsewhere sees the arrival push the cards down; with
// focus inside the feed the place is held there too.

import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import ReviewPane from './ReviewPane.svelte';
import { disposePRReviewStates, reviewStateForPR, reviewSubjectForPR } from '../../stores/reviewPanePinned.svelte';
import { applyPRUpdatedEvent } from '../../stores/prReviewStore.svelte';
import { appStorageGet } from '../../stores/appStorage';
import { HIDE_RESOLVED_KEY } from '../../stores/reviewHideResolved.svelte';
import { __setTransportHelloForTest, __setTransportStatusForTest } from '../../stores/transportStatus.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';
import type { PRDetail, ReviewThread } from '../../types/models';
import type { PRRef } from '../../utils/prReference';
import { installPRDraftsFake } from '../../../test/helpers/prDraftsFake';
import { setBindingMock, setReviewDiffMock } from '../../../test/mocks/bindings-app';

const OWNER = 'tools-arrivals';
const PR: PRRef = { forge: 'github', host: 'github.com', namespace: 'owner', repo: 'repo', number: 5 };
const KEY = 'github:owner/repo:5';

function detail(): PRDetail {
  return {
    number: 5, title: 'Arrivals', body: '', authorLogin: 'octocat', state: 'open', draft: false,
    headRefName: 'feature', baseRefName: 'main', baseRefSHA: 'base-main', headSHA: 'sha-a',
    url: 'https://github.com/owner/repo/pull/5', additions: 1, deletions: 0, changedFiles: 1,
    viewerIsAuthor: false, reviewDecision: '', latestReviews: [],
    checks: { total: 0, success: 0, pending: 0, failure: 0, skipped: 0, canceled: 0, checks: [] },
    mergeability: 'clean', readiness: { state: 'ready', blockers: [], settled: [] },
    merge: { methods: ['merge'], deleteBranchOffered: false, deleteBranchDefault: false, autoMergeAvailable: false, viewerCanMerge: false, viewerCanApprove: false, viewerApproved: false },
  };
}

// A comment on the PR itself, posted on `day` of January.
function note(id: string, day: number, replies = 0): ReviewThread {
  const at = (hour: number) => `2026-01-${String(day).padStart(2, '0')}T${String(hour).padStart(2, '0')}:00:00Z`;
  return {
    id, path: '', side: 'file', isResolvable: false, isResolved: false, isOutdated: false,
    comments: [
      { id: `c-${id}`, authorLogin: 'bob', body: `Note ${id}.\n\nA second paragraph so the card has some height.`, createdAt: at(0), databaseID: day, viewerCanEdit: false, viewerCanDelete: false },
      ...Array.from({ length: replies }, (_, index) => ({ id: `c-${id}-r${index}`, authorLogin: 'amy', body: `Reply ${index} on ${id}.`, createdAt: at(index + 1), databaseID: day * 100 + index, viewerCanEdit: false, viewerCanDelete: false })),
    ],
  };
}

const INITIAL = Array.from({ length: 12 }, (_, index) => note(`n${index + 1}`, index + 1));
let threads: ReviewThread[] = INITIAL;
let seq = 1;

const HELLO = { launchId: 'l', protocolVersion: PROTOCOL_VERSION, capabilities: ['pr-review-drafts.v1', 'pr-comment-actions.v1', 'pr-suggestions-reactions.v1'], backendId: 'b1', backendName: '', serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0 };

let app: ReturnType<typeof mount> | undefined;
let target: HTMLDivElement;
const props = { pr: { ownerPaneId: OWNER, backend: HOME_BACKEND, projectId: 'project-1', pr: PR } };

beforeEach(() => {
  __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
  // Reactions show on a backend that serves them.
  __setTransportHelloForTest(HELLO);
  threads = INITIAL;
  seq = 1;
  target = document.createElement('div');
  target.style.cssText = 'position:fixed;top:0;left:0;width:1100px;height:900px;display:flex;flex-direction:column';
  document.body.append(target);
  setBindingMock('HighlightSchemaVersion', async () => 'test-schema');
  setBindingMock('HighlightClassNames', async () => ['none']);
  setBindingMock('HighlightPatch', async () => ({ lines: [] }));
  setBindingMock('HighlightPatchWithContext', async () => ({ lines: [] }));
  setBindingMock('SubscribePRUpdates', async () => ({ id: 'sub-1', prKey: KEY, detail: detail(), threads, headSHA: 'sha-a', seq: 1 }));
  setBindingMock('UnsubscribePRUpdates', async () => undefined);
  setReviewDiffMock('OpenPRDiff', async () => 'diff --git a/a.ts b/a.ts\nnew file mode 100644\n--- /dev/null\n+++ b/a.ts\n@@ -0,0 +1,1 @@\n+one\n');
  setBindingMock('ListPRCommits', async () => []);
  setBindingMock('ListPRReviewThreads', async () => threads);
  setBindingMock('GetPRDetail', async () => detail());
  setBindingMock('SetPRCILogFollows', async () => ({ logs: {} }));
  setBindingMock('ListPRDiffReviewComments', async () => []);
  installPRDraftsFake();
});

afterEach(async () => {
  if (app) await unmount(app);
  app = undefined;
  target.remove();
  disposePRReviewStates(OWNER);
});

async function frames(count = 2): Promise<void> {
  for (let i = 0; i < count; i += 1) await new Promise((done) => requestAnimationFrame(() => done(null)));
}

function testid(id: string): HTMLElement | null {
  return target.querySelector<HTMLElement>(`[data-testid="${id}"]`);
}

function push(next: ReviewThread[]): void {
  threads = next;
  seq += 1;
  applyPRUpdatedEvent({ prKey: KEY, detail: detail(), threads: next, headSHA: 'sha-a', seq });
  flushSync();
}

function entry(id: string): HTMLElement {
  const el = target.querySelector<HTMLElement>(`[data-feed-id="t:${id}"]`);
  expect(el, id).not.toBeNull();
  return el!;
}

function scroller(): HTMLElement {
  return testid('review-conversation')!.parentElement!;
}

// Where `id`'s card sits relative to the section's viewport.
function offsetOf(id: string): number {
  return entry(id).getBoundingClientRect().top - scroller().getBoundingClientRect().top;
}

async function openConversation(): Promise<void> {
  app = mount(ReviewPane, { target, props });
  const section = await vi.waitFor(() => {
    const found = testid('review-pr-conversation');
    expect(found).not.toBeNull();
    return found!;
  }, { timeout: 5_000 });
  section.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
  await vi.waitFor(() => expect(target.querySelectorAll('[data-feed-id]').length).toBe(INITIAL.length));
  await frames(3);
  // The feed overflows the section, or there is no place to hold.
  expect(scroller().scrollHeight).toBeGreaterThan(scroller().clientHeight + 200);
}

// Scrolled so a card in the middle sits part way past the viewport's top.
async function scrollIntoFeed(): Promise<string> {
  scroller().scrollTop = entry('n8').offsetTop + 17;
  await frames(2);
  expect(scroller().scrollTop).toBeGreaterThan(0);
  return 'n8';
}

describe('a reader scrolled into the Conversation feed', () => {
  it('keeps the top card where it was to the pixel when an arrival joins above, and the chip points to it', async () => {
    await openConversation();
    const top = await scrollIntoFeed();
    const before = offsetOf(top);

    push([...threads, note('n13', 13)]);
    await frames(3);
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
    // The arrival is in the feed, above, and the chip says so.
    expect(entry('n13').getBoundingClientRect().bottom).toBeLessThanOrEqual(scroller().getBoundingClientRect().top);
    const chip = testid('review-conversation-new')!;
    expect(chip.textContent).toContain('1 new');
    expect(chip.querySelector('.lucide-arrow-up')).not.toBeNull();

    // The press brings the arrival into view, and the chip goes.
    chip.click();
    await frames(3);
    expect(Math.abs(offsetOf('n13'))).toBeLessThanOrEqual(1);
    expect(testid('review-conversation-new')).toBeNull();
  });

  it('keeps the last step of a gesture when another arrival follows scrollend', async () => {
    await openConversation();
    const top = await scrollIntoFeed();
    const scroll = scroller();
    scroll.scrollTop -= 8;
    scroll.dispatchEvent(new Event('scroll'));
    const before = offsetOf(top);
    const reactions = [{ name: 'thumbsup', count: 2, viewerReacted: false }];
    push(threads.map((item) => item.id === 'n12'
      ? { ...item, comments: [{ ...item.comments[0], reactions }] }
      : item));
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
    // The DOM can already show the last step while the saved reading
    // point still reflects the previous scroll event.
    scroll.scrollTop -= 40;
    scroll.dispatchEvent(new Event('scrollend'));
    expect(Math.abs(offsetOf(top) - before - 40)).toBeLessThanOrEqual(1);
    push([...threads, note('n14', 14)]);
    await frames(3);
    expect(Math.abs(offsetOf(top) - before - 40)).toBeLessThanOrEqual(1);
  });

  it('lands a fragment in the conversation while an arrival is held above the reader', async () => {
    const card = note('n8', 8);
    card.comments[0].body = ['[Jump](#target)', 'Before the heading.', '## Target', 'After the heading.'].join('\n\n');
    threads = threads.map((item) => item.id === card.id ? card : item);
    await openConversation();
    await scrollIntoFeed();
    const scroll = scroller();
    const outer = testid('review-scroll')!;
    const before = outer.scrollTop;
    const feed = testid('review-conversation')!;
    const link = entry('n8').querySelector<HTMLAnchorElement>('a[data-md-fragment]')!;
    const heading = entry('n8').querySelector<HTMLElement>('[data-md-anchor="target"]')!;
    const offset = () => heading.getBoundingClientRect().top - scroll.getBoundingClientRect().top;
    scroll.dispatchEvent(new WheelEvent('wheel', { deltaY: -40 }));
    push([...threads, note('n13', 13)]);
    expect(parseFloat(feed.style.marginTop)).toBeLessThan(-10);
    expect(offset()).toBeGreaterThan(20);

    link.click();
    expect(feed.style.marginTop).toBe('');
    // Hold the actual landing. WebKit floors both the initial placement
    // and each subsequent correction to whole pixels.
    const landed = offset();
    expect(Math.abs(landed)).toBeLessThan(1);
    for (const day of [14, 15]) {
      push([...threads, note('n' + day, day)]);
      await frames(3);
      expect(Math.abs(offset() - landed)).toBeLessThan(1);
    }
    expect(outer.scrollTop).toBe(before);
  });

  it('counts travel seen by a feed update once as the wheel finishes near the top', async () => {
    await openConversation();
    await scrollIntoFeed();
    const feed = testid('review-conversation')!;
    const scroll = scroller();
    const start = scroll.scrollTop;
    expect(start).toBeGreaterThan(100);
    scroll.dispatchEvent(new WheelEvent('wheel', { deltaY: 40 - start }));
    scroll.scrollTop -= 50;
    push([...threads, note('n13', 13)]);
    const growth = -parseFloat(feed.style.marginTop);
    expect(growth).toBeGreaterThan(0);

    scroll.dispatchEvent(new Event('scroll'));
    scroll.scrollTop = 60;
    scroll.dispatchEvent(new Event('scroll'));
    expect(scroll.scrollTop).toBe(60);
    scroll.scrollTop = 40;
    scroll.dispatchEvent(new Event('scroll'));
    expect(Math.abs(scroll.scrollTop - 40 - growth)).toBeLessThanOrEqual(1);
    expect(feed.style.marginTop).toBe('');
  });

  it.each(['arrival', 'resize'])('handles %s without undoing a scroll still awaiting its event', async (change) => {
    await openConversation();
    const top = await scrollIntoFeed();
    // Between this frame's scroll dispatch and its resize delivery.
    scroller().dispatchEvent(new WheelEvent('wheel', { deltaY: -40 }));
    scroller().scrollTop -= 40;
    const reading = offsetOf(top);
    if (change === 'arrival') push([...threads, note('n13', 13)]);
    else entry('n12').style.paddingBottom = '60px';
    await frames(1);
    expect(Math.abs(offsetOf(top) - reading)).toBeLessThanOrEqual(1);
    await frames(2);
    expect(Math.abs(offsetOf(top) - reading)).toBeLessThanOrEqual(1);
    expect(testid('review-conversation')!.style.marginTop).toBe('');
  });

  it('keeps the top card where it was when scrolled to the end of the feed', async () => {
    await openConversation();
    scroller().scrollTop = scroller().scrollHeight;
    await frames(2);
    const top = [...target.querySelectorAll<HTMLElement>('[data-feed-id]')].find((el) => el.getBoundingClientRect().bottom > scroller().getBoundingClientRect().top)!.dataset.feedId!.slice(2);
    const before = offsetOf(top);
    push([...threads, note('n13', 13)]);
    // The arrival lays out taller a moment later (its body rendering),
    // before the scroll the hold made has dispatched its event.
    await new Promise((done) => setTimeout(done, 0));
    entry('n13').style.paddingBottom = '21px';
    await frames(3);
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
    expect(testid('review-conversation-new')!.textContent).toContain('1 new');
  });

  it('counts a bottom clamp when a card above the reader shrinks', async () => {
    await openConversation();
    const above = entry('n12');
    above.style.paddingBottom = '80px';
    await frames(2);
    const feed = scroller();
    feed.scrollTop = feed.scrollHeight;
    await frames(2);
    const before = offsetOf('n1');
    const height = feed.scrollHeight;
    above.style.paddingBottom = '';
    await frames(2);
    expect(height - feed.scrollHeight).toBeGreaterThan(40);
    expect(Math.abs(offsetOf('n1') - before)).toBeLessThanOrEqual(1);
  });

  const n12 = INITIAL[11];
  it.each([
    ['a reply', note('n12', 12, 3)],
    ['a reaction', { ...n12, comments: [{ ...n12.comments[0], reactions: [{ name: 'thumbsup', count: 2, viewerReacted: false }] }] }],
  ])('keeps the top card where it was when %s grows a card above it', async (_change, grown) => {
    await openConversation();
    const top = await scrollIntoFeed();
    const before = offsetOf(top);
    const heightBefore = entry('n12').getBoundingClientRect().height;

    push(threads.map((each) => (each.id === 'n12' ? grown : each)));
    await frames(3);
    expect(entry('n12').getBoundingClientRect().height).toBeGreaterThan(heightBefore);
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
    expect(testid('review-conversation-new')).toBeNull();
  });

  it('keeps the top card where it was when the reactions notice shows above the feed', async () => {
    await openConversation();
    expect(testid('review-reactions-unavailable')).toBeNull();
    const top = await scrollIntoFeed();
    const before = offsetOf(top);
    seq += 1;
    applyPRUpdatedEvent({ prKey: KEY, detail: detail(), threads, headSHA: 'sha-a', seq, reactionsUnavailable: 'GitHub did not answer the reactions.' });
    flushSync();
    await frames(3);
    expect(testid('review-reactions-unavailable')).not.toBeNull();
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
  });

  it('shows the bounded-read notice from a frame, keeping the top card where it was, and drops it when a frame lacks it', async () => {
    await openConversation();
    const top = await scrollIntoFeed();
    const before = offsetOf(top);
    const notice = 'Only the first 1000 threads and comments of this conversation are shown; the rest are on GitHub.';
    seq += 1;
    applyPRUpdatedEvent({ prKey: KEY, detail: detail(), threads, headSHA: 'sha-a', seq, threadsTruncated: notice });
    flushSync();
    await frames(3);
    expect(testid('review-threads-truncated')?.textContent).toBe(notice);
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
    seq += 1;
    applyPRUpdatedEvent({ prKey: KEY, detail: detail(), threads, headSHA: 'sha-a', seq });
    flushSync();
    await frames(2);
    expect(testid('review-threads-truncated')).toBeNull();
  });

  it('loses the chip once the arrival is scrolled into view', async () => {
    await openConversation();
    await scrollIntoFeed();
    push([...threads, note('n13', 13)]);
    await frames(3);
    expect(testid('review-conversation-new')).not.toBeNull();
    scroller().scrollTop = 0;
    await frames(3);
    expect(testid('review-conversation-new')).toBeNull();
  });
});

describe('the reading place across a remount and the jumps', () => {
  const state = () => reviewStateForPR(OWNER, reviewSubjectForPR(props.pr));
  const inView = (id: string) => {
    const view = scroller().getBoundingClientRect();
    const rect = entry(id).getBoundingClientRect();
    return rect.top >= view.top - 1 && rect.bottom <= view.bottom + 1;
  };

  it('restores the top card and keeps it in place through the next live arrival', async () => {
    await openConversation();
    const id = await scrollIntoFeed();
    const before = offsetOf(id);
    await unmount(app!);
    app = mount(ReviewPane, { target, props });
    await vi.waitFor(() => expect(target.querySelectorAll('[data-feed-id]').length).toBe(INITIAL.length));
    await frames(3);
    expect(scroller().scrollTop).toBeGreaterThan(0);
    expect(Math.abs(offsetOf(id) - before)).toBeLessThan(1);

    push([...threads, note('n13', 13)]);
    await frames(3);
    expect(entry('n13').getBoundingClientRect().bottom).toBeLessThanOrEqual(scroller().getBoundingClientRect().top);
    expect(Math.abs(offsetOf(id) - before)).toBeLessThan(1);
    expect(testid('review-conversation-new')?.textContent).toContain('1 new');
  });

  async function toggleConversation(): Promise<void> {
    testid('review-pr-conversation')!.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    await frames(3);
  }

  it('reopens on the same card when another comment arrived during a scroll', async () => {
    await openConversation();
    const top = await scrollIntoFeed();
    const scroll = scroller();
    scroll.addEventListener('scrollend', (event) => event.stopImmediatePropagation(), { capture: true });
    scroll.scrollTop -= 8;
    scroll.dispatchEvent(new Event('scroll'));
    const before = offsetOf(top);
    const height = scroll.scrollHeight;
    push([...threads, note('n13', 13)]);
    await frames(3);
    expect(parseFloat(testid('review-conversation')!.style.marginTop)).toBeLessThan(-10);
    expect(Math.abs(scroll.scrollHeight - height)).toBeLessThanOrEqual(1);
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);

    await toggleConversation();
    expect(testid('review-conversation')).toBeNull();
    await toggleConversation();
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
    expect(testid('review-conversation-new')).toBeNull();
  });

  it.each(['open', 'closed'])('keeps the next visible card in place if the top one disappears while %s', async (mode) => {
    await openConversation();
    const top = await scrollIntoFeed();
    const before = offsetOf('n7');
    expect(before).toBeGreaterThan(0);
    expect(before).toBeLessThan(scroller().clientHeight);
    if (mode === 'closed') await toggleConversation();
    push(threads.filter((item) => item.id !== top));
    if (mode === 'closed') await toggleConversation();
    await frames(3);

    expect(target.querySelector('[data-feed-id="t:n8"]')).toBeNull();
    expect(Math.abs(offsetOf('n7') - before)).toBeLessThanOrEqual(1);
  });

  it('uses the latest visible positions when a card grows before being deleted', async () => {
    await openConversation();
    const top = await scrollIntoFeed();
    const first = offsetOf('n7');
    entry(top).style.paddingBottom = '32px';
    await frames(2);
    const before = offsetOf('n7');
    expect(before - first).toBe(32);
    expect(before).toBeLessThan(scroller().clientHeight);

    await toggleConversation();
    push(threads.filter((item) => item.id !== top));
    await toggleConversation();
    expect(Math.abs(offsetOf('n7') - before)).toBeLessThanOrEqual(1);
  });

  it('shows the next card if every visible comment was removed while closed', async () => {
    await openConversation();
    await scrollIntoFeed();
    const view = scroller().getBoundingClientRect();
    const remaining = threads.filter((item) => {
      const rect = entry(item.id).getBoundingClientRect();
      return rect.bottom <= view.top || rect.top >= view.bottom;
    });
    const next = remaining.filter((item) => offsetOf(item.id) > 0).at(-1)!;
    expect(offsetOf(next.id)).toBeGreaterThanOrEqual(scroller().clientHeight);
    await toggleConversation();
    push(remaining);
    await toggleConversation();
    expect(Math.abs(offsetOf(next.id))).toBeLessThanOrEqual(1);
  });

  it('keeps the first visible card start when a thread above it folds on close', async () => {
    threads = INITIAL.map((item) => item.id === 'n8'
      ? { ...note('n8', 8, 4), isResolvable: true, isResolved: true, path: 'a.ts', line: 1, side: 'right' }
      : item);
    await openConversation();
    const replies = () => entry('n8').querySelector<HTMLButtonElement>('[data-testid="review-conversation-replies"]')!;
    replies().click();
    await frames(3);
    expect(replies().getAttribute('aria-expanded')).toBe('true');
    scroller().scrollTop += offsetOf('n7') - 64;
    await frames(2);
    const before = offsetOf('n7');
    expect(Math.abs(before - 64)).toBeLessThan(1);
    expect(offsetOf('n8')).toBeLessThan(-100);
    await toggleConversation();
    await toggleConversation();
    expect(replies().getAttribute('aria-expanded')).toBe('false');
    expect(Math.abs(offsetOf('n7') - before)).toBeLessThanOrEqual(1);
  });

  it('keeps the place in the conversation when hiding several threads in and above the view', async () => {
    // Hide n10 and n5..n8. The next card below the gap is n4.
    threads = INITIAL.map((item) => ['n5', 'n6', 'n7', 'n8', 'n10'].includes(item.id)
      ? { ...item, isResolvable: true, isResolved: true, path: 'a.ts', line: 1, side: 'right' }
      : item);
    await openConversation();
    await scrollIntoFeed();
    expect(offsetOf('n4')).toBeGreaterThan(scroller().clientHeight);
    await toggleConversation();
    state().setHideResolved(true);
    try {
      await toggleConversation();
      expect(target.querySelector('[data-feed-id="t:n8"]')).toBeNull();
      expect(Math.abs(offsetOf('n4'))).toBeLessThanOrEqual(1);
    } finally {
      state().setHideResolved(false);
    }
  });

  it('returns to the same spot after comments arrive while the section is closed', async () => {
    await openConversation();
    const top = await scrollIntoFeed();
    const before = offsetOf(top);
    await toggleConversation();
    push([...threads, note('n13', 13), note('n14', 14)]);
    await toggleConversation();
    expect(Math.abs(offsetOf(top) - before)).toBeLessThanOrEqual(1);
    expect(testid('review-conversation-new')).toBeNull();

    scroller().scrollTop = 0;
    await frames(2);
    await toggleConversation();
    push([...threads, note('n15', 15)]);
    await toggleConversation();
    expect(scroller().scrollTop).toBe(0);
    expect(inView('n15')).toBe(true);
  });

  it('brings the newest arrival into view on the chip\'s press', async () => {
    await openConversation();
    await scrollIntoFeed();
    push([...threads, note('n13', 13)]);
    await frames(2);
    expect(inView('n13')).toBe(false);
    testid('review-conversation-new')!.click();
    await frames(2);
    expect(inView('n13')).toBe(true);
  });

  it('lands a jump that opens the section on its thread once the fresh cards lay out', async () => {
    app = mount(ReviewPane, { target, props });
    await vi.waitFor(() => expect(testid('review-pr-conversation')).not.toBeNull(), { timeout: 5_000 });
    expect(target.querySelector('[data-feed-id]')).toBeNull();
    state().openConversationAt('n1');
    await vi.waitFor(() => expect(target.querySelectorAll('[data-feed-id]').length).toBe(INITIAL.length));
    await frames(3);
    expect(scroller().scrollTop).toBeGreaterThan(0);
    expect(inView('n1')).toBe(true);
  });

  it.each(['short', 'tall', 'clipped'])('reveals a %s thread without moving the pane strip', async (size) => {
    if (size !== 'clipped') target.style.height = '405px';
    target.style.overflowX = 'auto';
    if (size !== 'short') {
      const card = note('n1', 1);
      card.comments[0].body = Array.from({ length: 28 }, (_, i) => 'Paragraph ' + i).join('\n\n');
      threads = [card, ...INITIAL.slice(1)];
    }
    const rows = Array.from({ length: 400 }, (_, i) => '+line ' + i);
    setReviewDiffMock('OpenPRDiff', async () => 'diff --git a/a.ts b/a.ts\nnew file mode 100644\n--- /dev/null\n+++ b/a.ts\n@@ -0,0 +1,400 @@\n' + rows.join('\n') + '\n');
    await openConversation();
    // A neighbouring pane occupies the left of the strip.
    testid('review-pane')!.style.cssText = 'width:900px;margin-left:480px';
    const pane = testid('review-scroll')!;
    pane.scrollTop = pane.scrollHeight;
    await vi.waitFor(() => expect(testid('review-conversation')).toBeNull());
    expect(target.scrollLeft).toBe(0);
    const view = pane.getBoundingClientRect();

    state().jumpToConversationThread('n1');
    await vi.waitFor(() => expect(testid('review-conversation')).not.toBeNull());
    await frames(3);
    const body = scroller().getBoundingClientRect();
    const card = entry('n1').getBoundingClientRect();
    expect(card.top).toBeGreaterThanOrEqual(Math.max(view.top, body.top) - 1);
    expect(card.top).toBeLessThan(Math.min(view.bottom, body.bottom) - 20);
    if (size === 'short') expect(Math.abs(card.bottom - view.bottom)).toBeLessThanOrEqual(1);
    if (size === 'tall') expect(Math.abs(body.top - view.top)).toBeLessThanOrEqual(1);
    if (size === 'clipped') {
      // The whole section fits. The card extends past its clip, but
      // moving the diff cannot show more of it.
      expect(body.height).toBeLessThan(view.height);
      expect(card.height).toBeGreaterThan(view.height);
      expect(pane.scrollTop).toBe(0);
    }
    expect(target.scrollLeft).toBe(0);
  });

  it('scrolls a jumped-to thread into view and keeps that offset for a remount', async () => {
    await openConversation();
    expect(inView('n1')).toBe(false);
    state().openConversationAt('n1');
    await frames(2);
    expect(inView('n1')).toBe(true);
    expect(scroller().scrollTop).toBeGreaterThan(0);
    const before = offsetOf('n1');
    await unmount(app!);
    app = mount(ReviewPane, { target, props });
    await vi.waitFor(() => expect(target.querySelectorAll('[data-feed-id]').length).toBe(INITIAL.length));
    await frames(3);
    expect(Math.abs(offsetOf('n1') - before)).toBeLessThanOrEqual(1);
  });
});

describe('a reader at the top of the feed', () => {
  it('sees an arrival push the cards down, with no chip', async () => {
    await openConversation();
    expect(scroller().scrollTop).toBe(0);
    const before = offsetOf('n12');
    push([...threads, note('n13', 13)]);
    await frames(3);
    expect(scroller().scrollTop).toBe(0);
    expect(offsetOf('n13')).toBeLessThan(before + 1);
    expect(offsetOf('n12')).toBeGreaterThan(before + 20);
    expect(testid('review-conversation-new')).toBeNull();
  });

  it('with focus inside the feed keeps the top card where it was', async () => {
    await openConversation();
    // Focus on a card, as a reader's click or Tab would put it.
    entry('n12').tabIndex = -1;
    entry('n12').focus();
    expect(testid('review-conversation')!.contains(document.activeElement)).toBe(true);
    const before = offsetOf('n12');
    push([...threads, note('n13', 13)]);
    await frames(3);
    expect(Math.abs(offsetOf('n12') - before)).toBeLessThanOrEqual(1);
    expect(testid('review-conversation-new')!.textContent).toContain('1 new');
  });
});

it.each(['visible', 'folded'])('puts a %s fragment in an inline thread below the sticky file bar', async (kind) => {
  const card = note('inline', 1);
  const text = Array.from({ length: 40 }, (_, i) => `Body line ${i}.`).join('\n\n');
  card.comments[0].body = kind === 'folded'
    ? `[Jump](#target)\n\n<details>\n<summary>Explanation</summary>\n\n${text}\n\n## Target\n\n${text}\n\n</details>`
    : `[Jump](#target)\n\n## Target\n\n${text}`;
  threads = [{ ...card, path: 'a.ts', line: 1, side: 'right', isResolvable: true }];
  app = mount(ReviewPane, { target, props });
  const link = await vi.waitFor(() => {
    const node = testid('review-pr-thread')?.querySelector<HTMLAnchorElement>('a[data-md-fragment]');
    expect(node).toBeTruthy();
    return node!;
  });
  await frames(3);
  const heading = testid('review-pr-thread')!.querySelector<HTMLElement>('[data-md-anchor="target"]')!;
  if (kind === 'folded') expect(heading.closest('details')?.open).toBe(false);
  link.click();
  await frames(3);
  if (kind === 'folded') expect(heading.closest('details')?.open).toBe(true);
  const bar = testid('review-sticky-header')!;
  expect(bar).not.toBeNull();
  expect(Math.abs(heading.getBoundingClientRect().top - bar.getBoundingClientRect().bottom)).toBeLessThan(1);
});

describe('Hide resolved threads', () => {
  // Two threads on the diff's one line, one resolved.
  function lineThread(id: string, day: number, resolved: boolean): ReviewThread {
    return {
      id, path: 'a.ts', line: 1, side: 'right', isResolvable: true, isResolved: resolved, isOutdated: false,
      comments: [{ id: `c-${id}`, authorLogin: 'bob', body: `Thread ${id}.`, createdAt: `2026-01-0${day}T00:00:00Z`, databaseID: day, viewerCanEdit: false, viewerCanDelete: false }],
    };
  }

  async function openWithThreads(): Promise<void> {
    threads = [lineThread('open', 2, false), lineThread('done', 1, true)];
    app = mount(ReviewPane, { target, props });
    const section = await vi.waitFor(() => {
      const found = testid('review-pr-conversation');
      expect(found).not.toBeNull();
      return found!;
    }, { timeout: 5_000 });
    section.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    await vi.waitFor(() => expect(target.querySelectorAll('[data-testid="review-pr-thread"]').length).toBe(2));
  }

  async function toggle(): Promise<void> {
    testid('review-view-options')!.click();
    const item = await vi.waitFor(() => {
      const found = document.querySelector<HTMLElement>('[data-testid="review-hide-resolved-toggle"]');
      expect(found).not.toBeNull();
      return found!;
    });
    item.click();
    await frames(2);
  }

  it('hides the resolved thread from the feed and the diff, says so, and the note turns it off', async () => {
    await openWithThreads();
    expect(target.querySelectorAll('[data-testid="review-conversation-thread"]').length).toBe(2);
    expect(testid('review-conversation-hidden-resolved')).toBeNull();

    await toggle();
    await vi.waitFor(() => expect(target.querySelectorAll('[data-testid="review-pr-thread"]').length).toBe(1));
    expect([...target.querySelectorAll('[data-testid="review-conversation-thread"]')].map((el) => el.getAttribute('data-thread-id'))).toEqual(['open']);
    expect(testid('review-pr-conversation')!.textContent).toContain('1');
    const note = testid('review-conversation-hidden-resolved')!;
    expect(note.textContent).toContain('1 resolved hidden');
    // The note sits in the card column, clear of the avatar rail.
    const card = target.querySelector('[data-testid="review-conversation-thread"]')!.children[1] as HTMLElement;
    expect(note.getBoundingClientRect().left).toBe(card.getBoundingClientRect().left);

    expect(appStorageGet(HIDE_RESOLVED_KEY, HOME_BACKEND)).toBe('1');
    note.click();
    await vi.waitFor(() => expect(target.querySelectorAll('[data-testid="review-pr-thread"]').length).toBe(2));
    // The line turns the remembered preference off, as the menu does.
    expect(appStorageGet(HIDE_RESOLVED_KEY, HOME_BACKEND)).toBe('0');
    expect(target.querySelectorAll('[data-testid="review-conversation-thread"]').length).toBe(2);
    expect(testid('review-conversation-hidden-resolved')).toBeNull();
  });

  it('keeps a thread resolved while on where it is until the next reload', async () => {
    await openWithThreads();
    await toggle();
    await vi.waitFor(() => expect(target.querySelectorAll('[data-testid="review-pr-thread"]').length).toBe(1));
    push([lineThread('open', 2, true), lineThread('done', 1, true)]);
    await frames(2);
    expect(target.querySelectorAll('[data-testid="review-pr-thread"]').length).toBe(1);
    expect(target.querySelector('[data-testid="review-conversation-thread"][data-thread-id="open"]')).not.toBeNull();

    testid('review-reload')!.click();
    await vi.waitFor(() => expect(target.querySelectorAll('[data-testid="review-pr-thread"]').length).toBe(0));
    expect(testid('review-conversation-hidden-resolved')!.textContent).toContain('2 resolved hidden');
  });
});

describe('a failed thread read', () => {
  it('shows its own banner, kept through a diff reload, and its Retry reads again', async () => {
    await openConversation();
    setBindingMock('ListPRReviewThreads', async () => { throw new Error('The threads did not load.'); });
    testid('review-refresh-comments')!.click();
    const banner = await vi.waitFor(() => {
      const found = testid('review-threads-error');
      expect(found).not.toBeNull();
      return found!;
    });
    expect(banner.textContent).toContain('The threads did not load.');
    expect(testid('review-error')).toBeNull();

    // A diff load nobody asked for succeeds; the threads' failure stays.
    setBindingMock('ListPRReviewThreads', async () => threads);
    await reviewStateForPR(OWNER, reviewSubjectForPR({ ownerPaneId: OWNER, backend: HOME_BACKEND, projectId: 'project-1', pr: PR })).reload();
    await frames(2);
    expect(testid('review-threads-error')).not.toBeNull();

    testid('review-threads-error-retry')!.click();
    await vi.waitFor(() => expect(testid('review-threads-error')).toBeNull());
  });
});
