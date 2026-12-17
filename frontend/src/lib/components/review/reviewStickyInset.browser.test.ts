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

describe('the review diff viewport', () => {
  it('keeps the sticky header on the slab and the scrollbar in its margin', async () => {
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
    const scroll = host.querySelector<HTMLElement>('[data-testid="review-scroll"]')!;
    const bar = host.querySelector<HTMLElement>('[role="scrollbar"]')!;
    expect(bar).not.toBeNull();
    await waitFor(() => bar.dataset.visible === 'true', 'overflowing diff');
    expect(bar.getAttribute('aria-controls')).toBe(scroll.id);
    const width = scroll.clientWidth;
    expect(width).toBe(scroll.offsetWidth);
    expect(getComputedStyle(scroll).scrollbarWidth).toBe('none');
    scroll.scrollTop = 1200;
    const sticky = () => host.querySelector<HTMLElement>('[data-testid="review-sticky-header"]');
    await waitFor(() => sticky() !== null && bar.dataset.shown === 'true', 'sticky bar and thumb');
    function checkEdges() {
      const slab = host.querySelector<HTMLElement>('[data-testid="review-line-block"]')!.getBoundingClientRect();
      const head = sticky()!.getBoundingClientRect();
      expect(head.left).toBe(slab.left);
      expect(head.right).toBe(slab.right);
      expect(head.right).toBeLessThanOrEqual(bar.getBoundingClientRect().left);
    }
    checkEdges();
    const before = scroll.scrollTop;
    bar.dispatchEvent(new WheelEvent('wheel', { deltaY: 45, bubbles: true, cancelable: true }));
    expect(scroll.scrollTop).toBe(before + 45);

    host.classList.add('layout-compact');
    checkEdges();
    props.collapsedPaths = new Set(files.map((f) => f.path));
    await waitFor(() => bar.dataset.visible === 'false' && scroll.scrollHeight === scroll.clientHeight, 'the collapsed diff fits');
    expect(scroll.clientWidth).toBe(width);
    expect(sticky()).toBeNull();
    props.collapsedPaths = new Set();
    await waitFor(() => bar.dataset.visible === 'true', 'overflow after expanding');
    expect(scroll.clientWidth).toBe(width);
  });
});
