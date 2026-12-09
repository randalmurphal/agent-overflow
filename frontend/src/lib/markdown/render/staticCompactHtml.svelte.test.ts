import { afterEach, describe, expect, it } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import Streamdown from './Streamdown.svelte';
import { chatMarkdownTheme } from '../../components/chat/markdown/streamdownTheme';

// A static Streamdown with compact HTML appends its serialized blocks to its
// root itself: once when the root mounts, then in place of the previous
// blocks whenever the HTML changes, and removes them at unmount.
describe('<Streamdown> static compact HTML', () => {
  let target: HTMLElement | undefined;
  afterEach(() => {
    target?.remove();
    target = undefined;
  });

  it('places the HTML at mount, replaces it on change and removes it at unmount', () => {
    target = document.body.appendChild(document.createElement('div'));
    const input = $state({ content: 'first **one**', compactStaticHtml: true });
    const app = mount(Streamdown, {
      target,
      props: {
        get content() {
          return input.content;
        },
        get compactStaticHtml() {
          return input.compactStaticHtml;
        },
        theme: chatMarkdownTheme,
        static: true,
      },
    });
    flushSync();
    const root = target.firstElementChild!;
    expect(root.textContent?.trim()).toBe('first one');

    input.content = 'second **two**';
    flushSync();
    expect(root.textContent?.trim()).toBe('second two');

    // The rendered Block takes over once the compact HTML is withdrawn.
    input.compactStaticHtml = false;
    flushSync();
    expect(root.textContent?.trim()).toBe('second two');
    expect(root.querySelectorAll('strong')).toHaveLength(1);

    input.compactStaticHtml = true;
    flushSync();
    expect(root.textContent?.trim()).toBe('second two');
    expect(root.querySelectorAll('strong')).toHaveLength(1);

    unmount(app);
    expect(root.textContent?.trim()).toBe('');
  });
});
