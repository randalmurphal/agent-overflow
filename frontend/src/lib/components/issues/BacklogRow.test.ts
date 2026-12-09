// A Backlog row's labels on a pointer screen: the first two shown, and a
// count of the rest that names them in its title.

import { render } from '@testing-library/svelte';
import { describe, expect, it } from 'vitest';
import type { RowView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import BacklogRow from './BacklogRow.svelte';
import type { CardField } from '../../stores/issuesPane.svelte';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';
import { HOME_BACKEND } from '../../transport/backendKey';

function row(labels: { id: string; name: string }[]): RowView {
  return {
    order: 'k1',
    card: { id: '1', key: 'WEB-1', title: 'First story', status: { id: 's1', name: 'To Do' }, created: 0, updated: 0, labels },
  } as RowView;
}

function mountRow(value: RowView) {
  return render(BacklogRow, {
    props: {
      row: value, mark: undefined, boardRef: { backend: HOME_BACKEND, projectId: 'p1', connection: 'c1', board: '1' },
      hidden: new Set<CardField>(), unit: 'points', scale: [], typed: false, compact: false, open: false, carried: false,
      editing: null, words: [], onOpen: () => {}, onMenu: () => {}, onEdit: () => {},
    },
    context: ticketWriteSurfaceContext(() => true),
  });
}

describe('a backlog row', () => {
  it('shows two labels and counts the rest, naming them in the count\'s title', async () => {
    const view = mountRow(row([{ id: 'a', name: 'backend' }, { id: 'b', name: 'api' }, { id: 'c', name: 'billing' }, { id: 'd', name: '' }]));
    const labels = view.getByTestId('issues-card-labels');
    const more = labels.lastElementChild as HTMLElement;
    expect(more.textContent).toBe('+2');
    expect(more.title).toBe('billing, d');
    await view.rerender({ row: row([{ id: 'a', name: 'backend' }, { id: 'b', name: 'api' }, { id: 'e', name: 'ops' }]) });
    expect((view.getByTestId('issues-card-labels').lastElementChild as HTMLElement).title).toBe('ops');
  });
});
