import { describe, expect, it } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import TicketHistory from './TicketHistory.svelte';
import { DetailView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';

describe('<TicketHistory>', () => {
  it('marks a change an agent of a thread here made with the thread', () => {
    const detail = DetailView.createFrom({
      card: { id: '10012', key: 'WEB-12', title: 'Login fails on Safari' },
      history: [
        { at: 2_000, field: 'Status', from: 'In Progress', to: 'In Review', author: { id: 'acc-user1', name: 'User 1' }, agent: { id: 'thread-1', title: 'Fix the Safari login' } },
        { at: 1_000, field: 'Priority', from: 'Low', to: 'High', author: { id: 'acc-user1', name: 'User 1' } },
        { at: 500, field: 'Labels', to: 'web', author: { id: 'acc-user1', name: 'User 1' }, agent: { id: 'thread-2' } },
      ],
    });
    const { getAllByTestId } = render(TicketHistory, { props: { detail, backend: 'home' } });
    const marks = getAllByTestId('ticket-history-event').map((e) => e.querySelector('[data-testid="ticket-history-agent"]')?.textContent?.trim() ?? '');
    expect(marks).toEqual(['Agent · Fix the Safari login', '', 'Agent · a deleted thread']);
  });

  it('writes out the day the tracker keeps the history from, as a ticket writes its other dates', () => {
    const from = new Date(2026, 10, 12, 12).getTime();
    const detail = DetailView.createFrom({ card: { id: '10012', key: 'WEB-12', title: 'Login fails on Safari', created: new Date(2026, 8, 1, 9).getTime() }, history: [], history_from: from });
    const { getByTestId } = render(TicketHistory, { props: { detail, backend: 'home' } });
    expect(getByTestId('ticket-history-from').textContent).toBe(new Date(from).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' }));
    expect(getByTestId('ticket-history-from').textContent).toMatch(/Nov/);
  });

  it('says no day for a history kept from the day the ticket was made', () => {
    // A tracker that records no change in a ticket's first minutes
    // (Linear) keeps the history from just after its creation.
    const created = new Date(2026, 10, 12, 12).getTime();
    const detail = DetailView.createFrom({ card: { id: '10012', key: 'WEB-12', title: 'Login fails on Safari', created }, history: [], history_from: created + 180_000 });
    const { queryByTestId } = render(TicketHistory, { props: { detail, backend: 'home' } });
    expect(queryByTestId('ticket-history-from')).toBeNull();
  });

  it('says whether a change set, cleared or changed its field', () => {
    const detail = DetailView.createFrom({
      card: { id: '10012', key: 'WEB-12', title: 'Login fails on Safari' },
      history: [
        { at: 3_000, field: 'Status', from: 'To Do', to: 'In Progress' },
        { at: 2_000, field: 'Assignee', to: 'User 1' },
        { at: 1_000, field: 'Link', from: 'This issue blocks WEB-17' },
      ],
    });
    const { getAllByTestId } = render(TicketHistory, { props: { detail, backend: 'home' } });
    const said = getAllByTestId('ticket-history-event').map((e) => e.textContent?.replace(/\s+/g, ' ').trim() ?? '');
    expect(said[0]).toContain('changed Status To Do In Progress');
    expect(said[1]).toContain('set Assignee User 1');
    expect(said[2]).toContain('cleared Link This issue blocks WEB-17');
  });

  it('folds a change of long text to one line until its change is asked for', async () => {
    const before = `h2. Background\n\n${'Old text. '.repeat(40)}`;
    const after = `h2. Background\n\n${'New text. '.repeat(40)}`;
    const detail = DetailView.createFrom({
      card: { id: '10012', key: 'WEB-12', title: 'Login fails on Safari' },
      history: [{ at: 2_000, field: 'description', from: before, to: after, author: { id: 'acc-user1', name: 'User 1' } }],
    });
    const { getByTestId, queryByTestId } = render(TicketHistory, { props: { detail, backend: 'home' } });
    const event = getByTestId('ticket-history-event');
    expect(event.textContent).not.toContain('Old text.');
    expect(queryByTestId('ticket-history-change')).toBeNull();
    await fireEvent.click(getByTestId('ticket-history-show'));
    expect(getByTestId('ticket-history-change').textContent).toContain('Old text.');
    expect(getByTestId('ticket-history-change').textContent).toContain('New text.');
    await fireEvent.click(getByTestId('ticket-history-show'));
    expect(queryByTestId('ticket-history-change')).toBeNull();
  });
});
