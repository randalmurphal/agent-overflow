import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import { tick } from 'svelte';
import TicketPicker, { type PickItem, type PickList } from './TicketPicker.svelte';

const INITIAL_ITEMS: PickItem[] = [
  { id: '1', name: 'Alice' },
  { id: '2', name: 'Bob' },
];

describe('<TicketPicker> debounce', () => {
  let anchor: HTMLButtonElement;

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    anchor = document.createElement('button');
    document.body.appendChild(anchor);
  });

  afterEach(() => {
    vi.useRealTimers();
    anchor.remove();
  });

  async function flushMicrotasks(): Promise<void> {
    await Promise.resolve();
    await tick();
    await Promise.resolve();
    await tick();
  }

  it('coalesces rapid remote searches onto one trailing call', async () => {
    const load = vi.fn(async (query: string): Promise<PickList> => ({
      items: query ? [{ id: '3', name: `Match ${query}` }] : INITIAL_ITEMS,
      more: true,
    }));

    const view = render(TicketPicker, {
      props: {
        anchor,
        open: true,
        label: 'Assignee',
        load,
        checked: new Set<string>(),
        onPick: () => {},
        onClose: () => {},
      },
    });
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(1);
    expect(load).toHaveBeenLastCalledWith('');

    const input = document.body.querySelector<HTMLInputElement>('[data-testid="ticket-picker-find"]')!;
    expect(input).not.toBeNull();

    await fireEvent.input(input, { target: { value: 'c' } });
    await vi.advanceTimersByTimeAsync(100);
    await fireEvent.input(input, { target: { value: 'ch' } });
    await vi.advanceTimersByTimeAsync(100);
    await fireEvent.input(input, { target: { value: 'charlie' } });
    await vi.advanceTimersByTimeAsync(249);
    expect(load).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(1);
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(2);
    expect(load).toHaveBeenLastCalledWith('charlie');
    view.unmount();
  });

  it('cancels a pending remote search when cleared or closed before the quiet edge', async () => {
    const load = vi.fn(async (): Promise<PickList> => ({ items: INITIAL_ITEMS, more: true }));
    const view = render(TicketPicker, {
      props: {
        anchor,
        open: true,
        label: 'Assignee',
        load,
        checked: new Set<string>(),
        onPick: () => {},
        onClose: () => {},
      },
    });
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(1);

    const input = document.body.querySelector<HTMLInputElement>('[data-testid="ticket-picker-find"]')!;
    await fireEvent.input(input, { target: { value: 'al' } });
    await vi.advanceTimersByTimeAsync(100);
    await fireEvent.input(input, { target: { value: '   ' } });
    await vi.advanceTimersByTimeAsync(300);
    expect(load).toHaveBeenCalledTimes(1);

    await fireEvent.input(input, { target: { value: 'bo' } });
    await vi.advanceTimersByTimeAsync(100);
    await view.rerender({
      anchor,
      open: false,
      label: 'Assignee',
      load,
      checked: new Set<string>(),
      onPick: () => {},
      onClose: () => {},
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(load).toHaveBeenCalledTimes(1);
    view.unmount();
  });
});
