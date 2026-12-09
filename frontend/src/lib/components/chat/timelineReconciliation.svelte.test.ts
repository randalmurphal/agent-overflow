import { describe, expect, it, vi } from 'vitest';
import { render } from '@testing-library/svelte';
import { flushSync } from 'svelte';
import type { UseStickToBottomController } from '../../utils/scroll/types';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
import TimelineReconciliationHarness from '../../../test/helpers/TimelineReconciliationHarness.svelte';

function setup() {
  const holds = new Set<symbol>();
  const stick = {
    beginContentReconciliation: () => {
      const token = Symbol();
      holds.add(token);
      return () => { holds.delete(token); };
    },
  } as unknown as UseStickToBottomController;
  const measures: Array<{ rows: number; held: number; signal: AbortSignal; done: () => void }> = [];
  const list = {
    measureMountedRows: (signal: AbortSignal) => new Promise<void>((resolve) => {
      measures.push({ rows: document.querySelectorAll('[data-row]').length, held: holds.size, signal, done: resolve });
    }),
  } as unknown as TimelineVirtualizerHandle;
  const view = render(TimelineReconciliationHarness, { props: { list, stick } });
  const install = (rows: string[]) => {
    (view.component as unknown as { install(rows: string[]): void }).install(rows);
    flushSync();
  };
  return { holds, measures, install, view };
}

describe('installTimelineReconciliation', () => {
  it('measures the rows an install rendered while it holds the controller, and releases after', async () => {
    const { holds, measures, install } = setup();
    expect(measures).toEqual([]);

    install(['a', 'b', 'c']);
    await vi.waitFor(() => expect(measures).toHaveLength(1));
    expect(measures[0].rows).toBe(3);
    expect(measures[0].held).toBe(1);
    expect(holds.size).toBe(1);

    measures[0].done();
    await vi.waitFor(() => expect(holds.size).toBe(0));
  });

  it('aborts a measurement a newer install replaces, and releases on unmount', async () => {
    const { holds, measures, install, view } = setup();
    install(['a', 'b']);
    await vi.waitFor(() => expect(measures).toHaveLength(1));
    install(['a', 'b', 'c', 'd']);
    await vi.waitFor(() => expect(measures).toHaveLength(2));
    expect(measures.map((m) => m.rows)).toEqual([2, 4]);
    expect(measures[0].signal.aborted).toBe(true);
    expect(measures[1].signal.aborted).toBe(false);
    expect(holds.size).toBe(1);

    view.unmount();
    expect(measures[1].signal.aborted).toBe(true);
    expect(holds.size).toBe(0);
  });
});
