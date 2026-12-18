// Real-Chromium suite for a dashboard widget's box: a list of many tickets
// scrolls in its own box, so it does not stretch its row of the grid, and
// a widget fills the height of its grid cell, so widgets of one row end
// on one line.

import { afterEach, describe, expect, it } from 'vitest';
import { mount, unmount } from 'svelte';
import '../../../app.css';
import { inPaneStrip } from '../../../test/helpers/paneStrip';
import type { RangeView, WidgetValue, WidgetView } from '../../../../bindings/agent-overflow/internal/trackerdash/models';
import DashboardWidget from './DashboardWidget.svelte';
import type { TicketListSource } from './TicketListActions.svelte';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';
import DashboardScreen from './DashboardScreen.svelte';
import { pickDashboardNext } from '../../stores/trackerDashboard.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { raf, waitFor } from '../../../test/helpers/browserFrames';

const mounted: { app: object; host: HTMLElement }[] = [];

afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
});

const HOW = { words: ['The tickets that have not moved.'], counts: 'Tickets', range: 'It counts now.', rules: 'none', sql: 'SELECT 1', reads: ['tickets'] };
const RANGE = { id: 'sprints_5', label: 'Last 5 sprints', periods: [], previous: 'the 5 sprints before' } as unknown as RangeView;
const TICKETS: TicketListSource = { backend: '', connection: 'conn-1', project: 'project-1', writeBlocked: '', threadBlocked: '' };

function widget(target: HTMLElement, view: Record<string, unknown>, value: unknown): void {
  const app = mount(DashboardWidget, {
    target,
    context: ticketWriteSurfaceContext(() => true),
    props: {
      view: { how: HOW, width: 6, unit: 'tickets', ...view } as unknown as WidgetView, value: value as WidgetValue, range: RANGE, estimates: 'points',
      onDrill() {}, onPerson() {}, onEpic() {}, onTicket() {}, tickets: TICKETS,
    },
  });
  mounted.push({ app, host: target });
}

it('reveals a requested widget in the dashboard only', async () => {
  const host = document.createElement('div');
  host.style.cssText = 'display:flex;flex-direction:column;width:700px;height:400px';
  document.body.append(host);
  const strip = inPaneStrip(host);
  const board = { backend: HOME_BACKEND, projectId: 'p1', connection: 'conn-1', board: '1' };
  const widgets = Array.from({ length: 12 }, (_, i) => ({
    id: 'w' + i, title: 'Count ' + i, width: 12, unit: 'tickets', form: 'number', how: HOW, now: true,
  }));
  const dashboard = { id: 'kept', title: 'Mine', default_range: RANGE.id, ranges: [RANGE], widgets };
  setBindingMock('TrackerDashboards', async () => ({ dashboards: [dashboard], proposals: [], ask: '' }));
  setBindingMock('EvaluateTrackerDashboard', async () => ({
    at: 1, range: RANGE, estimates: 'points', widgets: widgets.map(({ id }) => ({ id, value: { v: 1 } })),
  }));
  pickDashboardNext(board, dashboard.id, 'w6');
  const app = mount(DashboardScreen, { target: host, props: {
    source: { backend: HOME_BACKEND, board, subscription: 'sub', changes: 0, dashboards: 0 },
    boardName: 'Web', pins: [], shown: true, compact: false, computerName: 'Here', onOpenTicket() {},
  } });
  mounted.push({ app, host });
  const grid = () => host.querySelector<HTMLElement>('[data-testid="dashboard-grid"]');
  await waitFor(() => !!grid()?.parentElement?.scrollTop, 'the dashboard scroll');
  const selected = host.querySelector<HTMLElement>('[data-widget-cell="w6"]')!;
  expect(Math.abs(selected.getBoundingClientRect().top - grid()!.parentElement!.getBoundingClientRect().top)).toBeLessThanOrEqual(1);
  expect(strip.scrollLeft).toBe(0);
});

describe('a dashboard widget\'s box', () => {
  it('scrolls a list of 50 tickets in its own box and fills its grid cell beside it', async () => {
    const grid = document.createElement('div');
    grid.style.cssText = 'display: grid; grid-template-columns: 1fr 1fr; gap: 8px; width: 900px;';
    const cells = [document.createElement('div'), document.createElement('div')];
    for (const c of cells) grid.append(c);
    document.body.append(grid);
    mounted.push({ app: {}, host: grid });
    const rows = Array.from({ length: 50 }, (_, i) => ({ row: i, id: String(10_000 + i), key: `WEB-${i}`, title: `Issue ${i}`, status: 'In Progress', counted: true, note: '9 days in In Progress' }));
    widget(cells[0], { id: 'stuck_list', title: 'Stuck tickets', form: 'list', now: true }, { id: 'stuck_list', tickets: rows });
    widget(cells[1], { id: 'pace', title: 'Usual pace', form: 'number', unit: 'estimate', good: 'up' }, { id: 'pace', value: { v: 12 } });
    await raf();
    const list = cells[0].querySelector<HTMLElement>('[data-testid="dashboard-list"]')!;
    expect(list.querySelectorAll('[data-testid="dashboard-list-row"]')).toHaveLength(50);
    expect(list.clientHeight, 'the list is held to about twelve rows').toBeLessThanOrEqual(352);
    expect(list.scrollHeight, 'and scrolls to the rest').toBeGreaterThan(list.clientHeight);
    const [long, short] = cells.map((c) => c.querySelector<HTMLElement>('[data-testid="dashboard-widget"]')!.getBoundingClientRect());
    expect(long.height).toBeLessThan(480);
    expect(short.height, 'the widget beside it ends on the same line').toBeCloseTo(long.height, 0);
  });

  it('gives a chart of periods the height its tile has left over, and its own height in a tile of its own', async () => {
    const buckets = [1, 2, 3].map((n) => ({ key: `sprint:${n}`, label: `Sprint ${n}`, cells: [{ v: n * 3 }], total: { v: n * 3 } }));
    const chart = (target: HTMLElement) => widget(target, { id: 'done', title: 'Finished per sprint', form: 'bars', bucket: 'sprint', unit: 'estimate' }, { id: 'done', series: [''], buckets });
    const tall = document.createElement('div');
    tall.style.cssText = 'width: 440px; height: 420px;';
    const own = document.createElement('div');
    own.style.cssText = 'width: 440px;';
    document.body.append(tall, own);
    chart(tall);
    chart(own);
    await raf();
    await raf();
    const plot = (host: HTMLElement) => host.querySelector<HTMLElement>('[data-testid="dashboard-plot"]')!;
    const tile = (host: HTMLElement) => host.querySelector<HTMLElement>('[data-testid="dashboard-widget"]')!.getBoundingClientRect();
    expect(tile(tall).height).toBe(420);
    expect(plot(tall).clientHeight).toBeGreaterThan(300);
    expect(plot(tall).querySelector('svg')!.getAttribute('height')).toBe(String(plot(tall).clientHeight));
    expect(plot(tall).getBoundingClientRect().bottom).toBeLessThanOrEqual(tile(tall).bottom);
    expect(plot(own).clientHeight).toBe(168);
  });

  it('gives each row of a chart of names its whole total on one line, inside the tile, and a long name its room', async () => {
    const names = ['Checkout and payments rework for the web', 'Search', 'Mobile'];
    const buckets = names.map((label, i) => ({ key: `epic:${i}`, label, cells: [{ v: 54 - i * 20 }], total: { v: 54 - i * 20 } }));
    const host = document.createElement('div');
    host.style.cssText = 'width: 640px;';
    document.body.append(host);
    widget(host, { id: 'epics', title: 'Open work by epic', form: 'bars', bucket: 'epic', unit: 'estimate' }, { id: 'epics', series: [''], buckets });
    await raf();
    await raf();
    const box = host.querySelector<HTMLElement>('[data-testid="dashboard-bars"]')!.getBoundingClientRect();
    const totals = [...host.querySelectorAll<HTMLElement>('[data-testid="dashboard-bar-total"]')];
    expect(totals.map((t) => t.textContent)).toEqual(['54 points', '34 points', '14 points']);
    for (const t of totals) {
      expect(t.scrollWidth, 'the total is not cut').toBeLessThanOrEqual(t.clientWidth);
      expect(t.getBoundingClientRect().height, 'on one line').toBeLessThan(20);
      expect(t.getBoundingClientRect().right).toBeLessThanOrEqual(box.right + 0.5);
    }
    const label = host.querySelector<HTMLElement>('[data-testid="dashboard-bar-label"]')!;
    expect(label.scrollWidth, 'the long name is whole').toBeLessThanOrEqual(label.clientWidth);
  });
});
