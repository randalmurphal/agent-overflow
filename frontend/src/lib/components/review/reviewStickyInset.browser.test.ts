// The sticky file bar over the review diff stops at the scroller's
// scrollbar, in real Chromium: the inset is measured when the scroller
// mounts and follows its resizes.

import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { mount, unmount } from 'svelte';
import '../../../app.css';
import ReviewDiffBody from './ReviewDiffBody.svelte';
import { parseReviewFiles, type ReviewFile } from '../../utils/patchParser';
import { waitFor } from '../../../test/helpers/browserFrames';
import { rawProps } from '../../../test/helpers/rawProps.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';

function patchOf(fileCount: number, lines: number): string {
  const out: string[] = [];
  for (let file = 0; file < fileCount; file += 1) {
    const path = `src/f${file}.ts`;
    out.push(`diff --git a/${path} b/${path}`, 'new file mode 100644', '--- /dev/null', `+++ b/${path}`, `@@ -0,0 +1,${lines} @@`);
    for (let line = 1; line <= lines; line += 1) out.push(`+f${file}:${line}`);
  }
  return out.join('\n') + '\n';
}

let host: HTMLElement;
let app: object | undefined;
let files: ReviewFile[] = [];

beforeEach(() => {
  setBindingMock('HighlightSchemaVersion', async () => 'test-schema');
  setBindingMock('HighlightClassNames', async () => ['none']);
  setBindingMock('HighlightPatch', async () => ({ lines: [] }));
  host = document.createElement('div');
  host.style.cssText = 'position:fixed;top:0;left:0;width:900px;height:500px;display:flex';
  document.body.appendChild(host);
});

afterEach(() => {
  if (app) unmount(app);
  app = undefined;
  host.remove();
  files[0]?.body.segments[0]?.store.dispose();
  files = [];
});

describe('the sticky file bar', () => {
  // Headless Chromium reserves no width for a scrollbar, even under
  // app.css's ::-webkit-scrollbar. The inset is read as offsetWidth less
  // clientWidth, which a right border widens the same way, so a border
  // stands in for the scrollbar here.
  it('stops at the scroller\'s scrollbar, and follows it when it goes', async () => {
    const bar = document.head.appendChild(document.createElement('style'));
    bar.textContent = '[data-testid="review-scroll"] { border-right: 7px solid transparent; }';
    try {
      files = parseReviewFiles(patchOf(3, 200));
      const props = rawProps({
        subjectId: 'subject',
        spanOwner: 'thread-1',
        scope: 'workspace',
        files,
        viewMode: 'stacked' as 'stacked' | 'split',
        wordWrap: false,
        collapsedPaths: new Set<string>() as ReadonlySet<string>,
        onToggleCollapsed: () => {},
      });
      app = mount(ReviewDiffBody, { target: host, props });
      const scrollEl = host.querySelector<HTMLElement>('[data-testid="review-scroll"]')!;
      await waitFor(() => scrollEl.scrollHeight > scrollEl.clientHeight * 4, 'the diff laid out');
      expect(scrollEl.offsetWidth - scrollEl.clientWidth).toBe(7);
      scrollEl.scrollTop = 1200;
      const stickyBar = () => host.querySelector<HTMLElement>('[data-testid="review-sticky-header"]');
      await waitFor(() => stickyBar() !== null, 'the sticky bar');
      const sticky = stickyBar()!;
      expect(sticky.style.right).toBe('calc(7px + var(--review-slab-inset))');

      bar.remove();
      await waitFor(() => scrollEl.offsetWidth === scrollEl.clientWidth, 'the stand-in scrollbar gone');
      await waitFor(() => sticky.style.right === 'calc(0px + var(--review-slab-inset))', 'the bar at the edge');
    } finally {
      bar.remove();
    }
  });
});
