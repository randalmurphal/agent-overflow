// The active-row reveal when the popover opens, driven the way the composer
// drives it: only `open` changes, so nothing else re-runs the reveal.
import { afterEach, expect, it, vi } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import ComposerMentionPopover from './ComposerMentionPopover.svelte';
import type { WorkspaceFile } from '../../types/workspaceFile';

const results: WorkspaceFile[] = [
  { path: 'src/main.ts', kind: 'file', parentPath: 'src' },
  { path: 'src/helper.ts', kind: 'file', parentPath: 'src' },
];

afterEach(() => {
  vi.restoreAllMocks();
});

// It runs once the Popover has moved the list to <body>, so scrolling the
// active row never scrolls the composer the list was rendered in.
it('reveals the active row on open, after the list is portaled', () => {
  const where: Array<Node | null> = [];
  vi.spyOn(HTMLElement.prototype, 'scrollIntoView').mockImplementation(function record(this: HTMLElement) {
    where.push(this.closest('[data-popover]')?.parentNode ?? null);
  });
  const anchor = document.createElement('button');
  const target = document.createElement('div');
  document.body.append(anchor, target);
  const props = $state({ backend: '', anchor, open: false, query: 'src', results, activeIndex: 1, onSelect: () => {} });
  const component = mount(ComposerMentionPopover, { target, props });
  try {
    flushSync();
    expect(where).toEqual([]);
    props.open = true;
    flushSync();
    expect(where).toEqual([document.body]);
  } finally {
    unmount(component);
    anchor.remove();
    target.remove();
  }
});
