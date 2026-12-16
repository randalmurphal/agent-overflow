import { describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import SessionDivider from './SessionDivider.svelte';
import TimelineLeaf from './TimelineLeaf.svelte';
import { buildPane, makeItem, makeThread } from '../../../test/helpers/chat';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import type { Item } from '../../types/models';

const OPENING = 'This thread started a new session: claude claude-opus-4-7 -> codex gpt-5.4.';

function sessionItem(overrides: Partial<Item> = {}): Item {
  return makeItem({
    id: 'session-row-1',
    kind: 'session',
    role: 'system',
    status: 'completed',
    summary: 'New session: claude claude-opus-4-7 -> codex gpt-5.4',
    meta: JSON.stringify({
      from: { provider: 'claude', model: 'claude-opus-4-7' },
      to: { provider: 'codex', model: 'gpt-5.4' },
    }),
    payloadId: 'session-row-1',
    payloadKind: 'session_facts',
    ...overrides,
  });
}

describe('<SessionDivider>', () => {
  it('loads what the new session was told only when expanded', async () => {
    const dataMock = setBindingMock('GetPayloadData', async () => ({ data: OPENING }));
    const { getByTestId, queryByTestId } = render(SessionDivider, { props: { item: sessionItem() } });

    expect(getByTestId('session-label').textContent).toBe('New session · Claude Opus 4.7 → Codex GPT 5.4');
    const toggle = getByTestId('session-toggle');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(queryByTestId('session-detail')).toBeNull();
    expect(dataMock).not.toHaveBeenCalled();

    await fireEvent.click(toggle);
    await waitFor(() => expect(getByTestId('session-opening').textContent).toBe(OPENING));
    expect(dataMock).toHaveBeenCalledWith('thread-1', 'session-row-1');
    expect(toggle.getAttribute('aria-expanded')).toBe('true');

    await fireEvent.click(toggle);
    expect(queryByTestId('session-detail')).toBeNull();
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
  });

  it('says a read that failed and reads again on retry', async () => {
    let fail = true;
    setBindingMock('GetPayloadData', async () => {
      if (fail) throw new Error('the boundary row is missing');
      return { data: OPENING };
    });
    const { getByTestId, getByRole } = render(SessionDivider, { props: { item: sessionItem() } });

    await fireEvent.click(getByTestId('session-toggle'));
    await waitFor(() => expect(getByRole('alert').textContent).toContain('the boundary row is missing'));

    fail = false;
    await fireEvent.click(getByTestId('session-retry'));
    await waitFor(() => expect(getByTestId('session-opening').textContent).toBe(OPENING));
  });

  it('is a plain divider when the row links no facts', () => {
    const dataMock = setBindingMock('GetPayloadData', async () => ({ data: OPENING }));
    const { getByTestId, queryByTestId } = render(SessionDivider, {
      props: { item: sessionItem({ payloadId: undefined, payloadKind: undefined }) },
    });
    expect(getByTestId('session-label').textContent).toBe('New session · Claude Opus 4.7 → Codex GPT 5.4');
    expect(queryByTestId('session-toggle')).toBeNull();
    expect(dataMock).not.toHaveBeenCalled();
  });

  it("keeps the reader's expansion in the pane registry across a remount", async () => {
    const dataMock = setBindingMock('GetPayloadData', async () => ({ data: OPENING }));
    const item = sessionItem();
    const pane = await buildPane(makeThread({ id: 'thread-1' }), [item]);

    const first = render(SessionDivider, { props: { pane, item } });
    await fireEvent.click(first.getByTestId('session-toggle'));
    await waitFor(() => expect(first.getByTestId('session-opening').textContent).toBe(OPENING));
    first.unmount();

    const second = render(SessionDivider, { props: { pane, item } });
    await waitFor(() => expect(second.getByTestId('session-opening').textContent).toBe(OPENING));
    expect(second.getByTestId('session-toggle').getAttribute('aria-expanded')).toBe('true');
    expect(dataMock).toHaveBeenCalledTimes(1);
  });
});

describe('<TimelineLeaf> session dispatch', () => {
  it('renders the divider, never the assistant fallback', async () => {
    const item = sessionItem();
    const pane = await buildPane(makeThread({ id: 'thread-1' }), [item]);

    const { getByTestId, container } = render(TimelineLeaf, { props: { pane, item } });

    expect(getByTestId('session-divider')).toBeTruthy();
    expect(container.querySelector('[data-item-id]')?.getAttribute('data-item-id')).toBe(item.id);
    expect(container.querySelector('[data-testid="assistant-message-body"]')).toBeNull();
  });
});
