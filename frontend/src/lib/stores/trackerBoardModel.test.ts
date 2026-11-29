// The patch rule replayed from the run the Go model recorded
// (internal/trackerapp/testdata/board_patch_cases.json, written by
// TestPatchCasesMatchTheModel, which checks every step against reading
// the board again). Each step's held board is digested in the text both
// sides write (heldCanon in internal/trackerapp/patch_model_test.go), so
// a step this port applies differently fails here with its index.
import { describe, expect, it } from 'vitest';
import { columnCount } from '../components/issues/boardFormat';
import cases from '../../../../internal/trackerapp/testdata/board_patch_cases.json';
import type {
  BoardPatch,
  BoardView,
  CardView,
  RowView,
  SectionPage,
  SectionTotal,
} from '../../../bindings/agent-overflow/internal/trackerapp/models';
import {
  appendPage,
  applyBoardPatch,
  cardMatches,
  matchParts,
  filtering,
  cardURL,
  columnLimitNote,
  columnWith,
  columnsReached,
  withWaiting,
  createRowInterner,
  columnList,
  heldFromView,
  listRows,
  listSprint,
  sectionList,
  withPlan,
  withRow,
  heldSections,
  heldTotalsAt,
  screenColumns,
  sectionKey,
  searchWords,
  shownColumn,
  type HeldBoard,
  type ScreenColumn,
} from './trackerBoardModel';

interface Step {
  ids?: string[];
  patch?: BoardPatch;
  page?: number;
  rows?: SectionPage;
  expect: string;
}

const recorded = cases as unknown as { sections: unknown[]; view: BoardView; steps: Step[]; final: string };

function num(v: number): string {
  return String(v);
}

function tot(t: SectionTotal): string {
  return `${t.rows}/${num(t.estimate)}`;
}

/** heldCanon's text, written the way the Go side writes it. */
function canon(h: HeldBoard): string {
  let out = `totals all ${tot(h.totals.all)} backlog ${tot(h.totals.backlog)} sprints`;
  for (const id of [...h.totals.sprints.keys()].sort()) {
    const t = h.totals.sprints.get(id)!;
    if (t.rows > 0) out += ` ${id}=${tot(t)}`;
  }
  out += ' columns';
  for (const i of [...h.totals.columns.keys()].sort((a, b) => a - b)) {
    const t = h.totals.columns.get(i)!;
    if (t.rows > 0) out += ` ${i}=${tot(t)}`;
  }
  out += '\n';
  for (const s of h.sections) {
    out += `${s.section.kind} ${s.section.sprint ?? ''} ${s.section.column ?? 0} `;
    out += s.next ? `next ${s.next.order} ${s.next.issue} ${s.next.lifetime} ${s.next.revision}\n` : 'whole\n';
    for (const r of s.rows) out += `${r.card.id} ${r.order} ${r.estimate == null ? '-' : num(r.estimate)} ${r.card.title}\n`;
  }
  return out;
}

/** The 32-bit FNV-1a of the text's UTF-8 bytes, in hex, as Go's hash/fnv. */
function digest(text: string): string {
  let h = 0x811c9dc5;
  for (const byte of new TextEncoder().encode(text)) {
    h ^= byte;
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h.toString(16).padStart(8, '0');
}

describe('the patch rule, replayed from the Go model', () => {
  it('holds after every recorded step what the Go reference holds', () => {
    const intern = createRowInterner();
    let held = heldFromView(structuredClone(recorded.view), intern, false);
    expect(heldSections(held)).toEqual(recorded.sections);
    expect(recorded.steps.some((s) => s.page !== undefined), 'the run loads a further page').toBe(true);
    expect(recorded.steps.some((s) => s.patch?.totals), 'the run has a patch with totals').toBe(true);
    expect(recorded.steps.some((s) => s.patch && !s.patch.totals), 'the run has a patch for the totals held').toBe(true);
    recorded.steps.forEach((step, i) => {
      if (step.page !== undefined) held = appendPage(held, step.page, structuredClone(step.rows!), intern);
      else held = applyBoardPatch(held, step.ids!, structuredClone(step.patch!), intern);
      expect(digest(canon(held)), `step ${i}:\n${canon(held)}`).toBe(step.expect);
    });
    expect(canon(held)).toBe(recorded.final);
  });

  it('keeps the arrays and rows a patch does not touch', () => {
    const intern = createRowInterner();
    const held = heldFromView(structuredClone(recorded.view), intern, false);
    const step = recorded.steps.find((s) => s.patch && s.patch.sections.some((p) => (p.rows ?? []).length === 0))!;
    const next = applyBoardPatch(held, step.ids!, structuredClone(step.patch!), intern);
    const named = new Set(step.ids);
    next.sections.forEach((sec, i) => {
      const before = held.sections[i];
      const touched = before.rows.some((r) => named.has(r.card.id)) || (step.patch!.sections[i].rows ?? []).length > 0;
      if (!touched) expect(sec.rows).toBe(before.rows);
      for (const r of sec.rows) {
        if (!named.has(r.card.id)) expect(before.rows).toContain(r);
      }
    });
  });

  it('names the totals it holds and refuses a patch of other sections', () => {
    const held = heldFromView(structuredClone(recorded.view), createRowInterner(), false);
    expect(heldTotalsAt(held)).toEqual({ lifetime: recorded.view.lifetime, revision: recorded.view.totals_revision, groups: '' });
    const regrouped = heldFromView({ ...structuredClone(recorded.view), groups: 'g1' }, createRowInterner(), false);
    expect(heldTotalsAt(regrouped).groups).toBe('g1');
    const patch = structuredClone(recorded.steps.find((s) => s.patch)!.patch!);
    patch.sections = patch.sections.slice(1);
    expect(() => applyBoardPatch(held, [], patch, createRowInterner())).toThrow(/answered 5 sections for the 6 asked/);
  });
});

function row(id: string, order: string, status: string, extra: Partial<CardView> = {}): RowView {
  return { order, estimate: 2, card: { id, key: `WEB-${id}`, title: `Issue ${id}`, status: { id: status }, created: 0, updated: 0, ...extra } } as RowView;
}

function sprintBoard(rowsBySprint: Record<string, RowView[]>, more: string[] = [], unread: string[] = []): HeldBoard {
  const columns = [
    { name: 'To Do', statuses: [{ id: 's1', group: 'todo' }], total: { rows: 0, estimate: 0 } },
    { name: 'In Progress', statuses: [{ id: 's2', group: 'in_progress' }], total: { rows: 0, estimate: 0 } },
  ];
  const view = {
    id: '1', lifetime: 1, revision: 1, totals_revision: 1, name: 'WEB board', plans_sprints: true, estimate: { unit: 'points' }, counts: 'points',
    columns, sprints: [...Object.keys(rowsBySprint), ...unread].map((id) => ({ id, name: id, state: 'active', total: { rows: 0, estimate: 0 } })),
    all: { rows: 0, estimate: 0 }, backlog: { rows: 0, estimate: 0 }, sync: {},
    screen: [...Object.keys(rowsBySprint), ...unread].map((id) => ({ kind: 'sprint', sprint: id })),
    sections: Object.entries(rowsBySprint).map(([id, rows]) => ({
      section: { kind: 'sprint', sprint: id }, rows,
      next: more.includes(id) ? { order: 'z', issue: 'z', lifetime: 1, revision: 1 } : null,
    })),
  } as unknown as BoardView;
  return heldFromView(view, (r) => r, false);
}

describe('the Board screen', () => {
  it('keys a section the same whether the wire names its first column or leaves it out', () => {
    expect(sectionKey({ kind: 'column', column: 0 })).toBe(sectionKey({ kind: 'column' }));
    expect(sectionKey({ kind: 'sprint', sprint: '8' })).not.toBe(sectionKey({ kind: 'sprint', sprint: '9' }));
  });

  it('groups sprint rows into columns by status, merges sprints in board order and leaves out an unmapped status', () => {
    const held = sprintBoard({
      '8': [row('1', 'a', 's1'), row('2', 'c', 's2'), row('3', 'd', 'gone')],
      '9': [row('4', 'b', 's1')],
    });
    const cols = screenColumns(held);
    expect(cols.map((c) => c.rows.map((r) => r.card.id))).toEqual([['1', '4'], ['2']]);
    expect(cols.map((c) => c.total)).toEqual([{ rows: 2, estimate: 4, unestimated: 0 }, { rows: 1, estimate: 2, unestimated: 0 }]);
    expect(cols.map((c) => c.statusGroups)).toEqual([['todo'], ['in_progress']]);
    expect(cols.every((c) => c.moreFrom === null)).toBe(true);
    // Unchanged columns keep their arrays across a rebuild.
    expect(screenColumns(held, cols)[0].rows).toBe(cols[0].rows);
  });

  it('has no column total while a sprint is still loading, and names the section to load', () => {
    const cols = screenColumns(sprintBoard({ '8': [row('1', 'a', 's1')] }, ['8']));
    expect(cols.map((c) => [c.total, c.moreFrom])).toEqual([[null, 0], [null, 0]]);
  });

  it('holds a screen section the view did not carry as unread until its first page, and keeps a patch off it', () => {
    const held = sprintBoard({ '8': [row('1', 'a', 's1')] }, [], ['9']);
    expect(held.sections.map((s) => [s.section, s.rows.length, s.unread ?? false])).toEqual([
      [{ kind: 'sprint', sprint: '8' }, 1, false],
      [{ kind: 'sprint', sprint: '9' }, 0, true],
    ]);
    expect(screenColumns(held).map((c) => [c.total, c.moreFrom, c.unread])).toEqual([[null, 1, false], [null, 1, false]]);
    expect(screenColumns(sprintBoard({}, [], ['9'])).map((c) => c.unread)).toEqual([true, true]);

    const patch = { lifetime: 1, revision: 2, sections: [{ rows: [] }, { rows: [row('2', 'b', 's1')] }] } as unknown as BoardPatch;
    const patched = applyBoardPatch(held, ['2'], patch, (r) => r);
    expect(patched.sections[1]).toBe(held.sections[1]);

    const read = appendPage(patched, 1, { section: { kind: 'sprint', sprint: '9' }, rows: [row('2', 'b', 's1')], next: null } as SectionPage, (r) => r);
    expect(read.sections[1]).toEqual({ section: { kind: 'sprint', sprint: '9' }, rows: [row('2', 'b', 's1')], next: null });
    expect(screenColumns(read).map((c) => [c.rows.map((r) => r.card.id), c.moreFrom, c.unread])).toEqual([[['1', '2'], null, false], [[], null, false]]);
  });
});

describe('Only mine and Search', () => {
  const card = row('1', 'a', 's1', {
    title: 'Export skips rows', assignee: { id: 'acc-user1', name: 'User 1' },
    labels: [{ id: 'bug', name: 'bug' }], parent: { id: '9', key: 'WEB-9', title: 'Import reliability' },
  }).card;

  it('keeps the cards assigned to the account and those holding every word', () => {
    expect(cardMatches(card, { mine: 'acc-user1', words: [] })).toBe(true);
    expect(cardMatches(card, { mine: 'acc-user2', words: [] })).toBe(false);
    expect(cardMatches(card, { mine: null, words: searchWords('  EXPORT   reliability ') })).toBe(true);
    expect(cardMatches(card, { mine: null, words: searchWords('web-1 bug user') })).toBe(true);
    expect(cardMatches(card, { mine: null, words: searchWords('export missing') })).toBe(false);
  });

  it('marks in a text the parts a search word is found in, overlapping words as one part', () => {
    const texts = (text: string, words: string[]) => matchParts(text, words).map((p) => (p.hit ? `[${p.text}]` : p.text)).join('');
    expect(texts('Export reliability', [])).toBe('Export reliability');
    expect(texts('Export reliability', ['port', 'rel'])).toBe('Ex[port] [rel]iability');
    expect(texts('Export export', ['export'])).toBe('[Export] [export]');
    expect(texts('reliability', ['relia', 'liab', 'ty'])).toBe('[reliab]ili[ty]');
    expect(texts('Export', ['none'])).toBe('Export');
    // A text whose lower case is longer is left as it is.
    expect(texts('İstanbul', ['i'])).toBe('İstanbul');
  });

  it("keeps only a tile's tickets while a tile filters the board, with Only mine and Search on top", () => {
    expect(filtering({ mine: null, words: [], only: new Set<string>() })).toBe(true);
    expect(filtering({ mine: null, words: [], only: null })).toBe(false);
    expect(cardMatches(card, { mine: null, words: [], only: new Set(['1']) })).toBe(true);
    expect(cardMatches(card, { mine: null, words: [], only: new Set(['2']) })).toBe(false);
    expect(cardMatches(card, { mine: 'acc-user2', words: [], only: new Set(['1']) })).toBe(false);
  });
});

describe('the row interner', () => {
  it('shares equal parts by content and keeps a renamed one apart', () => {
    const intern = createRowInterner();
    const a = intern(row('1', 'a', 's1', { assignee: { id: 'u', name: 'User 1' }, parent: { id: '9', title: 'Epic' } }));
    const b = intern(row('2', 'b', 's1', { assignee: { id: 'u', name: 'User 1' }, parent: { id: '9', title: 'Epic' } }));
    const c = intern(row('3', 'c', 's1', { assignee: { id: 'u', name: 'User 1' }, parent: { id: '9', title: 'Epic, renamed' } }));
    expect(b.card.assignee).toBe(a.card.assignee);
    expect(b.card.status).toBe(a.card.status);
    expect(b.card.parent).toBe(a.card.parent);
    expect(c.card.parent).not.toBe(a.card.parent);
    expect(c.card.parent?.title).toBe('Epic, renamed');
  });
});

describe('a moved card on the Board screen', () => {
  function kanban(leftOut: string[] = []): HeldBoard {
    const columns = [
      { name: 'To Do', statuses: [{ id: 's1', group: 'todo' }], total: { rows: 2, estimate: 4 } },
      { name: 'In Progress', statuses: [{ id: 's2', group: 'in_progress' }, { id: 's9', group: 'in_progress' }], total: { rows: 1, estimate: 2 } },
      { name: 'Done', statuses: [{ id: 's3', group: 'done' }], total: { rows: 0, estimate: 0 } },
    ];
    const view = {
      id: '1', lifetime: 1, revision: 1, totals_revision: 1, name: 'WEB board', plans_sprints: false, estimate: { unit: 'points' }, counts: 'points',
      columns, sprints: [], all: { rows: 3, estimate: 6 }, backlog: { rows: 0, estimate: 0 }, sync: {}, regrouped: Object.fromEntries(leftOut.map((s) => [s, 'left_out'])),
      screen: [0, 1, 2].map((column) => ({ kind: 'column', column })),
      sections: [
        { section: { kind: 'column', column: 0 }, rows: [row('1', 'a', 's1'), row('2', 'c', 's1')], next: null },
        { section: { kind: 'column', column: 1 }, rows: [row('3', 'b', 's2')], next: null },
        { section: { kind: 'column', column: 2 }, rows: [], next: null },
      ],
    } as unknown as BoardView;
    return heldFromView(view, (r) => r, false);
  }
  const shownOf = (held: HeldBoard) => screenColumns(held).map((col) => shownColumn(held, col, { mine: null, words: [] }));
  const ids = (col: { rows: readonly RowView[] }) => col.rows.map((r) => r.card.id);

  it('marks each column by the groups the project puts its statuses in, a left-out status by the tracker\'s', () => {
    const held = { ...kanban(), regrouped: new Map([['s1', 'in_progress'], ['s2', 'left_out'], ['s9', 'done']]) };
    expect(screenColumns(held).map((col) => col.statusGroups)).toEqual([['in_progress'], ['in_progress', 'done'], ['done']]);
  });

  it('answers the columns a ticket\'s moves reach, each with its moves', () => {
    const held = kanban();
    const move = (id: string, to: string) => ({ id, name: id, to: { id: to } }) as never;
    const reached = columnsReached(held.shape.columns, [move('21', 's2'), move('22', 's9'), move('31', 's3')]);
    expect([...reached.keys()]).toEqual([1, 2]);
    expect(reached.get(1)!.map((m) => m.id)).toEqual(['21', '22']);
    expect(columnsReached(held.shape.columns, []).size).toBe(0);
  });

  it('draws a waiting card where it waits, from the row the board holds, in its order or before the card named, and keeps the columns it does not touch', () => {
    const held = kanban();
    const cols = screenColumns(held);
    const shown = shownOf(held);
    const all = { mine: null, words: [] };
    expect(withWaiting(cols.map((_, i) => columnList(i)), cols, shown, [], all)).toBe(shown);
    const moved = withWaiting(cols.map((_, i) => columnList(i)), cols, shown, [{ issue: '1', list: columnList(1) }], all);
    expect(moved.map(ids)).toEqual([['2'], ['1', '3'], []]);
    expect(moved[2]).toBe(shown[2]);
    // The row drawn is the board's, not a copy taken at the drop.
    expect(moved[1].rows[0]).toBe(held.sections[0].rows[0]);
    // Counts stay the board's: the headers count a moved card by columnWith.
    expect(moved.map((c) => c.counted)).toEqual([2, 1, 0]);
    expect(withWaiting(cols.map((_, i) => columnList(i)), cols, shown, [{ issue: '2', list: columnList(0), before: '1' }], all).map(ids)).toEqual([['2', '1'], ['3'], []]);
    expect(withWaiting(cols.map((_, i) => columnList(i)), cols, shown, [{ issue: '1', list: columnList(0), before: null }], all).map(ids)).toEqual([['2', '1'], ['3'], []]);
    // A card the filter hides is drawn nowhere; one the board no longer
    // holds, and a column the board no longer has, draw nothing.
    const words = { mine: null, words: ['issue 3'] };
    expect(withWaiting(cols.map((_, i) => columnList(i)), cols, cols.map((col) => shownColumn(held, col, words)), [{ issue: '1', list: columnList(1) }], words).map(ids)).toEqual([[], ['3'], []]);
    expect(withWaiting(cols.map((_, i) => columnList(i)), cols, shown, [{ issue: '9', list: columnList(1) }], all)).toBe(shown);
    expect(withWaiting(cols.map((_, i) => columnList(i)), cols, shown, [{ issue: '1', list: columnList(5) }], all)).toBe(shown);
  });

  it('says a column\'s limits, and whether it is over or under them once every row of it is held', () => {
    const base = screenColumns(kanban())[0];
    const sub = row('9', 'z', 's1', { type: { id: 't5', name: 'Sub-task', level: -1 } } as never);
    const note = (limit: ScreenColumn['limit'], over: Partial<ScreenColumn> = {}) => columnLimitNote({ ...base, limit, ...over });
    expect(note(undefined)).toBeNull();
    expect(note({ min: 0, max: 3, skipsSubtasks: false })).toMatchObject({ text: 'max 3', state: 'within' });
    expect(note({ min: 0, max: 1, skipsSubtasks: false })).toMatchObject({ text: 'max 1', state: 'over', title: 'The tracker limits this column to at most 1 ticket. It holds 2.' });
    expect(note({ min: 3, max: 5, skipsSubtasks: false })).toMatchObject({ text: 'min 3 · max 5', state: 'under' });
    // Subtasks do not count against limits that skip them.
    expect(note({ min: 0, max: 2, skipsSubtasks: true }, { rows: [...base.rows, sub] })).toMatchObject({ state: 'within' });
    expect(note({ min: 0, max: 2, skipsSubtasks: false }, { rows: [...base.rows, sub] })).toMatchObject({ state: 'over' });
    // A column with rows still to read is not judged.
    expect(note({ min: 0, max: 1, skipsSubtasks: false }, { moreFrom: 0 })).toMatchObject({ text: 'max 1', state: 'unknown' });
  });

  it('reads a column\'s limits from the board, none for a column without one', () => {
    const held = kanban();
    const limited = { ...held, shape: { ...held.shape, columns: held.shape.columns.map((c, i) => (i === 1 ? { ...c, min: 1, max: 3, limit_skips_subtasks: true } : c)) } } as HeldBoard;
    expect(screenColumns(limited).map((c) => c.limit)).toEqual([undefined, { min: 1, max: 3, skipsSubtasks: true }, undefined]);
  });

  it('sums the estimates of the cards a filter leaves, which a header says, and of a card carried in or out', () => {
    const held = kanban();
    const cols = screenColumns(held);
    const words = { mine: null, words: ['issue 2'] };
    const found = shownColumn(held, cols[0], words);
    expect([found.counted, found.estimate]).toEqual([1, 2]);
    expect(columnCount(cols[0], found, true, 'points')).toBe('1 · 2 pts');
    expect(columnCount(cols[0], shownColumn(held, cols[0], { mine: null, words: [] }), false, 'points')).toBe('2 · 4 pts');
    const card = held.sections[1].rows[0];
    const into = columnWith(held, cols[0], found, card, 1, ['s1'], true);
    expect(columnCount(into.col, into.shown, true, 'points')).toBe('2 · 4 pts');
    // A status left out of counts adds nothing to the sum.
    const leftOut = kanban(['s1']);
    expect(shownColumn(leftOut, screenColumns(leftOut)[0], words).estimate).toBe(0);
  });

  it('counts a card into a column by the statuses it may have there and out of another by its own, unless one is left out of counts', () => {
    const held = kanban();
    const cols = screenColumns(held);
    const shown = shownOf(held);
    const card = held.sections[0].rows[0];
    const into = columnWith(held, cols[1], shown[1], card, 1, ['s2'], true);
    expect(into.col.total).toEqual({ rows: 2, estimate: 4, unestimated: 0 });
    expect([into.col.counted, into.shown.counted]).toEqual([2, 2]);
    const out = columnWith(held, cols[0], shown[0], card, -1, ['s1'], true);
    expect(out.col.total).toEqual({ rows: 1, estimate: 2, unestimated: 0 });
    // A card the filter hides changes the column, not what it shows.
    expect(columnWith(held, cols[1], shown[1], card, 1, ['s2'], false).shown).toBe(shown[1]);
    // From a status left out of counts into one counted: it counts there.
    const leftOut = kanban(['s1']);
    const doing = screenColumns(leftOut)[1];
    expect(columnWith(leftOut, doing, shownOf(leftOut)[1], card, 1, ['s2'], true).col.counted).toBe(doing.counted + 1);
    const todo = screenColumns(leftOut)[0];
    expect(columnWith(leftOut, todo, shownOf(leftOut)[0], card, -1, ['s1'], true).col).toBe(todo);
    // Into a status left out: nothing; into a column whose statuses are not
    // all counted, before its move is known: nothing either.
    const nine = kanban(['s9']);
    const mixed = screenColumns(nine)[1];
    expect(columnWith(nine, mixed, shownOf(nine)[1], card, 1, ['s9'], true).col).toBe(mixed);
    expect(columnWith(nine, mixed, shownOf(nine)[1], card, 1, ['s2', 's9'], true).col).toBe(mixed);
  });

  it('answers a card\'s address: its own, else its board\'s with its key', () => {
    const held = kanban();
    const card = row('1', 'a', 's1').card;
    expect(cardURL(held.shape, card)).toBe('');
    expect(cardURL({ ...held.shape, issueURL: 'https://example.atlassian.net/browse/' }, card)).toBe('https://example.atlassian.net/browse/WEB-1');
    expect(cardURL({ ...held.shape, issueURL: 'https://example.atlassian.net/browse/' }, { ...card, key: 'WEB 1/2' })).toBe('https://example.atlassian.net/browse/WEB%201%2F2');
    expect(cardURL(held.shape, { ...card, url: 'https://linear.app/example/issue/WEB-1/title' })).toBe('https://linear.app/example/issue/WEB-1/title');
  });
});

/** A sprint board with active sprint 8 on the Board screen, future sprint
 * 9 and the backlog planned, each section's rows as given. */
function planBoard(rows: { '8': RowView[]; '9'?: RowView[]; backlog?: RowView[] }, planning: boolean): HeldBoard {
  const columns = [
    { name: 'To Do', statuses: [{ id: 's1', group: 'todo' }], total: { rows: 0, estimate: 0 } },
    { name: 'In Progress', statuses: [{ id: 's2', group: 'in_progress' }], total: { rows: 0, estimate: 0 } },
  ];
  const sprint = (id: string, state: string) => ({ id, name: `Sprint ${id}`, state, total: { rows: 0, estimate: 0 } });
  const page = (section: object, held: RowView[]) => ({ section, rows: held, next: null });
  const view = {
    id: '1', lifetime: 1, revision: 1, totals_revision: 1, name: 'WEB board', plans_sprints: true, estimate: { unit: 'points' }, counts: 'points',
    columns, sprints: [sprint('8', 'active'), sprint('9', 'future')],
    all: { rows: 0, estimate: 0 }, backlog: { rows: 0, estimate: 0 }, sync: {},
    screen: [{ kind: 'sprint', sprint: '8' }],
    plan: [{ kind: 'sprint', sprint: '8' }, { kind: 'sprint', sprint: '9' }, { kind: 'backlog' }],
    pace: { sprints: 3, rows: 4, estimate: 10 },
    sections: [
      page({ kind: 'sprint', sprint: '8' }, rows['8']),
      ...(rows['9'] ? [page({ kind: 'sprint', sprint: '9' }, rows['9'])] : []),
      ...(rows.backlog ? [page({ kind: 'backlog' }, rows.backlog)] : []),
    ],
  } as unknown as BoardView;
  return heldFromView(view, (r) => r, planning);
}

describe('the Backlog screen\'s sections', () => {
  it('holds the planned sections unread after the Board screen\'s while planning, and only the Board screen\'s when not', () => {
    const keys = (h: HeldBoard) => h.sections.map((s) => `${sectionList(s.section)}${s.unread ? ' unread' : ''}`);
    const plain = planBoard({ '8': [row('1', 'a', 's1')] }, false);
    expect(keys(plain)).toEqual(['sprint:8']);
    expect(plain.totals.pace).toEqual({ sprints: 3, rows: 4, estimate: 10 });
    const planned = withPlan(plain, true);
    expect(keys(planned)).toEqual(['sprint:8', 'sprint:9 unread', 'backlog unread']);
    // The active sprint's rows are the Board screen's, kept as they are.
    expect(planned.sections[0]).toBe(plain.sections[0]);
    expect(withPlan(planned, true)).toBe(planned);
    expect(keys(planBoard({ '8': [] }, true))).toEqual(['sprint:8', 'sprint:9 unread', 'backlog unread']);
    // Off again: the planned rows go, the Board screen's stay.
    const read = planBoard({ '8': [row('1', 'a', 's1')], '9': [row('2', 'b', 's1')], backlog: [row('3', 'c', 's1')] }, true);
    expect(keys(read)).toEqual(['sprint:8', 'sprint:9', 'backlog']);
    const off = withPlan(read, false);
    expect(keys(off)).toEqual(['sprint:8']);
    expect(off.sections[0]).toBe(read.sections[0]);
    expect(withPlan(off, false)).toBe(off);
  });

  it('takes the pace with the totals a patch carries, and keeps it when the patch carries none', () => {
    const held = planBoard({ '8': [row('1', 'a', 's1')] }, false);
    const pace = { sprints: 3, rows: 5, estimate: 12 };
    const zero = { rows: 0, estimate: 0, unestimated: 0 };
    const moved = applyBoardPatch(held, [], { lifetime: 1, revision: 2, totals: { revision: 2, all: zero, backlog: zero, pace }, sections: [{ rows: [] }] } as unknown as BoardPatch, (r) => r);
    expect(moved.totals.pace).toEqual(pace);
    const kept = applyBoardPatch(moved, [], { lifetime: 1, revision: 3, sections: [{ rows: [] }] } as unknown as BoardPatch, (r) => r);
    expect(kept.totals.pace).toEqual(pace);
  });

  it('keeps a planned sprint\'s rows off the Board screen\'s columns', () => {
    const held = planBoard({ '8': [row('1', 'a', 's1')], '9': [row('2', 'b', 's1')], backlog: [row('3', 'c', 's2')] }, true);
    expect(screenColumns(held).map((c) => c.rows.map((r) => r.card.id))).toEqual([['1'], []]);
    // An unread planned sprint does not hold the columns' totals back.
    expect(screenColumns(planBoard({ '8': [row('1', 'a', 's1')] }, true)).every((c) => c.moreFrom === null && c.total !== null)).toBe(true);
  });

  it('names each list and the sprint it moves a ticket into', () => {
    const held = planBoard({ '8': [row('1', 'a', 's1')], '9': [row('2', 'b', 's1')], backlog: [row('3', 'c', 's2')] }, true);
    expect(listRows(held, 'sprint:9')).toEqual({ name: 'Sprint 9', rows: [held.sections[1].rows[0]] });
    expect(listRows(held, 'backlog')?.name).toBe('the backlog');
    expect(listRows(held, columnList(1))?.rows.map((r) => r.card.id)).toEqual([]);
    expect(listRows(held, 'sprint:7')).toBeNull();
    expect([listSprint('sprint:9'), listSprint('backlog'), listSprint(columnList(0))]).toEqual(['9', null, undefined]);
  });

  it('counts a row with no estimate apart from the points, carried in or out', () => {
    const none = { ...row('1', 'a', 's1'), estimate: null };
    const held = planBoard({ '8': [none, row('2', 'b', 's2')] }, false);
    expect(screenColumns(held).map((c) => c.total)).toEqual([{ rows: 1, estimate: 0, unestimated: 1 }, { rows: 1, estimate: 2, unestimated: 0 }]);
    const total = { rows: 4, estimate: 6, unestimated: 1 };
    expect(withRow(total, none, 1)).toEqual({ rows: 5, estimate: 6, unestimated: 2 });
    expect(withRow(total, row('2', 'b', 's2'), -1)).toEqual({ rows: 3, estimate: 4, unestimated: 1 });
    // A total from a computer that does not count them starts from none.
    expect(withRow({ rows: 1, estimate: 2 }, none, 1)).toEqual({ rows: 2, estimate: 2, unestimated: 1 });
  });

  it('counts a support ticket as no estimate but not as without one, carried in or out', () => {
    const support = { ...row('1', 'a', 's1'), estimate: null, support: true };
    const none = { ...row('3', 'c', 's1'), estimate: null };
    const held = planBoard({ '8': [support, none, row('2', 'b', 's2')] }, false);
    expect(screenColumns(held).map((c) => c.total)).toEqual([{ rows: 2, estimate: 0, unestimated: 1 }, { rows: 1, estimate: 2, unestimated: 0 }]);
    const total = { rows: 4, estimate: 6, unestimated: 1 };
    expect(withRow(total, support, 1)).toEqual({ rows: 5, estimate: 6, unestimated: 1 });
    expect(withRow(total, support, -1)).toEqual({ rows: 3, estimate: 6, unestimated: 1 });
  });
});
