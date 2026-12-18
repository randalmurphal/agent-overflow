import { render, waitFor } from '@testing-library/svelte';
import type { RenderResult } from 'mermaid';
import { expect, it, vi } from 'vitest';
import { cdp } from 'vitest/browser';
import { raf } from '../../../test/helpers/browserFrames';
import { Lexer, Streamdown, type Extension } from '../../markdown';
import { chatMarkdownTheme } from './markdown/streamdownTheme';
import ChatMarkdown from './ChatMarkdown.svelte';

async function collect() {
  // WeakRef keeps targets alive until the end of the creating job.
  await raf();
  await cdp().send('HeapProfiler.collectGarbage');
}

it('shares one parse of the committed prefix and releases obsolete link definitions', async () => {
  const prefix = '[ref]: https://example.test/doc\n\nSee [ref].\n\n';
  const spy = vi.spyOn(Lexer.prototype, 'blockTokens');
  try {
    const view = render(ChatMarkdown, { props: { source: prefix + 'More text.', streaming: true } });
    expect(view.container.querySelector('a')?.href).toBe('https://example.test/doc');
    await view.rerender({ streaming: false });
    expect(spy.mock.calls.filter(([source]) => source === prefix)).toHaveLength(1);
    const definitions = spy.mock.contexts.flatMap(lexer =>
      lexer instanceof Lexer && lexer.document?.links ? [new WeakRef(lexer.document.links)] : [],
    );
    expect(definitions.length).toBeGreaterThan(0);

    await view.rerender({ source: 'See [ref].' });
    expect(view.container.querySelector('a')).toBeNull();
    expect(view.container.textContent).toContain('See [ref].');
    // Release the spy's own references to each lexer before collecting.
    spy.mockClear();
    await collect();
    expect(definitions.every(ref => !ref.deref())).toBe(true);
  } finally {
    spy.mockRestore();
  }
});

it('parses the last block once and releases its tokens while the message stays mounted', async () => {
  const tokens: WeakRef<object>[] = [];
  const probe: Extension = {
    name: 'cell',
    level: 'inline',
    tokenizer(source) {
      if (source !== 'cell') return;
      const token = { type: 'text', raw: source, text: source };
      tokens.push(new WeakRef(token));
      return token;
    },
  };
  const { container } = render(Streamdown, {
    props: {
      theme: chatMarkdownTheme,
      compactStaticHtml: true,
      parseIncompleteMarkdown: false,
      content: '| name |\n| --- |\n| cell |',
      extensions: [probe],
    },
  });
  expect(tokens).toHaveLength(1);
  await collect();
  expect(tokens[0].deref()).toBeUndefined();
  expect(container.querySelector('td')).toHaveTextContent('cell');
});

it('releases an outgoing diagram while its draw is still pending', async () => {
  const api = (await import('mermaid')).default;
  let finish!: (result: RenderResult) => void;
  const pending = new Promise<RenderResult>((resolve) => { finish = resolve; });
  const draw = vi.spyOn(api, 'render').mockReturnValueOnce(pending);
  try {
    const view = render(ChatMarkdown, { props: { source: '```mermaid\ngraph LR;leaving-->diagram\n```' } });
    await waitFor(() => expect(draw).toHaveBeenCalledOnce());
    const target = new WeakRef(view.container.querySelector('[data-mermaid-svg]')!);
    await view.rerender({ source: 'The diagram is gone.' });
    expect(view.container.querySelector('[data-mermaid-svg]')).toBeNull();
    await collect();
    expect(target.deref()).toBeUndefined();
  } finally {
    finish({ svg: '<svg><text>done</text></svg>', diagramType: 'flowchart' });
    await pending;
    draw.mockRestore();
  }
});
