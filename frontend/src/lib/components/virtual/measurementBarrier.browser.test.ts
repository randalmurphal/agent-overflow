import { expect, it, vi } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import TimelineVirtualizerHarness from './TimelineVirtualizerHarness.svelte';
import { createUseStickToBottomController } from '../../utils/scroll/index.svelte';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import { captureResizeObserverLoopErrors } from '../../../test/helpers/resizeObserverLoopErrors';

it('commits fresh geometry for retained rows and expanded mount windows before completing', async () => {
  const host = document.createElement('div');
  document.body.append(host);
  const errors = captureResizeObserverLoopErrors();
  const controller = createUseStickToBottomController();
  const app = mount(TimelineVirtualizerHarness, {
    target: host,
    props: { initialRows: Array.from({ length: 60 }, (_, i) => ({ id: `row-${i}`, heightPx: 100, label: `Row ${i}` })),
      viewportPx: 600, bufferSize: 400, controlledHost: controller.virtualizerHost },
  });
  try {
    await waitFor(() => Boolean(app.handle()), 'virtualizer handle');
    const list = app.handle()!;
    await list.holdForRowMeasurements(new AbortController().signal);
    const before = list.sizeAt(59);
    await raf();
    app.resizeRow('row-59', 20);
    await tick();
    await list.holdForRowMeasurements(new AbortController().signal);
    expect(list.sizeAt(59)).toBe(20);
    expect(before).toBe(100);
    // A replacement can redistribute height without changing the total.
    await raf();
    const total = list.getTotalSize();
    app.resizeRow('row-59', 60);
    app.resizeRow('row-58', 60);
    await tick();
    await list.holdForRowMeasurements(new AbortController().signal);
    expect([list.sizeAt(58), list.sizeAt(59)]).toEqual([60, 60]);
    expect(list.getTotalSize()).toBe(total);
    // Unchanged rows still produce a fresh measurement and complete.
    await list.holdForRowMeasurements(new AbortController().signal);
    await raf();
    expect(errors.messages).toEqual([]);
  } finally {
    errors.stop();
    controller.detach();
    await unmount(app);
    host.remove();
  }
});

it('remeasures just the retained row affected by a disclosure and skips an offscreen change', async () => {
  const host = document.createElement('div');
  document.body.append(host);
  const app = mount(TimelineVirtualizerHarness, {
    target: host,
    props: {
      initialRows: Array.from({ length: 100 }, (_, i) => ({ id: String(i), heightPx: 80, label: String(i) })),
      viewportPx: 480,
      bufferSize: 300,
    },
  });
  const { signal } = new AbortController();
  const observe = vi.spyOn(ResizeObserver.prototype, 'observe');
  try {
    await waitFor(() => Boolean(app.handle()), 'virtualizer handle');
    const list = app.handle()!;
    await list.holdForRowMeasurements(signal);
    await raf();
    const mounted = Array.from(host.querySelectorAll<HTMLElement>('[data-row-index]'));
    expect(mounted.length).toBeGreaterThan(2);
    expect(mounted.length).toBeLessThan(100);
    const row = mounted[1]!;
    const index = Number(row.dataset.rowIndex);
    const offscreen = mounted[0]!.dataset.rowIndex === '0' ? 99 : 0;

    observe.mockClear();
    await list.holdForRowMeasurements(signal, (i) => i === offscreen);
    expect(observe).not.toHaveBeenCalled();

    app.resizeRow(String(index), 140);
    await tick();
    await list.holdForRowMeasurements(signal, (i) => i === index);
    expect(list.sizeAt(index)).toBe(140);
    const retained = new Set(mounted.map((el) => el.closest('[data-virtual-row]')));
    const observed = observe.mock.calls.map(([element]) => element).filter((element) => retained.has(element));
    expect(observed).toEqual([row.closest('[data-virtual-row]')]);
    // Measurement resolves in ResizeObserver. Leave that delivery before
    // another test mounts a new viewport in this document.
    await raf();
  } finally {
    observe.mockRestore();
    await unmount(app);
    host.remove();
  }
});

it('cancels a hidden measurement and completes an overlapping replacement and unmount', async () => {
  const host = document.createElement('div');
  document.body.append(host);
  const app = mount(TimelineVirtualizerHarness, {
    target: host,
    props: { initialRows: [{ id: 'row', heightPx: 100, label: 'row' }], viewportPx: 600, bufferSize: 400 },
  });
  let mounted = true;
  try {
    await waitFor(() => Boolean(app.handle()), 'virtualizer handle');
    const list = app.handle()!;
    await list.holdForRowMeasurements(new AbortController().signal);
    await raf();
    host.style.display = 'none';
    const abort = new AbortController();
    const cancelled = list.holdForRowMeasurements(abort.signal);
    const next = list.holdForRowMeasurements(new AbortController().signal);
    abort.abort();
    await cancelled;
    host.style.display = '';
    await next;
    await raf();
    const pending = list.holdForRowMeasurements(new AbortController().signal);
    await unmount(app);
    mounted = false;
    await pending;
  } finally {
    if (mounted) await unmount(app);
    host.remove();
  }
});
