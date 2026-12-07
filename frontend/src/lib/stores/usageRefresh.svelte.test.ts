import { describe, expect, it, vi } from 'vitest';
import { bumpAllUsageRefresh, bumpUsageRefresh, getUsageRefreshVersion, onThreadUsageRefresh } from './usageRefresh.svelte';

describe('usageRefresh', () => {
  it('bumps the version and notifies the thread\'s listeners until they unsubscribe', () => {
    const mine = vi.fn();
    const other = vi.fn();
    const stop = onThreadUsageRefresh('t1', mine);
    onThreadUsageRefresh('t2', other);
    bumpUsageRefresh('t1', 'failed');
    expect(getUsageRefreshVersion()).toBe(1);
    expect(mine).toHaveBeenCalledWith('failed');
    expect(other).not.toHaveBeenCalled();
    bumpAllUsageRefresh();
    expect(getUsageRefreshVersion()).toBe(2);
    expect(other).toHaveBeenCalledTimes(1);
    stop();
    bumpUsageRefresh('t1');
    expect(mine).toHaveBeenCalledTimes(2);
  });
});

// The tests run in order: the second sees what the first left.
describe('usageRefresh between tests', () => {
  let calls = 0;
  const leftover = () => {
    calls += 1;
  };

  it('a test bumps the version and leaves a listener subscribed', () => {
    onThreadUsageRefresh('t1', leftover);
    bumpUsageRefresh('t1');
    expect(calls).toBe(1);
  });

  it('the next test starts at version 0 with no listener', () => {
    expect(getUsageRefreshVersion()).toBe(0);
    bumpAllUsageRefresh();
    expect(calls).toBe(1);
  });
});
