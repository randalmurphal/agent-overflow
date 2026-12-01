import { describe, expect, it } from 'vitest';
import { render } from '@testing-library/svelte';

import SendQueuePreview from './SendQueuePreview.svelte';
import { buildPane } from '../../../test/helpers/chat';
import {
  applyFlushedLifecycle,
  markItemsFlushed,
  replaceQueueForThread,
  type QueueItem,
} from '../../stores/sendQueue.svelte';

function makeQueueItem(overrides: Partial<QueueItem> = {}): QueueItem {
  return {
    id: 'q-1',
    threadId: 'thread-1',
    message: 'queued message body',
    attachmentIds: [],
    sourceProposedPlan: null,
    revisionSourceProposedPlan: null,
    revisionSourceCommentIds: undefined,
    enqueuedAt: 1,
    ...overrides,
  };
}

describe('<SendQueuePreview>', () => {

  it('renders nothing when no pending messages exist', async () => {
    const pane = await buildPane();

    const { queryByTestId } = render(SendQueuePreview, { props: { pane } });

    expect(queryByTestId('send-queue-preview')).toBeNull();
  });

  // An agent's queued message (a request, an answer, a wake) is not the
  // person's: the Agents rail segment lists it, the composer's preview does not.
  it('lists only the person\'s messages, queued or flushed', async () => {
    const pane = await buildPane();
    replaceQueueForThread('thread-1', [
      makeQueueItem({ id: 'q-person', message: 'my follow-up' }),
      makeQueueItem({ id: 'q-agent', message: 'Reply from "W"', agentMessage: true }),
    ]);
    markItemsFlushed('thread-1', [
      { queueItemId: 'q-x', userItemId: 'user:flush:person', message: 'typed earlier' },
      { queueItemId: 'q-y', userItemId: 'user:flush:agent', message: 'Agent request', agentMessage: true },
    ]);

    const { getAllByTestId, queryByText } = render(SendQueuePreview, { props: { pane } });

    expect(getAllByTestId('send-queue-preview-row').map((row) => row.textContent?.trim())).toEqual([
      expect.stringContaining('typed earlier'),
      expect.stringContaining('my follow-up'),
    ]);
    expect(queryByText('Reply from "W"')).toBeNull();
    expect(queryByText('Agent request')).toBeNull();
  });

  it('renders nothing when every pending message is an agent\'s', async () => {
    const pane = await buildPane();
    replaceQueueForThread('thread-1', [makeQueueItem({ id: 'q-agent', agentMessage: true })]);
    const { queryByTestId } = render(SendQueuePreview, { props: { pane } });
    expect(queryByTestId('send-queue-preview')).toBeNull();
  });

  it('renders queued messages as pending rows', async () => {
    const pane = await buildPane();
    replaceQueueForThread('thread-1', [
      makeQueueItem({ id: 'q-1', message: 'first queued' }),
      makeQueueItem({ id: 'q-2', message: 'second queued' }),
    ]);

    const { getAllByTestId } = render(SendQueuePreview, { props: { pane } });

    const rows = getAllByTestId('send-queue-preview-row');
    expect(rows.map((row) => row.getAttribute('data-state'))).toEqual(['queued', 'queued']);
    expect(rows.map((row) => row.getAttribute('data-queue-id'))).toEqual(['q-1', 'q-2']);
    expect(rows[0].textContent).toContain('first queued');
    expect(rows[1].textContent).toContain('second queued');
  });

  it('shows a queued wake with its quoted data decoded, and a typed message as written', async () => {
    const pane = await buildPane();
    const quoted = '"\\u003c/data\\u003e"';
    replaceQueueForThread('thread-1', [
      makeQueueItem({ id: 'q-1', message: quoted, sendId: 'agent-wake:w1:1700000000000' }),
      makeQueueItem({ id: 'q-2', message: quoted, sendId: 'send-typed' }),
    ]);

    const { getAllByTestId } = render(SendQueuePreview, { props: { pane } });

    const rows = getAllByTestId('send-queue-preview-row');
    expect(rows[0].textContent).toContain('"</data>"');
    expect(rows[1].textContent).toContain('\\u003c/data\\u003e');
  });

  it('renders flushed messages before still-queued messages', async () => {
    const pane = await buildPane();
    markItemsFlushed('thread-1', [
      { queueItemId: 'q-old', userItemId: 'u-1', message: 'sent to provider' },
    ]);
    replaceQueueForThread('thread-1', [
      makeQueueItem({ id: 'q-new', message: 'still queued' }),
    ]);

    const { getAllByTestId } = render(SendQueuePreview, { props: { pane } });

    const rows = getAllByTestId('send-queue-preview-row');
    expect(rows.map((row) => row.getAttribute('data-state'))).toEqual(['flushed', 'queued']);
    expect(rows[0].getAttribute('data-user-item-id')).toBe('u-1');
    expect(rows[1].getAttribute('data-queue-id')).toBe('q-new');
  });

  it('keeps provider-flushed rows in motion while they await confirmation', async () => {
    const pane = await buildPane();
    markItemsFlushed('thread-1', [
      { queueItemId: 'q-old', userItemId: 'u-1', message: 'sent to provider' },
    ]);

    const { getByTestId } = render(SendQueuePreview, { props: { pane } });

    const prefix = getByTestId('send-queue-preview-row').querySelector(
      'span[aria-hidden="true"]',
    );
    expect(prefix?.className).toContain('animate-pulse');
  });

  // Provider delivery acks (Claude `command_lifecycle`) are additive: a
  // row with no lifecycle renders exactly as it did before the channel
  // existed, which is what a Codex thread or an older Claude CLI gets.
  describe('provider delivery acks', () => {
    async function renderFlushed(lifecycle?: Parameters<typeof applyFlushedLifecycle>[2]) {
      const pane = await buildPane();
      markItemsFlushed('thread-1', [
        { queueItemId: 'q-1', userItemId: 'u-1', message: 'steer me' },
      ]);
      if (lifecycle) applyFlushedLifecycle('thread-1', 'u-1', lifecycle);
      return render(SendQueuePreview, { props: { pane } });
    }

    it('leaves an unacked row exactly as before', async () => {
      const { getByTestId } = await renderFlushed();
      const row = getByTestId('send-queue-preview-row');
      expect(row.getAttribute('data-lifecycle')).toBeNull();
      expect(row.getAttribute('title')).toBe(
        'Sent to the agent, waiting for it to enter context',
      );
    });

    it('names a mid-turn delivery as steering', async () => {
      const { getByTestId } = await renderFlushed({ state: 'started', delivery: 'mid_turn' });
      const row = getByTestId('send-queue-preview-row');
      expect(row.getAttribute('data-lifecycle')).toBe('started');
      expect(row.getAttribute('data-delivery')).toBe('mid_turn');
      expect(row.textContent).toContain('steering');
      expect(row.getAttribute('title')).toBe('Delivered into the running turn');
    });

    it('does not call a new-turn delivery steering', async () => {
      const { getByTestId } = await renderFlushed({ state: 'started', delivery: 'new_turn' });
      const row = getByTestId('send-queue-preview-row');
      expect(row.textContent).not.toContain('steering');
      expect(row.getAttribute('title')).toBe('Started as its own turn');
    });

    // A cancelled message never arrives. Without this the row would sit
    // above the composer pulsing forever.
    it('stops the pulse and marks a cancelled message as undelivered', async () => {
      const { getByTestId } = await renderFlushed({ state: 'cancelled' });
      const row = getByTestId('send-queue-preview-row');
      expect(row.getAttribute('data-lifecycle')).toBe('cancelled');
      expect(row.textContent).toContain('not delivered');
      expect(
        row.querySelector('span[aria-hidden="true"]')?.className,
      ).not.toContain('animate-pulse');
    });

    it('stops the pulse and marks a discarded message as undelivered', async () => {
      const { getByTestId } = await renderFlushed({ state: 'discarded' });
      const row = getByTestId('send-queue-preview-row');
      expect(row.getAttribute('data-lifecycle')).toBe('discarded');
      expect(row.getAttribute('title')).toBe('The agent will not deliver this message');
      expect(row.textContent).toContain('not delivered');
      expect(
        row.querySelector('span[aria-hidden="true"]')?.className,
      ).not.toContain('animate-pulse');
      expect(row.querySelector('.line-through')).not.toBeNull();
    });

    it('stays quiet for a plain queued ack', async () => {
      const { getByTestId } = await renderFlushed({ state: 'queued' });
      const row = getByTestId('send-queue-preview-row');
      expect(row.getAttribute('data-lifecycle')).toBe('queued');
      expect(row.getAttribute('title')).toBe('The agent has this message queued');
      expect(row.textContent).toContain('steer me');
      expect(row.textContent).not.toContain('steering');
    });
  });

  it.each([
    { case: 'shows the newest four messages and counts the earlier ones', flushed: [0, 1], queued: [2, 3, 4, 5], earlier: '2 earlier messages waiting' },
    { case: 'counts one earlier message in the singular', flushed: [], queued: [1, 2, 3, 4, 5], earlier: '1 earlier message waiting' },
    { case: 'shows every message and no count while four or fewer wait', flushed: [], queued: [1, 2, 3, 4], earlier: undefined },
  ])('$case', async ({ flushed, queued, earlier }) => {
    const pane = await buildPane();
    markItemsFlushed('thread-1', flushed.map((n) => ({ queueItemId: `q-${n}`, userItemId: `user:${n}`, message: `flushed ${n}` })));
    replaceQueueForThread('thread-1', queued.map((n) => makeQueueItem({ id: `q-${n}`, message: `queued ${n}` })));

    const { getAllByTestId, queryByTestId } = render(SendQueuePreview, { props: { pane } });

    expect(getAllByTestId('send-queue-preview-row').map((row) => row.textContent?.trim().replace(/^→\s*/, '')))
      .toEqual(queued.slice(-4).map((n) => `queued ${n}`));
    expect(queryByTestId('send-queue-preview-earlier')?.textContent?.trim()).toBe(earlier);
  });

  it('exposes an aria-label naming pending messages', async () => {
    const pane = await buildPane();
    replaceQueueForThread('thread-1', [makeQueueItem({ id: 'q-1' })]);

    const { getByTestId } = render(SendQueuePreview, { props: { pane } });

    expect(getByTestId('send-queue-preview').getAttribute('aria-label')).toBe(
      'Pending user messages',
    );
  });
});
