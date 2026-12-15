import { flushSync, mount, unmount } from 'svelte';
import { expect, it } from 'vitest';
import { chatMarkdownTheme } from '../../components/chat/markdown/streamdownTheme';
import Block from './Block.svelte';

// Reading the flag subscribes a sibling to its parent. The root prop exposes
// those reads for the same renderChildren snippet used at every depth.
it.each([null, 'center'] as const)('keeps append state reads independent of sibling count (align %s)', async (align) => {
  async function readsFor(size: number) {
    const target = document.createElement('div');
    let reads = 0;
    const app = mount(Block, {
      target,
      context: new Map([['streamdown', { snippets: {}, theme: chatMarkdownTheme }]]),
      props: {
        block: Array.from({ length: size }, (_, i) => `text ${i}`).join('\n\n'),
        align,
        get directAppendTail() {
          reads++;
          return true;
        },
      },
    });
    try {
      flushSync();
      expect(target.querySelectorAll('p')).toHaveLength(size);
      const hosts = target.querySelectorAll('[data-streamdown-direct-append-safe]');
      expect(hosts).toHaveLength(1);
      expect(hosts[0].textContent).toBe(`text ${size - 1}`);
      return reads;
    } finally {
      await unmount(app);
    }
  }

  expect(await readsFor(16)).toBe(await readsFor(1));
});
