import { describe, expect, it } from 'vitest';
import { ignoreRejection, ignoreThrow } from './ignoreFailure';

describe('ignoreRejection', () => {
  it('resolves after a fulfilled promise settles', async () => {
    let settled = false;
    const promise = Promise.resolve().then(() => {
      settled = true;
    });
    await ignoreRejection(promise, 'observed-elsewhere');
    expect(settled).toBe(true);
  });

  it('resolves instead of rejecting', async () => {
    await expect(ignoreRejection(Promise.reject(new Error('reported')), 'owner-reports')).resolves.toBeUndefined();
  });

  it('waits for a rejection to settle before resolving', async () => {
    let reject!: (err: Error) => void;
    const promise = new Promise<void>((_, rejectWith) => {
      reject = rejectWith;
    });
    let done = false;
    const waiting = ignoreRejection(promise, 'owner-reports').then(() => {
      done = true;
    });
    await Promise.resolve();
    expect(done).toBe(false);
    reject(new Error('reported'));
    await waiting;
    expect(done).toBe(true);
  });

  it('resolves at once when there is nothing to wait for', async () => {
    await expect(ignoreRejection(null, 'observed-elsewhere')).resolves.toBeUndefined();
    await expect(ignoreRejection(undefined, 'observed-elsewhere')).resolves.toBeUndefined();
  });

  it('calls a function at once and drops its synchronous throw or its rejection', async () => {
    let called = false;
    const waiting = ignoreRejection(() => {
      called = true;
      throw new Error('reported');
    }, 'owner-reports');
    expect(called).toBe(true);
    await expect(waiting).resolves.toBeUndefined();
    await expect(ignoreRejection(() => Promise.reject(new Error('reported')), 'owner-reports')).resolves.toBeUndefined();
  });

  it('accepts only a listed reason', async () => {
    // @ts-expect-error a reason must be an IgnoredFailure.
    await ignoreRejection(Promise.resolve(), 'because');
  });
});

describe('ignoreThrow', () => {
  it('runs synchronously and drops what it throws', () => {
    const ran: string[] = [];
    ignoreThrow(() => {
      ran.push('ran');
      throw new Error('storage unavailable');
    }, 'best-effort');
    ran.push('after');
    expect(ran).toEqual(['ran', 'after']);
  });

  it('accepts only a listed reason', () => {
    // @ts-expect-error a reason must be an IgnoredFailure.
    ignoreThrow(() => undefined, 'because');
  });

  it('accepts only a synchronous function', async () => {
    // A rejection here would escape ignoreThrow; these must not compile.
    // @ts-expect-error an async function returns a promise.
    ignoreThrow(async () => {}, 'best-effort');
    const settled = Promise.resolve();
    // @ts-expect-error a promise-returning function.
    ignoreThrow(() => settled, 'best-effort');
    await settled;
  });
});
