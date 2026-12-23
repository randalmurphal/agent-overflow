import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { __setTransportHelloForTest } from './transportStatus.svelte';
import {
  THREAD_FIND_DEBOUNCE_MS,
  THREAD_FIND_LIMIT,
  createThreadFind,
  currentHitIndex,
  type ThreadFindHost,
} from './threadFind.svelte';

interface Hit { itemId: string; turnIndex: number; itemIndex: number }

function hit(itemId: string, turnIndex: number, itemIndex = 0): Hit {
  return { itemId, turnIndex, itemIndex };
}

// Every query these tests type is in this text, so a candidate with it is
// a hit unless a test says otherwise.
const SHOWN = 'needle needles nee first second third abcde other';

function wireHit(h: Hit, summary = SHOWN) {
  return {
    id: h.itemId, threadId: 't1', turnIndex: h.turnIndex, itemIndex: h.itemIndex,
    kind: 'assistant_text', role: 'assistant', status: 'completed', summary, createdAt: 0, updatedAt: 0,
  };
}

type WireItem = ReturnType<typeof wireHit>;

const SINCE = { threadId: 't1', needle: 'needle', selection: {}, limit: THREAD_FIND_LIMIT, capped: false, generation: 'g', rev: 1, epoch: 0, importChunks: 0, importOrder: -1 };

/** A full answer of the store: these candidates. */
function full(items: WireItem[], capped = false) {
  return { since: { ...SINCE, capped }, incremental: false, items, changed: [], capped };
}

function host(overrides: Partial<ThreadFindHost> = {}) {
  const requestScrollToItem = vi.fn();
  const withdrawScrollToItem = vi.fn();
  const paint = vi.fn();
  const value: ThreadFindHost = {
    paneId: () => 'p1',
    scope: () => ({ threadId: 't1', backend: 'home', generation: 0 }),
    pane: () => ({ requestScrollToItem, withdrawScrollToItem }),
    readingPosition: () => null,
    isOnScreen: () => false,
    findRuns: (item) => [item.summary],
    findRunsLive: () => false,
    paint,
    ...overrides,
  };
  return { value, requestScrollToItem, withdrawScrollToItem, paint };
}

async function settle(): Promise<void> {
  await vi.advanceTimersByTimeAsync(THREAD_FIND_DEBOUNCE_MS + 1);
}

beforeEach(() => {
  vi.useFakeTimers();
  __setTransportHelloForTest({
    protocolVersion: PROTOCOL_VERSION, capabilities: [], backendId: '', backendName: '',
    serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
  });
});

afterEach(() => {
  vi.useRealTimers();
  __setTransportHelloForTest(null);
});

describe('currentHitIndex', () => {
  const hits = [hit('a', 1), hit('b', 3, 2), hit('c', 7)];

  it('picks the first hit at or below the reading position', () => {
    expect(currentHitIndex(hits, { turnIndex: 3, itemIndex: 2 })).toBe(1);
    expect(currentHitIndex(hits, { turnIndex: 3, itemIndex: 3 })).toBe(2);
    expect(currentHitIndex(hits, { turnIndex: 0, itemIndex: 0 })).toBe(0);
  });

  it('picks the last hit when none is below, and the first with no position', () => {
    expect(currentHitIndex(hits, { turnIndex: 9, itemIndex: 0 })).toBe(2);
    expect(currentHitIndex(hits, null)).toBe(0);
    expect(currentHitIndex([], null)).toBe(-1);
  });
});

describe('thread find', () => {
  it('debounces the read, scopes it to the pane, and reports pending until it answers', async () => {
    const search = setBindingMock('SearchTimelineItems', async () => full([wireHit(hit('a', 1))]));
    const h = host();
    const find = createThreadFind(h.value);
    find.search('nee');
    find.search('needle');
    expect(find.result.pending).toBe(true);
    await settle();
    expect(search).toHaveBeenCalledTimes(1);
    expect(search.mock.calls[0]).toEqual(['t1', 'needle', {}, THREAD_FIND_LIMIT, null]);
    expect(find.result).toMatchObject({ count: 1, current: 0, pending: false });
    find.clear();
  });

  it('reads an agent transcript through the scoped search', async () => {
    const scoped = setBindingMock('SearchTimelineItems', async () => full([wireHit(hit('child', 2))]));
    const h = host({ scope: () => ({ threadId: 't1', scopeRootId: 'root', backend: 'home', generation: 0 }) });
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    expect(scoped.mock.calls[0]).toEqual(['t1', 'needle', { scopeRootId: 'root' }, THREAD_FIND_LIMIT, null]);
    expect(find.result.count).toBe(1);
    find.clear();
  });

  it('drops a late answer for an older query', async () => {
    const answers: Array<(answer: unknown) => void> = [];
    setBindingMock('SearchTimelineItems', () => new Promise((resolve) => answers.push(resolve)));
    const h = host();
    const find = createThreadFind(h.value);
    find.search('first');
    await settle();
    find.search('second');
    await settle();
    answers[0](full([wireHit(hit('a', 1))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(find.result).toMatchObject({ count: 0, pending: true });
    answers[1](full([wireHit(hit('b', 2)), wireHit(hit('c', 3))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(find.result).toMatchObject({ count: 2, pending: false });
    find.clear();
  });

  it('keeps one read in flight and only the newest waiting', async () => {
    const answers: Array<(answer: unknown) => void> = [];
    const search = setBindingMock('SearchTimelineItems', () => new Promise((resolve) => answers.push(resolve)));
    const find = createThreadFind(host().value);
    for (const query of ['a', 'ab', 'abc', 'abcd', 'abcde']) {
      find.search(query);
      await settle();
      find.refresh();
      await vi.advanceTimersByTimeAsync(2000);
    }
    expect(search).toHaveBeenCalledTimes(1);
    answers[0](full([]));
    await vi.advanceTimersByTimeAsync(0);
    expect(search).toHaveBeenCalledTimes(2);
    expect(search.mock.calls[1][1]).toBe('abcde');
    answers[1](full([wireHit(hit('e', 1))]));
    await vi.advanceTimersByTimeAsync(2000);
    expect(search).toHaveBeenCalledTimes(2);
    expect(find.result).toMatchObject({ count: 1, pending: false });
    find.clear();
  });

  it('a remounted find on the same pane queues behind the read the old one left out', async () => {
    const answers: Array<(answer: unknown) => void> = [];
    const search = setBindingMock('SearchTimelineItems', () => new Promise((resolve) => answers.push(resolve)));
    const before = createThreadFind(host().value);
    before.search('needle');
    await settle();
    before.clear();
    const after = createThreadFind(host().value);
    after.search('needle');
    await settle();
    expect(search).toHaveBeenCalledTimes(1);
    answers[0](full([wireHit(hit('a', 1))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(search).toHaveBeenCalledTimes(2);
    answers[1](full([wireHit(hit('a', 1))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(after.result).toMatchObject({ count: 1, pending: false });
    expect(before.result.count).toBe(0);
    after.clear();
  });

  it('a close drops the waiting read', async () => {
    const answers: Array<(answer: unknown) => void> = [];
    const search = setBindingMock('SearchTimelineItems', () => new Promise((resolve) => answers.push(resolve)));
    const find = createThreadFind(host().value);
    find.search('first');
    await settle();
    find.search('second');
    await settle();
    find.clear();
    answers[0](full([wireHit(hit('a', 1))]));
    await vi.advanceTimersByTimeAsync(2000);
    expect(search).toHaveBeenCalledTimes(1);
    expect(find.result).toMatchObject({ count: 0, current: -1, pending: false });

    // Reopened and typing before the out read returns: the dropped read
    // does not run ahead of the new query's own debounce.
    find.search('first');
    await settle();
    find.search('second');
    await settle();
    find.clear();
    find.search('third');
    answers[1](full([]));
    await vi.advanceTimersByTimeAsync(0);
    expect(search).toHaveBeenCalledTimes(2);
    await settle();
    expect(search).toHaveBeenCalledTimes(3);
    expect(search.mock.calls[2][1]).toBe('third');
    find.clear();
  });

  it('an invalidation during a pending query re-reads after it', async () => {
    const answers: Array<(answer: unknown) => void> = [];
    const search = setBindingMock('SearchTimelineItems', () => new Promise((resolve) => answers.push(resolve)));
    const find = createThreadFind(host().value);
    find.search('needle');
    await settle();
    find.refresh();
    await vi.advanceTimersByTimeAsync(2000);
    expect(search).toHaveBeenCalledTimes(1);
    answers[0](full([]));
    await vi.advanceTimersByTimeAsync(0);
    expect(search).toHaveBeenCalledTimes(2);
    answers[1](full([wireHit(hit('a', 1))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(find.result).toMatchObject({ count: 1, current: 0, pending: false });
    find.clear();
  });

  it('a refresh never moves the view, even from no hits to some', async () => {
    let answer: WireItem[] = [];
    setBindingMock('SearchTimelineItems', async () => full(answer));
    const h = host({ readingPosition: () => ({ turnIndex: 4, itemIndex: 0 }) });
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    expect(find.result.count).toBe(0);
    answer = [wireHit(hit('a', 1)), wireHit(hit('b', 6))];
    find.refresh();
    await vi.advanceTimersByTimeAsync(2000);
    expect(find.result).toMatchObject({ count: 2, current: 1 });
    expect(h.paint).toHaveBeenLastCalledWith('needle', 'b');
    expect(h.requestScrollToItem).not.toHaveBeenCalled();
    find.clear();
  });

  it('drops answers from an old owner or generation and searches the new one', async () => {
    const answers: Array<{ resolve: (answer: unknown) => void; reject: (err: unknown) => void }> = [];
    const search = setBindingMock('SearchTimelineItems', () => new Promise((resolve, reject) => answers.push({ resolve, reject })));
    let scope = { threadId: 't1', backend: 'home', generation: 0 };
    const find = createThreadFind(host({ scope: () => scope }).value);
    find.search('needle');
    await settle();
    answers[0].resolve(full([wireHit(hit('a', 1))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(find.result.count).toBe(1);

    // The conversation moved to another computer while a refresh was out.
    find.refresh();
    await vi.advanceTimersByTimeAsync(2000);
    scope = { ...scope, backend: 'remote' };
    answers[1].resolve(full([wireHit(hit('a', 1)), wireHit(hit('b', 2))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(find.result.count).toBe(1);
    find.rescope();
    expect(find.result).toMatchObject({ count: 0, current: -1, pending: true });
    await vi.advanceTimersByTimeAsync(0);
    expect(search).toHaveBeenCalledTimes(3);

    // A same-thread reload while that read is out: its failure is not
    // this generation's, so nothing is reported.
    scope = { ...scope, generation: 1 };
    const { getToasts } = await import('./toast.svelte');
    const toasts = getToasts().length;
    answers[2].reject(new Error('gone'));
    await vi.advanceTimersByTimeAsync(0);
    expect(getToasts().length).toBe(toasts);
    expect(find.result.pending).toBe(true);
    find.rescope();
    await vi.advanceTimersByTimeAsync(0);
    answers[3].resolve(full([wireHit(hit('c', 3))]));
    await vi.advanceTimersByTimeAsync(0);
    expect(find.result).toMatchObject({ count: 1, pending: false });
    find.clear();
  });

  it('withdraws its reveal when the query changes or the find closes', async () => {
    setBindingMock('SearchTimelineItems', async () => full([wireHit(hit('a', 1))]));
    const h = host();
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    expect(h.requestScrollToItem).toHaveBeenCalledWith('a', { mark: true, owner: expect.any(Object) });
    const owner = h.requestScrollToItem.mock.calls[0][1].owner;
    find.search('other');
    expect(h.withdrawScrollToItem).toHaveBeenLastCalledWith(owner);
    h.withdrawScrollToItem.mockClear();
    find.clear();
    expect(h.withdrawScrollToItem).toHaveBeenCalledWith(owner);
  });

  it('starts at the hit nearest the reading position and jumps only when it is off screen', async () => {
    setBindingMock('SearchTimelineItems', async () => full([wireHit(hit('a', 1)), wireHit(hit('b', 5)), wireHit(hit('c', 9))]));
    let onScreen = false;
    const h = host({ readingPosition: () => ({ turnIndex: 4, itemIndex: 0 }), isOnScreen: () => onScreen });
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    expect(find.result.current).toBe(1);
    expect(h.requestScrollToItem).toHaveBeenCalledWith('b', { mark: true, owner: expect.any(Object) });
    expect(h.paint).toHaveBeenLastCalledWith('needle', 'b');

    h.requestScrollToItem.mockClear();
    onScreen = true;
    find.search('needles');
    await settle();
    expect(h.requestScrollToItem).not.toHaveBeenCalled();
    find.clear();
  });

  it('steps with wrap in both directions and always reveals the step', async () => {
    setBindingMock('SearchTimelineItems', async () => full([wireHit(hit('a', 1)), wireHit(hit('b', 2))]));
    const h = host({ isOnScreen: () => true });
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    expect(find.result.current).toBe(0);
    find.next();
    expect(find.result.current).toBe(1);
    find.next();
    expect(find.result.current).toBe(0);
    find.previous();
    expect(find.result.current).toBe(1);
    expect(h.requestScrollToItem.mock.calls.map((c) => c[0])).toEqual(['b', 'a', 'b']);
    find.clear();
  });

  it('a refresh keeps the current hit and does not move the view', async () => {
    let answer = [wireHit(hit('a', 1)), wireHit(hit('b', 2))];
    setBindingMock('SearchTimelineItems', async () => full(answer));
    const h = host({ isOnScreen: () => true });
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    find.next();
    h.requestScrollToItem.mockClear();
    answer = [wireHit(hit('z', 0)), wireHit(hit('a', 1)), wireHit(hit('b', 2))];
    find.refresh();
    await vi.advanceTimersByTimeAsync(2000);
    expect(find.result).toMatchObject({ count: 3, current: 2 });
    expect(h.requestScrollToItem).not.toHaveBeenCalled();
    find.clear();
  });

  it('an empty query and clear drop hits and paint nothing', async () => {
    const search = setBindingMock('SearchTimelineItems', async () => full([wireHit(hit('a', 1))]));
    const h = host();
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    find.search('');
    expect(find.result).toMatchObject({ count: 0, current: -1, pending: false });
    expect(h.paint).toHaveBeenLastCalledWith('', null);

    find.search('needle');
    find.clear();
    await settle();
    expect(search).toHaveBeenCalledTimes(1);
    expect(find.result).toMatchObject({ count: 0, current: -1, pending: false });
    expect(h.paint).toHaveBeenLastCalledWith('', null);
  });

  it('a failed read ends pending with no hits', async () => {
    setBindingMock('SearchTimelineItems', async () => { throw new Error('offline'); });
    const find = createThreadFind(host().value);
    find.search('needle');
    await settle();
    expect(find.result).toMatchObject({ count: 0, current: -1, pending: false });
    find.clear();
  });

  it('reports the count capped when the store stopped at its limit', async () => {
    // A query of punctuation alone narrows nothing in the store: every row
    // is a candidate up to the limit, and fewer of them show a match.
    const items = Array.from({ length: THREAD_FIND_LIMIT }, (_, i) => wireHit(hit(`i${i}`, i), i % 2 ? 'a % b' : 'no sign'));
    setBindingMock('SearchTimelineItems', async () => full(items, true));
    const find = createThreadFind(host().value);
    find.search('%');
    await settle();
    expect(find.result).toMatchObject({ count: THREAD_FIND_LIMIT / 2, capped: true });
    find.clear();
  });

  it('counts only the candidates whose find text shows a match', async () => {
    // The store's candidates over-match: a link's target holds "example"
    // and a summary's markup joins "foo" and "bar", but only what the row
    // shows counts.
    setBindingMock('SearchTimelineItems', async () => full([
      wireHit(hit('link', 1), 'Read [docs](https://example.com/x)'),
      wireHit(hit('bold', 2), '**foo**bar'),
    ]));
    const shown: Record<string, string> = { link: 'Read docs', bold: 'foobar' };
    const h = host({ findRuns: (item) => [shown[item.id]] });
    const find = createThreadFind(h.value);
    find.search('example');
    await settle();
    expect(find.result).toMatchObject({ count: 0, current: -1, capped: false });
    find.search('foobar');
    await settle();
    expect(find.result).toMatchObject({ count: 1, current: 0 });
    expect(h.paint).toHaveBeenLastCalledWith('foobar', 'bold');
    find.clear();
  });

  it('a refresh passes the last answer and applies only what changed', async () => {
    const answers: unknown[] = [
      full([wireHit(hit('a', 1)), wireHit(hit('b', 2))]),
      // b changed and no longer matches; c is new.
      { since: { ...SINCE, rev: 5 }, incremental: true, items: [wireHit(hit('c', 3))], changed: ['b', 'c'], capped: false },
      { since: { ...SINCE, rev: 6 }, incremental: true, items: [], changed: [], capped: false },
    ];
    const search = setBindingMock('SearchTimelineItems', async () => answers.shift());
    const find = createThreadFind(host().value);
    find.search('needle');
    await settle();
    expect(find.result.count).toBe(2);
    find.refresh();
    await vi.advanceTimersByTimeAsync(2000);
    expect(search.mock.calls[1][4]).toEqual({ ...SINCE, capped: false });
    expect(find.result.count).toBe(2);
    find.refresh();
    await vi.advanceTimersByTimeAsync(2000);
    expect(search.mock.calls[2][4]).toEqual({ ...SINCE, rev: 5 });
    expect(find.result).toMatchObject({ count: 2, pending: false });
    // A new query reads in full.
    answers.push(full([wireHit(hit('d', 4))]));
    find.search('other');
    await settle();
    expect(search.mock.calls[3][4]).toBeNull();
    expect(find.result.count).toBe(1);
    find.clear();
  });

  it('re-decides the hits when live find text changes with no read', async () => {
    setBindingMock('SearchTimelineItems', async () => full([wireHit(hit('think', 1), 'tail only')]));
    let expanded = false;
    const h = host({
      findRuns: () => (expanded ? ['the opening needle, then the tail only'] : []),
      findRunsLive: () => true,
    });
    const find = createThreadFind(h.value);
    find.search('needle');
    await settle();
    expect(find.result.count).toBe(0);
    expanded = true;
    find.reevaluate();
    expect(find.result).toMatchObject({ count: 1, current: 0 });
    expect(h.paint).toHaveBeenLastCalledWith('needle', 'think');
    find.clear();
  });
});
