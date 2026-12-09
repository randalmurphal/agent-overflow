// In real Chromium: an overview section's body comes back at the scroll
// offset it was handed, over a Markdown body, before the first paint.

import { afterEach, describe, expect, it } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import ReviewMarkdownBody from '../../../test/helpers/ReviewMarkdownBody.svelte';

let target: HTMLDivElement | undefined;
let app: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (app) unmount(app);
  app = undefined;
  target?.remove();
});

describe('an overview section body', () => {
  it('restores its scroll offset over a Markdown body before the first paint', async () => {
    target = document.createElement('div');
    target.style.cssText = 'position:fixed;top:0;left:0;width:420px';
    document.body.append(target);
    const source = Array.from({ length: 60 }, (_, i) => `Paragraph ${i + 1} of the description.`).join('\n\n');
    app = mount(ReviewMarkdownBody, { target, props: { source, scrollTop: 300 } });
    flushSync();
    // Resize observers are notified after layout and before the frame
    // paints, in the order they were made: this one reads after the body's.
    const body = target.querySelector<HTMLElement>('.overflow-y-auto')!;
    const atFrame = await new Promise<number>((resolve) => {
      const observer = new ResizeObserver(() => {
        observer.disconnect();
        resolve(body.scrollTop);
      });
      observer.observe(body);
    });
    expect(atFrame).toBe(300);
  });
});
