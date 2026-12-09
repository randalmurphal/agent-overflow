import { afterEach, describe, expect, it, vi } from 'vitest';
import { createReviewFind, REVIEW_FIND_REMOTE_DEBOUNCE_MS, type ReviewFindHost, type ReviewFindSource } from './reviewFind.svelte';
import { closePaneFind, openPaneFind, registerPaneFindProvider, setPaneFindQuery } from './paneFind.svelte';
import { setPatchTextBudgetForTest } from '../utils/patchMemory.svelte';
import type { ReviewFindHit } from '../utils/reviewFindIdentity';
import { scanReviewFind } from '../utils/reviewFindScan';
import { placeReviewFindHit } from '../utils/reviewFindRows';
import { indexReviewComments } from '../utils/reviewRows';
import { streamPatch } from '../../test/helpers/streamedPatch';

interface Hit { identity: string; at: number }

// A source over `items` (identity strings) that pauses after every
// `slice` matches until the test releases it.
function source(items: () => string[], options: { slice?: number; remote?: boolean; fail?: () => Error | null } = {}) {
  const gates: (() => void)[] = [];
  let runs = 0;
  const src: ReviewFindSource<Hit> = {
    remote: options.remote ?? false,
    run: async (query, context) => {
      runs += 1;
      const failure = options.fail?.();
      if (failure) throw failure;
      const all = items().filter((item) => item.includes(query));
      for (let i = 0; i < all.length; i += 1) {
        if (options.slice && i > 0 && i % options.slice === 0) {
          if (!context.live()) return false;
          await new Promise<void>((resolve) => gates.push(resolve));
          if (!context.live()) return false;
        }
        context.emit({ identity: all[i], at: i });
      }
      return all.length >= 100;
    },
  };
  return {
    src,
    get runs() { return runs; },
    async release() {
      while (gates.length > 0) {
        gates.shift()!();
        await flush();
      }
    },
    /** Lets the paused scan run to its next pause. */
    async step() {
      gates.shift()?.();
      await flush();
    },
  };
}

async function flush(): Promise<void> {
  for (let i = 0; i < 5; i += 1) await Promise.resolve();
}

function host(src: () => ReviewFindSource<Hit> | null, overrides: Partial<ReviewFindHost<Hit>> = {}) {
  const reveals: [string, boolean][] = [];
  const paints: [string, string | null][] = [];
  const h: ReviewFindHost<Hit> = {
    paneId: () => 'pane-r',
    source: src,
    readingPosition: () => () => true,
    reveal: (hit, force) => {
      reveals.push([hit.identity, force]);
      return true;
    },
    paint: (query, current) => paints.push([query, current?.identity ?? null]),
    ...overrides,
  };
  return { h, reveals, paints };
}

afterEach(() => {
  vi.useRealTimers();
  setPatchTextBudgetForTest(null);
});

function deferred() {
  let resolve!: (done: boolean) => void;
  const promise = new Promise<boolean>((done) => { resolve = done; });
  return { promise, resolve };
}

describe('review find', () => {
  it('a reveal that opens a fold is one host call across the recount its change causes', async () => {
    const s = source(() => ['f0', 'f1', 'f2', 'f3'], { slice: 1 });
    // The reader is past f0 when the query starts; the opened fold moves
    // the reading position above it.
    let readFrom = 1;
    let find: ReturnType<typeof createReviewFind<Hit>>;
    const shown = deferred();
    const { h, reveals } = host(() => s.src, {
      readingPosition: () => {
        const from = readFrom;
        return (hit) => hit.at >= from;
      },
      reveal: (hit, force) => {
        reveals.push([hit.identity, force]);
        // The fold opens: the files change and the pane recounts while the
        // query still scans; the reveal shows the match after.
        readFrom = 0;
        queueMicrotask(() => find.refresh());
        return shown.promise;
      },
    });
    find = createReviewFind(h, () => 'conflicts');
    find.search('f');
    await flush();
    await s.step();
    expect(reveals).toEqual([['f1', false]]);
    // The recount keeps what the query published, f1 current, though the
    // reading position moved above f0.
    expect([find.result.current, find.result.count, find.result.pending]).toEqual([1, 2, true]);
    await s.release();
    expect([find.hits[find.result.current].identity, find.wants('f1')]).toEqual(['f1', true]);
    shown.resolve(true);
    await flush();
    expect([find.wants('f1'), find.result.count, find.result.pending]).toEqual([false, 4, false]);
    // Later recounts and restarts never reveal it again.
    find.refresh();
    await s.release();
    find.refresh();
    await flush();
    find.refresh();
    await s.release();
    expect(reveals).toEqual([['f1', false]]);
  });

  it.each(['the rescan ends first', 'the reveal settles first'] as const)('a reveal waiting on a file that loads is served once its rescan and its settle are both in: %s', async (order) => {
    let items = ['g1', 'g2'];
    const s = source(() => items);
    const first = deferred();
    let steps = 0;
    const { h, reveals } = host(() => s.src, {
      // The step's first reveal is the one still running.
      reveal: (hit, force) => {
        reveals.push([hit.identity, force]);
        return force && ++steps === 1 ? first.promise : true;
      },
    });
    const find = createReviewFind(h, () => 'diff');
    find.search('g');
    await flush();
    find.next();
    reveals.length = 0;
    reveals.push(['g2', true]);
    expect(find.wants('g2')).toBe(true);
    // The file loads: the content changes and one rescan runs; the host
    // answers that it could not show the match yet.
    items = ['g0', 'g1', 'g2'];
    if (order === 'the rescan ends first') {
      find.refresh();
      await flush();
      expect(reveals).toEqual([['g2', true]]);
      first.resolve(false);
      await flush();
    } else {
      first.resolve(false);
      await flush();
      expect(reveals).toEqual([['g2', true]]);
      find.refresh();
      await flush();
    }
    expect(reveals).toEqual([['g2', true], ['g2', true]]);
    expect([find.selected, find.wants('g2')]).toEqual(['g2', false]);
  });

  it('a step whose reveal is running when a live log grows reveals once', async () => {
    let items = ['l1', 'l2'];
    const s = source(() => items);
    const running = deferred();
    const { h, reveals } = host(() => s.src, {
      reveal: (hit, force) => {
        reveals.push([hit.identity, force]);
        return force ? running.promise : true;
      },
    });
    const find = createReviewFind(h, () => 'log');
    find.search('l');
    await flush();
    find.next();
    expect(reveals).toEqual([['l1', false], ['l2', true]]);
    items = ['l1', 'l2', 'l3'];
    find.refresh();
    await flush();
    expect([find.result.count, find.result.current]).toEqual([3, 1]);
    running.resolve(true);
    await flush();
    items = ['l1', 'l2', 'l3', 'l4'];
    find.refresh();
    await flush();
    expect(reveals).toEqual([['l1', false], ['l2', true]]);
    expect(find.wants('l2')).toBe(false);
  });

  it('a reveal of a match not present now is asked again at each publish, swap and content change, once each, until shown', async () => {
    const s = source(() => ['w1', 'w2', 'w3'], { slice: 1 });
    let present = false;
    const { h, reveals } = host(() => s.src, {
      reveal: (hit, force) => {
        reveals.push([hit.identity, force]);
        return present;
      },
    });
    const find = createReviewFind(h, () => 'diff');
    find.search('w');
    await flush();
    // The first publish chose w1.
    expect(reveals.length).toBe(1);
    await s.step();
    expect(reveals.length).toBe(2);
    // The swap.
    await s.step();
    expect([reveals.length, find.result.pending]).toEqual([3, false]);
    // A content change, then its recount's pauses (nothing) and its swap.
    find.refresh();
    expect(reveals.length).toBe(4);
    await s.step();
    expect(reveals.length).toBe(4);
    await s.release();
    expect(reveals.length).toBe(5);
    present = true;
    find.refresh();
    await s.release();
    expect([reveals.length, find.wants('w1')]).toEqual([6, false]);
    expect(reveals.every((call) => call[0] === 'w1')).toBe(true);
  });

  it('a query that finds nothing while the view loads chooses and reveals its first match once one appears', async () => {
    let items: string[] = [];
    const s = source(() => items);
    const { h, reveals } = host(() => s.src);
    const find = createReviewFind(h, () => 'conflicts');
    find.search('e');
    await flush();
    expect([find.result.count, find.selected]).toEqual([0, null]);
    items = ['e1', 'e2'];
    find.refresh();
    await flush();
    expect([find.result.count, find.result.current, find.selected]).toEqual([2, 0, 'e1']);
    expect(reveals).toEqual([['e1', false]]);
    find.refresh();
    await flush();
    expect(reveals).toEqual([['e1', false]]);
  });

  describe('a recount swaps its result in whole', () => {
    const ids = (find: { hits: readonly Hit[] }) => find.hits.map((hit) => hit.identity);

    it('orders the survivors by the published set, not by a recount in progress', async () => {
      let items = ['a1', 'a2', 'a3', 'a4', 'a5', 'a6'];
      const s = source(() => items, { slice: 2 });
      const { h } = host(() => s.src);
      const find = createReviewFind(h, () => 'diff');
      find.search('a');
      await flush();
      await s.step();
      find.next();
      expect([ids(find), find.selected, find.result.pending]).toEqual([['a1', 'a2', 'a3', 'a4'], 'a2', true]);
      // A recount starts and reaches a pause; nothing it found is published.
      find.refresh();
      await flush();
      expect([ids(find), find.selected, find.result.pending]).toEqual([['a1', 'a2', 'a3', 'a4'], 'a2', true]);
      // The selected match goes (its draft opens an editor): a recount again.
      items = items.filter((item) => item !== 'a2');
      find.refresh();
      await flush();
      expect(ids(find)).toEqual(['a1', 'a2', 'a3', 'a4']);
      await s.release();
      expect([ids(find), find.selected, find.result.pending]).toEqual([['a1', 'a3', 'a4', 'a5', 'a6'], 'a3', false]);
    });

    it('a recount superseded by a new query is dropped, and the query publishes from empty', async () => {
      const s = source(() => ['b1', 'b2', 'b3', 'b4'], { slice: 2 });
      const { h } = host(() => s.src);
      const find = createReviewFind(h, () => 'diff');
      find.search('b');
      await flush();
      await s.release();
      find.refresh();
      await flush();
      expect([ids(find), find.result.pending]).toEqual([['b1', 'b2', 'b3', 'b4'], true]);
      find.search('b3');
      expect([ids(find), find.result.pending]).toEqual([[], true]);
      await s.release();
      expect([ids(find), find.selected]).toEqual([['b3'], 'b3']);
    });

    it('a step during a recount walks the published matches; one gone at the swap gives way to its survivor, which its unshown reveal passes to', async () => {
      let items = ['c1', 'c2', 'c3'];
      const s = source(() => items, { slice: 1 });
      let present = (identity: string) => identity !== 'c2';
      const { h, reveals } = host(() => s.src, {
        reveal: (hit, force) => {
          reveals.push([hit.identity, force]);
          return present(hit.identity) && hit.identity !== 'c3';
        },
      });
      const find = createReviewFind(h, () => 'diff');
      find.search('c');
      await flush();
      await s.release();
      // c2's match is replaced on its line; Next is pressed during the recount.
      items = ['c1', 'c3'];
      find.refresh();
      await flush();
      reveals.length = 0;
      find.next();
      expect([find.selected, find.wants('c2'), reveals]).toEqual(['c2', true, [['c2', true]]]);
      await s.release();
      // The reader asked to move and was shown nothing: the survivor is
      // revealed, as a step's.
      expect([ids(find), find.selected, find.wants('c2')]).toEqual([['c1', 'c3'], 'c3', false]);
      expect(reveals).toEqual([['c2', true], ['c3', true]]);
      expect(find.wants('c3')).toBe(true);
      // Owed until shown, then never again.
      present = () => true;
      h.reveal = (hit, force) => {
        reveals.push([hit.identity, force]);
        return true;
      };
      find.refresh();
      await s.release();
      expect([find.wants('c3'), reveals.at(-1)]).toEqual([false, ['c3', true]]);
      const asked = reveals.length;
      find.refresh();
      await s.release();
      expect(reveals.length).toBe(asked);
    });

    it('a query\'s own reveal, gone at the swap, does not pass to the survivor: nothing scrolls', async () => {
      let items = ['q1', 'q2'];
      const s = source(() => items, { slice: 1 });
      const { h, reveals } = host(() => s.src, {
        reveal: (hit, force) => {
          reveals.push([hit.identity, force]);
          return false;
        },
      });
      const find = createReviewFind(h, () => 'diff');
      find.search('q');
      await s.release();
      expect([find.selected, find.wants('q1'), find.result.pending]).toEqual(['q1', true, false]);
      items = ['q2'];
      find.refresh();
      await s.release();
      expect([find.selected, find.wants('q1'), find.wants('q2')]).toEqual(['q2', false, false]);
      expect(reveals.every(([identity]) => identity === 'q1')).toBe(true);
    });

    it.each(['shown', 'not shown', 'failed'] as const)('a step whose reveal is running when its match goes at the swap passes to the survivor, asked once that call ends (%s)', async (ending) => {
      let items = ['r1', 'r2', 'r3'];
      const s = source(() => items, { slice: 1 });
      let running: { resolve: (done: boolean) => void; reject: (err: Error) => void } | null = null;
      const { h, reveals } = host(() => s.src, {
        reveal: (hit, force) => {
          reveals.push([hit.identity, force]);
          if (!force) return true;
          return new Promise<boolean>((resolve, reject) => { running = { resolve, reject }; });
        },
      });
      const find = createReviewFind(h, () => 'diff');
      find.search('r');
      await flush();
      await s.release();
      find.next();
      expect(reveals.at(-1)).toEqual(['r2', true]);
      // r2's evicted text is being read; a refresh removes it and its
      // recount ends first.
      items = ['r1', 'r3'];
      find.refresh();
      await s.release();
      expect([find.selected, find.wants('r2'), find.wants('r3')]).toEqual(['r3', false, true]);
      // One call in flight: the survivor is not asked yet.
      expect(reveals.at(-1)).toEqual(['r2', true]);
      find.refresh();
      await s.release();
      expect(reveals.at(-1)).toEqual(['r2', true]);
      const call = running!;
      running = null;
      if (ending === 'failed') call.reject(new Error('read failed'));
      else call.resolve(ending === 'shown');
      await flush();
      // The reader asked to move and the current match is elsewhere.
      expect(reveals.at(-1)).toEqual(['r3', true]);
      expect(find.result.error).toBeNull();
      running!.resolve(true);
      await flush();
      expect(find.wants('r3')).toBe(false);
      const asked = reveals.length;
      find.refresh();
      await s.release();
      expect(reveals.length).toBe(asked);
    });

    it('steps wrap during a recount of a completed set, and not over a new query prefix', async () => {
      const s = source(() => ['e1', 'e2', 'e3', 'e4', 'e5'], { slice: 2 });
      const { h } = host(() => s.src);
      const find = createReviewFind(h, () => 'diff');
      find.search('e');
      await flush();
      await s.release();
      find.refresh();
      await flush();
      expect([find.selected, find.result.pending]).toEqual(['e1', true]);
      find.previous();
      expect(find.selected).toBe('e5');
      find.next();
      expect(find.selected).toBe('e1');
      await s.release();
      find.search('e');
      await flush();
      expect([ids(find), find.selected]).toEqual([['e1', 'e2'], 'e1']);
      find.previous();
      expect(find.selected).toBe('e1');
    });

    it.each(['a newer recount', 'a new query', 'close', 'unmount'] as const)('a recount stopped by %s stops at its next liveness check and leaves nothing it found', async (by) => {
      interface Run { live: () => boolean; emit: (hit: Hit) => void; reads: number; done: boolean; emitted: Hit[] }
      const runs: Run[] = [];
      const gates: (() => void)[] = [];
      const items = ['r1', 'r2', 'r3', 'r4', 'r5', 'r6'];
      const src: ReviewFindSource<Hit> = {
        remote: false,
        run: async (query, context) => {
          const run: Run = { live: context.live, emit: context.emit, reads: 0, done: false, emitted: [] };
          runs.push(run);
          try {
            for (let i = 0; i < items.length; i += 1) {
              if (i > 0 && i % 2 === 0) {
                if (!context.live()) return false;
                await new Promise<void>((resolve) => gates.push(resolve));
                if (!context.live()) return false;
              }
              run.reads += 1;
              if (!items[i].includes(query)) continue;
              const hit = { identity: items[i], at: i };
              run.emitted.push(hit);
              context.emit(hit);
            }
            return false;
          } finally {
            run.done = true;
          }
        },
      };
      const releaseAll = async () => {
        while (gates.length > 0) {
          gates.shift()!();
          await flush();
        }
      };
      const { h, paints } = host(() => src);
      const find = createReviewFind(h, () => 'diff');
      const unregister = registerPaneFindProvider('pane-r', find);
      try {
        find.search('r');
        await flush();
        await releaseAll();
        find.refresh();
        await flush();
        const recount = runs[1];
        expect([runs.length, recount.reads, recount.live(), find.result.pending]).toEqual([2, 2, true, true]);
        const paintsBefore = paints.length;
        if (by === 'a newer recount') find.refresh();
        else if (by === 'a new query') find.search('r2');
        else if (by === 'close') find.clear();
        else unregister();
        expect(recount.live()).toBe(false);
        // A source that keeps emitting into the stopped scan adds nothing.
        const late = { identity: 'r9', at: 9 };
        recount.emit(late);
        await releaseAll();
        // It stopped at its pause and read nothing past it.
        expect([recount.done, recount.reads]).toEqual([true, 2]);
        const shown = new Set(find.hits);
        expect([...recount.emitted, late].some((hit) => shown.has(hit))).toBe(false);
        if (by === 'close' || by === 'unmount') {
          expect([runs.length, find.hits.length, find.result.pending]).toEqual([2, 0, false]);
          expect(paints.slice(paintsBefore).every(([, current]) => current === null)).toBe(true);
        } else {
          const next = runs[2];
          expect([runs.length, next.done, find.result.pending]).toEqual([3, true, false]);
          expect(find.hits.every((hit) => next.emitted.includes(hit))).toBe(true);
          expect(ids(find)).toEqual(by === 'a new query' ? ['r2'] : items);
        }
      } finally {
        unregister();
      }
    });

    it('keeps the published cap until the swap', async () => {
      let items = Array.from({ length: 100 }, (_, i) => `d${i}`);
      const s = source(() => items, { slice: 50 });
      const { h } = host(() => s.src);
      const find = createReviewFind(h, () => 'diff');
      find.search('d');
      await flush();
      await s.release();
      expect([find.result.count, find.result.capped]).toEqual([100, true]);
      items = items.slice(0, 60);
      find.refresh();
      await flush();
      expect([find.result.count, find.result.capped, find.result.pending]).toEqual([100, true, true]);
      await s.release();
      expect([find.result.count, find.result.capped, find.result.pending]).toEqual([60, false, false]);
    });
  });

  it('a newer step or a close drops the outstanding reveal', async () => {
    const s = source(() => ['n1', 'n2', 'n3']);
    const { h, reveals } = host(() => s.src, {
      reveal: (hit, force) => {
        reveals.push([hit.identity, force]);
        return false;
      },
    });
    const find = createReviewFind(h, () => 'conflicts');
    find.search('n');
    await flush();
    find.next();
    expect([find.wants('n1'), find.wants('n2')]).toEqual([false, true]);
    find.clear();
    expect(find.wants('n2')).toBe(false);
  });

  it('counts progressively, picks the first match below the reading position, and moves only for it', async () => {
    const items = ['a1', 'a2', 'a3', 'a4', 'a5'];
    const s = source(() => items, { slice: 2 });
    const { h, reveals } = host(() => s.src, { readingPosition: () => (hit) => hit.at >= 3 });
    const find = createReviewFind(h, () => 'diff');
    find.search(' a ');
    await flush();
    expect(find.result.pending).toBe(true);
    expect(find.result.progressive).toBe(true);
    await s.release();
    expect(find.result.pending).toBe(false);
    expect(find.result.count).toBe(5);
    expect(find.result.current).toBe(3);
    expect(reveals).toEqual([['a4', false]]);
  });

  it('chooses the last match when none is below, and steps wrap and always move', async () => {
    const s = source(() => ['x1', 'x2']);
    const { h, reveals } = host(() => s.src, { readingPosition: () => () => false });
    const find = createReviewFind(h, () => 'diff');
    find.search('x');
    await flush();
    expect(find.result.current).toBe(1);
    find.next();
    expect(find.result.current).toBe(0);
    find.previous();
    expect(find.result.current).toBe(1);
    expect(reveals).toEqual([['x2', false], ['x1', true], ['x2', true]]);
  });

  it('does not wrap past a scan still running', async () => {
    const s = source(() => ['y1', 'y2', 'y3'], { slice: 2 });
    const { h } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    find.search('y');
    await flush();
    // The scan published its first slice at its pause.
    await s.release();
    find.search('y');
    await flush();
    expect(find.result.pending).toBe(true);
    find.previous();
    expect(find.result.current).toBe(0);
  });

  it('a new query mid-scan stops the old scan, whose late matches never land', async () => {
    const s = source(() => ['q1', 'q2', 'q3', 'q4', 'r1'], { slice: 1 });
    const { h } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    find.search('q');
    await flush();
    find.search('r');
    await s.release();
    expect(find.result.count).toBe(1);
    expect(find.hits.map((hit) => hit.identity)).toEqual(['r1']);
  });

  it('a content change rescans in place: the current match is kept, nothing scrolls', async () => {
    let items = ['c1', 'c2', 'c3'];
    const s = source(() => items);
    const { h, reveals } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    find.search('c');
    await flush();
    find.next();
    expect(find.result.current).toBe(1);
    reveals.length = 0;
    items = ['c0', 'c1', 'c2', 'c2b', 'c3'];
    find.refresh();
    // Pending, with the published matches as they were until the swap.
    expect([find.result.pending, find.result.count, find.result.current]).toEqual([true, 3, 1]);
    await flush();
    expect(find.result.count).toBe(5);
    expect(find.result.current).toBe(2);
    expect(reveals).toEqual([]);
    // The current match gone with the one after it (a block closed): the
    // first surviving match after it is current, though one before is
    // nearer, and is not brought on screen.
    items = ['c0', 'c1', 'c3'];
    find.refresh();
    await flush();
    expect(find.hits.map((hit) => hit.identity)).toEqual(['c0', 'c1', 'c3']);
    expect(find.result.current).toBe(2);
    // With nothing after it, the one before.
    items = ['c0', 'c1'];
    find.refresh();
    await flush();
    expect(find.result.current).toBe(1);
    expect(reveals).toEqual([]);
    // A step still reveals.
    find.previous();
    expect(reveals).toEqual([['c0', true]]);
  });

  it('a content change while a query scans restarts it without revealing again', async () => {
    let items = ['q1', 'q2', 'q3'];
    const s = source(() => items, { slice: 2 });
    const { h, reveals } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    find.search('q');
    await flush();
    expect([find.result.current, find.result.pending]).toEqual([0, true]);
    expect(reveals).toEqual([['q1', false]]);
    items = ['q0', 'q1', 'q2', 'q3'];
    find.refresh();
    await flush();
    await s.release();
    expect([find.result.count, find.result.pending]).toEqual([4, false]);
    expect(reveals).toEqual([['q1', false]]);
    // The restart keeps the match that was current, though q0 now comes
    // first at the reading position.
    expect([find.selected, find.result.current]).toEqual(['q1', 1]);
    // A new query reveals its first match again.
    find.search('q3');
    await flush();
    expect(reveals).toEqual([['q1', false], ['q3', false]]);
  });

  it('a step taken while a query scans is kept when the scan ends', async () => {
    const s = source(() => ['s1', 's2', 's3'], { slice: 2 });
    const { h, reveals } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    find.search('s');
    await flush();
    expect([find.result.current, find.result.count, find.result.pending]).toEqual([0, 2, true]);
    find.next();
    expect(find.result.current).toBe(1);
    await s.release();
    expect([find.result.current, find.result.count, find.result.pending]).toEqual([1, 3, false]);
    expect(reveals).toEqual([['s1', false], ['s2', true]]);
  });

  it('a step taken while a content change rescans is kept when the rescan ends', async () => {
    let items = ['k1', 'k2', 'k3'];
    const s = source(() => items, { slice: 2 });
    const { h, reveals } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    find.search('k');
    await flush();
    await s.release();
    expect([find.result.current, find.result.pending]).toEqual([0, false]);
    items = ['k1', 'k2', 'k3', 'k4'];
    find.refresh();
    await flush();
    find.next();
    find.next();
    expect(find.hits[find.result.current].identity).toBe('k3');
    reveals.length = 0;
    await s.release();
    expect(find.result.count).toBe(4);
    expect(find.hits[find.result.current].identity).toBe('k3');
    expect(reveals).toEqual([]);
  });

  it('an answer for content no longer shown applies nothing', async () => {
    let stale = false;
    const s = source(() => ['z1', 'z2']);
    const src: ReviewFindSource<Hit> = {
      remote: false,
      run: async (query, context) => (stale ? null : s.src.run(query, context)),
    };
    const { h } = host(() => src);
    const find = createReviewFind(h, () => 'log');
    find.search('z');
    await flush();
    find.next();
    stale = true;
    find.refresh();
    await flush();
    // Nothing applies; the host's rescan is still owed.
    expect([find.result.current, find.result.count, find.result.pending]).toEqual([1, 2, true]);
    find.search('z1');
    await flush();
    expect([find.result.count, find.result.pending]).toEqual([0, true]);
  });

  it('a reveal that changed the content shows the match again after the rescan', async () => {
    let items = ['f1'];
    const s = source(() => items);
    let opened = false;
    const { h, reveals } = host(() => s.src, {
      reveal: (hit, force) => {
        reveals.push([hit.identity, force]);
        if (!force || opened) return true;
        opened = true;
        return false;
      },
    });
    const find = createReviewFind(h, () => 'conflicts');
    find.search('f');
    await flush();
    find.next();
    items = ['f1'];
    find.refresh();
    await flush();
    expect(reveals).toEqual([['f1', false], ['f1', true], ['f1', true]]);
  });

  it('a view change starts the query over', async () => {
    let items = ['v1', 'v2'];
    const s = source(() => items);
    const { h } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    find.search('v');
    await flush();
    find.next();
    items = ['v9'];
    find.rescope();
    expect(find.result.count).toBe(0);
    expect(find.result.pending).toBe(true);
    await flush();
    expect(find.hits.map((hit) => hit.identity)).toEqual(['v9']);
    expect(find.result.current).toBe(0);
  });

  it('shows a failed scan as its error and clears it on the next answer', async () => {
    let failure: Error | null = new Error('boom');
    const s = source(() => ['e1'], { fail: () => failure });
    const { h } = host(() => s.src);
    const find = createReviewFind(h, () => 'log');
    find.search('e');
    await flush();
    expect(find.result.error).toBe('boom');
    expect(find.result.count).toBe(0);
    expect(find.result.pending).toBe(false);
    failure = null;
    find.refresh();
    await flush();
    expect(find.result.error).toBeNull();
    expect(find.result.count).toBe(1);
  });

  it('debounces a remote source and runs one read at a time', async () => {
    vi.useFakeTimers();
    const s = source(() => ['l1'], { remote: true });
    const { h } = host(() => s.src);
    const find = createReviewFind(h, () => 'log');
    find.search('l');
    find.search('l1');
    expect(s.runs).toBe(0);
    await vi.advanceTimersByTimeAsync(REVIEW_FIND_REMOTE_DEBOUNCE_MS);
    expect(s.runs).toBe(1);
    expect(find.result.count).toBe(1);
  });

  it('close clears matches and paint; reopen searches again; a second close is a no-op', async () => {
    const s = source(() => ['o1']);
    const { h, paints } = host(() => s.src);
    const find = createReviewFind(h, () => 'diff');
    const release = registerPaneFindProvider('pane-r', find);
    openPaneFind('pane-r');
    setPaneFindQuery('pane-r', 'o');
    await flush();
    expect(find.result.count).toBe(1);
    closePaneFind('pane-r');
    closePaneFind('pane-r');
    expect(find.result.count).toBe(0);
    expect(paints.at(-1)).toEqual(['', null]);
    openPaneFind('pane-r');
    await flush();
    expect(find.result.count).toBe(1);
    // The pane's body goes: the session ends with it.
    release();
    expect(find.result.count).toBe(0);
    expect(paints.at(-1)).toEqual(['', null]);
  });

  it('with no source answers nothing and drops what it had', async () => {
    let src: ReviewFindSource<Hit> | null = source(() => ['n1']).src;
    const { h } = host(() => src);
    const find = createReviewFind(h, () => 'diff');
    find.search('n');
    await flush();
    expect(find.result.count).toBe(1);
    src = null;
    find.rescope();
    expect(find.result.count).toBe(0);
    expect(find.result.pending).toBe(false);
  });

  it('a live log that grows updates the count in place and keeps the current match without moving', async () => {
    vi.useFakeTimers();
    const log = ['step 1 done'];
    const s = source(() => log, { remote: true });
    const { h, reveals } = host(() => s.src);
    const find = createReviewFind(h, () => 'log');
    find.search('done');
    await vi.advanceTimersByTimeAsync(REVIEW_FIND_REMOTE_DEBOUNCE_MS);
    expect([find.result.current, find.result.count]).toEqual([0, 1]);
    expect(reveals).toEqual([['step 1 done', false]]);
    for (const step of [2, 3]) {
      log.push(`step ${step} done`);
      find.refresh();
      // The old count stays while the new read is out.
      expect(find.result.count).toBe(step - 1);
      await vi.advanceTimersByTimeAsync(0);
      expect([find.result.current, find.result.count, find.result.pending]).toEqual([0, step, false]);
    }
    expect(s.runs).toBe(3);
    expect(reveals).toEqual([['step 1 done', false]]);
  });
});

describe('review find over evicted diff text', () => {
  function evictedFiles() {
    const lines = Array.from({ length: 2000 }, (_, i) => `+line ${i}${i % 100 === 7 ? ' needle' : ''}`);
    setPatchTextBudgetForTest(300);
    const patch = ['diff --git a/big.ts b/big.ts', '--- a/big.ts', '+++ b/big.ts', `@@ -0,0 +1,${lines.length} @@`, ...lines, ''].join('\n');
    const out = streamPatch(patch, 200);
    expect(out.files[0].body.resident()).toBe(false);
    return out;
  }

  function scanning(files: ReturnType<typeof evictedFiles>['files']): ReviewFindSource<ReviewFindHit> {
    return {
      remote: false,
      run: (query, context) => scanReviewFind({ files, comments: indexReviewComments([], []), commentText: (body) => [{ text: body, shown: true }] }, query, {
        limit: 1000, live: context.live, emit: context.emit, pause: () => new Promise((resolve) => setTimeout(resolve, 0)),
      }),
    };
  }

  function gate(source: ReturnType<typeof evictedFiles>['source']): () => void {
    const gates: (() => void)[] = [];
    const real = source.read.getMockImplementation()!;
    source.read.mockImplementation(async (offset, next) => {
      await new Promise<void>((resolve) => gates.push(resolve));
      return real(offset, next);
    });
    return () => {
      source.read.mockImplementation(real);
      while (gates.length > 0) gates.shift()!();
    };
  }

  it('a close while a read is out leaves nothing behind when it lands', async () => {
    // The scan pauses on `setTimeout`: faked, a scan the close failed to
    // stop would run to its end below.
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const { parser, files, source } = evictedFiles();
    try {
      const open = gate(source);
      const { h, paints } = host(() => scanning(files) as unknown as ReviewFindSource<Hit>);
      const find = createReviewFind(h, () => 'diff');
      find.search('needle');
      await vi.waitFor(() => expect(source.read).toHaveBeenCalled());
      find.clear();
      const reads = source.read.mock.calls.length;
      open();
      await vi.runAllTimersAsync();
      expect([find.result.count, find.result.pending, find.hits.length]).toEqual([0, false, 0]);
      expect(paints.at(-1)).toEqual(['', null]);
      expect(source.read.mock.calls.length).toBeLessThan(reads + 30);
    } finally {
      parser.store.dispose();
    }
  });

  it('a query change while a read is out answers only the new query', async () => {
    const { parser, files, source } = evictedFiles();
    try {
      const open = gate(source);
      const { h } = host(() => scanning(files) as unknown as ReviewFindSource<Hit>);
      const find = createReviewFind(h, () => 'diff');
      find.search('needle');
      await vi.waitFor(() => expect(source.read).toHaveBeenCalled());
      find.search('line 1999');
      open();
      await vi.waitFor(() => expect(find.result.pending).toBe(false));
      expect(find.hits.map((hit) => placeReviewFindHit({ files, comments: indexReviewComments([], []) }, hit as unknown as ReviewFindHit)?.line)).toEqual([4 + 1999]);
    } finally {
      parser.store.dispose();
    }
  });

  it('a read that fails ends the scan with its error for the bar', async () => {
    const { parser, files, source } = evictedFiles();
    try {
      source.read.mockRejectedValue(new Error('backend gone'));
      const { h } = host(() => scanning(files) as unknown as ReviewFindSource<Hit>);
      const find = createReviewFind(h, () => 'diff');
      find.search('needle');
      await vi.waitFor(() => expect(find.result.pending).toBe(false));
      expect(find.result.error).toMatch(/backend gone/);
      expect(find.result.count).toBe(0);
    } finally {
      parser.store.dispose();
    }
  });
});
