import { render, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import { testStore } from '../../../test/helpers/testStore';
import { Streamdown } from '../../markdown';
import { chatMarkdownTheme } from './markdown/streamdownTheme';
import '../../../app.css';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import ChatMarkdown from './ChatMarkdown.svelte';

// Real-Chromium geometry for the markdown block rhythm: every pair of
// adjacent blocks is separated by the same `--markdown-block-gap` (one body
// em, 13px), whatever the two block types are, and a heading adds half a gap
// above itself only. Headings, lists and the other blocks own their margins
// in different places (app.css element rules, theme classes, the paragraph
// adjacency class), so a drift in any one of them shows up here as one
// transition measuring differently from the rest.

const BODY_PX = 13;
const HEADING_TOP_PX = BODY_PX * 1.5;

const SOURCE = [
  'Intro paragraph.',
  '**Label**',
  '- one\n- two\n  - nested\n- three',
  'Paragraph after list.',
  '## Heading two',
  'Paragraph after heading.',
  '### Heading three',
  '- list after heading',
  '```ts\nconst a = 1;\n```',
  '| A | B |\n| --- | --- |\n| 1 | 2 |',
  '> quoted',
  '---',
  '1. first\n2. second',
  '> [!NOTE]\n> An alert.',
  '$$\nx^2\n$$',
  'Closing paragraph.',
].join('\n\n');

beforeEach(() => {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none', 'keyword']);
  document.body.innerHTML = '';
});

function markdownBody(): HTMLElement {
  const body = document.createElement('div');
  body.className = 'markdown-body';
  body.style.width = '600px';
  document.body.appendChild(body);
  return body;
}

function gap(first: Element, second: Element): number {
  return second.getBoundingClientRect().top - first.getBoundingClientRect().bottom;
}

/** Every adjacent top-level block pair must sit exactly one gap apart,
 *  except that a heading sits one and a half gaps below its predecessor. */
function expectUniformRhythm(blocks: Element[]): void {
  expect(blocks.length).toBeGreaterThan(10);
  const measured = blocks.slice(1).map((block, index) => ({
    pair: `${blocks[index].tagName} -> ${block.tagName}`,
    gap: Math.round(gap(blocks[index], block) * 10) / 10,
  }));
  const expected = blocks.slice(1).map((block, index) => ({
    pair: `${blocks[index].tagName} -> ${block.tagName}`,
    gap: /^H[1-6]$/.test(block.tagName) ? HEADING_TOP_PX : BODY_PX,
  }));
  expect(measured).toEqual(expected);
}

describe('markdown block rhythm', () => {
  it('spaces every settled block transition by one block gap', async () => {
    const body = markdownBody();
    render(ChatMarkdown, { target: body, props: { source: SOURCE, pathRefs: [] } });
    const root = await waitFor(() => {
      const committed = body.querySelector('.md-committed');
      expect(committed?.querySelector('.math-display')).toBeTruthy();
      expect(committed?.querySelector('pre')).toBeTruthy();
      return committed!;
    });
    expectUniformRhythm([...root.children]);
  });

  it.each(['compact', 'live', 'static'])('preserves outer margins on a %s theme change without new text', async mode => {
    const body = markdownBody();
    const theme = testStore().raw(() => chatMarkdownTheme);
    const component = mount(Streamdown, {
      target: body,
      props: {
        content: '## Heading\n\n- Item',
        class: 'md-committed',
        compactStaticHtml: mode !== 'live',
        static: mode === 'static',
        parseIncompleteMarkdown: mode === 'live',
        trimFirstBlockMargin: true,
        trimLastBlockMargin: true,
        get theme() { return theme.current; },
      },
    });
    try {
      await tick();
      theme.current = { ...chatMarkdownTheme, h2: { base: 'md-blk changed-heading' } };
      await tick();
      const heading = body.querySelector('h2')!;
      expect(heading).toHaveClass('changed-heading');
      expect(getComputedStyle(heading).marginTop).toBe('0px');
      expect(getComputedStyle(body.querySelector('ul')!).marginBottom).toBe('0px');
    } finally {
      await unmount(component);
    }
  });

  it('keeps a nested list tight against its item', async () => {
    const body = markdownBody();
    render(ChatMarkdown, { target: body, props: { source: SOURCE, pathRefs: [] } });
    const nested = await waitFor(() => {
      const found = body.querySelector('li > ul');
      expect(found).not.toBeNull();
      return found!;
    });
    expect(getComputedStyle(nested).marginTop).toBe('4px');
    expect(getComputedStyle(nested).marginBottom).toBe('4px');
  });

  it('keeps the same list and gap while a possible marker becomes a paragraph', async () => {
    const body = markdownBody();
    const source = '- first\n- last';
    const { rerender } = render(ChatMarkdown, { target: body, props: { source, streaming: true } });
    const list = body.querySelector('ul')!;
    const first = list.firstElementChild;
    for (const text of ['D', 'Done.']) {
      await rerender({ source: source + '\n\n' + text });
      expect(body.querySelector('li')).toBe(first);
      expect(gap(list, body.querySelector('p')!)).toBeCloseTo(BODY_PX, 1);
    }
    await rerender({ source: '3. revised\n4. last' });
    const ordered = body.querySelector('ol')!;
    expect(ordered.start).toBe(3);
    expect(ordered).toHaveAttribute('data-sd-trim-first-block');
    expect(ordered).toHaveAttribute('data-sd-trim-last-block');
    expect(body.querySelector('ul')).toBeNull();
  });

  it('keeps the reader on a wide header as the first row and footer arrive', async () => {
    const body = markdownBody();
    body.style.width = '180px';
    const header = '| [docs](https://example.test) | ThisCellIsWiderThanTheWholePane |\n| --- | --- |';
    const { rerender } = render(ChatMarkdown, { target: body, props: { source: header, streaming: true } });
    const table = () => body.querySelector<HTMLElement>('[data-streamdown-table]')!;
    table().querySelector('a')!.focus();
    table().scrollLeft = 27;
    expect(table().scrollLeft).toBe(27);
    const rows = header + '\n| one | ok |\n| two | ok |';
    const footer = rows + '\n| --- | --- |\n| total | 2 |';
    for (const source of [rows, footer, footer + '\n\nDone.']) {
      await rerender({ source });
      expect(document.activeElement).toBe(table().querySelector('th a'));
      expect(table().scrollLeft).toBe(27);
    }
  });

  it('keeps independent pan positions when a list containing two tables settles', async () => {
    const body = markdownBody();
    body.style.width = '180px';
    const table = '| Name | ThisCellIsWiderThanTheWholePane |\n| --- | --- |\n| one | ok |';
    const nested = table.replace(/^/gm, '  ');
    const source = [table, '- Compare', nested, nested].join('\n\n');
    const { rerender } = render(ChatMarkdown, { target: body, props: { source, streaming: true } });
    const tables = () => Array.from(body.querySelectorAll<HTMLElement>('[data-streamdown-table]'));
    expect(body.querySelectorAll('li table')).toHaveLength(2);
    const offsets = [13, 27, 41];
    tables().forEach((scroller, i) => { scroller.scrollLeft = offsets[i]; });
    expect(tables().map(el => el.scrollLeft)).toEqual(offsets);
    await rerender({ streaming: false });
    expect(tables().map(el => el.scrollLeft)).toEqual(offsets);
  });

  it('keeps a panned table when another follows and settling adds a blank line to its source', async () => {
    const body = markdownBody();
    body.style.width = '180px';
    const table = '| Name | Status |\n| --- | --- |\n| one | ThisCellIsWiderThanTheWholePane |\n| two | ok |';
    const source = '## Preview\n\n' + table;
    const { rerender } = render(ChatMarkdown, { target: body, props: { source, streaming: true } });
    await waitFor(() => expect(body.querySelector('h2')).toHaveAttribute('data-sd-trim-first-block'));
    const scroller = body.querySelector<HTMLElement>('[data-streamdown-table]')!;
    const first = scroller.querySelector('td')!;
    const geometry = () => [scroller.offsetHeight, scroller.getBoundingClientRect().top, scroller.scrollLeft];
    scroller.scrollLeft = 42;
    expect(scroller.scrollLeft).toBe(42);
    const before = geometry();
    // The splitter commits at the first blank line. The settled lexer
    // includes every following newline in the first table's raw source.
    const both = source + '\n\n\n' + table;
    for (const streaming of [true, false]) {
      await rerender({ source: both, streaming });
      expect(body.querySelectorAll('table')).toHaveLength(2);
      expect(body.querySelectorAll('td')).toHaveLength(8);
      expect(body.querySelector('td')).toBe(first);
      expect(geometry()).toEqual(before);
    }
    await rerender({ source: both.replace('one', 'corrected') });
    expect(body.querySelector('td')?.textContent).toBe('corrected');
  });

  it('leaves the code block interior outside the block gap', async () => {
    const body = markdownBody();
    render(ChatMarkdown, { target: body, props: { source: SOURCE, pathRefs: [] } });
    // `.markdown-body pre` also matches the pre inside the code block wrapper,
    // where its margin is interior space, not the gap between blocks.
    const pre = await waitFor(() => {
      const found = body.querySelector('.streamdown-code-host pre');
      expect(found).not.toBeNull();
      return found!;
    });
    expect(getComputedStyle(pre).marginTop).toBe('8px');
    expect(getComputedStyle(pre).marginBottom).toBe('8px');
  });

  // The component render path in production is the streaming volatile tail:
  // each block type rendered there must sit exactly where it will sit once
  // committed, or the settle re-split moves it.
  it.each([
    ['paragraph', 'Tail paragraph being typed', 'P', BODY_PX],
    ['list', '- one\n- two', 'UL', BODY_PX],
    ['ordered list', '1. one\n2. two', 'OL', BODY_PX],
    ['heading', '## Heading', 'H2', HEADING_TOP_PX],
    ['code block', '```ts\nconst a = 1;', 'DIV', BODY_PX],
    ['table', '| A | B |\n| --- | --- |\n| 1 | 2 |', 'DIV', BODY_PX],
    ['blockquote', '> quoted', 'BLOCKQUOTE', BODY_PX],
    ['math', '$$\nx^2', 'DIV', BODY_PX],
  ])('places a streaming %s tail one gap below the committed prefix', async (_, tail, tag, expected) => {
    const body = markdownBody();
    render(ChatMarkdown, {
      target: body,
      props: { source: `Intro paragraph.\n\n${tail}`, pathRefs: [], streaming: true },
    });
    const [committed, first] = await waitFor(() => {
      const last = body.querySelector('.md-committed > p');
      const head = last?.nextElementSibling ?? body.querySelector('.md-volatile')?.firstElementChild;
      expect(last?.tagName).toBe('P');
      expect(head?.tagName).toBe(tag);
      return [last!, head!];
    });
    expect(gap(committed, first)).toBeCloseTo(expected, 1);
  });

  it.each([
    ['list', '- one\n- two\n\nTail paragraph being typed'],
    ['heading', '## Heading\n\nTail paragraph being typed'],
  ])('keeps the %s -> paragraph gap across the streaming seam', async (_, source) => {
    const body = markdownBody();
    render(ChatMarkdown, { target: body, props: { source, pathRefs: [], streaming: true } });
    const [committed, tail] = await waitFor(() => {
      const last = body.querySelector('.md-committed')?.lastElementChild;
      const first = body.querySelector('.md-volatile')?.firstElementChild;
      expect(first?.tagName).toBe('P');
      return [last!, first!];
    });
    expect(gap(committed, tail)).toBeCloseTo(BODY_PX, 1);
  });
});
