// A posts turn that settles while its last post is still revealing keeps
// that post where it is. A response divider mounted at settlement would push
// the text down in the settling frame, and bottom follow would then glide it
// back up.
import { describe, expect, it } from 'vitest';
import '../../../app.css';
import { tick } from 'svelte';
import { makeItem } from '../../../test/helpers/chat';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import {
  mountTimeline,
  seedTimelineItems,
  setupTimelineHarness,
  waitForQuietBottom,
  type QuietBottomOptions,
} from '../../../test/helpers/timelineBrowserHarness';
import type { Item } from '../../types/models';

setupTimelineHarness();

const QUIET_BOTTOM: QuietBottomOptions = { epsilonPx: 2, stableFrames: 12, frameBudget: 480 };
const TURN = 100;
const TURN_ID = 'turn-posts';
const POST_ID = 'post-streaming';
const POST_TEXT = Array.from(
  { length: 24 },
  (_, i) => `Sentence ${i} of the post keeps the reveal busy past the end of the turn.`,
).join(' ');

const PROSE = {
  question: (i: number) => `Question ${i}: does the fixture hold enough prose to wrap?`,
  replyLead: (i: number) => `Reply ${i} carries ordinary prose so the row has a realistic height.`,
  replyList: '- one point\n- another point',
};

function turnRow(threadId: string, itemIndex: number, fields: Partial<Item>): Item {
  return makeItem({ threadId, turnIndex: TURN, itemIndex, createdAt: TURN, updatedAt: TURN, ...fields });
}

function post(threadId: string, itemIndex: number, fields: Partial<Item>): Item {
  return turnRow(threadId, itemIndex, {
    kind: 'assistant_text', role: 'assistant', posts: 2, status: 'completed', ...fields,
  });
}

function dividerCount(scrollEl: HTMLElement): number {
  return scrollEl.querySelectorAll('[data-testid="response-divider"]').length;
}

function measurePost(scrollEl: HTMLElement) {
  const message = scrollEl.querySelector<HTMLElement>(`[data-item-id="${POST_ID}"] [data-item-kind="assistant_text"]`)!;
  const row = message.closest<HTMLElement>('[data-row-geometry-content]')!;
  const rowBox = row.getBoundingClientRect();
  const messageTop = message.getBoundingClientRect().top;
  return { rowHeight: rowBox.height, messageTop, messageOffset: messageTop - rowBox.top };
}

describe('a posts turn settling while its last post reveals', () => {
  it.each([
    { shape: 'a post directly below the user message', firstPost: false, dividers: 0 },
    { shape: 'a second post after a run and a post', firstPost: true, dividers: 1 },
  ])('does not move $shape', async ({ firstPost, dividers }) => {
    const threadId = `thread-posts-settle-${dividers}`;
    const items = seedTimelineItems(threadId, PROSE);
    items.push(turnRow(threadId, 0, { id: 'posts-user', kind: 'user_text', role: 'user', summary: 'Post the result.' }));
    if (firstPost) {
      items.push(
        turnRow(threadId, 1, { id: 'posts-tool', kind: 'tool_call', toolName: 'Bash', posts: 1, status: 'completed', summary: 'ls' }),
        post(threadId, 2, { id: 'post-first', summary: 'The first post.' }),
      );
    }
    const { pane, scrollEl } = await mountTimeline(threadId, items, QUIET_BOTTOM);
    pane.setActiveTurn({ turnId: TURN_ID, turnIndex: TURN, startedAt: Date.now() });

    const itemIndex = firstPost ? 3 : 1;
    pane.applyProviderItemUpserts([post(threadId, itemIndex, { id: POST_ID, status: 'streaming', summary: '', rev: -1 })]);
    await tick();
    pane.applyItemDelta({ threadId, itemId: POST_ID, kind: 'assistant_text', delta: POST_TEXT, updatedAt: TURN + 1 });
    await waitFor(
      () => (scrollEl.querySelector(`[data-item-id="${POST_ID}"]`)?.textContent ?? '').includes('Sentence 1'),
      'the post to reveal its first words',
    );

    // The wire completes the post first. What follows is the turn settling
    // and nothing else, measured before another frame can reveal text.
    pane.applyProviderItemUpserts([post(threadId, itemIndex, { id: POST_ID, summary: POST_TEXT, rev: 5, updatedAt: TURN + 2 })]);
    await tick();
    expect(pane.isItemSmoothing(POST_ID), 'the post is still revealing').toBe(true);
    expect(dividerCount(scrollEl)).toBe(dividers);
    expect(pane.timelineTurns.activeKey).toBe(TURN);
    const before = measurePost(scrollEl);

    pane.settleTurn({
      turnId: TURN_ID,
      turnIndex: TURN,
      startedAt: Date.now() - 1_000,
      completedAt: Date.now(),
      stopReason: 'end_turn',
      assistantMessageId: null,
      tokenUsage: null,
      aborted: false,
      errorMessage: '',
    });
    await tick();
    expect(pane.timelineTurns.activeKey).toBeNull();
    expect(pane.isItemSmoothing(POST_ID), 'the turn settles before the reveal ends').toBe(true);
    const after = measurePost(scrollEl);
    expect(after.rowHeight - before.rowHeight).toBe(0);
    expect(after.messageTop - before.messageTop).toBe(0);
    expect(dividerCount(scrollEl)).toBe(dividers);

    // Nothing arrives above the text for the rest of the reveal either.
    await waitFor(() => {
      expect(dividerCount(scrollEl)).toBe(dividers);
      expect(Math.abs(measurePost(scrollEl).messageOffset - before.messageOffset)).toBeLessThan(0.1);
      return !pane.isItemSmoothing(POST_ID);
    }, 'the reveal to end');
    await raf();
    expect(dividerCount(scrollEl)).toBe(dividers);
    await waitForQuietBottom(scrollEl, 'bottom follow after the turn', QUIET_BOTTOM);
  });
});
