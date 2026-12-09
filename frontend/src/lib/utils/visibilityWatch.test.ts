import { describe, expect, it, vi } from 'vitest';
import { testStore } from '../../test/helpers/testStore';
import { lazyVisibilityWatch } from './visibilityWatch';

describe('lazyVisibilityWatch', () => {
  it('adds nothing until watched, then one listener however often it is watched', () => {
    const store = testStore();
    const onChange = vi.fn();
    const watch = lazyVisibilityWatch(store, onChange);
    document.dispatchEvent(new Event('visibilitychange'));
    expect(onChange).not.toHaveBeenCalled();
    watch();
    watch();
    expect(store.lifetime.size).toBe(1);
    document.dispatchEvent(new Event('visibilitychange'));
    expect(onChange).toHaveBeenCalledTimes(1);
  });

  it('removes the listener at reset and adds it again on the next watch', () => {
    const store = testStore();
    const onChange = vi.fn();
    const watch = lazyVisibilityWatch(store, onChange);
    watch();
    store.reset();
    document.dispatchEvent(new Event('visibilitychange'));
    expect(onChange).not.toHaveBeenCalled();
    watch();
    document.dispatchEvent(new Event('visibilitychange'));
    expect(onChange).toHaveBeenCalledTimes(1);
  });
});
