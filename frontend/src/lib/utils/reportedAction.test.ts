import { afterEach, describe, expect, it, vi } from 'vitest';
import { backgroundAction, reportedAction } from './reportedAction';
import { getToasts } from '../stores/toast.svelte';
import {
  frontendErrorCaptureStateForTest,
  setFrontendDiagnosticObserverForTest,
} from './frontendErrorCapture';
import { TransportError } from '../transport/wsClient';

class Abandoned extends Error {}

/** An error whose message cannot be read: formatting it throws. */
function hostileError(): object {
  return Object.defineProperty({}, 'message', {
    get() {
      throw new Error('getter exploded');
    },
  });
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('reportedAction', () => {
  it('toasts a rejection with its context and keeps the error behind the toast', async () => {
    const err = new Error('disk full');
    await reportedAction('Failed to save', async () => {
      throw err;
    });
    const toast = getToasts().at(-1);
    expect(toast?.type).toBe('error');
    expect(toast?.message).toBe('Failed to save: disk full');
    expect(toast?.captured?.report.chain).toEqual(['disk full']);
  });

  it('toasts a synchronous throw and never rejects', async () => {
    await expect(reportedAction('Failed to save', () => {
      throw new Error('bad input');
    })).resolves.toBeUndefined();
    expect(getToasts().at(-1)?.message).toBe('Failed to save: bad input');
  });

  it('starts the action synchronously and toasts nothing on success', async () => {
    const before = getToasts().length;
    let started = false;
    const done = reportedAction('Failed to save', async () => {
      started = true;
    });
    expect(started).toBe(true);
    await done;
    expect(getToasts().length).toBe(before);
  });

  it('stays silent for an expected error and toasts every other one', async () => {
    const expected = (err: unknown) => err instanceof Abandoned;
    const before = getToasts().length;
    await reportedAction('Failed to add', () => Promise.reject(new Abandoned('dismissed')), { expected });
    expect(getToasts().length).toBe(before);
    await reportedAction('Failed to add', () => Promise.reject(new Error('refused')), { expected });
    expect(getToasts().at(-1)?.message).toBe('Failed to add: refused');
  });

  it('keeps a paired computer\'s refusal sticky and shown once', async () => {
    const refusal = new TransportError('method_not_found', 'unknown method');
    refusal.dispatchRefusal = 'unsupported';
    const before = getToasts().length;
    await reportedAction('Failed to add', () => Promise.reject(refusal));
    await reportedAction('Failed to add', () => Promise.reject(refusal));
    const added = getToasts().slice(before);
    expect(added).toHaveLength(1);
    expect(added[0].duration).toBe(0);
    expect(added[0].captured?.report.refusal).toBeDefined();
  });

  it('falls back to the console when the error cannot be formatted or the predicate throws', async () => {
    const console_ = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const before = getToasts().length;
    const hostile = hostileError();
    await expect(reportedAction('Failed to save', () => Promise.reject(hostile))).resolves.toBeUndefined();
    const broken = () => {
      throw new Error('predicate failed');
    };
    await expect(reportedAction('Failed to save', () => Promise.reject(new Error('x')), { expected: broken }))
      .resolves.toBeUndefined();
    expect(getToasts().length).toBe(before);
    expect(console_).toHaveBeenCalledTimes(2);
    expect(console_.mock.calls[0]?.[1]).toBe(hostile);
  });
});

describe('backgroundAction', () => {
  it('warns and records a diagnostic under its label, with the error as detail', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const observed = vi.fn();
    setFrontendDiagnosticObserverForTest(observed);
    const err = new Error('read failed');
    await expect(backgroundAction('threads refresh failed', () => Promise.reject(err))).resolves.toBeUndefined();
    expect(warn).toHaveBeenCalledWith('threads refresh failed', err);
    expect(observed).toHaveBeenCalledWith('threads refresh failed', 'read failed');
  });

  it('reports a synchronous throw and stays silent on success', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const observed = vi.fn();
    setFrontendDiagnosticObserverForTest(observed);
    await backgroundAction('ok', () => undefined);
    expect(observed).not.toHaveBeenCalled();
    await backgroundAction('sync throw', () => {
      throw new Error('boom');
    });
    expect(observed).toHaveBeenCalledWith('sync throw', 'boom');
  });

  it('keeps one diagnostic signature for a label however its errors vary', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    for (let i = 0; i < 50; i += 1) {
      await backgroundAction('constant label', () => Promise.reject(new Error(`failure ${i}`)));
    }
    expect(frontendErrorCaptureStateForTest().distinctSignatures).toBe(1);
  });

  it('falls back to the console when the error cannot be formatted', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const console_ = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const hostile = hostileError();
    await expect(backgroundAction('label', () => Promise.reject(hostile))).resolves.toBeUndefined();
    expect(console_).toHaveBeenCalledTimes(1);
    expect(console_.mock.calls[0]?.[1]).toBe(hostile);
  });
});
