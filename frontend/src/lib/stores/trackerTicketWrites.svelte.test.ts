import { flushSync } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { WriteView } from '../../../bindings/agent-overflow/internal/trackerapp/models';
import {
  editTicketFields,
  fieldTarget,
  loadTicketLinkTypes,
  ticketLinkTypes,
  ticketWrite,
  type TicketWriteContext,
} from './trackerTicketWrites.svelte';
import { trackerTicketKey } from './trackerTicket.svelte';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { FORM_READ_AGE_MS } from '../pageTiming';
import { trimColdCaches } from '../utils/idleCacheTrim';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { stageBackend } from '../../test/helpers/backends';
import { detachBackend } from '../transport/backends';
import { getToasts } from './toast.svelte';

function ticketCtx(issue: string, backend: BackendKey = HOME_BACKEND): TicketWriteContext {
  const ref = { backend, projectId: 'p1', connection: 'c1', issue };
  return { key: trackerTicketKey(ref), ref, label: `PROJ-${issue}` };
}

function applied(): WriteView {
  return { parts: [{ step: 'edit', state: 'applied' }] } as WriteView;
}

describe('trackerTicketWrites lifecycle', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('clears detached backend reads while retaining open-form heldReads across idle trim', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-01T00:00:00Z'));
    stageBackend({ id: 'remote-a' });
    setBindingMock('TrackerLinkTypes', async (connection: string) => [{ id: connection, name: connection }]);

    await loadTicketLinkTypes(HOME_BACKEND, 'c-home');
    await loadTicketLinkTypes('remote-a', 'c-remote');
    expect(ticketLinkTypes(HOME_BACKEND, 'c-home')).not.toBeNull();
    expect(ticketLinkTypes('remote-a', 'c-remote')).not.toBeNull();

    detachBackend('remote-a');
    expect(ticketLinkTypes('remote-a', 'c-remote')).toBeNull();
    expect(ticketLinkTypes(HOME_BACKEND, 'c-home')).not.toBeNull();

    vi.advanceTimersByTime(FORM_READ_AGE_MS + 60_000);
    trimColdCaches();
    expect(ticketLinkTypes(HOME_BACKEND, 'c-home')?.value).toEqual([{ id: 'c-home', name: 'c-home' }]);
  });

  it('prunes settled empty write boxes on idle trim and reattaches mounted readers', async () => {
    setBindingMock('EditTrackerIssue', () => Promise.resolve(applied()));
    const target = fieldTarget('priority');
    const edit = [{ field: 'priority', value: { kind: 'option', id: 'p1' } }] as never;

    const ctx = ticketCtx('t-1');
    const boxless = ticketCtx('t-never-written');
    let pending = false;
    let boxlessRuns = 0;

    const stop = $effect.root(() => {
      $effect(() => { pending = ticketWrite(ctx.key, target)?.pending === true; });
      $effect(() => { void ticketWrite(boxless.key, target); boxlessRuns += 1; });
    });

    try {
      flushSync();
      await editTicketFields(ctx, target, edit);
      flushSync();
      const runsAfterWarm = boxlessRuns;

      // Before idle trim, rewriting the warm ticket reuses its box without waking boxless readers.
      await editTicketFields(ctx, target, edit);
      flushSync();
      expect(boxlessRuns).toBe(runsAfterWarm);

      // Idle trim drops the settled empty box; a later write recreates it and reattaches readers.
      trimColdCaches();
      flushSync();
      let finishWrite!: (value: WriteView) => void;
      setBindingMock('EditTrackerIssue', () => new Promise<WriteView>((resolve) => { finishWrite = resolve; }));
      const next = editTicketFields(ctx, target, edit);
      flushSync();
      expect(pending).toBe(true);
      expect(boxlessRuns).toBe(runsAfterWarm + 1);
      finishWrite(applied());
      await next;
      flushSync();
      expect(pending).toBe(false);
    } finally {
      stop();
    }
  });
});

// The two tests below run in order: the first leaves a write pending, the
// second sees what the between-test reset left of it, then lets the first
// write's send fail and a second leaked write's wait end.
describe('trackerTicketWrites across the reset after a test', () => {
  const ctx = ticketCtx('reset-1');
  const target = fieldTarget('priority');
  const edit = [{ field: 'priority', value: { kind: 'option', id: 'p1' } }] as never;
  let failLeaked: (err: Error) => void = () => {};
  let endWait: () => void = () => {};

  it('leaves a write pending', () => {
    setBindingMock('EditTrackerIssue', () => new Promise<WriteView>((_resolve, reject) => { failLeaked = reject; }));
    void editTicketFields(ctx, target, edit);
    expect(ticketWrite(ctx.key, target)?.pending).toBe(true);
    const waiting = fieldTarget('assignee');
    void editTicketFields(ctx, waiting, [{ field: 'assignee', value: { kind: 'user', id: 'u1' } }] as never, new Promise((resolve) => { endWait = resolve; }));
    expect(ticketWrite(ctx.key, waiting)?.pending).toBe(true);
  });

  it('starts with no write held, and the leaked write settles into nothing', async () => {
    expect(ticketWrite(ctx.key, target)).toBeNull();
    const sent = setBindingMock('EditTrackerIssue', () => new Promise<WriteView>(() => {}));
    void editTicketFields(ctx, target, edit);
    failLeaked(new Error('socket closed'));
    endWait();
    for (let i = 0; i < 10; i += 1) await Promise.resolve();
    expect(ticketWrite(ctx.key, target)?.pending).toBe(true);
    // The write that waited sends nothing once its wait ends.
    expect(sent.mock.calls.map((call) => (call[1] as { fields: { field: string }[] }).fields[0].field)).toEqual(['priority']);
    expect(getToasts()).toEqual([]);
  });
});
