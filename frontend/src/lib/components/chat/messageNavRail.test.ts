import { describe, expect, it } from 'vitest';
import type { Item } from '../../types/models';
import type { TimelineNode } from '../../utils/subagentGrouping';
import { PANE_DENSITY_MIN_WIDTHS } from '../../utils/paneWidths';
import {
  NAV_RAIL_HIT_WIDTH_PX,
  NAV_TICK_SPACING_PX,
  NAV_RAIL_ROW_CONTENT_MAX_WIDTH_PX,
  NAV_RAIL_ROW_LEFT_PADDING_PX,
  NAV_RAIL_ROW_MAX_WIDTH_PX,
  NAV_RAIL_ROW_RIGHT_PADDING_PX,
  NAV_RAIL_TEXT_GAP_PX,
  NAV_RAIL_TICK_LEFT_PX,
  rowShellStyle,
  zoomedRowShellStyle,
  composerCardStyle,
  composerColumnStyle,
  deriveNavTicks,
  itemWindowBounds,
  mergeNavTicks,
  naturalRailHeightPx,
  previewTranslateYPercent,
  railClipOffsetPx,
  railGapLow,
  railHeightPx,
  railMaxClipPx,
  railOverflows,
  TICK_FULL_WIDTH_PX,
  TICK_REST_WIDTH_PX,
  tickDistanceScale,
  tickFraction,
  tickTransform,
  tickIndexFromPointer,
  tickNearestCenter,
  tickRangeInView,
  turnPreview,
  type BaselineTick,
  type MergedNavTicks,
  type NavTick,
} from './messageNavRail';

function item(partial: Partial<Item>): Item {
  return {
    id: 'i',
    threadId: 't',
    turnIndex: 0,
    itemIndex: 0,
    kind: 'user_text',
    role: 'user',
    status: 'completed',
    summary: '',
    createdAt: 0,
    updatedAt: 0,
    ...partial,
  } as Item;
}

function leaf(partial: Partial<Item>): TimelineNode {
  return { kind: 'leaf', item: item(partial) } as TimelineNode;
}

function tick(id: string, turnIndex: number, nodeIndex: number | null): NavTick {
  return { id, turnIndex, itemIndex: 0, nodeIndex };
}

function base(id: string, turnIndex: number): BaselineTick {
  return { id, turnIndex, itemIndex: 0 };
}

describe('deriveNavTicks', () => {
  it('collects top-level user messages with node index and position', () => {
    const nodes: TimelineNode[] = [
      leaf({ id: 'u1', kind: 'user_text', turnIndex: 3, itemIndex: 1 }),
      leaf({ id: 'a1', kind: 'assistant_text', role: 'assistant' }),
      leaf({ id: 'u2', kind: 'user_text', turnIndex: 4 }),
    ];
    expect(deriveNavTicks(nodes)).toEqual([
      { id: 'u1', turnIndex: 3, itemIndex: 1, nodeIndex: 0 },
      { id: 'u2', turnIndex: 4, itemIndex: 0, nodeIndex: 2 },
    ]);
  });

  it('skips wire-only user messages and non-leaf nodes', () => {
    const nodes: TimelineNode[] = [
      leaf({ id: 'wire', kind: 'user_text', meta: '{"wire_only":true}' }),
      { kind: 'read_group', parent: item({ id: 'rg' }) } as unknown as TimelineNode,
      leaf({ id: 'u1', kind: 'user_text' }),
    ];
    expect(deriveNavTicks(nodes)).toEqual([
      { id: 'u1', turnIndex: 0, itemIndex: 0, nodeIndex: 2 },
    ]);
  });
});

describe('deriveNavTicks and agent messages', () => {
  // A message another agent wrote is not the person's: no tick, so the rail
  // and its previous/next walk step over it. The person's own still tick.
  it('skips an agent thread\'s and a wake\'s messages and keeps the person\'s', () => {
    const nodes: TimelineNode[] = [
      leaf({ id: 'u1', kind: 'user_text', turnIndex: 1 }),
      leaf({ id: 'req', kind: 'user_text', turnIndex: 2, meta: '{"origin":"agent-thread","originThread":{"threadId":"t9"}}' }),
      leaf({ id: 'loop', kind: 'user_text', turnIndex: 3, meta: '{"origin":"agent-wake","originWake":{"kind":"loop"}}' }),
      leaf({ id: 'mixed', kind: 'user_text', turnIndex: 4, meta: '{"origin":"agent-wake","expandComposerCommands":true}' }),
      leaf({ id: 'u2', kind: 'user_text', turnIndex: 5 }),
    ];
    expect(deriveNavTicks(nodes).map((t) => t.id)).toEqual(['u1', 'mixed', 'u2']);
  });

  it('ends a turn preview at the person\'s next message, not at an agent\'s', () => {
    const items: Item[] = [
      item({ id: 'u1', kind: 'user_text', summary: 'ask the worker' }),
      item({ id: 'a1', kind: 'assistant_text', role: 'assistant', summary: 'asked' }),
      item({ id: 'w', kind: 'user_text', summary: 'Reply from', meta: '{"origin":"agent-thread"}' }),
      item({ id: 'a2', kind: 'assistant_text', role: 'assistant', summary: 'the worker says yes' }),
      item({ id: 'u2', kind: 'user_text', summary: 'thanks' }),
    ];
    const byId = new Map(items.map((it) => [it.id, it]));
    expect(turnPreview(items, 'u1', (id) => byId.get(id)).assistantText).toBe('the worker says yes');
  });
});

describe('mergeNavTicks', () => {
  const baseline = [base('b1', 0), base('b2', 1), base('b3', 2), base('b4', 5), base('b5', 6)];
  const loaded = [tick('b3', 2, 4), tick('b4', 5, 9)];
  const bounds = { first: { turnIndex: 2, itemIndex: 0 }, last: { turnIndex: 5, itemIndex: 3 } };

  it('splices loaded ticks over the baseline inside the window span', () => {
    const merged = mergeNavTicks(baseline, loaded, bounds.first, bounds.last, true, true);
    expect(merged.ticks.map((t) => [t.id, t.nodeIndex])).toEqual([
      ['b1', null],
      ['b2', null],
      ['b3', 4],
      ['b4', 9],
      ['b5', null],
    ]);
    expect(merged.loadedStart).toBe(2);
    expect(merged.loadedEnd).toBe(3);
  });

  it('drops a side of the baseline when the window reaches that end', () => {
    // hasMoreNewer false: a baseline tail entry beyond the window is a
    // reverted message — stale, never rendered.
    const merged = mergeNavTicks(baseline, loaded, bounds.first, bounds.last, true, false);
    expect(merged.ticks.map((t) => t.id)).toEqual(['b1', 'b2', 'b3', 'b4']);
    const noHistory = mergeNavTicks(baseline, loaded, bounds.first, bounds.last, false, true);
    expect(noHistory.ticks.map((t) => t.id)).toEqual(['b3', 'b4', 'b5']);
    expect(noHistory.loadedStart).toBe(0);
  });

  it('a send the baseline has not heard of renders from the loaded side', () => {
    const withSend = [...loaded, tick('fresh', 5, 12)];
    const merged = mergeNavTicks(baseline, withSend, bounds.first, bounds.last, true, false);
    expect(merged.ticks.map((t) => t.id)).toEqual(['b1', 'b2', 'b3', 'b4', 'fresh']);
  });

  it('a baseline tick inside the window that is not loaded does not double-render', () => {
    // b3 sits in-span but the loaded list omits it (deleted / not yet
    // revealed): the window is the truth inside its own span.
    const merged = mergeNavTicks(baseline, [tick('b4', 5, 9)], bounds.first, bounds.last, true, true);
    expect(merged.ticks.map((t) => t.id)).toEqual(['b1', 'b2', 'b4', 'b5']);
  });

  it('a loaded id never re-renders from a stale baseline position', () => {
    // The baseline snapshot can hold an id the window has since loaded at
    // a DIFFERENT position (edit-and-resend moved it), which sits outside
    // the window bounds — the rail keys ticks by id, so without the id
    // dedupe this duplicated a keyed-each key and aborted the flush.
    const staleBaseline = [base('b1', 0), base('moved', 1), base('b5', 6)];
    const loadedWithMoved = [tick('moved', 5, 9)];
    const merged = mergeNavTicks(
      staleBaseline,
      loadedWithMoved,
      { turnIndex: 2, itemIndex: 0 },
      { turnIndex: 5, itemIndex: 3 },
      true,
      true,
    );
    expect(merged.ticks.map((t) => t.id)).toEqual(['b1', 'moved', 'b5']);
    expect(merged.loadedStart).toBe(1);
    expect(merged.loadedEnd).toBe(1);
  });

  it('an empty window still maps the whole baseline as unloaded', () => {
    const merged = mergeNavTicks(baseline, [], null, null, true, false);
    expect(merged.ticks.map((t) => t.nodeIndex)).toEqual([null, null, null, null, null]);
    expect(merged.loadedStart).toBe(-1);
  });

  it('a fully loaded empty thread yields no ticks', () => {
    expect(mergeNavTicks([], [], null, null, false, false).ticks).toEqual([]);
  });
});

describe('itemWindowBounds', () => {
  it('answers the loaded item span and null when empty', () => {
    expect(itemWindowBounds([])).toBeNull();
    const items = [item({ turnIndex: 2, itemIndex: 1 }), item({ turnIndex: 7, itemIndex: 4 })];
    expect(itemWindowBounds(items)).toEqual({
      first: { turnIndex: 2, itemIndex: 1 },
      last: { turnIndex: 7, itemIndex: 4 },
    });
  });
});

describe('rail geometry', () => {
  it('keeps expanded ticks inside the hit strip and text beyond a dead gutter', () => {
    expect(NAV_RAIL_TICK_LEFT_PX + TICK_FULL_WIDTH_PX).toBe(NAV_RAIL_HIT_WIDTH_PX);
    expect(NAV_RAIL_ROW_LEFT_PADDING_PX - NAV_RAIL_HIT_WIDTH_PX)
      .toBe(NAV_RAIL_TEXT_GAP_PX);
    expect(NAV_RAIL_TEXT_GAP_PX).toBe(8);
    expect(
      NAV_RAIL_ROW_MAX_WIDTH_PX
      - NAV_RAIL_ROW_LEFT_PADDING_PX
      - NAV_RAIL_ROW_RIGHT_PADDING_PX,
    ).toBe(NAV_RAIL_ROW_CONTENT_MAX_WIDTH_PX);
    expect(NAV_RAIL_ROW_CONTENT_MAX_WIDTH_PX).toBe(920);
  });

  it('caps the row column at the reading width by default', () => {
    expect(rowShellStyle(false, false))
      .toBe('max-width: 992px; padding-left: 40px; padding-right: 32px');
    expect(rowShellStyle(true, false))
      .toBe('max-width: 992px; padding-left: 32px; padding-right: 32px');
  });

  it('lets the full-width row column fill the pane with 16px margins', () => {
    // The rail gutter stays on desktop so the text never sits under the rail.
    expect(rowShellStyle(false, true))
      .toBe('max-width: none; padding-left: 40px; padding-right: 16px');
    expect(rowShellStyle(true, true))
      .toBe('max-width: none; padding-left: 16px; padding-right: 16px');
  });

  it('stretches the composer column to the full-width row edges, and only when on', () => {
    expect(composerColumnStyle(false, false)).toBeUndefined();
    expect(composerColumnStyle(true, false)).toBeUndefined();
    expect(composerColumnStyle(false, true)).toBe(rowShellStyle(false, true));
    expect(composerColumnStyle(true, true)).toBe(rowShellStyle(true, true));
  });

  // Screen geometry of a zoomed shell in a pane of the given width.
  function screenShell(style: string, paneWidth: number) {
    const px = (name: string) => {
      const m = new RegExp(`${name}: ([\\d.]+)px`).exec(style);
      return m ? Number(m[1]) : Infinity;
    };
    const zoom = Number(/zoom: ([\d.]+)/.exec(style)?.[1] ?? 1);
    const width = Math.min(paneWidth, px('max-width') * zoom);
    const left = px('padding-left') * zoom;
    const right = px('padding-right') * zoom;
    return { zoom, left, right, content: width - left - right };
  }

  describe.each(Object.entries(PANE_DENSITY_MIN_WIDTHS))('zoom in a %s pane', (_density, paneWidth) => {
    it.each([
      [0.62, false], [1, false], [2, false],
      [0.62, true], [1, true], [2, true],
    ])('at %s (full width %s) scales the text and keeps the margins', (zoom, fullWidth) => {
      const shell = screenShell(zoomedRowShellStyle(false, fullWidth, zoom), paneWidth);
      const plain = screenShell(rowShellStyle(false, fullWidth), paneWidth);
      expect(shell.zoom).toBe(zoom);
      expect(shell.left).toBeCloseTo(plain.left, 6);
      expect(shell.right).toBeCloseTo(plain.right, 6);
      expect(shell.right).toBe(fullWidth ? 16 : 32);
      // The unzoomed copies (header, flash) share the zoomed rows' edges.
      const frame = screenShell(rowShellStyle(false, fullWidth, zoom), paneWidth);
      expect(frame.content).toBeCloseTo(shell.content, 6);
    });
  });

  it('zooms the composer card and leaves the default box alone at 100%', () => {
    expect(composerCardStyle(false, 1)).toBeUndefined();
    expect(composerCardStyle(false, 2)).toBe('zoom: 2');
    expect(composerCardStyle(true, 1)).toBe('max-width: none');
    expect(composerCardStyle(true, 0.62)).toBe('max-width: none; zoom: 0.62');
  });

  it('grows by the spacing constant until the column caps the window', () => {
    // Literal, not recomputed from the constant: a spacing change is a
    // deliberate test edit, not an automatic pass.
    expect(NAV_TICK_SPACING_PX).toBe(12);
    expect(naturalRailHeightPx(5)).toBe(48);
    expect(railHeightPx(5, 1000)).toBe(48);
    expect(railHeightPx(200, 300)).toBe(300);
    expect(railOverflows(200, 300)).toBe(true);
    expect(railOverflows(5, 300)).toBe(false);
  });

  it('slides the clipped strip with the reader, clamped to the strip', () => {
    // 199 gaps at 12px = 2388px strip in a 300px window.
    expect(railMaxClipPx(200, 300)).toBe(2088);
    expect(railMaxClipPx(5, 300)).toBe(0);
    // Pre-RO the column reports 0 available px: no window exists yet,
    // so nothing counts as clipped (not "everything does").
    expect(railMaxClipPx(200, 0)).toBe(0);
    // Ends clamp so the end tick is IN the window; the middle centers.
    expect(railClipOffsetPx(0, 200, 300)).toBe(0);
    expect(railClipOffsetPx(1, 200, 300)).toBe(2088);
    expect(railClipOffsetPx(0.5, 200, 300)).toBe(2388 * 0.5 - 150);
    // A strip that fits never slides, whatever the fraction says.
    expect(railClipOffsetPx(1, 5, 300)).toBe(0);
  });

  it('positions ticks fractionally, centering a lone tick', () => {
    expect(tickFraction(0, 1)).toBe(0.5);
    expect(tickFraction(0, 5)).toBe(0);
    expect(tickFraction(4, 5)).toBe(1);
    expect(tickFraction(2, 5)).toBe(0.5);
  });

  it('maps pointer Y linearly onto the index range, clamped', () => {
    expect(tickIndexFromPointer(-10, 100, 5)).toBe(0);
    expect(tickIndexFromPointer(0, 100, 5)).toBe(0);
    expect(tickIndexFromPointer(50, 100, 5)).toBe(2);
    expect(tickIndexFromPointer(500, 100, 5)).toBe(4);
    expect(tickIndexFromPointer(10, 0, 3)).toBe(0);
    expect(tickIndexFromPointer(10, 100, 0)).toBe(-1);
  });

  it('fisheye scale peaks at the hovered tick and tapers', () => {
    expect(tickDistanceScale(0)).toBe(1);
    expect(tickDistanceScale(1)).toBeLessThan(1);
    expect(tickDistanceScale(2)).toBeLessThan(tickDistanceScale(1));
    expect(tickDistanceScale(99)).toBe(tickDistanceScale(3));
    // null = no hover: every tick rests.
    expect(tickDistanceScale(null)).toBe(tickDistanceScale(3));
  });

  // A resting tick must carry NO transform: with one on every mounted
  // tick, Chromium re-allocated a PlaneRootTransform per tick on every
  // scroll frame (the 2026-08-23 Oilpan ratchet). The fisheye scales up
  // from the intrinsic resting width instead.
  it('a tick at rest has no transform; the fisheye scales up from the resting width', () => {
    expect(tickTransform(null)).toBe('');
    expect(tickTransform(3)).toBe('');
    expect(tickTransform(99)).toBe('');
    expect(TICK_REST_WIDTH_PX).toBeCloseTo(TICK_FULL_WIDTH_PX * tickDistanceScale(null));
    for (const distance of [0, 1, 2]) {
      const match = /^scaleX\(([\d.]+)\)$/.exec(tickTransform(distance));
      expect(match, `distance ${distance}`).not.toBeNull();
      const rendered = Number(match![1]) * TICK_REST_WIDTH_PX;
      expect(rendered).toBeCloseTo(TICK_FULL_WIDTH_PX * tickDistanceScale(distance), 2);
    }
  });
});

describe('tickRangeInView', () => {
  // Two unloaded ticks flank three loaded ones — only the loaded
  // segment can be in view.
  const merged: MergedNavTicks = {
    ticks: [tick('p', 0, null), tick('a', 1, 2), tick('b', 2, 5), tick('c', 3, 9), tick('s', 4, null)],
    loadedStart: 1,
    loadedEnd: 3,
  };

  it('returns the inclusive tick range intersecting the node range', () => {
    expect(tickRangeInView(merged, 0, 20)).toEqual([1, 3]);
    expect(tickRangeInView(merged, 3, 9)).toEqual([2, 3]);
    expect(tickRangeInView(merged, 5, 5)).toEqual([2, 2]);
  });

  it('returns null when no loaded tick is in view', () => {
    expect(tickRangeInView(merged, 3, 4)).toBeNull();
    expect(tickRangeInView(merged, 10, 20)).toBeNull();
    expect(tickRangeInView({ ticks: [], loadedStart: -1, loadedEnd: -1 }, 0, 10)).toBeNull();
    expect(tickRangeInView(merged, 6, 3)).toBeNull();
  });
});

const byId = (rows: readonly Item[]) => (id: string) => rows.find((it) => it.id === id);

describe('turnPreview', () => {
  const items: Item[] = [
    item({ id: 'u1', kind: 'user_text', summary: 'fix the   bug\n\nplease' }),
    item({ id: 'a1', kind: 'assistant_text', role: 'assistant', summary: 'looking' }),
    item({ id: 'tc', kind: 'tool_call', role: 'assistant', summary: 'grep' }),
    item({ id: 'child', kind: 'assistant_text', role: 'assistant', summary: 'sub', parentId: 'tc' }),
    item({ id: 'a2', kind: 'assistant_text', role: 'assistant', summary: 'fixed it' }),
    item({ id: 'u2', kind: 'user_text', summary: 'thanks' }),
    item({ id: 'a3', kind: 'assistant_text', role: 'assistant', summary: 'after next turn' }),
  ];

  it('pairs the ask with the turn final top-level assistant reply', () => {
    expect(turnPreview(items, 'u1', byId(items))).toEqual({
      userText: 'fix the bug please',
      assistantText: 'fixed it',
    });
  });

  it('reads the reply through the resolver, not the array copy', () => {
    // `pane.items` is `$state.raw`: a streamed delta writes the row in place,
    // so the array a scope captured can hold a stale summary while the
    // per-row box carries the live one.
    const live = new Map<string, Item>(items.map((it) => [it.id, it] as const));
    live.set('a2', { ...items[4], summary: 'fixed it, and tested' });
    expect(turnPreview(items, 'u1', (id) => live.get(id))).toEqual({
      userText: 'fix the bug please',
      assistantText: 'fixed it, and tested',
    });
  });

  it('a reply row that landed without text yet does not blank the previous reply', () => {
    const live = new Map<string, Item>(items.map((it) => [it.id, it] as const));
    live.set('a2', { ...items[4], summary: '' });
    expect(turnPreview(items, 'u1', (id) => live.get(id)).assistantText).toBe('looking');
  });

  it('stops at the next user message and tolerates a missing reply', () => {
    const tail = turnPreview(items, 'u2', byId(items));
    expect(tail.userText).toBe('thanks');
    expect(tail.assistantText).toBe('after next turn');
    expect(turnPreview(items, 'missing', byId(items))).toEqual({ userText: '', assistantText: '' });
  });

  it('a wire-only injection mid-turn neither ends the turn nor becomes the ask', () => {
    const withInjection = [
      item({ id: 'u1', kind: 'user_text', summary: 'real ask' }),
      item({ id: 'a1', kind: 'assistant_text', role: 'assistant', summary: 'early' }),
      item({
        id: 'inj',
        kind: 'user_text',
        summary: 'injected context',
        meta: '{"wire_only":true}',
      }),
      item({ id: 'a2', kind: 'assistant_text', role: 'assistant', summary: 'final answer' }),
      item({ id: 'u2', kind: 'user_text', summary: 'next ask' }),
    ];
    expect(turnPreview(withInjection, 'u1', byId(withInjection))).toEqual({
      userText: 'real ask',
      assistantText: 'final answer',
    });
  });

  it('scrubs attachment images and caps runaway text', () => {
    const long = 'x'.repeat(1000);
    const withAttachment = [
      item({
        id: 'u9',
        kind: 'user_text',
        summary: `see this\n\n![shot](attachment://abc123)`,
      }),
      item({ id: 'a9', kind: 'assistant_text', role: 'assistant', summary: long }),
    ];
    const preview = turnPreview(withAttachment, 'u9', byId(withAttachment));
    expect(preview.userText).toBe('see this');
    expect(preview.assistantText.length).toBeLessThan(long.length);
    expect(preview.assistantText.endsWith('…')).toBe(true);
  });
});

describe('previewTranslateYPercent', () => {
  it('flips near the window edges and centers elsewhere', () => {
    expect(previewTranslateYPercent(0)).toBe(0);
    expect(previewTranslateYPercent(0.05)).toBe(0);
    expect(previewTranslateYPercent(1)).toBe(-100);
    expect(previewTranslateYPercent(0.95)).toBe(-100);
    expect(previewTranslateYPercent(0.5)).toBe(-50);
  });
});

describe('railGapLow', () => {
  const geometry = {
    getItemOffset: (nodeIndex: number): number => nodeIndex * 500,
  };
  const allLoaded: MergedNavTicks = {
    ticks: [tick('a', 0, 0), tick('b', 1, 2), tick('c', 2, 4)],
    loadedStart: 0,
    loadedEnd: 2,
  };

  it('names the gap, including the ends the dot hides at', () => {
    expect(railGapLow(allLoaded, -50, geometry)).toBe(-1); // above first
    expect(railGapLow(allLoaded, 500, geometry)).toBe(0); // between a and b
    expect(railGapLow(allLoaded, 2500, geometry)).toBe(2); // at/past last
    expect(railGapLow({ ticks: [], loadedStart: -1, loadedEnd: -1 }, 0, geometry)).toBeNull();
  });

  it('reaching a tick hops the gap in one step, never a fraction', () => {
    // Center inside message a (offset 0..999): still gap 0. Reaching
    // b's own offset moves straight to gap 1.
    expect(railGapLow(allLoaded, 0, geometry)).toBe(0);
    expect(railGapLow(allLoaded, 999, geometry)).toBe(0);
    expect(railGapLow(allLoaded, 1000, geometry)).toBe(1);
    expect(railGapLow(allLoaded, 1999, geometry)).toBe(1);
  });

  it('points into the unloaded gaps at the window edges', () => {
    const withUnloaded: MergedNavTicks = {
      ticks: [tick('p', 0, null), tick('b', 1, 1), tick('c', 2, 2), tick('s', 3, null)],
      loadedStart: 1,
      loadedEnd: 2,
    };
    // Above the first loaded tick (offset 500): between unloaded
    // history p and it — loadedStart − 1.
    expect(railGapLow(withUnloaded, 200, geometry)).toBe(0);
    // At/after the last loaded tick: between it and the unloaded tail,
    // NOT the past-the-end sentinel — s is still ahead.
    expect(railGapLow(withUnloaded, 1200, geometry)).toBe(2);
  });

  it('answers null with nothing loaded (no geometry to place against)', () => {
    const noneLoaded: MergedNavTicks = {
      ticks: [tick('p', 0, null), tick('q', 1, null)],
      loadedStart: -1,
      loadedEnd: -1,
    };
    expect(railGapLow(noneLoaded, 500, geometry)).toBeNull();
    // A single tick has no gap to be in.
    expect(railGapLow({ ticks: [tick('a', 0, 0)], loadedStart: 0, loadedEnd: 0 }, 0, geometry)).toBeNull();
  });
});

describe('tickNearestCenter', () => {
  // Ticks at nodes 0 / 5 / 10, rows 100px tall at offset node·100 →
  // row centers 50 / 550 / 1050.
  const merged: MergedNavTicks = {
    ticks: [tick('u1', 0, 0), tick('u2', 1, 5), tick('u3', 2, 10)],
    loadedStart: 0,
    loadedEnd: 2,
  };
  const geometry = {
    getItemOffset: (nodeIndex: number) => nodeIndex * 100,
    sizeAt: () => 100,
  };

  it('picks the on-screen tick whose row center is nearest the given center', () => {
    expect(tickNearestCenter(merged, [0, 2], 400, geometry)).toBe(1);
    expect(tickNearestCenter(merged, [0, 2], 120, geometry)).toBe(0);
    expect(tickNearestCenter(merged, [0, 2], 900, geometry)).toBe(2);
  });

  it('only considers ticks inside the range', () => {
    // Center hugs u1, but the range says only u2/u3 are on screen.
    expect(tickNearestCenter(merged, [1, 2], 60, geometry)).toBe(1);
  });

  it('a single-tick range answers that tick wherever the center is', () => {
    expect(tickNearestCenter(merged, [2, 2], 0, geometry)).toBe(2);
  });

  it('a tie goes to the earlier tick', () => {
    // Center 300 is 250 from both row centers 50 and 550.
    expect(tickNearestCenter(merged, [0, 1], 300, geometry)).toBe(0);
  });
});
