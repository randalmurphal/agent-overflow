// The commit dialog's virtualized file list in real Chromium: it opens at
// its first file, with the rows around it mounted.

import { afterEach, describe, expect, it } from 'vitest';
import { mount, unmount } from 'svelte';
import '../../../app.css';
import CommitFileList from './CommitFileList.svelte';
import type { CommitFile } from '../../types/git';
import { waitFor } from '../../../test/helpers/browserFrames';

let host: HTMLElement | undefined;
let app: object | undefined;

afterEach(() => {
  if (app) unmount(app);
  app = undefined;
  host?.remove();
});

describe('the commit file list', () => {
  it('opens at its first file', async () => {
    const files: CommitFile[] = Array.from({ length: 400 }, (_, index) => {
      const path = `src/file${String(index).padStart(3, '0')}.ts`;
      return { path, status: 'M', additions: 1, deletions: 0, version: `100644:${path}` };
    });
    host = document.body.appendChild(document.createElement('div'));
    host.style.cssText = 'position:fixed;top:0;left:0;width:500px;height:300px';
    app = mount(CommitFileList, {
      target: host,
      props: { files, selected: new Set<string>(), active: null, locked: false, onActivate: () => {}, onToggle: () => {}, onToggleAll: () => {} },
    });
    const list = host.querySelector<HTMLElement>('[data-testid="commit-file-list"]')!;
    const first = () => list.querySelector('[data-testid="commit-file-row"][aria-label="src/file000.ts"]');
    await waitFor(() => list.scrollHeight > list.clientHeight && first() !== null, 'the first row mounted');
    expect(list.scrollTop).toBe(0);
    expect(list.querySelector('[data-testid="commit-file-row"][aria-label="src/file399.ts"]')).toBeNull();
  });
});
