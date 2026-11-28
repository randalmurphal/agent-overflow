// Real-Chromium suite for the Time screen's By ticket grid: an empty
// cell draws its "+" only under the pointer or the keyboard, so a week of
// many tickets is not a field of plus signs.

import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { page } from 'vitest/browser';
import { mount, unmount } from 'svelte';
import '../../../app.css';
import TimeByTicket from './TimeByTicket.svelte';
import type { WorklogDays } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import { weekQuestions, weekShape, weekTickets } from '../../stores/trackerTimeModel';
import { waitFor } from '../../../test/helpers/browserFrames';

const mounted: { app: object; host: HTMLElement }[] = [];

beforeEach(async () => {
  await page.viewport(1280, 800);
});

afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
});

const MONDAY = '2026-11-09';

function mountGrid(): HTMLElement {
  const answer: WorklogDays = {
    worklogs: [{ id: '1', issue: '10001', key: 'WEB-1', title: 'First story', author: 'acct-1', day: MONDAY, spent_seconds: 3600, updated: 1 }],
  } as unknown as WorklogDays;
  const shape = weekShape(MONDAY, answer);
  const host = document.createElement('div');
  host.style.cssText = 'position: fixed; top: 0; left: 0; width: 900px; height: 400px;';
  document.body.appendChild(host);
  const app = mount(TimeByTicket, {
    target: host,
    props: {
      shape, worth: () => null, tickets: weekTickets(shape), today: MONDAY, compact: false, reading: false, openIssue: null,
      onOpenTicket: () => {}, onCell: () => {}, onCellMenu: () => {}, onLogOther: () => {}, questions: weekQuestions(shape), onQuestions: () => {},
    },
  });
  mounted.push({ app, host });
  return host;
}

describe('the By ticket grid', () => {
  it('draws an empty cell\'s plus only under the pointer or the keyboard', async () => {
    const host = mountGrid();
    const cells = [...host.querySelectorAll<HTMLElement>('[data-testid="time-cell"]')];
    const empty = cells.filter((c) => c.dataset.count === '0');
    expect(cells.length - empty.length, 'the one logged cell').toBe(1);
    expect(empty.length).toBeGreaterThanOrEqual(4);
    const plus = (cell: HTMLElement) => cell.querySelector<HTMLElement>('[data-testid="time-cell-add"]')!;
    for (const cell of empty) expect(getComputedStyle(plus(cell)).opacity).toBe('0');

    await page.elementLocator(empty[1]).hover();
    await waitFor(() => getComputedStyle(plus(empty[1])).opacity === '1', 'the hovered cell shows its plus');
    expect(getComputedStyle(plus(empty[2])).opacity).toBe('0');

    empty[2].focus({ focusVisible: true } as FocusOptions);
    await waitFor(() => getComputedStyle(plus(empty[2])).opacity === '1', 'the focused cell shows its plus');
  });
});
