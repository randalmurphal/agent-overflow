// The upsert commit through `threadItemWindow` directly: a batch that only
// rewrites held rows keeps the window's identity, admitted rows are placed
// by position, and the id index and windowed-row count stay exact through
// every chokepoint without a rebuild per batch.
import { compareTimelinePositions } from '../utils/timelinePosition';
import { flushSync } from 'svelte';
import { describe, expect, it, vi } from 'vitest';
import { setFrontendDiagnosticObserverForTest } from '../utils/frontendErrorCapture';
import { makeItem } from '../../test/helpers/chat';
import { seededRandom } from '../../test/helpers/seededRandom';
import { probeReactivity } from '../../test/helpers/reactivity.svelte';
import type { Item } from '../types/models';
import type { TimelineSelection } from '../../../bindings/agent-overflow/internal/store/models';
import { createThreadItemWindow } from './threadItemWindow.svelte';
import { applyItemUpsertsToWindow } from './threadItemUpserts';
import { isWindowedTimelineRow } from '../utils/timelineSelection';

const threadId = 't';

function harness(selection?: TimelineSelection) {
  const window = createThreadItemWindow({
    selection: selection ? () => selection : undefined,
    streamingReveal: () => ({
      reconcileItemWrite() {},
      withReconciledItems: <T>(items: Item[], apply: (items: Item[]) => T) => apply(items),
      disposeSmoothersForItems() {},
    }) as never,
    rowUiState: () => ({ disposeItems() {} }) as never,
    activityRuns: () => ({ noteMemberContentChanged() {}, noteWholesaleReplace() {} }) as never,
    switchLoad: () => ({ noteItemMutation() {}, noteItemMutations() {}, noteItemWindowReplacement() {} }),
  });
  function upsert(incoming: Item[]) {
    const next = applyItemUpsertsToWindow({
      current: window.getItems(),
      incoming,
      itemIndexById: window.itemIndexById,
      currentThreadId: threadId,
      selection,
      hasMoreNewer: false,
    });
    if (next && (next.structureChanged || next.changedItems.length > 0)) {
      window.commitUpsertResult(next, () => {});
    }
    return next;
  }
  function expectConsistent() {
    const items = window.getItems();
    expect(window.structuralItems).toBe(items);
    for (let index = 1; index < items.length; index += 1) {
      expect(compareTimelinePositions(items[index - 1], items[index])).toBeLessThanOrEqual(0);
    }
    expect(window.itemIndexById.size).toBe(items.length);
    items.forEach((item, index) => {
      expect(window.itemIndexById.get(item.id)).toBe(index);
      expect(window.getItemById(item.id)).toBe(item);
    });
    expect(window.windowedRowCount()).toBe(items.filter((item) => isWindowedTimelineRow(item, selection)).length);
  }
  return { window, upsert, expectConsistent };
}

function row(id: string, itemIndex: number, overrides: Partial<Item> = {}): Item {
  return makeItem({ id, threadId, turnIndex: 1, itemIndex, kind: 'tool_call', toolName: 'Bash', summary: id, ...overrides });
}


describe('threadItemWindow upsert commit', () => {
  it.each([undefined, 'agent'])('exposes only direct rows of scope %s across all deliveries', (parentId) => {
    const h = harness(parentId ? { scopeRootId: parentId } : undefined);
    const report = vi.fn();
    setFrontendDiagnosticObserverForTest(report);
    const own = (id: string, index: number) => row(id, index, { parentId });
    const child = row('child', 1, { parentId: 'launch' });
    const outside = row('outside', 3, { parentId: parentId ? undefined : 'other' });

    h.window.installTimelineItems([own('launch', 0), child]);
    expect(h.window.getItems().map(item => item.id)).toEqual(['launch']);
    h.expectConsistent();
    h.window.replaceTimelineItems([own('next', 2), outside]);
    expect(h.window.getItems().map(item => item.id)).toEqual(['next']);
    h.expectConsistent();
    expect(report).toHaveBeenCalledTimes(2);
    expect(report).toHaveBeenCalledWith('timeline window: refused rows outside the window scope', '1 of 2 rows');

    h.upsert([own('launch', 0), child, outside]);
    expect(h.window.getItems().map(item => item.id)).toEqual(['launch', 'next']);
    h.expectConsistent();
    expect(report).toHaveBeenCalledTimes(2);
  });

  it('rewrites held rows in place when a batch admits nothing', () => {
    const h = harness();
    h.upsert([row('a', 0), row('b', 1), row('c', 2)]);
    const items = h.window.getItems();
    const revision = h.window.timelineRevision;
    const arrayReads = probeReactivity(() => h.window.getItems());
    const rowReads = probeReactivity(() => h.window.getItemById('b'));
    const otherRowReads = probeReactivity(() => h.window.getItemById('a'));

    const settled = row('b', 1, { status: 'completed', summary: 'done', updatedAt: 5 });
    const next = h.upsert([settled]);

    expect(next?.items).toBe(items);
    expect(h.window.getItems()).toBe(items);
    expect(items[1]).toBe(settled);
    expect(h.window.timelineRevision).toBe(revision);
    flushSync();
    expect(arrayReads.evaluations).toBe(1);
    expect(rowReads.evaluations).toBe(2);
    expect(rowReads.latest).toBe(settled);
    expect(otherRowReads.evaluations).toBe(1);
    h.expectConsistent();
    for (const probe of [arrayReads, rowReads, otherRowReads]) probe.dispose();
  });

  it('advances the search revision for every summary change, structural or not', () => {
    const h = harness();
    h.upsert([row('a', 0), row('b', 1)]);
    const structural = h.window.timelineRevision;
    let search = h.window.searchRevision;
    const reads = probeReactivity(() => h.window.searchRevision);

    // A summary replacement in place: no structural change, new searchable text.
    h.upsert([row('b', 1, { summary: 'b with needle', updatedAt: 5 })]);
    flushSync();
    expect(h.window.timelineRevision).toBe(structural);
    expect(h.window.searchRevision).toBeGreaterThan(search);
    search = h.window.searchRevision;

    // A streaming delta through the single-row writer.
    h.window.writeItemAt(1, { ...h.window.getItems()[1], summary: 'b with needle and more' });
    flushSync();
    expect(h.window.searchRevision).toBeGreaterThan(search);
    search = h.window.searchRevision;

    // A write that leaves the text alone does not.
    h.window.writeItemAt(1, { ...h.window.getItems()[1], status: 'completed' });
    expect(h.window.searchRevision).toBe(search);
    flushSync();
    expect(reads.evaluations).toBe(3);
    reads.dispose();
  });

  it('publishes committed rows on regrouping but keeps array and text readers independent', () => {
    const h = harness();
    const structure = probeReactivity(() => h.window.structuralItems);
    const array = probeReactivity(() => h.window.getItems());
    function check(structureReads: number, arrayReads: number) {
      flushSync();
      expect(structure.evaluations).toBe(structureReads);
      expect(array.evaluations).toBe(arrayReads);
      expect(structure.latest).toBe(h.window.getItems());
      h.expectConsistent();
    }
    try {
      h.window.installTimelineItems([row('a', 0)]);
      check(2, 2);
      h.upsert([row('b', 1)]);
      check(3, 3);
      h.upsert([row('a', 2, { updatedAt: 4 })]);
      check(4, 4);
      const revision = h.window.timelineRevision;
      h.upsert([row('a', 2, { toolName: 'Read', updatedAt: 5 })]);
      check(5, 4);
      expect(h.window.timelineRevision).toBe(revision + 1);
      h.upsert([row('a', 2, { toolName: 'Read', summary: 'later', updatedAt: 6 })]);
      check(5, 4);
      h.window.writeItemAt(1, { ...h.window.getItems()[1], summary: 'last' });
      check(5, 4);
    } finally {
      structure.dispose();
      array.dispose();
    }
  });

  it('places out-of-order rows between held rows and reindexes from the first insertion', () => {
    const h = harness();
    h.upsert([0, 10, 20, 30, 40].map((i) => row(`h${i}`, i)));
    const next = h.upsert([row('x35', 35), row('x5', 5), row('x50', 50), row('x15', 15)]);
    expect(next?.reindexFrom).toBe(1);
    expect(h.window.getItems().map((item) => item.id))
      .toEqual(['h0', 'x5', 'h10', 'x15', 'h20', 'h30', 'x35', 'h40', 'x50']);
    h.expectConsistent();
  });

  it('keeps held rows first, then arrival order, among rows sharing a position', () => {
    const h = harness();
    h.upsert([row('h0', 0), row('h1', 1), row('h2', 2)]);
    h.upsert([row('late', 1), row('later', 1), row('earlier', 0)]);
    expect(h.window.getItems().map((item) => item.id))
      .toEqual(['h0', 'earlier', 'h1', 'late', 'later', 'h2']);
    h.expectConsistent();
  });

  it('places a row admitted and re-upserted in one batch at its final position', () => {
    const h = harness();
    h.upsert([row('a', 0), row('b', 10)]);
    const next = h.upsert([row('n', 20), row('n', 5, { summary: 'moved' })]);
    expect(h.window.getItems().map((item) => item.id)).toEqual(['a', 'n', 'b']);
    expect(next?.appendedItems.map((item) => item.summary)).toEqual(['moved']);
    h.expectConsistent();
  });

  it('keeps the index, boxes and windowed count exact across random batches', () => {
    for (const selection of [undefined, { scopeRootId: 'agent', tools: true }] as const) {
      const scope = selection?.scopeRootId;
      const h = harness(selection);
      const next = seededRandom(selection ? 7 : 3);
      let serial = 0;
      let peak = 0;
      const planUpdate = { kind: 'notification', toolName: 'plan_update' } as const;
      for (let step = 0; step < 300; step += 1) {
        const held = h.window.getItems();
        const op = next(10);
        if (op === 0 && held.length > 0) {
          const victims = new Set(held.filter(() => next(4) === 0).map((item) => item.id));
          h.window.dropTimelineItems((item) => victims.has(item.id));
        } else if (op === 1 && held.length > 0) {
          const index = next(held.length);
          const previous = held[index];
          h.window.writeItemAt(index, { ...previous, ...(next(2) === 0 ? planUpdate : { kind: 'tool_call', toolName: 'Bash' }) });
        } else {
          const batch: Item[] = [];
          const size = 1 + next(8);
          for (let i = 0; i < size; i += 1) {
            const choice = next(5);
            if (choice <= 1 || held.length === 0) {
              batch.push(row(`n${serial++}`, next(200), {
                parentId: scope, ...(next(4) === 0 ? planUpdate : {}), ...(next(5) === 0 ? { kind: 'assistant_text', toolName: '' } : {}),
              }));
            } else {
              const target = held[next(held.length)];
              const moved = choice === 4 && next(3) === 0;
              batch.push({
                ...target,
                summary: `${target.summary}+`,
                itemIndex: moved ? next(200) : target.itemIndex,
                ...(choice === 3 ? planUpdate : {}),
                updatedAt: target.updatedAt + 1,
              });
            }
          }
          const before = held.slice();
          const result = h.upsert(batch);
          // Placement matches a stable sort of the held rows (with their
          // final writes) followed by the admitted rows in arrival order.
          if (result && result.items !== held) {
            const written = new Map(result.rowWrites.map((write) => [write.index, write.item]));
            const expected = [...before.map((item, index) => written.get(index) ?? item), ...result.appendedItems]
              .sort(compareTimelinePositions);
            expect(h.window.getItems().map((item) => item.id)).toEqual(expected.map((item) => item.id));
          }
        }
        h.expectConsistent();
        peak = Math.max(peak, h.window.getItems().length);
      }
      // The batches reached a window big enough to place rows between others.
      expect(peak).toBeGreaterThan(20);
    }
  });
});
