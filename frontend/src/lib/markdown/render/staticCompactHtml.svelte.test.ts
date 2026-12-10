import { afterEach, describe, expect, it, vi } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import Streamdown from './Streamdown.svelte';
import { chatMarkdownTheme } from '../../components/chat/markdown/streamdownTheme';
import { EMBEDDED_HTML_EXTENSIONS } from '../parser/extensions/embeddedHtml';
import { sanitizeEmbeddedHtmlToken } from './htmlSanitize';
import { installPanXFade } from '../../utils/panXFade';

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

  it('emits no inline overscroll-behavior on table wrappers in staticHtml, Block, or Element', () => {
    const plainTable = ['| A | B |', '| --- | --- |', '| 1 | 2 |'].join('\n');
    const detailsTable = [
      '<div>',
      '',
      '| C | D |',
      '| --- | --- |',
      '| 3 | 4 |',
      '',
      '</div>',
    ].join('\n');

    const cases = [
      // Plain static compact HTML -> staticHtml.ts
      { content: plainTable, compactStaticHtml: true, static: true },
      // Live Streamdown top-level table -> Block.svelte
      { content: plainTable, compactStaticHtml: false, static: false },
      // Embedded HTML region table island -> HtmlRegion.svelte -> Element.svelte
      {
        content: detailsTable,
        compactStaticHtml: false,
        static: false,
        extensions: EMBEDDED_HTML_EXTENSIONS,
        renderHtml: (token: { raw: string; block?: boolean }) => sanitizeEmbeddedHtmlToken(token),
      },
    ];

    for (const props of cases) {
      target = document.body.appendChild(document.createElement('div'));
      const app = mount(Streamdown, {
        target,
        props: { ...props, theme: chatMarkdownTheme },
      });
      flushSync();
      const tables = [...target.querySelectorAll<HTMLElement>('[data-streamdown-table]')];
      expect(tables).toHaveLength(1);
      expect(tables[0].getAttribute('style') ?? '').not.toMatch(/overscroll-behavior/i);
      expect(tables[0].style.overscrollBehaviorX).toBe('');
      unmount(app);
      target.remove();
      target = undefined;
    }
  });

  it.each([
    { label: 'static Streamdown', props: { static: true, compactStaticHtml: true } },
    { label: 'CompactBlocks', props: { static: false, compactStaticHtml: true, parseIncompleteMarkdown: false } },
  ])('synchronously unobserves pan-x tables on unmount in $label', ({ props }) => {
    const observed = new Set<Element>();
    const unobserved = new Set<Element>();
    vi.spyOn(Object.getPrototypeOf(window.CSS) as { supports(c: string): boolean }, 'supports').mockReturnValue(true);
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe(el: Element): void { observed.add(el); }
        unobserve(el: Element): void { unobserved.add(el); }
        disconnect(): void {}
      },
    );
    const release = installPanXFade();
    try {
      target = document.body.appendChild(document.createElement('div'));
      const tableMd = ['| A | B |', '| --- | --- |', '| 1 | 2 |'].join('\n');
      const app = mount(Streamdown, {
        target,
        props: { ...props, content: tableMd, theme: chatMarkdownTheme },
      });
      flushSync();
      expect(observed.size).toBeGreaterThanOrEqual(2);
      expect(unobserved.size).toBe(0);

      unmount(app);
      for (const el of observed) {
        expect(unobserved.has(el)).toBe(true);
      }
    } finally {
      release();
      vi.restoreAllMocks();
    }
  });
});
