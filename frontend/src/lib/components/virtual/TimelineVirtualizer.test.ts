// happy-dom sanity for the renderAll seam: zero geometry means no RO
// deliveries and no viewport, so only renderAll mode mounts rows — the
// same behavior the unit project relied on with virtua's ssrCount shim.
// Everything geometric runs in timelineVirtualizer.browser.test.ts.

import { describe, expect, it, vi } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import TimelineVirtualizerHarness, { type HarnessRow } from './TimelineVirtualizerHarness.svelte';

function makeRows(count: number): HarnessRow[] {
  return Array.from({ length: count }, (_, i) => ({
    id: `row-${i}`,
    heightPx: 100,
    label: `Row ${i}`,
  }));
}

describe('TimelineVirtualizer under happy-dom', () => {
  it('windowed mode mounts nothing until a viewport is measured', () => {
    const host = document.createElement('div');
    document.body.appendChild(host);
    const app = mount(TimelineVirtualizerHarness, {
      target: host,
      props: { initialRows: makeRows(12) },
    });
    try {
      expect(host.querySelectorAll('[data-row-index]').length).toBe(0);
    } finally {
      unmount(app);
      host.remove();
    }
  });

  it('rejects duplicate row keys at the component boundary', () => {
    const host = document.createElement('div');
    document.body.appendChild(host);
    const duplicate = { id: 'same', heightPx: 100, label: 'Duplicate' };
    try {
      expect(() =>
        mount(TimelineVirtualizerHarness, {
          target: host,
          props: { initialRows: [duplicate, { ...duplicate }], renderAll: true },
        }),
      ).toThrow(/unique key/);
    } finally {
      host.remove();
    }
  });

  it('lets a leaving row read its item without reverting the live key index', async () => {
    const host = document.createElement('div');
    const rows = makeRows(5);
    const left: string[] = [];
    const app = mount(TimelineVirtualizerHarness, {
      target: host,
      props: {
        initialRows: rows.slice(0, 4),
        renderAll: true,
        onRowLeave: (id) => left.push(id),
      },
    });
    try {
      await tick();
      const list = app.handle()!;
      app.setRows(rows.slice(1));
      await tick();
      expect(left).toEqual(['row-0']);
      expect(list.keyAt(0)).toBe('row-1');
      expect(list.keyAt(list.getTotalSize() - 1)).toBe('row-4');
    } finally {
      await unmount(app);
    }
  });

  it('rejects a duplicate suffix before any of its rows join the live index', async () => {
    const host = document.createElement('div');
    const rows = makeRows(4);
    const app = mount(TimelineVirtualizerHarness, {
      target: host,
      props: { initialRows: rows.slice(0, 3), renderAll: true },
    });
    try {
      await tick();
      const list = app.handle()!;
      const initialSize = list.getTotalSize();
      for (const suffix of [[rows[0]], [rows[3], rows[0]], [rows[3], rows[3]]]) {
        app.setRows([...rows.slice(0, 3), ...suffix]);
        expect(() => list.getTotalSize()).toThrow(/unique key/);
      }
      app.setRows(rows);
      expect(list.getTotalSize()).toBeGreaterThan(initialSize);
      await tick();
      expect(host.querySelectorAll('[data-row-index]')).toHaveLength(4);
    } finally {
      await unmount(app);
    }
  });

  // Count calls from the item snippet itself. An update to one item
  // must not propagate to other mounted rows.
  describe('row identity reuse across projection passes', () => {
    it('appending a row re-renders only the new row', async () => {
      const host = document.createElement('div');
      document.body.appendChild(host);
      const counts = new Map<string, number>();
      const app = mount(TimelineVirtualizerHarness, {
        target: host,
        props: {
          initialRows: makeRows(3),
          renderAll: true,
          onRowRender: (id: string) => counts.set(id, (counts.get(id) ?? 0) + 1),
        },
      });
      try {
        // renderAll mounts every row with no geometry, and tracks data growth.
        expect(host.querySelectorAll('[data-row-index]').length).toBe(3);
        expect(counts.size).toBe(3);
        counts.clear();
        app.setRows([...app.getRows(), { id: 'row-new', heightPx: 100, label: 'New' }]);
        await tick();
        expect(host.querySelectorAll('[data-row-index]').length).toBe(4);
        expect(counts.get('row-new')).toBe(1);
        expect([...counts.keys()]).toEqual(['row-new']);
      } finally {
        unmount(app);
        host.remove();
      }
    });

    it('updates one item without projecting the same rows again', async () => {
      const isExact = vi.fn(() => false);
      const host = document.createElement('div');
      document.body.appendChild(host);
      const counts = new Map<string, number>();
      const app = mount(TimelineVirtualizerHarness, {
        target: host,
        props: {
          initialRows: makeRows(3),
          renderAll: true,
          estimate: { at: () => 100, isExact },
          onRowRender: (id: string) => counts.set(id, (counts.get(id) ?? 0) + 1),
        },
      });
      try {
        expect(isExact).toHaveBeenCalled();
        isExact.mockClear();
        counts.clear();
        app.resizeRow('row-1', 140);
        await tick();
        expect([...counts.keys()]).toEqual(['row-1']);
        expect(counts.get('row-1')).toBe(1);
        expect(isExact).not.toHaveBeenCalled();
        const row = host.querySelector<HTMLElement>('[data-row-id="row-1"]')!;
        expect(row.style.height).toBe('140px');
      } finally {
        unmount(app);
        host.remove();
      }
    });
  });
});
