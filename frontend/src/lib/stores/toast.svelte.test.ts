import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';
import { addErrorToast, addToast, getToasts, holdToast, releaseToast, removeToast } from './toast.svelte';
import { DisconnectedError } from '../transport/wsClient';
import { installComputerNamer } from '../transport/disconnectWording';
import { userFacingError } from '../utils/userFacingError';

describe('toast store', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    // Drain any state from prior tests.
    for (const t of Array.from(getToasts())) removeToast(t.id);
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('appends a new toast with monotonically unique ids', () => {
    const id1 = addToast('info', 'first');
    const id2 = addToast('error', 'second');
    expect(id1).not.toBe(id2);
    const list = getToasts();
    expect(list.map((t) => t.id)).toEqual([id1, id2]);
    expect(list.map((t) => t.message)).toEqual(['first', 'second']);
  });

  it('removes a toast automatically after its duration elapses', () => {
    const id = addToast('info', 'expires', 1000);
    expect(getToasts()).toHaveLength(1);
    vi.advanceTimersByTime(999);
    expect(getToasts()).toHaveLength(1);
    vi.advanceTimersByTime(2);
    expect(getToasts().find((t) => t.id === id)).toBeUndefined();
  });

  it('removeToast cancels the pending timer', () => {
    const id = addToast('info', 'cancel me', 1000);
    removeToast(id);
    expect(getToasts().find((t) => t.id === id)).toBeUndefined();

    // Fast-forward; nothing else should happen / throw.
    vi.advanceTimersByTime(5000);
    expect(getToasts().find((t) => t.id === id)).toBeUndefined();
  });

  it('removeToast on unknown id is a no-op', () => {
    const id = addToast('info', 'keep');
    removeToast('not-a-real-id');
    expect(getToasts().find((t) => t.id === id)).toBeDefined();
  });

  it('retains an actionable failure until explicitly dismissed', () => {
    const run = vi.fn();
    const id = addToast('error', 'Computer unavailable', 0, { label: 'Try again', run });
    vi.advanceTimersByTime(60_000);
    expect(getToasts().find((toast) => toast.id === id)?.action?.label).toBe('Try again');
    expect(run).not.toHaveBeenCalled();
    removeToast(id);
    expect(getToasts()).toEqual([]);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('keeps the error behind an error toast', () => {
    const err = new Error('disk full');
    const id = addErrorToast('Could not save: disk full', err);
    const toast = getToasts().find((t) => t.id === id);
    expect(toast?.type).toBe('error');
    expect(toast?.message).toBe('Could not save: disk full');
    expect(toast?.captured?.report.context).toBe('Could not save: disk full');
    expect(toast?.captured?.report.chain).toEqual(['disk full']);
    expect(addToast('error', 'plain') && getToasts().at(-1)?.captured).toBeUndefined();
  });

  it('shows calls that fail together on one computer as one toast', () => {
    installComputerNamer((key) => {
      const name = ({ nexus: 'Nexus', gpu: 'GPU box' } as Record<string, string>)[key];
      return name === undefined ? null : { name, local: false };
    });
    const offline = (backend: string) => new DisconnectedError('computer offline', { backend, reason: 'offline' });
    // Two parallel calls on Nexus, each toasting its own failure.
    const first = offline('nexus');
    const second = offline('nexus');
    const id = addErrorToast(userFacingError(first), first);
    expect(addErrorToast(userFacingError(second), second)).toBe(id);
    expect(getToasts().map((t) => t.message)).toEqual(['Nexus is offline.']);
    // Another computer's failure is its own toast.
    const gpu = offline('gpu');
    expect(addErrorToast(userFacingError(gpu), gpu)).not.toBe(id);
    // The same headline for a different reason stays apart too.
    const generic = addErrorToast('Could not rename the thread', first);
    expect(addErrorToast('Could not rename the thread', gpu)).not.toBe(generic);
    expect(addErrorToast('Could not rename the thread', second)).toBe(generic);
    expect(getToasts().map((t) => t.message)).toEqual([
      'Nexus is offline.', 'GPU box is offline.', 'Could not rename the thread', 'Could not rename the thread',
    ]);
  });

  it('restarts a repeated error toast\'s delay, and toasts again once it is gone', () => {
    const err = new Error('disk full');
    const id = addErrorToast('Could not save', err, 1000);
    vi.advanceTimersByTime(900);
    expect(addErrorToast('Could not save', new Error('disk full'), 1000)).toBe(id);
    vi.advanceTimersByTime(900);
    expect(getToasts().map((t) => t.id)).toEqual([id]);
    vi.advanceTimersByTime(101);
    expect(getToasts()).toEqual([]);
    expect(addErrorToast('Could not save', err, 1000)).not.toBe(id);
  });

  it('keeps a held repeated toast held', () => {
    const id = addErrorToast('Could not save', new Error('disk full'), 1000);
    holdToast(id);
    expect(addErrorToast('Could not save', new Error('disk full'), 1000)).toBe(id);
    vi.advanceTimersByTime(5000);
    expect(getToasts().map((t) => t.id)).toEqual([id]);
  });

  it('shows a plain error toast once while it is up, and never folds other kinds', () => {
    const id = addToast('error', 'Computer unavailable');
    expect(addToast('error', 'Computer unavailable')).toBe(id);
    expect(addToast('info', 'Saved')).not.toBe(addToast('info', 'Saved'));
    // A plain toast and one that carries its error are different toasts.
    expect(addErrorToast('Computer unavailable', new Error('unreachable'))).not.toBe(id);
  });

  it('never folds a toast that carries an action, nor folds another into it', () => {
    const copy = (text: string) => ({ label: 'Copy text', run: vi.fn(), keep: true, text });
    const lost = new DisconnectedError('socket closed', { backend: 'nexus' });
    // Two writes lost to the same failure: each toast holds its own text.
    const first = addErrorToast('Could not save your edit', lost, 0, copy('first draft'));
    const second = addErrorToast('Could not save your edit', lost, 0, copy('second draft'));
    expect(second).not.toBe(first);
    // A failure with nothing to do is not folded into one that has.
    const plain = addErrorToast('Could not save your edit', lost);
    expect(plain).not.toBe(first);
    // Nor one that has something to do into one that has not: its text
    // would be lost.
    const third = addErrorToast('Could not save your edit', lost, 0, copy('third draft'));
    expect(third).not.toBe(plain);
    // Plain toasts with an action stay apart the same way.
    const retry = { label: 'Retry', run: vi.fn() };
    const unavailable = addToast('error', 'Computer unavailable');
    const withRetry = addToast('error', 'Computer unavailable', 0, retry);
    expect(withRetry).not.toBe(unavailable);
    expect(addToast('error', 'Computer unavailable', 0, retry)).not.toBe(withRetry);
    expect(getToasts()).toHaveLength(7);
  });

  it('holds a toast past its delay and restarts the full delay on release', () => {
    const id = addToast('info', 'held', 1000);
    vi.advanceTimersByTime(900);
    holdToast(id);
    vi.advanceTimersByTime(5000);
    expect(getToasts().find((t) => t.id === id)).toBeDefined();

    releaseToast(id);
    vi.advanceTimersByTime(999);
    expect(getToasts().find((t) => t.id === id)).toBeDefined();
    vi.advanceTimersByTime(2);
    expect(getToasts().find((t) => t.id === id)).toBeUndefined();
  });

  it('does not start a timer for a persistent toast on release', () => {
    const id = addToast('error', 'Computer unavailable', 0);
    holdToast(id);
    releaseToast(id);
    expect(vi.getTimerCount()).toBe(0);
    removeToast(id);
  });
});
