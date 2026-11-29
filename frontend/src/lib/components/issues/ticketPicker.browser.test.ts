// Real-Chromium suite for a pick list's keyboard: the find field holds it
// from the opening, Down moves into the rows, Enter picks the first row
// the typed text leaves, and under compact the rows hold it instead.

import { afterEach, describe, expect, it, vi } from 'vitest';
import { page, userEvent } from 'vitest/browser';
import { flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import TicketPicker, { type PickItem } from './TicketPicker.svelte';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { waitFor } from '../../../test/helpers/browserFrames';

const mounted: object[] = [];
const made: HTMLElement[] = [];
afterEach(() => {
  for (const app of mounted.splice(0)) unmount(app);
  for (const el of made.splice(0)) el.remove();
  setCompactLayoutForTest(false);
});

const PEOPLE: PickItem[] = [{ id: 'u1', name: 'User 1' }, { id: 'u2', name: 'User 2' }, { id: 'u3', name: 'Second person' }];

function open(onPick = vi.fn(), placement?: 'bottom-start' | 'bottom-end', left = 100): { onPick: ReturnType<typeof vi.fn>; anchor: HTMLButtonElement } {
  const anchor = document.createElement('button');
  anchor.style.cssText = `position: fixed; top: 100px; left: ${left}px; width: 80px; height: 24px;`;
  document.body.appendChild(anchor);
  made.push(anchor);
  anchor.focus();
  mounted.push(mount(TicketPicker, {
    target: document.body,
    props: { anchor, open: true, label: 'Assignee', load: async () => ({ items: PEOPLE, more: false }), checked: new Set<string>(), clearLabel: 'Unassigned', onPick, onClose: () => {}, placement },
  }));
  flushSync();
  return { onPick, anchor };
}

const find = () => document.querySelector<HTMLInputElement>('[data-testid="ticket-picker-find"]');
const rows = () => [...document.querySelectorAll<HTMLElement>('[data-testid="ticket-picker-item"]')].map((el) => el.textContent?.trim());

describe("a pick list's keyboard", () => {
  it('starts in the find field, narrows as text is typed, and Enter picks the first row left', async () => {
    const { onPick } = open();
    await waitFor(() => rows().length === 3 && document.activeElement === find(), 'the list read and the find field focused');
    await userEvent.keyboard('sec');
    await waitFor(() => rows().length === 1, 'the list narrowed');
    expect(rows()).toEqual(['Second person']);
    await userEvent.keyboard('{Enter}');
    expect(onPick).toHaveBeenCalledWith(PEOPLE[2]);
  });

  it('picks nothing on Enter before text is typed, and Down moves into the rows', async () => {
    const { onPick } = open();
    await waitFor(() => rows().length === 3 && document.activeElement === find(), 'the list read and the find field focused');
    await userEvent.keyboard('{Enter}');
    expect(onPick).not.toHaveBeenCalled();
    await userEvent.keyboard('{ArrowDown}');
    expect((document.activeElement as HTMLElement).dataset.testid).toBe('ticket-picker-clear');
    await userEvent.keyboard('{ArrowDown}{Enter}');
    expect(onPick).toHaveBeenCalledWith(PEOPLE[0]);
  });

  it('keeps the keyboard on the rows under compact, so the on-screen keyboard stays down', async () => {
    setCompactLayoutForTest(true);
    open();
    await waitFor(() => (document.activeElement as HTMLElement | null)?.dataset.testid === 'ticket-picker-clear', 'the first row focused');
    expect(find()!.hasAttribute('data-autofocus')).toBe(false);
  });
});

describe("a pick list's place", () => {
  const list = () => document.querySelector<HTMLElement>('[data-popover]')!.getBoundingClientRect();

  it('opens from its control\'s start, or from its end for a control that ends its row', async () => {
    await page.viewport(1280, 800);
    const start = open(undefined, undefined, 400);
    await waitFor(() => rows().length === 3, 'the list read');
    expect(Math.round(list().left)).toBe(Math.round(start.anchor.getBoundingClientRect().left));
    for (const app of mounted.splice(0)) unmount(app);

    const end = open(undefined, 'bottom-end', 400);
    await waitFor(() => rows().length === 3, 'the list read');
    expect(Math.round(list().right)).toBe(Math.round(end.anchor.getBoundingClientRect().right));
  });
});
