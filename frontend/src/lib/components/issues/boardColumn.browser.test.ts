// Real-Chromium suite for a Board column: a column of 2,000 cards mounts
// the cards near the viewport only, and a column held in part asks for its
// next page as the reader nears the end of what is held, not before, and
// not while a page is being read or a filter reads the column whole.

import { afterEach, describe, expect, it, vi } from 'vitest';
import { mount, unmount } from 'svelte';
import '../../../app.css';
import BoardColumn from './BoardColumn.svelte';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';
import type { RowView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import type { ScreenColumn } from '../../stores/trackerBoardModel';
import type { CardField } from '../../stores/issuesPane.svelte';
import { waitFor } from '../../../test/helpers/browserFrames';
import { expectClearOfScrollbar, expectReaderThumb } from '../../../test/helpers/listScrollbar';
import { rawProps } from '../../../test/helpers/rawProps.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';

const VIEWPORT_PX = 600;
// The viewport plus the virtualizer's overscan on each side, in cards of
// at least 70px, with slack: far below the thousands held.
const MOUNTED_BOUND = 60;

const mounted: { app: object; host: HTMLElement }[] = [];

afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
});

function card(i: number): RowView {
  return {
    order: `k${String(i).padStart(5, '0')}`,
    estimate: 3,
    card: {
      id: String(i), key: `WEB-${i}`, title: `Issue ${i} with a title long enough to wrap onto a second line of the card`,
      status: { id: 's1', name: 'To Do' }, created: 0, updated: 0,
      assignee: { id: 'acc-user1', name: 'User 1' }, labels: [{ id: 'l', name: 'backend' }],
    },
  } as RowView;
}

function column(rows: RowView[], more: boolean): ScreenColumn {
  return { name: 'To Do', statusGroups: ['todo'], rows, moreFrom: more ? 0 : null, total: { rows: more ? rows.length + 500 : rows.length, estimate: 0 }, counted: rows.length, unread: false };
}

function mountColumn(rows: RowView[], more: boolean) {
  const host = document.createElement('div');
  host.style.cssText = `position: fixed; top: 0; left: 0; width: 320px; height: ${VIEWPORT_PX}px; display: flex;`;
  document.body.appendChild(host);
  const asks: number[] = [];
  const props = rawProps({
    column: column(rows, more),
    rows: rows as readonly RowView[],
    count: String(rows.length),
    filtered: false,
    firstRead: false,
    unit: 'points',
    scale: [],
    hidden: new Set<CardField>() as ReadonlySet<CardField>,
    now: Date.now(),
    paging: false,
    failed: false,
    onNearEnd: () => { asks.push(Date.now()); },
    shown: true,
    openIssue: null,
    boardRef: { backend: HOME_BACKEND, projectId: 'p1', connection: 'c1', board: 'b1' },
    regroups: new Map<string, string>(),
    typed: true,
    compact: false,
    carriedIssue: null as string | null,
    editing: null,
    list: 'column:0',
    dropNote: null as string | null,
    words: [] as readonly string[],
    slot: null as number | null,
    onOpenCard: () => {},
    onCardMenu: () => {},
    onEditCard: () => {},
    onMoveCard: () => {},
  });
  const app = mount(BoardColumn, { target: host, props, context: ticketWriteSurfaceContext(() => true) });
  mounted.push({ app, host });
  const scrollEl = host.querySelector<HTMLElement>('[data-testid="issues-column-cards"]')!;
  return { props, asks, scrollEl };
}

function mountedCards(scrollEl: HTMLElement): string[] {
  return [...scrollEl.querySelectorAll<HTMLElement>('[data-testid="issues-card"]')].map((el) => el.dataset.issue!);
}

async function settle(scrollEl: HTMLElement): Promise<void> {
  let last = '';
  let stable = 0;
  await waitFor(() => {
    const now = `${scrollEl.scrollTop}:${scrollEl.scrollHeight}`;
    stable = now === last ? stable + 1 : 0;
    last = now;
    return stable >= 3;
  }, 'stable geometry');
}

describe('BoardColumn', () => {
  it('tracks overflow as a filter removes and restores the list inside the same column', async () => {
    const rows = Array.from({ length: 20 }, (_, i) => card(i));
    const { props, scrollEl } = mountColumn([], false);
    const bar = scrollEl.parentElement!.querySelector<HTMLElement>('[role="scrollbar"]')!;
    const overflows = (expected: boolean) => waitFor(() =>
      (scrollEl.scrollHeight > scrollEl.clientHeight) === expected && bar.dataset.visible === String(expected),
      expected ? 'column overflows' : 'column fits',
    );
    async function scrollToEnd() {
      scrollEl.scrollTop = scrollEl.scrollHeight;
      const read = vi.spyOn(scrollEl, 'scrollTop', 'get');
      try {
        scrollEl.dispatchEvent(new Event('scroll'));
        expect(read).toHaveBeenCalledOnce();
      } finally {
        read.mockRestore();
      }
      await expectReaderThumb(scrollEl);
    }
    await overflows(false);
    props.column = column(rows, false);
    props.rows = rows;
    await overflows(true);
    props.rows = [];
    await overflows(false);
    // The status keeps the same height while the viewport changes.
    scrollEl.style.height = '18px';
    await overflows(true);
    await scrollToEnd();
    scrollEl.style.height = '';
    await overflows(false);
    props.rows = rows;
    await overflows(true);
    await scrollToEnd();
  });

  it('says the tracker\'s limit beside the column\'s name, marked once the column is over it', async () => {
    const rows = Array.from({ length: 3 }, (_, i) => card(i));
    const { props } = mountColumn(rows, false);
    const chip = () => document.querySelector<HTMLElement>('[data-testid="issues-column-limit"]');
    expect(chip()).toBeNull();
    props.column = { ...column(rows, false), limit: { min: 0, max: 2, skipsSubtasks: false } };
    await waitFor(() => chip() !== null, 'the limit');
    expect(chip()!.textContent).toBe('max 2');
    expect(chip()!.dataset.state).toBe('over');
    expect(chip()!.title).toBe('The tracker limits this column to at most 2 tickets. It holds 3.');
    props.column = { ...column(rows, false), limit: { min: 0, max: 3, skipsSubtasks: false } };
    await waitFor(() => chip()!.dataset.state === 'within', 'the column within its limit');
  });

  it('mounts the cards near the viewport of a 2,000-card column, at the top and at the end', async () => {
    const rows = Array.from({ length: 2_000 }, (_, i) => card(i));
    const { scrollEl } = mountColumn(rows, false);
    await settle(scrollEl);
    await waitFor(() => mountedCards(scrollEl).length > 0, 'cards mounted');
    expect(mountedCards(scrollEl).length).toBeLessThan(MOUNTED_BOUND);
    expect(mountedCards(scrollEl)[0]).toBe('0');
    await expectClearOfScrollbar(scrollEl, 'issues-card-assignee-edit');

    scrollEl.scrollTop = scrollEl.scrollHeight;
    await settle(scrollEl);
    scrollEl.scrollTop = scrollEl.scrollHeight;
    await settle(scrollEl);
    await waitFor(() => mountedCards(scrollEl).includes('1999'), 'the last card mounted');
    expect(mountedCards(scrollEl).length).toBeLessThan(MOUNTED_BOUND);
  });

  it('asks for the next page near the end of what is held, once per page', async () => {
    const rows = Array.from({ length: 100 }, (_, i) => card(i));
    const { props, asks, scrollEl } = mountColumn(rows, true);
    await settle(scrollEl);
    expect(asks).toHaveLength(0);
    const held = () => scrollEl.querySelector<HTMLElement>('[data-issue="99"]');
    const toEndOfHeld = async () => {
      // The last card held, at the foot of the viewport.
      for (let i = 0; i < 20 && !held(); i += 1) {
        scrollEl.scrollTop += VIEWPORT_PX;
        await settle(scrollEl);
      }
      scrollEl.scrollTop += held()!.getBoundingClientRect().bottom - scrollEl.getBoundingClientRect().bottom;
      await settle(scrollEl);
    };

    // A page in flight holds the ask back.
    props.paging = true;
    await toEndOfHeld();
    expect(asks).toHaveLength(0);
    props.paging = false;
    await waitFor(() => asks.length === 1, 'the next page asked for');

    // The page lands: the reader is no longer near the end.
    props.paging = true;
    const more = Array.from({ length: 200 }, (_, i) => card(i));
    props.column = column(more, true);
    props.rows = more;
    props.paging = false;
    await settle(scrollEl);
    expect(asks).toHaveLength(1);

    // A filter reads the column whole: nothing pages on scroll.
    props.filtered = true;
    scrollEl.scrollTop = scrollEl.scrollHeight;
    await settle(scrollEl);
    expect(asks).toHaveLength(1);
  });

  it('is as long as the column is, and a jump to its end reads every page and lands on the last card', async () => {
    const all = Array.from({ length: 400 }, (_, i) => card(i));
    const part = (n: number): ScreenColumn => ({ ...column(all.slice(0, n), n < all.length), total: { rows: all.length, estimate: 0 } });
    const { props, asks, scrollEl } = mountColumn(all.slice(0, 100), true);
    props.column = part(100);
    await settle(scrollEl);
    const places = () => scrollEl.querySelectorAll('[data-testid="issues-column-place"]').length;
    // 400 cards of at least 70 px before any page is read.
    expect(scrollEl.scrollHeight).toBeGreaterThan(400 * 70);
    expect(asks).toHaveLength(0);

    scrollEl.scrollTop = scrollEl.scrollHeight;
    for (let held = 100; held < all.length; held += 100) {
      const asked = asks.length;
      await waitFor(() => asks.length > asked, `the page after ${held} asked for`);
      props.paging = true;
      props.column = part(held + 100);
      props.rows = all.slice(0, held + 100);
      props.paging = false;
    }
    await settle(scrollEl);
    scrollEl.scrollTop = scrollEl.scrollHeight;
    await settle(scrollEl);
    await waitFor(() => mountedCards(scrollEl).includes('399') && places() === 0, 'the last card');
    // Whole: nothing more is asked for.
    const asked = asks.length;
    scrollEl.scrollTop = 0;
    await settle(scrollEl);
    scrollEl.scrollTop = scrollEl.scrollHeight;
    await settle(scrollEl);
    expect(asks).toHaveLength(asked);

    // No places under a filter or after a failed read.
    const again = mountColumn(all.slice(0, 100), true);
    again.props.column = part(100);
    await settle(again.scrollEl);
    const long = again.scrollEl.scrollHeight;
    again.props.failed = true;
    await waitFor(() => again.scrollEl.scrollHeight < long / 2, 'the places gone after a failed read');
    again.props.failed = false;
    again.props.filtered = true;
    await settle(again.scrollEl);
    expect(again.scrollEl.scrollHeight).toBeLessThan(long / 2);
  });
});
