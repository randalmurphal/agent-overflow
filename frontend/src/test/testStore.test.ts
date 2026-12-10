import { describe, expect, it } from 'vitest';
import type { Cell } from '../lib/utils/store.svelte';
import { testStore } from './helpers/testStore';
import { getBindingMock, setBindingMock } from './mocks/bindings-app';

// The tests run in order: the second reads what the first left.
let cell: Cell<number> | undefined;
let mockAtReset: boolean | null = null;
let resets = 0;

// Each test reads what the one before it left, so they never shuffle.
describe('testStore across tests', { shuffle: false }, () => {
  it('a test changes a test store whose cleanup reads a binding mock', () => {
    const store = testStore();
    cell = store.state(() => 0);
    cell.current = 3;
    const mock = setBindingMock('GetVersion', async () => '1.0.0');
    store.lifetime.add(() => {
      mockAtReset = getBindingMock('GetVersion') === mock;
    });
    store.onReset(() => {
      resets += 1;
    });
  });

  it('resets the store after the test, while the test\'s binding mocks were still installed', () => {
    expect(cell!.current).toBe(0);
    expect(mockAtReset).toBe(true);
  });

  it('resets a store once, after the test that made it, and not after later tests', () => {
    expect(resets).toBe(1);
  });
});
