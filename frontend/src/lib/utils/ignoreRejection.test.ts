import { describe, expect, it } from 'vitest';
import { ignoreRejection } from './ignoreRejection';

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

  it('accepts only a listed reason', async () => {
    // @ts-expect-error a reason must be an IgnoredRejection.
    await ignoreRejection(Promise.resolve(), 'because');
  });
});
