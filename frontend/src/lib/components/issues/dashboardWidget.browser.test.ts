// Real-Chromium suite for a dashboard widget's box: a list of many tickets
// scrolls in its own box, so it does not stretch its row of the grid, and
// a widget fills the height of its grid cell, so widgets of one row end
// on one line.

import { afterEach, describe, expect, it } from 'vitest';
import { mount, unmount } from 'svelte';
import '../../../app.css';
import type { RangeView, WidgetValue, WidgetView } from '../../../../bindings/agent-overflow/internal/trackerdash/models';
import DashboardWidget from './DashboardWidget.svelte';
import type { TicketListSource } from './TicketListActions.svelte';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';
import { raf } from '../../../test/helpers/browserFrames';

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
});
