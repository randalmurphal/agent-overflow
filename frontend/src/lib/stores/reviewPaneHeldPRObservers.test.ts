// The review store's companion-closed and thread-removed observers attach
// on its first state and detach with the store's reset, so tests do not
// stack them and every test's first state attaches them again.

import { expect, it, vi } from 'vitest';
import type { Thread } from '../types/models';
import { companionSubjectKey } from './companionSubject';
import { reviewStateForPane, type ReviewSubject } from './reviewPane.svelte';

const live = vi.hoisted(() => ({ companionClosed: 0, threadRemoved: 0 }));

// Counts the registrations that have not been undone.
function counted<A extends unknown[]>(add: (...args: A) => () => void, key: keyof typeof live) {
  return (...args: A): (() => void) => {
    const off = add(...args);
    live[key] += 1;
    return () => {
      live[key] -= 1;
      off();
    };
  };
}

vi.mock('./companionPanes.svelte', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./companionPanes.svelte')>();
  return { ...actual, addCompanionClosedObserver: counted(actual.addCompanionClosedObserver, 'companionClosed') };
});
vi.mock('./threads.svelte', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./threads.svelte')>();
  return { ...actual, addThreadRemovedObserver: counted(actual.addThreadRemovedObserver, 'threadRemoved') };
});

function subject(): ReviewSubject {
  const workspace = { projectId: 'project-1', workspacePath: '/tmp/ws' };
  const thread = { id: 'thread-1', projectId: workspace.projectId } as Thread;
  return { identity: companionSubjectKey({ thread, workspace }), threadId: thread.id, rowId: thread.id, workspace };
}

// The tests run in order: each reads what the reset after the one before it did.
it('attaches each observer once, on the first state', () => {
  expect(live).toEqual({ companionClosed: 0, threadRemoved: 0 });
  reviewStateForPane('pane-1', subject(), { deferInitialLoad: true });
  reviewStateForPane('pane-2', subject(), { deferInitialLoad: true });
  expect(live).toEqual({ companionClosed: 1, threadRemoved: 1 });
});

it('detaches them at the reset and attaches them again on the next first state', () => {
  expect(live).toEqual({ companionClosed: 0, threadRemoved: 0 });
  reviewStateForPane('pane-1', subject(), { deferInitialLoad: true });
  expect(live).toEqual({ companionClosed: 1, threadRemoved: 1 });
});
