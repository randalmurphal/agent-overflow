import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render } from '@testing-library/svelte';
import SplitResizer from './SplitResizer.svelte';
import type { SplitWidth } from './splitWidth.svelte';

function fakeColumn(width: number) {
  return {
    width,
    bounds: { min: 100, max: 600 },
    set: vi.fn(),
    remember: vi.fn(),
    reset: vi.fn(),
  };
}

describe('SplitResizer drag', () => {
  afterEach(() => cleanup());

  it('drives the width while the pointer is down and releases its listeners when the drag ends', async () => {
    const column = fakeColumn(300);
    const { getByTestId } = render(SplitResizer, { column: column as unknown as SplitWidth, testId: 'split' });
    const handle = getByTestId('split');
    handle.setPointerCapture = () => {};

    await fireEvent.pointerDown(handle, { clientX: 100, pointerId: 1 });
    await fireEvent.pointerMove(handle, { clientX: 130, pointerId: 1 });
    expect(column.set).toHaveBeenLastCalledWith(330, false);
    await fireEvent.pointerUp(handle, { pointerId: 1 });
    expect(column.remember).toHaveBeenCalledTimes(1);

    // The ended drag no longer moves the column or remembers again.
    await fireEvent.pointerMove(handle, { clientX: 200, pointerId: 1 });
    await fireEvent.pointerCancel(handle, { pointerId: 1 });
    expect(column.set).toHaveBeenCalledTimes(1);
    expect(column.remember).toHaveBeenCalledTimes(1);
  });
});
