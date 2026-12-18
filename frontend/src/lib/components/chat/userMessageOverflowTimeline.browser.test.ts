import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import {
  applySettingsSnapshot,
  getSettings,
} from '../../stores/settings.svelte';
import { waitFor } from '../../../test/helpers/browserFrames';
import {
  mountTimeline,
  seedTimelineItems,
  setupTimelineHarness,
} from '../../../test/helpers/timelineBrowserHarness';

const QUIET_BOTTOM = {
  epsilonPx: 2,
  stableFrames: 12,
  frameBudget: 360,
};

const PROSE = {
  question: (index: number) => `Question ${index} stays short.`,
  replyLead: (index: number) => `Reply ${index} stays short too.`,
  replyList: '- short',
};

setupTimelineHarness();

afterEach(() => {
  document.documentElement.style.removeProperty('font-size');
});

describe('timeline user-message overflow measurement', () => {
  it('keeps the message in place when opened just after jumping to its reply', async () => {
    const threadId = 'user-overflow-jump';
    const items = seedTimelineItems(threadId, PROSE);
    const question = items[items.length - 10];
    const reply = items[items.length - 9];
    question.summary = 'one line of a long message\n'.repeat(40);
    const { scrollEl, pane } = await mountTimeline(threadId, items, QUIET_BOTTOM);
    const row = (id: string) => scrollEl.querySelector<HTMLElement>(`[data-item-id="${id}"]`)!;
    const start = scrollEl.scrollTop;
    pane.requestScrollToItem(reply.id);
    await waitFor(() => scrollEl.scrollTop < start, 'jump to the reply');

    const text = row(question.id).querySelector<HTMLElement>('[data-testid="user-message-summary"]')!;
    const toggle = row(question.id).querySelector<HTMLButtonElement>('[data-testid="user-message-clamp-toggle"]')!;
    const view = scrollEl.getBoundingClientRect();
    expect(toggle.getBoundingClientRect().top).toBeGreaterThanOrEqual(view.top);
    expect(toggle.getBoundingClientRect().bottom).toBeLessThanOrEqual(view.bottom);

    const before = text.getBoundingClientRect();
    toggle.click();
    await waitFor(() => {
      const after = text.getBoundingClientRect();
      return after.height > before.height && row(reply.id).getBoundingClientRect().top >= after.bottom;
    }, 'reply below the expanded message');
    expect(Math.abs(text.getBoundingClientRect().top - before.top)).toBeLessThan(1);
  });

  it('remeasures a mounted message when the root font size changes', async () => {
    const threadId = 'user-overflow-typography';
    const items = seedTimelineItems(threadId, PROSE);
    const target = items[items.length - 2];
    target.summary = Array.from(
      { length: 18 },
      (_, index) => `sentence ${index} about a typography-only reflow`,
    ).join(' ');
    const { host } = await mountTimeline(threadId, items, QUIET_BOTTOM);
    const row = host.querySelector(`[data-item-id="${target.id}"]`);
    if (!row) throw new Error('target user row did not mount');
    const toggle = () => row.querySelector('[data-testid="user-message-clamp-toggle"]');

    expect(toggle()).toBeNull();

    document.documentElement.style.fontSize = `${(20 * 16) / 13}px`;
    applySettingsSnapshot({ ...getSettings(), fontSize: 20 });
    await waitFor(() => toggle() !== null, 'overflow toggle after font-scale reflow');

    document.documentElement.style.removeProperty('font-size');
    applySettingsSnapshot({ ...getSettings(), fontSize: 13 });
    await waitFor(() => toggle() === null, 'overflow toggle retires after font-scale restore');
  });
});
