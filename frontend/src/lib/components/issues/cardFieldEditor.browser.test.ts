// Real-Chromium suite for the editor a card's estimate mark opens: the
// box of a typed value ends where its mark does, so it opens over its own
// card and not past the card's edge.

import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { page, userEvent } from 'vitest/browser';
import { flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import CardFieldEditor from './CardFieldEditor.svelte';
import type { RowView, WriteView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import { cardWriteContext } from '../../stores/trackerBoardCarry.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';
import { waitFor } from '../../../test/helpers/browserFrames';
import { setBindingMock } from '../../../test/mocks/bindings-app';

const mounted: object[] = [];

beforeEach(async () => {
  await page.viewport(1280, 800);
});

const made: HTMLElement[] = [];
afterEach(() => {
  for (const app of mounted.splice(0)) unmount(app);
  for (const el of made.splice(0)) el.remove();
});

const REF = { backend: HOME_BACKEND, projectId: 'p1', connection: 'c1', board: '1' };
const ROW = { order: 'a', estimate: 3, card: { id: '1', key: 'WEB-1', title: 'One', status: { id: 's1', name: 'To Do' }, created: 0, updated: 0 } } as RowView;

describe("a card's estimate editor", () => {
  it('opens over its card, ending where the estimate mark ends', async () => {
    const card = document.createElement('div');
    card.style.cssText = 'position: fixed; top: 100px; left: 300px; width: 260px; height: 80px;';
    const mark = document.createElement('button');
    mark.style.cssText = 'position: absolute; right: 8px; bottom: 8px; width: 24px; height: 20px;';
    card.appendChild(mark);
    document.body.appendChild(card);
    made.push(card);
    mounted.push(mount(CardFieldEditor, {
      target: document.body,
      props: { ctx: cardWriteContext(REF, ROW), row: ROW, field: 'points', unit: 'points', scale: [], board: '1', typed: true, anchor: mark, onClose: () => {} },
    }));
    flushSync();
    const panel = () => document.querySelector<HTMLElement>('[data-testid="issues-card-typed"]')?.closest<HTMLElement>('[data-popover]') ?? null;
    await waitFor(() => panel()?.dataset.placement === 'bottom-end' && panel()!.getBoundingClientRect().width > 0, 'the editor placed');
    const box = panel()!.getBoundingClientRect();
    const edge = card.getBoundingClientRect();
    expect(box.right).toBeLessThanOrEqual(edge.right);
    expect(box.left).toBeGreaterThanOrEqual(edge.left);
    expect(Math.abs(box.right - mark.getBoundingClientRect().right)).toBeLessThanOrEqual(1);
  });

  it('takes the keyboard from the mark that opened it, so a typed number lands in it', async () => {
    const mark = document.createElement('button');
    mark.style.cssText = 'position: fixed; top: 120px; left: 400px; width: 24px; height: 20px;';
    document.body.appendChild(mark);
    made.push(mark);
    mark.focus();
    mounted.push(mount(CardFieldEditor, {
      target: document.body,
      props: { ctx: cardWriteContext(REF, ROW), row: ROW, field: 'points', unit: 'points', scale: [], board: '1', typed: true, anchor: mark, onClose: () => {} },
    }));
    flushSync();
    const input = () => document.querySelector<HTMLInputElement>('[data-testid="issues-card-typed"] [data-testid="ticket-field-input"]');
    await waitFor(() => input() !== null && document.activeElement === input(), 'the points field focused');
    await userEvent.keyboard('8');
    expect(input()!.value).toBe('38');
  });

  it('lists the board\'s fixed scale to pick from, the estimate it has checked, and sets the one picked', async () => {
    const mark = document.createElement('button');
    mark.style.cssText = 'position: fixed; top: 120px; left: 400px; width: 24px; height: 20px;';
    document.body.appendChild(mark);
    made.push(mark);
    const set = setBindingMock('SetTrackerEstimate', async () => ({ parts: [{ step: 'estimate', state: 'applied', issue: ROW.card.id }] }) as WriteView);
    const scale = [1, 2, 3, 5, 8].map((value) => ({ value, label: String(value) }));
    mounted.push(mount(CardFieldEditor, {
      target: document.body,
      props: { ctx: cardWriteContext(REF, ROW), row: { ...ROW, estimate: 3 }, field: 'points', unit: 'points', scale, board: '1', typed: true, anchor: mark, onClose: () => {} },
    }));
    flushSync();
    const items = () => [...document.querySelectorAll<HTMLElement>('[data-testid="ticket-picker-item"]')];
    await waitFor(() => items().length === 5, 'the scale listed');
    expect(document.querySelector('[data-testid="ticket-field-input"]')).toBeNull();
    expect(items().map((i) => i.textContent?.replace(/\s+/g, ' ').trim())).toEqual(['1', '2', '3 ✓', '5', '8']);
    expect(document.querySelector('[data-testid="ticket-picker-clear"]')?.textContent).toContain('No estimate');
    // The one it has sends nothing; another sends that value.
    items()[2].click();
    items()[3].click();
    await waitFor(() => set.mock.calls.length === 1, 'the estimate set');
    expect(set.mock.calls[0].slice(0, 2)).toEqual([REF.connection, { board: '1', issue: ROW.card.id, value: 5 }]);
  });
});
