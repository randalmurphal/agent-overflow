import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import {
  clearSidebarCursor,
  clearSidebarCursorScope,
  getSidebarCursorThreadId,
  isSidebarCursorActivatable,
  isSidebarCursorShown,
  landSidebarCursorInScope,
  resetSidebarCursorStore,
  setSidebarCursorForTest,
  stepSidebarCursor,
  stepSidebarCursorInScope,
} from './sidebarCursor.svelte';
import {
  closeSidebarPeek,
  keepSidebarPeek,
  openSidebarPeek,
  sidebarPresentation,
  toggleSidebarCollapsed,
} from './sidebarLayout.svelte';

function seedRow(threadId: string): HTMLElement {
  const div = document.createElement('div');
  div.setAttribute('data-sidebar-thread-id', threadId);
  document.body.appendChild(div);
  return div;
}

function seedRows(ids: string[]): void {
  for (const id of ids) seedRow(id);
}

describe('sidebarCursor store', () => {
  beforeEach(() => {
    resetSidebarCursorStore();
    document.body.innerHTML = '';
  });
  afterEach(() => {
    resetSidebarCursorStore();
    document.body.innerHTML = '';
  });

  describe('stepSidebarCursor', () => {
    it.each([
      ['lands on the fallback id on cold start (no cursor) without stepping', 1, 'b', 'b'],
      ['lands on row 0 going down when fallback is null', 1, null, 'a'],
      ['lands on the last row going up when fallback is null', -1, null, 'c'],
    ] as const)('%s', (_name, delta, fallback, expected) => {
      seedRows(['a', 'b', 'c']);
      stepSidebarCursor(delta, fallback);
      expect(getSidebarCursorThreadId()).toBe(expected);
    });

    it('steps forward through the visible order on subsequent calls', () => {
      seedRows(['a', 'b', 'c']);
      setSidebarCursorForTest('a');
      stepSidebarCursor(1, 'a');
      expect(getSidebarCursorThreadId()).toBe('b');
      stepSidebarCursor(1, 'a');
      expect(getSidebarCursorThreadId()).toBe('c');
    });

    it.each([
      ['wraps to the first row when stepping past the end', 'c', 1, 'c', 'a'],
      ['wraps to the last row when stepping before the start', 'a', -1, 'a', 'c'],
      ['falls back to the supplied id when the current cursor falls out of the visible set', 'missing-thread', 1, 'b', 'b'],
    ] as const)('%s', (_name, cursor, delta, fallback, expected) => {
      seedRows(['a', 'b', 'c']);
      setSidebarCursorForTest(cursor);
      stepSidebarCursor(delta, fallback);
      expect(getSidebarCursorThreadId()).toBe(expected);
    });

    it('uses row 0 / last row when both cursor and fallback are absent from the visible set', () => {
      seedRows(['a', 'b']);
      setSidebarCursorForTest('missing');
      stepSidebarCursor(1, 'also-missing');
      expect(getSidebarCursorThreadId()).toBe('a');
      stepSidebarCursor(-1, 'also-missing');
      // Cursor is now 'a' (a valid row), so step -1 wraps to last row.
      expect(getSidebarCursorThreadId()).toBe('b');
    });

    it('clears the cursor and is a no-op when the sidebar renders no rows', () => {
      setSidebarCursorForTest('a');
      stepSidebarCursor(1, 'a');
      expect(getSidebarCursorThreadId()).toBeNull();
    });
  });

  describe('clearSidebarCursor', () => {
    it('drops the cursor back to null', () => {
      setSidebarCursorForTest('a');
      expect(getSidebarCursorThreadId()).toBe('a');
      clearSidebarCursor();
      expect(getSidebarCursorThreadId()).toBeNull();
    });
  });

  describe('scoped peek cursor', () => {
    afterEach(() => {
      keepSidebarPeek(null);
      closeSidebarPeek();
      if (sidebarPresentation() !== 'docked') toggleSidebarCollapsed();
    });

    it('steps inside a scoped root, signals edges, and preserves docked cursor id when scope clears', () => {
      const container = document.createElement('div');
      for (const id of ['p1', 'p2']) {
        const row = document.createElement('div');
        row.setAttribute('data-sidebar-thread-id', id);
        container.appendChild(row);
      }
      document.body.appendChild(container);
      const scope = { kind: 'project', rowKey: 'proj-a' } as const;

      if (sidebarPresentation() === 'docked') toggleSidebarCollapsed();
      openSidebarPeek(scope);

      // Unscoped cursor is hidden inside a scoped peek.
      setSidebarCursorForTest('other-docked');
      expect(isSidebarCursorShown()).toBe(false);

      // First step in scope lands on fallback if present, else first/last.
      expect(stepSidebarCursorInScope(1, 'p2', container, scope)).toBe('moved');
      expect(getSidebarCursorThreadId()).toBe('p2');
      expect(isSidebarCursorShown()).toBe(true);

      // Stepping past the bottom edge signals `'edge'` instead of wrapping.
      expect(stepSidebarCursorInScope(1, 'p2', container, scope)).toBe('edge');
      expect(stepSidebarCursorInScope(-1, 'p2', container, scope)).toBe('moved');
      expect(getSidebarCursorThreadId()).toBe('p1');
      expect(stepSidebarCursorInScope(-1, 'p2', container, scope)).toBe('edge');

      // Clearing scope hides the cursor inside the scoped peek without dropping the id.
      clearSidebarCursorScope();
      expect(isSidebarCursorShown()).toBe(false);
      expect(getSidebarCursorThreadId()).toBe('p1');

      // Land directly, then hold peek for dialog: cursor hides while kept.
      landSidebarCursorInScope('p2', scope);
      expect(isSidebarCursorShown()).toBe(true);
      keepSidebarPeek(scope);
      expect(isSidebarCursorShown()).toBe(false);
      keepSidebarPeek(null);

      // Empty container signals `'empty'`.
      const empty = document.createElement('div');
      expect(stepSidebarCursorInScope(1, null, empty, scope)).toBe('empty');
    });

    it('isSidebarCursorActivatable requires a rendered, non-inert row in the active sidebar', () => {
      // No row rendered in DOM (e.g. folded project or search hiding the row).
      setSidebarCursorForTest('hidden-row');
      expect(isSidebarCursorShown()).toBe(true);
      expect(isSidebarCursorActivatable()).toBe(false);

      // Rendered inside an inert container (e.g. compact off-list screen).
      const inertWrap = document.createElement('aside');
      inertWrap.setAttribute('inert', '');
      const inertRow = document.createElement('div');
      inertRow.setAttribute('data-sidebar-thread-id', 'hidden-row');
      inertWrap.appendChild(inertRow);
      document.body.appendChild(inertWrap);
      expect(isSidebarCursorActivatable()).toBe(false);

      // Once visible and non-inert, the preserved docked cursor activates again.
      inertWrap.removeAttribute('inert');
      expect(isSidebarCursorActivatable()).toBe(true);
    });
  });
});
