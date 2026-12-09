import { describe, expect, it } from 'vitest';
import { resetRegistry } from '../../test/resetRegistry';
import {
  beginThreadInterrupt,
  finishThreadInterrupt,
  isThreadInterruptCurrent,
  isThreadInterruptPending,
} from './threadInterruptState.svelte';

describe('threadInterruptState', () => {

  it('allows one interrupt transaction per thread', () => {
    const token = beginThreadInterrupt('thread-a');
    expect(token).not.toBeNull();
    expect(beginThreadInterrupt('thread-a')).toBeNull();
    expect(beginThreadInterrupt('thread-b')).not.toBeNull();
    expect(isThreadInterruptPending('thread-a')).toBe(true);
    expect(isThreadInterruptPending('thread-b')).toBe(true);
  });

  it('does not let an older completion clear a newer transaction', () => {
    const first = beginThreadInterrupt('thread-a')!;
    finishThreadInterrupt('thread-a', first);
    const second = beginThreadInterrupt('thread-a')!;

    finishThreadInterrupt('thread-a', first);
    expect(isThreadInterruptPending('thread-a')).toBe(true);

    finishThreadInterrupt('thread-a', second);
    expect(isThreadInterruptPending('thread-a')).toBe(false);
  });

  it('never matches a transaction begun before a reset to one begun after it', async () => {
    const before = beginThreadInterrupt('thread-reset')!;
    expect(await resetRegistry.reset()).toEqual([]); // as between two tests
    const after = beginThreadInterrupt('thread-reset')!;
    expect(isThreadInterruptCurrent('thread-reset', before)).toBe(false);
    finishThreadInterrupt('thread-reset', before);
    expect(isThreadInterruptPending('thread-reset')).toBe(true);
    expect(isThreadInterruptCurrent('thread-reset', after)).toBe(true);
  });
});
