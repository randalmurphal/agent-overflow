// A dashboard widget as rendered: a number with its change against the
// range before, a gap said in words, a widget that counts now never with
// a change mark, a metric's failure said in its place, the table's person
// narrowing and its cells opening their rows, a list's tickets opening,
// and How this is counted in the widget's place.

import { fireEvent, render, within } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';
import type { RangeView, WidgetValue, WidgetView } from '../../../../bindings/agent-overflow/internal/trackerdash/models';
import type { DrillState, LoggedTimeRead } from '../../stores/trackerDashboard.svelte';
import DashboardDrill from './DashboardDrill.svelte';
import DashboardWidget from './DashboardWidget.svelte';
import type { TicketListSource } from './TicketListActions.svelte';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';

const HOW = { words: ['The estimate of the tickets finished in each sprint, averaged.'], counts: 'The points of each sprint added up', range: 'It counts the range\'s sprints.', rules: 'none', sql: 'SELECT 1', reads: ['tickets'] };
const RANGE = { id: 'sprints_5', label: 'Last 5 sprints', periods: [], previous: 'the 5 sprints before' } as unknown as RangeView;

const TICKETS: TicketListSource = { backend: '', connection: 'conn-1', project: 'project-1', writeBlocked: '', threadBlocked: '' };
const SHOWN = ticketWriteSurfaceContext(() => true);

function view(over: Record<string, unknown>): WidgetView {
  return { id: 'pace', title: 'Usual pace', form: 'number', width: 4, unit: 'estimate', good: 'up', how: HOW, ...over } as unknown as WidgetView;
}

function draw(v: WidgetView, value: WidgetValue | undefined, range: RangeView = RANGE, extra: Record<string, unknown> = {}) {
  const onDrill = vi.fn();
  const onPerson = vi.fn();
  const onEpic = vi.fn();
  const onTicket = vi.fn();
  const r = render(DashboardWidget, { props: { view: v, value, range, estimates: 'points', onDrill, onPerson, onEpic, onTicket, tickets: TICKETS, ...extra }, context: SHOWN });
  return { ...r, onDrill, onPerson, onEpic, onTicket };
}

describe('a number', () => {
  it('shows its value and its change from the range before, colored by its good direction, and opens its rows', async () => {
    const { getByTestId, onDrill } = draw(view({}), { id: 'pace', value: { v: 12 }, previous: { v: 9 }, trend: [{ v: 10 }, { v: 14 }] } as WidgetValue);
    expect(getByTestId('dashboard-number-value').textContent).toBe('12');
    const mark = getByTestId('dashboard-change');
    expect(mark.dataset.tone).toBe('good');
    expect(mark.textContent).toContain('Up 3 points from 9, the 5 sprints before');
    // The button's name is its number; the lines under it are its description.
    const described = document.getElementById(getByTestId('dashboard-number').getAttribute('aria-describedby') ?? '');
    expect(described?.textContent?.trim()).toBe('Up 3 points from 9, the 5 sprints before');
    await fireEvent.click(getByTestId('dashboard-number'));
    expect(onDrill).toHaveBeenCalledWith({ widget: 'pace' });
  });

  it('says how many tickets the range before did not count, which could turn its change', () => {
    const { getByTestId } = draw(view({ unit: 'tickets' }), { id: 'pace', value: { v: 1 }, previous: { v: 0.5, nc: 2 } } as WidgetValue);
    expect(getByTestId('dashboard-change').textContent?.trim()).toBe('Up 0.5 tickets from 0.5, the 5 sprints before, 2 not counted then');
  });

  it('says why it is not compared when the range before is a gap', () => {
    const why = 'This computer keeps fewer than 5 finished sprints before these to compare with.';
    const { getByTestId, queryByTestId } = draw(view({}), { id: 'pace', value: { v: 12 }, previous: { gap: true } } as WidgetValue, { ...RANGE, previous_gap: why } as RangeView);
    expect(getByTestId('dashboard-change-gap').textContent).toBe(`Not compared: ${why}`);
    expect(queryByTestId('dashboard-change')).toBeNull();
  });

  it('that counts now shows "Now" and never a change mark, whatever its answer holds', () => {
    const { getByTestId, queryByTestId } = draw(view({ id: 'stuck', now: true, good: 'down', unit: 'tickets' }), { id: 'stuck', value: { v: 4 }, previous: { v: 2 } } as WidgetValue);
    expect(getByTestId('dashboard-now')).toBeTruthy();
    expect(queryByTestId('dashboard-change')).toBeNull();
    expect(queryByTestId('dashboard-change-gap')).toBeNull();
  });
});

describe('a number with tickets not counted', () => {
  function drill(value: object, over: object = {}) {
    const state = {
      target: { widget: 'stuck' },
      page: 0,
      loading: false,
      error: null,
      answer: { title: 'Stuck', value, unit: 'tickets', estimates: 'points', count: 0, tickets: 0, counted: 0, page: 0, pages: 1, rows: [], at: 0, ...over },
    } as unknown as DrillState;
    return render(DashboardDrill, { props: { drill: state, onPage: vi.fn(), onTicket: vi.fn(), tickets: TICKETS, onClose: vi.fn() }, context: SHOWN });
  }

  it('reads in the same words on the tile, a cell\'s tip, the list and the drill', () => {
    const n = { v: 3, nc: 2 };
    const tile = draw(view({ id: 'stuck', unit: 'tickets', now: true }), { id: 'stuck', value: n } as unknown as WidgetValue);
    expect(tile.getByTestId('dashboard-number-value').textContent).toBe('3');
    expect(tile.getByTestId('dashboard-number-not-counted').textContent).toBe('2 not counted');
    expect(tile.getByTestId('dashboard-number').getAttribute('aria-label')).toBe('Usual pace: 3 tickets, 2 not counted. Show its tickets');
    tile.unmount();

    const table = draw(view({ id: 'carrying', form: 'table', unit: 'tickets', bucket: 'person', series: ['To do'] }), {
      id: 'carrying', series: ['To do'], buckets: [{ key: 'acct-1', label: 'User 1', cells: [n], total: n }],
    } as unknown as WidgetValue);
    expect(table.getByTestId('dashboard-cell').getAttribute('title')).toBe('User 1, To do: 3 tickets, 2 not counted');
    table.unmount();

    const list = draw(view({ id: 'stuck_list', form: 'list', unit: 'tickets', now: true }), { id: 'stuck_list', tickets: [], not_counted: 2 } as unknown as WidgetValue);
    expect(list.getByTestId('dashboard-not-counted').textContent).toBe('2 not counted');
    list.unmount();

    const d = drill(n);
    expect(d.getByTestId('dashboard-drill-value').textContent).toBe('3 tickets');
    expect(d.getByTestId('dashboard-drill-value-not-counted').textContent).toBe('2 not counted');
  });

  it('names the drill by its whole title, which wraps, and leaves out a count of tickets its value already says', () => {
    const title = 'Committed, added, removed and completed, Sprint E, Added';
    const same = drill({ v: 3 }, { title, count: 3, tickets: 3 });
    expect(same.getByRole('dialog', { name: title })).toBeTruthy();
    const heading = same.getByTestId('dashboard-drill-heading');
    expect(heading.textContent).toBe(title);
    expect(heading.className).not.toContain('truncate');
    expect(same.getByTestId('dashboard-drill-value').textContent).toBe('3 tickets');
    expect(same.queryByTestId('dashboard-drill-count')).toBeNull();
    same.unmount();

    // Rows beside the tickets, or a value in another unit, still say the count.
    const rows = drill({ v: 3 }, { count: 4, tickets: 3 });
    expect(rows.getByTestId('dashboard-drill-count').textContent).toBe('4 rows, 3 tickets');
    rows.unmount();
    const points = drill({ v: 3 }, { unit: 'estimate', count: 3, tickets: 3 });
    expect(points.getByTestId('dashboard-drill-value').textContent).toBe('3 points');
    expect(points.getByTestId('dashboard-drill-count').textContent).toBe('3 tickets');
  });

  it('lists a ticket that counts twice as two rows with their periods, and says so in its header', () => {
    // A key that two rows share is repaired and reported, never drawn
    // silently; each row has its own.
    const reported = vi.fn();
    vi.stubGlobal('reportError', reported);
    const row = { id: '10002', key: 'WEB-2', title: 'Second story', status: 'Done', counted: true, value: 5 };
    const d = drill({ v: 10 }, {
      unit: 'estimate',
      count: 2,
      tickets: 1,
      counted: 2,
      rows: [{ ...row, row: 0, period: 'WEB Sprint 5' }, { ...row, row: 1, period: 'WEB Sprint 6' }],
    });
    expect(d.getByTestId('dashboard-drill-count').textContent).toBe('2 rows, 1 ticket');
    expect(d.getAllByTestId('dashboard-drill-period').map((e) => e.textContent)).toEqual(['WEB Sprint 5', 'WEB Sprint 6']);
    expect(d.getAllByTestId('dashboard-drill-row-value').map((e) => e.textContent)).toEqual(['5 points', '5 points']);
    expect(reported).not.toHaveBeenCalled();
    vi.unstubAllGlobals();
  });

  it('heads each group of a drill\'s rows with its name, its rows over every page and its own number, and no heading for one group', () => {
    const row = { status: 'Done', counted: true };
    const rows = [
      { ...row, row: 0, id: '10001', key: 'WEB-1', title: 'First story', value: 5, series: 'Finished tickets' },
      { ...row, row: 1, id: '10001', key: 'WEB-1', title: 'First story', value: 0.5, series: 'Review credit', note: '10% of 5 points for commented, logged time' },
      { ...row, row: 2, id: '10002', key: 'WEB-2', title: 'Second story', counted: false, series: 'Review credit', note: 'who worked on it is not read yet' },
      { ...row, row: 3, id: '10001', key: 'WEB-1', title: 'First story', value: 0, series: 'Review credit', heading: 'Acted but did not qualify', note: 'no credit: commented; needs 2 of commented, logged time' },
    ];
    const groups = [
      { series: 'Finished tickets', value: { v: 1 }, rows: 1 },
      { series: 'Review credit', value: { v: 0.1, nc: 1 }, rows: 7 },
      { series: 'Review credit', heading: 'Acted but did not qualify', value: { v: 0 }, rows: 1 },
    ];
    const d = drill({ v: 1.1, nc: 1 }, { unit: 'estimate', count: 9, tickets: 2, counted: 8, rows, groups });
    const heads = d.getAllByTestId('dashboard-drill-group');
    expect(heads.map((h) => within(h).getByTestId('dashboard-drill-group-name').textContent)).toEqual(['Finished tickets', 'Review credit', 'Review credit · Acted but did not qualify']);
    expect(heads.map((h) => within(h).getByTestId('dashboard-drill-group-rows').textContent)).toEqual(['1 row', '7 rows', '1 row']);
    expect(heads.map((h) => h.textContent?.replace(/\s+/g, ' ').trim())).toEqual([
      'Finished tickets 1 row 1 point',
      'Review credit 7 rows 0.1 points 1 not counted',
      'Review credit · Acted but did not qualify 1 row 0 points',
    ]);
    // Each heading sits before its group's first row.
    const order = [...d.getByTestId('dashboard-drill-rows').querySelectorAll('[data-testid="ticket-list-group"], [data-testid="dashboard-drill-row"]')].map((e) => (e as HTMLElement).dataset.testid);
    expect(order).toEqual(['ticket-list-group', 'dashboard-drill-row', 'ticket-list-group', 'dashboard-drill-row', 'dashboard-drill-row', 'ticket-list-group', 'dashboard-drill-row']);
    d.unmount();
    const one = drill({ v: 1 }, { unit: 'estimate', count: 1, tickets: 1, counted: 1, rows: rows.slice(0, 1), groups: groups.slice(0, 1) });
    expect(one.queryByTestId('dashboard-drill-group')).toBeNull();
  });

  it('says in the drill that the board\'s first read has not finished, from its answer', () => {
    const d = drill({ v: 1 }, { reading: true });
    expect(d.getByTestId('dashboard-drill-reading').textContent).toBe("This board's first read has not finished: these numbers count the tickets read so far.");
    d.unmount();
    expect(drill({ v: 1 }).queryByTestId('dashboard-drill-reading')).toBeNull();
  });

  it('is not known when it counted nothing, with no change mark, on the tile and in the drill', () => {
    const tile = draw(view({ unit: 'tickets' }), { id: 'pace', value: { nc: 2 }, previous: { v: 1 } } as unknown as WidgetValue);
    expect(tile.getByTestId('dashboard-number-value').textContent).toBe('Not known');
    expect(tile.getByTestId('dashboard-number-not-counted').textContent).toBe('2 not counted');
    expect(tile.queryByTestId('dashboard-change')).toBeNull();
    tile.unmount();
    const d = drill({ nc: 2 });
    expect(d.getByTestId('dashboard-drill-value').textContent).toBe('Not known');
    expect(d.getByTestId('dashboard-drill-value-not-counted').textContent).toBe('2 not counted');
  });
});

it('says beside a widget of credit that the last read of who worked on the tickets failed, and nothing without it', () => {
  const sentence = 'Credit may not count everything: the last read of who worked on the tickets failed. Jira refused the request: 401 Unauthorized.';
  const failing = draw(view({}), { id: 'pace', value: { v: 12 }, evidence: sentence } as WidgetValue);
  expect(failing.getByTestId('dashboard-widget-evidence').textContent).toBe(sentence);
  failing.unmount();
  expect(draw(view({}), { id: 'pace', value: { v: 12 } } as WidgetValue).queryByTestId('dashboard-widget-evidence')).toBeNull();
});

it('says why its metric failed, in its place', () => {
  const { getByTestId, queryByTestId } = draw(view({}), { id: 'pace', error: 'The query read more than 20,000 rows, the limit for one widget.' } as WidgetValue);
  expect(getByTestId('dashboard-widget-error').textContent).toBe('The query read more than 20,000 rows, the limit for one widget.');
  expect(queryByTestId('dashboard-number')).toBeNull();
});

it('shows How this is counted in its place, and its numbers again when turned off', async () => {
  const { getByTestId, queryByTestId } = draw(view({}), { id: 'pace', value: { v: 12 } } as WidgetValue);
  await fireEvent.click(getByTestId('dashboard-how-toggle'));
  expect(getByTestId('dashboard-how').textContent).toContain('Rules it reads: none.');
  expect(getByTestId('dashboard-how-sql').textContent).toBe('SELECT 1');
  expect(queryByTestId('dashboard-number')).toBeNull();
  await fireEvent.click(getByTestId('dashboard-how-toggle'));
  expect(getByTestId('dashboard-number')).toBeTruthy();
});

it('narrows the page to a table\'s person and opens a cell\'s rows', async () => {
  const v = view({ id: 'carrying', title: 'Who is carrying what', form: 'table', bucket: 'person', series: ['To do', 'Doing', 'Done'] });
  const value = {
    id: 'carrying',
    series: ['To do', 'Doing', 'Done'],
    buckets: [{ key: 'acct-1', label: 'User 1', cells: [{ v: 3 }, { v: 2 }, {}], total: { v: 5 } }, { key: '', label: 'Unassigned', cells: [{ v: 1 }, {}, {}], total: { v: 1 } }],
    more: 2,
    not_counted: 1,
  } as unknown as WidgetValue;
  const { getAllByTestId, getByTestId, onPerson, onDrill } = draw(v, value);
  const rows = getAllByTestId('dashboard-table-row');
  // Unassigned narrows nothing.
  expect(within(rows[1]).queryByTestId('dashboard-table-label')).toBeNull();
  await fireEvent.click(within(rows[0]).getByTestId('dashboard-table-label'));
  expect(onPerson).toHaveBeenCalledWith({ id: 'acct-1', label: 'User 1' });
  await fireEvent.click(within(rows[0]).getAllByTestId('dashboard-cell')[1]);
  expect(onDrill).toHaveBeenCalledWith({ widget: 'carrying', cell: { bucket: 'acct-1', series: 'Doing' } });
  await fireEvent.click(within(rows[0]).getByTestId('dashboard-cell-total'));
  expect(onDrill).toHaveBeenLastCalledWith({ widget: 'carrying', cell: { bucket: 'acct-1', series: '' } });
  expect(getByTestId('dashboard-more').textContent).toBe('2 more people');
  // More opens the rows of the people the table left out.
  await fireEvent.click(getByTestId('dashboard-more'));
  expect(onDrill).toHaveBeenLastCalledWith({ widget: 'carrying', rest: true });
  // Its "not counted" opens the whole table.
  await fireEvent.click(getByTestId('dashboard-not-counted'));
  expect(onDrill).toHaveBeenLastCalledWith({ widget: 'carrying' });
  // Unassigned's cell opens Unassigned's rows of its series, its key empty.
  await fireEvent.click(within(rows[1]).getAllByTestId('dashboard-cell')[0]);
  expect(onDrill).toHaveBeenLastCalledWith({ widget: 'carrying', cell: { bucket: '', series: 'To do' } });
});

it('opens a listed ticket, and the rest and the uncounted in the drill', async () => {
  const v = view({ id: 'stuck_list', title: 'Stuck tickets', form: 'list', now: true, unit: 'tickets' });
  const value = {
    id: 'stuck_list',
    tickets: [{ row: 0, id: '10001', key: 'WEB-1', title: 'First story', status: 'In Progress', counted: true, note: '9 days in In Progress' }],
    more: 3,
    not_counted: 1,
  } as unknown as WidgetValue;
  const { getByTestId, onTicket, onDrill } = draw(v, value);
  await fireEvent.click(getByTestId('dashboard-list-row'));
  expect(onTicket).toHaveBeenCalledWith(expect.objectContaining({ id: '10001', key: 'WEB-1' }));
  expect(getByTestId('dashboard-not-counted').textContent).toBe('1 not counted');
  await fireEvent.click(getByTestId('dashboard-more'));
  expect(onDrill).toHaveBeenCalledWith({ widget: 'stuck_list' });
});

describe('a chart of the sprint\'s days', () => {
  const day = (key: string, label: string, v: object, over: object = {}) => ({ key, label, cells: [v], total: v, ...over });
  const burn = view({ id: 'burndown', title: 'Burndown', form: 'line', bucket: 'day', unit: 'estimate', good: 'down', width: 6, pace: true });
  const buckets = [
    day('day:start', 'Start', { v: 12 }),
    day('day:2026-11-23', 'Nov 23', { v: 10, nc: 1 }),
    day('day:2026-11-24', 'Nov 24', { v: 7 }, { partial: true }),
    day('day:2026-11-25', 'Nov 25', {}, { last: true }),
  ];

  it('names the sprint it counted in How this is counted, and says why it has no days', async () => {
    const counted = draw(burn, { id: 'burndown', series: [''], buckets, range_words: 'It counts WEB Sprint 9 at its start and at the end of each working day; the range does not change it.' } as unknown as WidgetValue);
    await fireEvent.click(counted.getByTestId('dashboard-how-toggle'));
    expect(counted.getByTestId('dashboard-how').textContent).toContain('It counts WEB Sprint 9 at its start');
    counted.unmount();
    const none = draw(burn, { id: 'burndown', note: 'No sprint is active on this board.' } as unknown as WidgetValue);
    expect(none.getByTestId('dashboard-widget-note').textContent).toBe('No sprint is active on this board.');
    expect(none.queryByTestId('dashboard-line')).toBeNull();
  });

  it('says a chart whose periods hold no number has nothing to count, in place of empty axes', () => {
    const empty = [day('sprint:1', 'Sprint 1', {}), day('sprint:2', 'Sprint 2', { gap: true })];
    const line = draw(view({ id: 'cycle', title: 'Days from start to done, by sprint', form: 'line', bucket: 'sprint', unit: 'days', width: 6 }), { id: 'cycle', series: [''], buckets: empty } as unknown as WidgetValue);
    expect(line.getByTestId('dashboard-widget-empty').textContent).toBe('Nothing to count.');
    expect(line.queryByTestId('dashboard-line')).toBeNull();
    line.unmount();
    const bars = draw(view({ id: 'done', title: 'Finished per sprint', form: 'bars', bucket: 'sprint', unit: 'estimate', width: 6 }), { id: 'done', series: [''], buckets: empty } as unknown as WidgetValue);
    expect(bars.getByTestId('dashboard-widget-empty').textContent).toBe('Nothing to count.');
    bars.unmount();
    // A period that counts zero is a number.
    const zero = draw(view({ id: 'done', title: 'Finished per sprint', form: 'bars', bucket: 'sprint', unit: 'estimate', width: 6 }), { id: 'done', series: [''], buckets: [day('sprint:1', 'Sprint 1', { v: 0 })] } as unknown as WidgetValue);
    expect(zero.queryByTestId('dashboard-widget-empty')).toBeNull();
    expect(zero.getByTestId('dashboard-bars')).toBeInTheDocument();
  });

  it('draws an even pace for the burndown alone, not for any line of days', () => {
    const value = { id: 'burndown', series: [''], buckets } as unknown as WidgetValue;
    const paced = draw(burn, value);
    expect(paced.getByTestId('dashboard-legend').textContent).toContain('On pace');
    paced.unmount();
    const made = draw(view({ id: 'w_1', title: 'Made per day', form: 'line', bucket: 'day', unit: 'tickets', width: 6 }), { ...value, id: 'w_1' } as WidgetValue);
    expect(made.queryByTestId('dashboard-legend')).toBeNull();
  });
});

it('adds no total to a table whose series overlap', () => {
  const value = {
    id: 'sprint_scope',
    series: ['Committed', 'Added', 'Removed', 'Completed'],
    buckets: [{ key: 'sprint:1', label: 'WEB Sprint 1', cells: [{ v: 6 }, { v: 7 }, { v: 3 }, { v: 3 }], total: { v: 19 } }],
  } as unknown as WidgetValue;
  const v = { id: 'sprint_scope', title: 'Committed, added, removed and completed', form: 'table', bucket: 'sprint', series: value.series };
  const overlapping = draw(view({ ...v, overlap: true }), value);
  expect(overlapping.queryByTestId('dashboard-cell-total')).toBeNull();
  expect(overlapping.getByTestId('dashboard-table').textContent).not.toContain('Total');
  overlapping.unmount();
  expect(draw(view(v), value).getByTestId('dashboard-cell-total')).toBeTruthy();
});

it('compares a state with what held when the range began, not with the range before', () => {
  const { getByTestId } = draw(view({ id: 'stuck', state: true, good: 'down', unit: 'tickets' }), { id: 'stuck', value: { v: 4 }, previous: { v: 2, nc: 1 } } as WidgetValue);
  expect(getByTestId('dashboard-change').textContent?.trim()).toBe('Up 2 tickets from 2, when the range began, 1 not counted then');
  expect(getByTestId('dashboard-change').dataset.tone).toBe('bad');
});

describe('your logged time', () => {
  const logged = view({ id: 'logged', title: 'Logged', unit: 'time', how: { ...HOW, reads: ['worklogs'] } });
  const unread = { id: 'logged', value: { ur: 2 }, unread: ['2026-11-24', '2026-11-25'] } as unknown as WidgetValue;
  function read(over: Partial<LoggedTimeRead> = {}): LoggedTimeRead {
    return { reading: false, failure: '', retry: vi.fn(), ...over };
  }

  it('says it is reading in place of a number that will change', () => {
    const w = draw(logged, unread, RANGE, { logged: read({ reading: true }) });
    expect(w.getByTestId('dashboard-widget-reading').textContent).toBe('Reading your logged time…');
    expect(w.queryByTestId('dashboard-number')).toBeNull();
    w.unmount();
    const counted = draw(logged, { id: 'logged', value: { v: 3600 } } as WidgetValue, RANGE, { logged: read({ reading: true }) });
    expect(counted.queryByTestId('dashboard-widget-reading')).toBeNull();
    expect(counted.getByTestId('dashboard-number-value').textContent).toBe('1h');
  });

  it('is not known with the days not read, and after a failed read says why and reads again on the person\'s press', async () => {
    const r = read({ failure: 'Jira asked to wait' });
    const w = draw(logged, unread, RANGE, { logged: r });
    expect(w.getByTestId('dashboard-number-value').textContent).toBe('Not known');
    expect(w.getByTestId('dashboard-number-not-read').textContent).toBe('2 days not read');
    expect(w.getByTestId('dashboard-widget-unread').textContent).toContain('Not known: 2 days not read of your logged time. Jira asked to wait');
    await fireEvent.click(w.getByTestId('dashboard-widget-unread-retry'));
    expect(r.retry).toHaveBeenCalledTimes(1);
    w.unmount();
  });

  it('keeps a known number beside why reading it again failed, with Read again', async () => {
    const r = read({ failure: 'Jira asked to wait.' });
    const w = draw(logged, { id: 'logged', value: { v: 3600 } } as WidgetValue, RANGE, { logged: r });
    expect(w.getByTestId('dashboard-number-value').textContent).toBe('1h');
    expect(w.getByTestId('dashboard-widget-unread').textContent).toContain('Your logged time was not read again: Jira asked to wait.');
    await fireEvent.click(w.getByTestId('dashboard-widget-unread-retry'));
    expect(r.retry).toHaveBeenCalledTimes(1);
    w.unmount();
    const fine = draw(logged, { id: 'logged', value: { v: 3600 } } as WidgetValue, RANGE, { logged: read() });
    expect(fine.queryByTestId('dashboard-widget-unread')).toBeNull();
    fine.unmount();
    const other = draw(view({}), { id: 'pace', value: { v: 2 } } as WidgetValue, RANGE, { logged: read({ failure: 'Jira asked to wait.' }) });
    expect(other.queryByTestId('dashboard-widget-unread')).toBeNull();
  });

  it('offers Read again for days still not read when no read is out and none failed', async () => {
    const r = read();
    const w = draw(logged, unread, RANGE, { logged: r });
    expect(w.getByTestId('dashboard-widget-unread').textContent).toContain('Not known: 2 days not read of your logged time.');
    expect(w.getByTestId('dashboard-widget-unread').textContent).not.toContain('undefined');
    await fireEvent.click(w.getByTestId('dashboard-widget-unread-retry'));
    expect(r.retry).toHaveBeenCalledTimes(1);
    w.unmount();
    const reading = draw(logged, unread, RANGE, { logged: read({ reading: true }) });
    expect(reading.queryByTestId('dashboard-widget-unread')).toBeNull();
  });

  it('says a list that counts days older than the logged time kept is not known, with nothing to read again', () => {
    const list = view({ id: 'logged', title: 'Logged on', form: 'list', unit: 'time', how: { ...HOW, reads: ['worklogs'] } });
    const old = { id: 'logged', tickets: [{ row: 0, key: 'WEB-1', title: 'One' }], old: true } as unknown as WidgetValue;
    const w = draw(list, old, RANGE, { logged: read({ failure: 'Jira asked to wait.' }) });
    expect(w.getByTestId('dashboard-widget-unread').textContent?.trim()).toBe('Not known: it counts days older than the logged time kept.');
    expect(w.queryByTestId('dashboard-widget-unread-retry')).toBeNull();
    w.unmount();
    const whole = draw(list, { ...old, old: undefined } as unknown as WidgetValue, RANGE, { logged: read() });
    expect(whole.queryByTestId('dashboard-widget-unread')).toBeNull();
  });

  it('says an empty chart or list of it is not known while its days are not read, and nothing to count once they are', () => {
    const r = read();
    const ranked = view({ id: 'logged', title: 'By assignee', form: 'bars', bucket: 'person', unit: 'time', how: { ...HOW, reads: ['worklogs'] } });
    const list = view({ id: 'logged', title: 'Logged on', form: 'list', unit: 'time', how: { ...HOW, reads: ['worklogs'] } });
    for (const [v, empty] of [[ranked, 'Nothing to count.'], [list, 'No tickets.']] as const) {
      const cold = draw(v, { id: 'logged', unread: ['2026-11-24', '2026-11-25'] } as unknown as WidgetValue, RANGE, { logged: r });
      expect(cold.queryByTestId('dashboard-widget-empty')).toBeNull();
      expect(cold.getByTestId('dashboard-widget-unread').textContent).toContain('Not known: 2 days not read of your logged time.');
      cold.unmount();
      const old = draw(v, { id: 'logged', old: true } as WidgetValue, RANGE, { logged: r });
      expect(old.queryByTestId('dashboard-widget-empty')).toBeNull();
      expect(old.getByTestId('dashboard-widget-unread').textContent?.trim()).toBe('Not known: it counts days older than the logged time kept.');
      old.unmount();
      const read_ = draw(v, { id: 'logged' } as WidgetValue, RANGE, { logged: r });
      expect(read_.getByTestId('dashboard-widget-empty').textContent).toBe(empty);
      expect(read_.queryByTestId('dashboard-widget-unread')).toBeNull();
      read_.unmount();
    }
  });

  it('offers no Read again beside a number older than the logged time kept, which says so in its place', () => {
    const w = draw(logged, { id: 'logged', value: { old: true }, trend: [{ old: true }, { ur: 1 }], unread: ['2026-11-25'] } as unknown as WidgetValue, RANGE, { logged: read({ failure: 'Jira asked to wait.' }) });
    expect(w.getByTestId('dashboard-number-value').textContent).toBe('Not known');
    expect(w.getByTestId('dashboard-number-not-read').textContent).toBe('older than the logged time kept');
    expect(w.queryByTestId('dashboard-widget-unread')).toBeNull();
  });

  it('says in How this is counted which days of it the page reads', async () => {
    const w = draw(logged, { id: 'logged', value: { v: 3600 } } as WidgetValue);
    await fireEvent.click(w.getByTestId('dashboard-how-toggle'));
    expect(w.getByTestId('dashboard-how-worklogs').textContent).toBe('It counts your own logged time, and its numbers are known once every day of the last 182 days up to today is read. While a widget of it is counted, its computer reads from the tracker the days not read yet, 31 days a read, and the newest 31 days again at most once every 5 minutes; once it starts, it reads them all even if this page closes. After a read fails it reads nothing more on its own until Read again or Refresh, which read every day again. A day before those 182 is not read, so a number that counts one is not known.');
    w.unmount();
    const tickets = draw(view({}), { id: 'pace', value: { v: 2 } } as WidgetValue);
    await fireEvent.click(tickets.getByTestId('dashboard-how-toggle'));
    expect(tickets.queryByTestId('dashboard-how-worklogs')).toBeNull();
  });

  it('says in the drill the days it could not read', () => {
    const state = {
      target: { widget: 'logged' },
      page: 0,
      loading: false,
      error: null,
      answer: { title: 'Logged', value: { v: 3600, ur: 1 }, unit: 'time', estimates: 'points', count: 0, tickets: 0, counted: 0, page: 0, pages: 1, rows: [], at: 0 },
    } as unknown as DrillState;
    const d = render(DashboardDrill, { props: { drill: state, onPage: vi.fn(), onTicket: vi.fn(), tickets: TICKETS, onClose: vi.fn() }, context: SHOWN });
    expect(d.getByTestId('dashboard-drill-value').textContent).toBe('1h');
    expect(d.getByTestId('dashboard-drill-value-not-read').textContent).toBe('1 day not read');
  });
});

it('says in How this is counted that a count of threads is the board\'s computer\'s', async () => {
  const threads = draw(view({ how: { ...HOW, reads: ['tickets', 'threads'] } }), { id: 'pace', value: { v: 2 } } as WidgetValue, RANGE, { computer: 'build-box' });
  await fireEvent.click(threads.getByTestId('dashboard-how-toggle'));
  expect(threads.getByTestId('dashboard-how-threads').textContent).toBe("It counts the threads on build-box linked to these tickets; a ticket's Work lists those of every attached computer.");
  threads.unmount();
  const tickets = draw(view({}), { id: 'pace', value: { v: 2 } } as WidgetValue, RANGE, { computer: 'build-box' });
  await fireEvent.click(tickets.getByTestId('dashboard-how-toggle'));
  expect(tickets.queryByTestId('dashboard-how-threads')).toBeNull();
});
