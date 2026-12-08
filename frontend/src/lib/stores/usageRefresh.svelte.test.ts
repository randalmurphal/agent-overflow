import { describe, expect, it, vi } from 'vitest';
import { bumpAllUsageRefresh, bumpUsageRefresh, onGlobalUsageRefresh, onThreadUsageRefresh } from './usageRefresh.svelte';

describe('usageRefresh', () => {
  it('notifies the thread\'s listeners until they unsubscribe', () => {
    const mine = vi.fn();
    const other = vi.fn();
    const stop = onThreadUsageRefresh('t1', mine);
    onThreadUsageRefresh('t2', other);
    bumpUsageRefresh('t1', 'failed');
    expect(mine).toHaveBeenCalledWith('failed');
    expect(other).not.toHaveBeenCalled();
    bumpAllUsageRefresh();
    expect(other).toHaveBeenCalledTimes(1);
    stop();
    bumpUsageRefresh('t1');
    expect(mine).toHaveBeenCalledTimes(2);
  });

  it('notifies global listeners for every thread\'s change and for a gap', () => {
    const aggregate = vi.fn();
    const stop = onGlobalUsageRefresh(aggregate);
    bumpUsageRefresh('t1', 'failed');
    bumpUsageRefresh('t2');
    expect(aggregate).toHaveBeenCalledTimes(2);
    // Aggregate surfaces never show one thread's error.
    expect(aggregate).toHaveBeenNthCalledWith(1);
    bumpAllUsageRefresh();
    expect(aggregate).toHaveBeenCalledTimes(3);
    stop();
    bumpUsageRefresh('t1');
    expect(aggregate).toHaveBeenCalledTimes(3);
  });
});

// The tests run in order: the second sees what the first left.
describe('usageRefresh between tests', () => {
  let calls = 0;
  const leftover = () => {
    calls += 1;
  };

  it('a test leaves thread and global listeners subscribed', () => {
    onThreadUsageRefresh('t1', leftover);
    onGlobalUsageRefresh(leftover);
    bumpUsageRefresh('t1');
    expect(calls).toBe(2);
  });

  it('the next test starts with no listener', () => {
    bumpAllUsageRefresh();
    expect(calls).toBe(2);
  });
});
