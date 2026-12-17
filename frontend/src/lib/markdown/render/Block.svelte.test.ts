import { flushSync, mount, unmount } from 'svelte';
import { expect, it, vi } from 'vitest';
import { chatMarkdownTheme } from '../../components/chat/markdown/streamdownTheme';
import { CommittedDocument } from './committedDocument';
import * as staticHtml from './staticHtml';
import * as rows from './streamingRows.svelte';
import Streamdown from './Streamdown.svelte';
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

function mountStreamingBlock(content: string, streamingRows?: rows.StreamingRows) {
  const target = document.createElement('div');
  const input = $state({ prefix: '', content, allowed: true });
  const common = { theme: chatMarkdownTheme, compactStaticHtml: true, streamingRows };
  const allowed = $derived(input.allowed ? ['*'] : []);
  const prefix = streamingRows && mount(Streamdown, {
    target,
    props: {
      ...common,
      get content() { return input.prefix; },
      get allowedLinkPrefixes() { return allowed; },
      parseIncompleteMarkdown: false,
    },
  });
  const app = mount(Streamdown, {
    target,
    props: {
      ...common,
      get content() { return input.content; },
      get allowedLinkPrefixes() { return allowed; },
      parseIncompleteMarkdown: true,
      isolatedVolatileTail: true,
    },
  });
  flushSync();
  async function dispose() {
    await unmount(app);
    if (prefix) await unmount(prefix);
  }
  return { target, input, dispose };
}

it.each([
  ['list', '- **done**\n- opening', 'li', ''],
  ['table', '| Name |\n| --- |\n| **done** |\n| opening', 'td', ' now'],
])('commits the open %s row without rebuilding finished rows', async (_, source, selector, suffix) => {
  const { target, input, dispose } = mountStreamingBlock(source, new rows.StreamingRows(vi.fn()));
  const first = target.querySelector('strong');
  const serialize = vi.spyOn(staticHtml, 'renderStaticTokenHtml');
  try {
    expect(first).toHaveTextContent('done');
    expect(target.querySelector(`${selector} [data-streamdown-direct-append-safe]`)).toHaveTextContent('opening');
    // The reply can end here or continue straight into a new paragraph.
    input.prefix = suffix ? source + suffix + '\n\n' : source;
    input.content = suffix ? 'Next paragraph.' : '';
    flushSync();
    expect(serialize).not.toHaveReturnedWith(expect.stringContaining('done'));
    expect(target.querySelector('strong')).toBe(first);
    expect(Array.from(target.querySelectorAll(selector), node => node.textContent?.trim()))
      .toEqual(['done', 'opening' + suffix]);
    expect(target.querySelector(`${selector} [data-streamdown-direct-append-safe]`)).toBeNull();
  } finally {
    serialize.mockRestore();
    await dispose();
  }
});

it('applies a changed link policy to already painted rows at commit', async () => {
  const { target, input, dispose } = mountStreamingBlock(
    '- [first](https://example.test/)\n- second', new rows.StreamingRows(vi.fn()),
  );
  try {
    expect(target.querySelector('li a')).toHaveTextContent('first');
    input.allowed = false;
    input.prefix = input.content;
    input.content = '';
    flushSync();
    expect(target.querySelector('li a')).toBeNull();
    expect(target.querySelector('[data-streamdown-link-blocked]')).toHaveTextContent('first');
  } finally {
    await dispose();
  }
});

it('skips the unchanged prefix on append and rechecks it after a missed edit', async () => {
  const doc = new CommittedDocument();
  const original = 'First.\n\nSecond.\n\nThird.\n\nFourth.';
  const initial = doc.parse(original, undefined);
  let parsed = $state.raw(initial);
  const target = document.createElement('div');
  const app = mount(Streamdown, {
    target,
    props: {
      theme: chatMarkdownTheme, compactStaticHtml: true, parseIncompleteMarkdown: false,
      get content() { return parsed.cache.source.content; },
      get parsed() { return parsed; },
    },
  });
  try {
    flushSync();
    const first = target.querySelector('p');
    expect(first?.textContent).toBe('First.');
    const read = vi.fn();
    initial.cache.blockRawIndexes = new Proxy(initial.cache.blockRawIndexes, {
      get(target, key, receiver) {
        if (key === '0') read();
        return Reflect.get(target, key, receiver);
      },
    });
    parsed = doc.parse(original + '\n\nFifth.', undefined);
    flushSync();
    expect(read).not.toHaveBeenCalled();
    expect(target.querySelector('p')).toBe(first);
    expect(target.querySelectorAll('p')).toHaveLength(5);

    // Two changes before the next paint. Only the second is an append.
    const corrected = original.replace('First.', 'Changed.');
    doc.parse(corrected, undefined);
    parsed = doc.parse(corrected + '\n\nLatest.', undefined);
    flushSync();
    expect(Array.from(target.querySelectorAll('p'), p => p.textContent)).toEqual([
      'Changed.', 'Second.', 'Third.', 'Fourth.', 'Latest.',
    ]);
  } finally {
    await unmount(app);
  }
});

it.each([
  ['list', '- **one**', '\n- two', 'li'],
  ['table', '| Name |\n| --- |\n| **one** |', '\n| two', 'tbody tr'],
])('releases a finished %s row once and leaves it alone during tail growth', async (_, first, next, selector) => {
  const serialize = vi.spyOn(staticHtml, 'renderStaticTokenHtml');
  const { target, input, dispose } = mountStreamingBlock(first);
  try {
    const row = target.querySelector(selector)!;
    expect(serialize).not.toHaveBeenCalled();
    input.content += next;
    flushSync();
    const strong = row.querySelector('strong');
    expect(strong?.textContent).toBe('one');
    expect(serialize).toHaveBeenCalledTimes(1);
    expect(serialize).toHaveReturnedWith(expect.stringContaining('one'));
    for (const delta of [' more', ' **text**', ' still growing']) {
      input.content += delta;
      flushSync();
    }
    expect(serialize).toHaveBeenCalledTimes(1);
    expect(target.querySelector(selector)).toBe(row);
    expect(row.querySelector('strong')).toBe(strong);
    expect(target.querySelectorAll(selector)[1].textContent).toContain('still growing');
  } finally {
    serialize.mockRestore();
    await dispose();
  }
});

// Reading the selection between row writes forces layout on Blink, even
// when there is no selection. Exercise both the compact and component paths.
it.each(['plain', 'nested', 'standalone'])('bounds selection reads for a %s list update', async (kind) => {
  async function readsFor(size: number) {
    const list = Array.from({ length: size }, (_, i) => `- item ${i}`).join('\n');
    const initial = (kind === 'nested' ? '- outer\n  - inner\n' : '') + list;
    const spy = vi.spyOn(document, 'getSelection');
    const { input, target, dispose } = mountStreamingBlock(
      initial, kind === 'standalone' ? undefined : new rows.StreamingRows(vi.fn()),
    );
    try {
      const mounted = spy.mock.calls.length;
      spy.mockClear();
      input.content = initial.replaceAll('item', 'updated');
      flushSync();
      expect(target.textContent).toContain(`updated ${size - 1}`);
      return [mounted, spy.mock.calls.length];
    } finally {
      spy.mockRestore();
      await dispose();
    }
  }
  expect(await readsFor(16)).toEqual(await readsFor(3));
});

it.each([
  ['list', '- outer\n  - inner\n- [docs](https://example.test)', '\n- **next**', '\n- last'],
  ['table', '| Name |\n| --- |\n| done |\n| [docs](https://example.test) |', '\n| **next** |', '\n| last |'],
])('releases later %s rows while the reader stays on a live link', async (_, first, second, third) => {
  const serialize = vi.spyOn(staticHtml, 'renderStaticTokenHtml');
  const { target, input, dispose } = mountStreamingBlock(first, new rows.StreamingRows(vi.fn()));
  document.body.appendChild(target);
  try {
    const link = target.querySelector('a')!;
    link.focus();
    input.content += second;
    flushSync();
    expect(document.activeElement).toBe(link);
    serialize.mockClear();
    input.content += third;
    flushSync();
    expect(serialize).toHaveReturnedWith(expect.stringContaining('next'));
    expect(document.activeElement).toBe(link);
    expect(target.textContent).toContain('last');
  } finally {
    serialize.mockRestore();
    target.remove();
    await dispose();
  }
});

it('visits retained rows only when the lexer revises them', async () => {
  const group = rows.rowGroup;
  const readFirst = vi.fn();
  // Count reads after the lexer has already produced the row array.
  const spy = vi.spyOn(rows, 'rowGroup').mockImplementation((tokens) => {
    const result = group(tokens);
    if (!result) return;
    result.rows = new Proxy(result.rows, {
      get(target, key, receiver) {
        if (key === '0') readFirst();
        return Reflect.get(target, key, receiver);
      },
    });
    return result;
  });
  const { target, input, dispose } = mountStreamingBlock(
    '- one\n- two\n- three', new rows.StreamingRows(vi.fn()),
  );
  try {
    expect(readFirst).toHaveBeenCalled();
    readFirst.mockClear();
    input.content += ' more\n- four';
    flushSync();
    expect(readFirst).not.toHaveBeenCalled();
    input.content = input.content.replace('two', 'revised');
    flushSync();
    expect(Array.from(target.querySelectorAll('li'), li => li.textContent?.trim())).toEqual([
      'one', 'revised', 'three more', 'four',
    ]);
    // A correction can make a previously finished row the new live tail.
    input.content = '- one\n- revised again';
    flushSync();
    expect(target.querySelectorAll('li')).toHaveLength(2);
    expect(target.querySelector('li:last-child')).toHaveTextContent('revised again');
    input.content += ' now';
    flushSync();
    expect(target.querySelector('li:last-child')).toHaveTextContent('revised again now');
  } finally {
    spy.mockRestore();
    await dispose();
  }
});

it.each([
  ['list', '- **fixed**', '\n- ', 'ul > li'],
  ['table', '| Name |\n| --- |\n| **fixed**', '\n| ', 'tbody > tr'],
])('reconciles corrections across static and component %s rows', async (_, start, separator, selector) => {
  const image = '![alt](https://example.test/test.jpg)';
  const block = (...items: string[]) => [start, ...items].join(separator);
  const { target, input, dispose } = mountStreamingBlock(block('old', 'extra'), new rows.StreamingRows(vi.fn()));
  const fixed = target.querySelector('strong');
  const values = () => Array.from(target.querySelectorAll(selector), row => row.textContent?.trim());
  try {
    expect(values()).toEqual(['fixed', 'old', 'extra']);
    input.content = block(image, 'new');
    flushSync();
    expect(values()).toEqual(['fixed', '', 'new']);
    const img = target.querySelector('img');
    expect(img).toHaveAttribute('alt', 'alt');
    input.content = block(image);
    flushSync();
    expect(target.querySelector('img')).toBe(img);
    expect(values()).toEqual(['fixed', '']);
    input.content = block('corrected');
    flushSync();
    expect(target.querySelector('img')).toBeNull();
    expect(values()).toEqual(['fixed', 'corrected']);
    expect(target.querySelector('strong')).toBe(fixed);

    input.content = block(image, 'last');
    flushSync();
    input.prefix = input.content;
    input.content = '';
    flushSync();
    expect(values()).toEqual(['fixed', '', 'last']);
    expect(target.querySelectorAll('img')).toHaveLength(1);
    expect(target.querySelector('img')).toHaveAttribute('alt', 'alt');
    expect(target.querySelector('[data-streamdown-direct-append-safe]')).toBeNull();
  } finally {
    await dispose();
  }
});

it('keeps an image mounted without retrying it when the following list item grows', async () => {
  const serialize = vi.spyOn(staticHtml, 'renderStaticTokenHtml');
  const { target, input, dispose } = mountStreamingBlock(
    '- ![alt](https://example.test/test.jpg)\n- two', new rows.StreamingRows(vi.fn()),
  );
  try {
    const image = target.querySelector('img');
    expect(image).not.toBeNull();
    for (const delta of [' more', '\n- three', ' still growing']) {
      input.content += delta;
      flushSync();
    }
    expect(target.querySelector('img')).toBe(image);
    expect(target.textContent).toContain('three still growing');
    expect(serialize.mock.calls.filter(([tokens]) => tokens[0]?.type === 'list_item')).toHaveLength(1);
  } finally {
    serialize.mockRestore();
    await dispose();
  }
});

it.each(['standalone', 'paired'])('keeps list paragraphs and link policy current in a %s stream', async (mode) => {
  const { target, input, dispose } = mountStreamingBlock(
    '- [first](https://example.test/)\n- second',
    mode === 'paired' ? new rows.StreamingRows(vi.fn()) : undefined,
  );
  try {
    expect(target.querySelector('li a')?.textContent).toBe('first');
    input.content += '\n\n- third';
    flushSync();
    expect(target.querySelectorAll('li p')).toHaveLength(3);
    input.allowed = false;
    flushSync();
    expect(target.querySelector('li a')).toBeNull();
    expect(target.querySelector('li [data-streamdown-link-blocked]')?.textContent).toContain('first');
  } finally {
    await dispose();
  }
});

it('preserves the nested table and its scroll container when the next list item arrives', async () => {
  const { target, input, dispose } = mountStreamingBlock(
    '- item\n\n  | name |\n  | --- |\n  | first |',
    new rows.StreamingRows(vi.fn()),
  );
  try {
    const scroller = target.querySelector('li [data-streamdown-table]');
    expect(scroller?.textContent).toContain('first');
    input.content += '\n- next';
    flushSync();
    expect(target.querySelectorAll('li')).toHaveLength(2);
    expect(target.querySelector('li [data-streamdown-table]')).toBe(scroller);
  } finally {
    await dispose();
  }
});
