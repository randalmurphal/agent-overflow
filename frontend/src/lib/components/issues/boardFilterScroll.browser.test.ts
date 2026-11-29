// Real-Chromium suite for a filtered Board whose matches are past the
// edge: a filter that leaves every column in view empty scrolls the
// columns to the first one with a match, and one with a match already in
// view moves nothing.

import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { page } from 'vitest/browser';
import { mount, unmount } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import '../../../app.css';
import BoardScreen from './BoardScreen.svelte';
import type { BoardPatch, BoardView, RowView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import type { CardField } from '../../stores/issuesPane.svelte';
import type { CardFilter } from '../../stores/trackerBoardModel';
import { attachTrackerBoard } from '../../stores/trackerBoard.svelte';
import { trackerBoardUpdated } from '../../stores/trackerBoardEvents';
import { HOME_BACKEND } from '../../transport/backendKey';
import { virtualRowsPlaced, waitFor } from '../../../test/helpers/browserFrames';
import { setBindingMock } from '../../../test/mocks/bindings-app';

const mounted: { app: object; host: HTMLElement }[] = [];
const releases: (() => void)[] = [];

beforeEach(async () => {
  await page.viewport(1280, 800);
});

afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
  for (const release of releases.splice(0)) release();
});

const REF = { backend: HOME_BACKEND, projectId: 'p1', connection: 'c1', board: '1' };
const COLUMNS = 7;

function row(i: number, column: number, title: string): RowView {
  return {
    order: `k${String(i).padStart(5, '0')}`,
    card: {
      id: String(i), key: `WEB-${i}`, title, status: { id: `s${column}`, name: `Status ${column}` }, created: 0, updated: 0,
      // The first card names its epic and a label, which a search finds too.
      ...(i === 1 ? { parent: { id: '100', key: 'WEB-100', title: 'Checkout' }, labels: [{ id: 'l1', name: 'billing' }] } : {}),
    },
  } as RowView;
}

/** A board of seven columns, each with one card, the first's titled
 * "near" and the last's "far". */
function board(): BoardView {
  const rows = Array.from({ length: COLUMNS }, (_, c) => [row(c + 1, c, c === 0 ? 'near' : c === COLUMNS - 1 ? 'far' : `Issue ${c}`)]);
  return {
    id: '1', lifetime: 1, revision: 1, totals_revision: 1, name: 'WEB board', plans_sprints: false, estimate: { unit: 'none' }, counts: 'issues',
    columns: rows.map((_, c) => ({ name: `Column ${c}`, statuses: [{ id: `s${c}`, group: 'in_progress' }], total: { rows: 1, estimate: 0 } })),
    sprints: [], all: { rows: COLUMNS, estimate: 0 }, backlog: { rows: 0, estimate: 0 }, sync: { read_at: 1 },
    screen: rows.map((_, column) => ({ kind: 'column', column })),
    sections: rows.map((r, column) => ({ section: { kind: 'column', column }, rows: r, next: null })),
  } as unknown as BoardView;
}

async function mountBoard(): Promise<{ columns: HTMLElement; filter: (words: string[]) => void }> {
  setBindingMock('SubscribeTrackerBoard', async () => ({ id: 'sub', seq: 10, loaded: true, view: board(), poll_every: 10_000 }));
  setBindingMock('SetTrackerSubscriptionVisible', async () => {});
  setBindingMock('ReleaseTrackerSubscription', async () => {});
  const held = attachTrackerBoard(REF, true);
  releases.push(() => held.release());
  await waitFor(() => held.current?.held != null, 'the board held');
  const host = document.createElement('div');
  host.style.cssText = 'position: fixed; top: 0; left: 0; width: 900px; height: 600px; display: flex; flex-direction: column;';
  document.body.appendChild(host);
  const state = new SvelteMap<string, CardFilter>([['filter', { mine: null, words: [] }]]);
  const app = mount(BoardScreen, {
    target: host,
    props: {
      boardKey: held.key, boardRef: REF, get held() { return held.current!.held!; }, firstRead: false, paging: new Set<string>(), sectionErrors: new Map(),
      get filter() { return state.get('filter')!; }, hidden: new Set<CardField>() as ReadonlySet<CardField>, compact: false, shown: true,
      openIssue: null, typed: true, onOpenCard: () => {}, onMoveWithFields: () => {}, ticketProject: () => null, onStartWork: () => {},
    },
  });
  mounted.push({ app, host });
  await virtualRowsPlaced(host);
  const columns = host.querySelector<HTMLElement>('[data-testid="issues-columns"]')!;
  return { columns, filter: (words) => state.set('filter', { mine: null, words }) };
}

function inView(columns: HTMLElement, issue: string): boolean {
  const card = columns.querySelector<HTMLElement>(`[data-testid="issues-card"][data-issue="${issue}"]`);
  if (!card) return false;
  const c = card.getBoundingClientRect();
  const box = columns.getBoundingClientRect();
  return c.left >= box.left && c.right <= box.right;
}

describe('a filtered board', () => {
  it('scrolls to the first column with a match when every column in view has none', async () => {
    const { columns, filter } = await mountBoard();
    expect(columns.scrollWidth, 'the seven columns are wider than the board').toBeGreaterThan(columns.clientWidth);
    expect(columns.scrollLeft).toBe(0);
    expect(inView(columns, String(COLUMNS))).toBe(false);
    filter(['far']);
    await waitFor(() => inView(columns, String(COLUMNS)), 'the matching card in view');
    expect(columns.scrollLeft).toBeGreaterThan(0);
  });

  it('marks the words the search found in a card, and nothing once the search ends', async () => {
    const { columns, filter } = await mountBoard();
    const marks = () => [...columns.querySelectorAll('[data-testid="issues-match"]')].map((el) => el.textContent);
    expect(marks()).toEqual([]);
    filter(['ea']);
    await waitFor(() => marks().length > 0, 'the match marked');
    expect(marks()).toEqual(['ea']);
    expect(columns.querySelector('[data-testid="issues-card-title"]')!.textContent).toBe('near');
    filter(['web-1']);
    await waitFor(() => marks().join() === 'WEB-1', 'the key marked');
    // A card found by its epic or a label marks the word there.
    filter(['checkout']);
    await waitFor(() => marks().join() === 'Checkout', 'the epic marked');
    expect(columns.querySelector('[data-testid="issues-card-parent"] [data-testid="issues-match"]')).not.toBeNull();
    filter(['billing']);
    await waitFor(() => marks().join() === 'billing', 'the label marked');
    expect(columns.querySelector('[data-testid="issues-card-labels"] [data-testid="issues-match"]')).not.toBeNull();
    filter([]);
    await waitFor(() => marks().length === 0, 'the marks gone');
  });

  it('keeps a card\'s height when its time in its status arrives after the card', async () => {
    const patches: ((p: BoardPatch) => void)[] = [];
    setBindingMock('TrackerBoardPatch', () => new Promise<BoardPatch>((resolve) => { patches.push(resolve); }));
    const { columns } = await mountBoard();
    const card = () => columns.querySelector<HTMLElement>('[data-testid="issues-card"][data-issue="2"]')!;
    expect(card().querySelector('[data-testid="issues-card-days"]')).toBeNull();
    const before = card().getBoundingClientRect().height;
    // The ticket's history is read: the board's next patch carries the time.
    const timed = { ...row(2, 1, 'Issue 1') };
    timed.card = { ...timed.card, status_since: Date.now() - 3.5 * 86_400_000 };
    trackerBoardUpdated({ scope: { connection: 'c1', board: '1' }, seq: 11, changed: ['2'] }, HOME_BACKEND);
    await waitFor(() => patches.length === 1, 'the patch read');
    patches[0]({ lifetime: 1, revision: 2, sections: Array.from({ length: COLUMNS }, (_, c) => ({ rows: c === 1 ? [timed] : [] })) } as unknown as BoardPatch);
    await waitFor(() => card().querySelector('[data-testid="issues-card-days"]') !== null, 'the time shown');
    expect(card().querySelector('[data-testid="issues-card-days"]')!.textContent).toBe('3 days in Status 1');
    expect(card().getBoundingClientRect().height).toBe(before);
  });

  it('moves nothing when a column in view holds a match', async () => {
    const { columns, filter } = await mountBoard();
    filter(['near']);
    await waitFor(() => columns.querySelectorAll('[data-testid="issues-card"]').length === 1, 'the board filtered');
    expect(columns.scrollLeft).toBe(0);
    expect(inView(columns, '1')).toBe(true);
  });
});
