import { render } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import ChatMarkdown from './ChatMarkdown.svelte';
import DirectMarkdownDifferentialHarness from './DirectMarkdownDifferentialHarness.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';

/**
 * Absolute character offset of a selection endpoint within `root`.
 *
 * Selection assertions are written against this rather than against a
 * particular Text node, because which node holds a given character is the
 * literal owner's business and it legitimately differs before and after an
 * authoritative render (an update that merely EXTENDS what the
 * reveal painted appends to the existing bounded nodes instead of collapsing
 * the leaf into one). What must not move is where the reader's selection sits
 * in the text.
 */
function textOffsetWithin(root: Element, node: Node, offset: number): number {
  const prefix = document.createRange();
  prefix.selectNodeContents(root);
  prefix.setEnd(node, offset);
  return prefix.toString().length;
}

function textRangeWidth(root: Element): number {
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  const first = walker.nextNode();
  if (!(first instanceof Text)) return 0;
  let last = first;
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    if (node instanceof Text) last = node;
  }
  const range = document.createRange();
  range.setStart(first, 0);
  range.setEnd(last, last.length);
  return range.getBoundingClientRect().width;
}

beforeEach(() => {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => []);
  setBindingMock('HighlightCode', async ({ lang }: { lang: string }) => ({
    lang,
    lines: [],
    truncated: false,
  }));
});

describe('direct markdown reveal selection', () => {
  it('keeps a range in a compact committed block while the live tail changes', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);

    await harness.append('Committed prefix words stay selected.\n\n');
    await harness.append('Live tail ');

    const paragraph = container.querySelector<HTMLElement>(
      '[data-differential-direct] .md-committed p',
    );
    const selectedNode = paragraph?.firstChild;
    if (!paragraph || !(selectedNode instanceof Text)) {
      throw new Error('compact committed paragraph did not mount');
    }
    const start = selectedNode.data.indexOf('prefix');
    if (start < 0) throw new Error('committed selection text was absent');

    const selection = window.getSelection();
    selection?.removeAllRanges();
    selection?.setBaseAndExtent(selectedNode, start, selectedNode, start + 6);
    expect(selection?.toString()).toBe('prefix');

    // The committed range needs no full-message snapshot as the tail grows.
    const root = paragraph.closest('.markdown-body')!;
    const readText = vi.spyOn(root, 'textContent', 'get');
    try {
      await harness.append('continues ');
      await harness.append('with **structure**.');
      expect(readText).not.toHaveBeenCalled();
    } finally {
      readText.mockRestore();
    }

    expect(paragraph.isConnected).toBe(true);
    expect(
      container.querySelector('[data-differential-direct] .md-committed p'),
    ).toBe(paragraph);
    expect(paragraph.firstChild).toBe(selectedNode);
    expect(selection?.toString()).toBe('prefix');
    expect(selection?.anchorNode).toBe(selectedNode);
  });

  it('keeps a backward selection while a list grows and commits', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
    const root = container.querySelector('[data-differential-direct]')!;
    await harness.append('- **selected** words');
    const strong = root.querySelector('.md-volatile strong')!;
    const text = document.createTreeWalker(strong, NodeFilter.SHOW_TEXT).nextNode()!;
    const selection = window.getSelection()!;
    selection.setBaseAndExtent(text, text.textContent!.length, text, 0);
    await harness.append('\n- next item');
    expect(selection.toString()).toBe('selected');
    expect(selection.anchorNode).toBe(text);

    // Sealed rows stay mounted even while the containing list is live.
    const readText = vi.spyOn(strong.closest('.markdown-body')!, 'textContent', 'get');
    try {
      await harness.append(' with **markup**');
      expect(readText).not.toHaveBeenCalled();
    } finally {
      readText.mockRestore();
    }
    await harness.append('\n\nDone.');
    expect(selection.toString()).toBe('selected');
    expect(selection.anchorOffset).toBeGreaterThan(selection.focusOffset);
    selection.removeAllRanges();
  });

  it.each([
    ['table row', '| Name | Value |\n| --- | --- |\n| Last | selected |', 'td:last-child', ['\n|', ' New | next |']],
    ['list boundary', '- first\n- last selected', 'li:last-child', ['\n\nE', 'n', 'd.']],
  ] as const)('keeps the last word selected across a partial %s', async (_, source, selector, chunks) => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
    const root = container.querySelector('[data-differential-direct]')!;
    await harness.append(source);
    const cell = root.querySelector(selector)!;
    const walker = document.createTreeWalker(cell, NodeFilter.SHOW_TEXT);
    let node = walker.nextNode();
    while (node && !node.textContent?.includes('selected')) node = walker.nextNode();
    if (!node) throw new Error('selected text did not mount');
    const start = node.textContent!.indexOf('selected');
    const selection = window.getSelection()!;
    try {
      selection.setBaseAndExtent(node, start + 'selected'.length, node, start);
      for (const chunk of chunks) {
        await harness.append(chunk);
        expect(selection.toString()).toBe('selected');
        expect(selection.anchorOffset).toBeGreaterThan(selection.focusOffset);
      }
    } finally {
      selection.removeAllRanges();
    }
  });

  it('keeps the heading link and the live container across a gap after a table', async () => {
    const table = '## [Routes](https://example.test)\n\n| Route |\n| --- |\n| ready |';
    const { container, rerender } = render(ChatMarkdown, { props: { source: table, streaming: true } });
    const link = container.querySelector<HTMLAnchorElement>('h2 a')!;
    const tail = container.querySelector('.markdown-body > .md-volatile')!;
    link.focus();
    await rerender({ source: table + '\n\n' });
    expect(container.querySelector('h2 a')).toBe(link);
    expect(document.activeElement).toBe(link);
    expect(tail.isConnected).toBe(true);
    expect(tail.textContent).toBe('');
    expect(container.querySelector('.md-committed td')).toHaveTextContent('ready');
    await rerender({ source: table + '\n\nDone.' });
    expect(tail).toHaveTextContent('Done.');
    await rerender({ streaming: false });
    expect(tail.isConnected).toBe(false);
  });

  it('keeps a link focused while a table grows and commits', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
    const root = container.querySelector('[data-differential-direct]')!;
    await harness.append('| Name | Status |\n| --- | --- |\n| [docs](https://example.test) | ok |');
    const link = root.querySelector<HTMLAnchorElement>('.md-volatile td a')!;
    link.focus();
    expect(document.activeElement).toBe(link);
    await harness.append('\n| second | loading');
    expect(document.activeElement).toBe(link);
    const cell = root.querySelector('tbody tr:last-child td')!;
    const status = cell.nextElementSibling!;
    expect(cell.textContent).toBe('second');
    expect(status.textContent).toBe('loading');
    await harness.append(' more |');
    expect(root.querySelector('tbody tr:last-child td')).toBe(cell);
    expect(cell.nextElementSibling).toBe(status);
    await harness.append('\n\nDone.');
    expect(root.querySelector('tbody tr:last-child td')).toBe(cell);
    expect(cell.nextElementSibling).toBe(status);
    expect(status.textContent).toBe('loading more');
    expect(document.activeElement).toBe(root.querySelector('td a'));
    expect(document.activeElement?.textContent).toBe('docs');
  });

  it('keeps a backward range across cells when a footer changes the table structure', async () => {
    const source = '| A | B |\n| --- | --- |\n| docs | ok |\n| test | ok |';
    const { container, rerender } = render(ChatMarkdown, { props: { source, streaming: true } });
    const [first, second] = container.querySelectorAll('td');
    const text = (cell: Element) => document.createTreeWalker(cell, NodeFilter.SHOW_TEXT).nextNode()!;
    const selection = window.getSelection()!;
    try {
      selection.setBaseAndExtent(text(second), 2, text(first), 0);
      expect(selection.toString()).toBe('docs\tok');
      await rerender({ source: source + '\n| --- | --- |\n| total | 2 |' });
      expect(container.querySelector('tfoot td')).toHaveTextContent('total');
      expect(selection.toString()).toBe('docs\tok');
      expect(selection.focusNode?.textContent).toBe('docs');
    } finally {
      selection.removeAllRanges();
    }
  });

  it('retires later rows without disturbing focus or rebinding list listeners', async () => {
    const source = '- [docs](https://example.test)\n- next';
    const { container, rerender } = render(ChatMarkdown, { props: { source, streaming: true } });
    const link = container.querySelector('a')!;
    link.focus();
    // Rebinding the delegation root on each new row stalls WebKit.
    const listen = vi.spyOn(container.querySelector('ul')!, 'addEventListener');
    const longer = source + '\n- **third**\n- last';
    await rerender({ source: longer });
    expect(listen).not.toHaveBeenCalled();
    const third = container.querySelector('strong')!;
    expect(third.textContent).toBe('third');
    await rerender({ source: longer + '\n\nDone.' });
    expect(document.activeElement).toBe(link);
    expect(container.querySelector('strong')).toBe(third);
  });

  it('preserves the focused link when a list turns loose, without following a changed URL', async () => {
    const source = '- [docs](https://example.test)\n- two';
    const { container, rerender } = render(ChatMarkdown, { props: { source, streaming: true } });
    container.querySelector('a')!.focus();
    const loose = source + '\n\n- three';
    await rerender({ source: loose });
    expect(document.activeElement).toBe(container.querySelector('li p a'));
    await rerender({ source: loose.replace('example.test', 'other.test') + '\n\nDone.' });
    expect(document.activeElement).not.toBe(container.querySelector('a'));
    expect(container.querySelector('a')?.hostname).toBe('other.test');
  });

  it('keeps a range when a closed list moves from the volatile tail to the prefix', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);

    await harness.append('- first item\n- second item');
    const item = container.querySelector<HTMLElement>(
      '[data-differential-direct] .md-volatile li',
    );
    const selectedNode = item
      ? Array.from(item.childNodes).find(
          (node): node is Text => node instanceof Text && node.data.includes('first'),
        )
      : undefined;
    if (!item || !(selectedNode instanceof Text)) {
      throw new Error('volatile list item did not mount');
    }
    const start = selectedNode.data.indexOf('first');
    const selection = window.getSelection();
    selection?.removeAllRanges();
    selection?.setBaseAndExtent(selectedNode, start, selectedNode, start + 5);
    expect(selection?.toString()).toBe('first');

    await harness.append('\n\nPartial table row still growing');

    expect(
      container.querySelector('[data-differential-direct] .md-committed li'),
    ).not.toBeNull();
    expect(selection?.toString()).toBe('first');
  });

  it('keeps an existing range while literal appends cross Text-node chunks', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);

    await harness.append('Alpha ');
    await harness.append('beta ');
    await harness.append('gamma ');

    const host = container.querySelector<HTMLElement>(
      '[data-differential-direct] [data-streamdown-direct-append-safe]',
    );
    const selectedNode = host?.firstChild;
    if (!host || !(selectedNode instanceof Text)) {
      throw new Error('direct streaming text host did not mount');
    }

    const range = document.createRange();
    range.setStart(selectedNode, 0);
    range.setEnd(selectedNode, 5);
    const selection = window.getSelection();
    selection?.removeAllRanges();
    selection?.addRange(range);
    expect(selection?.toString()).toBe('Alpha');

    for (let index = 0; index < 100; index++) {
      expect(await harness.append(`word${index} `)).toBe(true);
    }

    expect(selection?.toString()).toBe('Alpha');
    expect(selection?.getRangeAt(0).startContainer).toBe(selectedNode);
    expect(host.childNodes.length).toBeGreaterThan(1);
  });

  it('keeps a backward selection on the paragraph sealed above an identical opening', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
    const root = container.querySelector('[data-differential-direct]')!;
    await harness.append('Para one.');
    await harness.append('\n\nBeat ');
    expect(await harness.append('eleven ')).toBe(true);
    expect(await harness.append('keeps ')).toBe(true);
    const host = root.querySelector('.md-volatile [data-streamdown-direct-append-safe]')!;
    const text = host.lastChild as Text;
    const selection = window.getSelection()!;
    const start = text.data.indexOf('eleven');
    expect(start).toBeGreaterThanOrEqual(0);
    selection.setBaseAndExtent(text, start + 6, text, start);
    expect(selection.toString()).toBe('eleven');

    await harness.append('growing.\n\nBeat ');
    expect(root.querySelector('.md-volatile')?.textContent?.trim()).toBe('Beat');
    expect(selection.toString()).toBe('eleven');
    expect(root.querySelector('.md-committed')?.contains(selection.anchorNode)).toBe(true);
    expect(selection.anchorOffset).toBeGreaterThan(selection.focusOffset);
  });

  it('keeps the selected text when a final reply is the existing parser checkpoint', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
    await harness.append('Alpha ');
    expect(await harness.append('beta ')).toBe(true);
    const host = container.querySelector('[data-differential-direct] [data-streamdown-direct-append-safe]')!;
    const text = host.firstChild!;
    const selection = window.getSelection()!;
    selection.setBaseAndExtent(text, 5, text, 0);
    expect(selection.toString()).toBe('Alpha');

    await harness.complete('Alpha ');
    expect(host.textContent).toBe('Alpha');
    expect(selection.toString()).toBe('Alpha');
    expect(selection.anchorOffset).toBe(5);
    expect(selection.focusOffset).toBe(0);
  });

  it('keeps a range in direct text when punctuation falls back to the parser', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);

    await harness.append('Alpha ');
    expect(await harness.append('beta ')).toBe(true);

    const host = container.querySelector<HTMLElement>(
      '[data-differential-direct] [data-streamdown-direct-append-safe]',
    );
    const selectedNode = host?.childNodes.item(1);
    if (!host || !(selectedNode instanceof Text)) {
      throw new Error('direct streaming suffix did not mount');
    }

    const selection = window.getSelection();
    selection?.removeAllRanges();
    selection?.setBaseAndExtent(selectedNode, 5, selectedNode, 1);
    expect(selection?.toString()).toBe('beta');

    expect(await harness.append('.')).toBe(false);

    expect(host.textContent).toBe('Alpha beta .');
    expect(selection?.toString()).toBe('beta');
    // The endpoints still sit on the same characters. Under single ownership
    // the fallback appends rather than rebuilding the leaf, so in practice
    // nothing touches these nodes at all.
    expect(textOffsetWithin(host, selection!.anchorNode!, selection!.anchorOffset)).toBe(10);
    expect(textOffsetWithin(host, selection!.focusNode!, selection!.focusOffset)).toBe(6);
  });

  it.each([
    ['focus', 5, 10],
    ['anchor', 1, 6],
  ] as const)(
    'keeps a cross-message selection whose %s endpoint is in direct text',
    async (insideEndpoint, directOffset, authoritativeOffset) => {
      const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
      await harness.append('Alpha ');
      expect(await harness.append('beta ')).toBe(true);

      const directRoot = container.querySelector<HTMLElement>(
        '[data-differential-direct]',
      );
      const host = directRoot?.querySelector<HTMLElement>(
        '[data-streamdown-direct-append-safe]',
      );
      const directNode = host?.childNodes.item(1);
      if (!directRoot || !host || !(directNode instanceof Text)) {
        throw new Error('direct streaming suffix did not mount');
      }
      const outside = document.createElement('div');
      const outsideText = document.createTextNode('Earlier message');
      outside.append(outsideText);
      container.insertBefore(outside, directRoot);

      const selection = window.getSelection();
      selection?.removeAllRanges();
      if (insideEndpoint === 'focus') {
        selection?.setBaseAndExtent(
          outsideText,
          outsideText.length,
          directNode,
          directOffset,
        );
      } else {
        selection?.setBaseAndExtent(
          directNode,
          directOffset,
          outsideText,
          outsideText.length,
        );
      }

      expect(await harness.append('.')).toBe(false);
      const insideNode = insideEndpoint === 'focus'
        ? selection?.focusNode
        : selection?.anchorNode;
      const insideOffset = insideEndpoint === 'focus'
        ? selection?.focusOffset
        : selection?.anchorOffset;
      const outsideNode = insideEndpoint === 'focus'
        ? selection?.anchorNode
        : selection?.focusNode;
      const outsideOffset = insideEndpoint === 'focus'
        ? selection?.anchorOffset
        : selection?.focusOffset;

      expect(insideNode && host.contains(insideNode)).toBe(true);
      expect(textOffsetWithin(host, insideNode!, insideOffset!)).toBe(authoritativeOffset);
      expect(outsideNode).toBe(outsideText);
      expect(outsideOffset).toBe(outsideText.length);
    },
  );

  it('restores a direct-text range when a closing marker rebuilds the leaf', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);

    expect(await harness.append('*Alpha ')).toBe(false);
    expect(await harness.append('beta ')).toBe(true);
    expect(await harness.append('gamma')).toBe(true);

    const oldHost = container.querySelector<HTMLElement>(
      '[data-differential-direct] [data-streamdown-direct-append-safe]',
    );
    const selectedNode = oldHost?.childNodes.item(1);
    if (!oldHost || !(selectedNode instanceof Text)) {
      throw new Error('direct streaming emphasis suffix did not mount');
    }
    const start = selectedNode.data.indexOf('gamma');
    if (start < 0) throw new Error('direct streaming emphasis suffix was incomplete');

    const selection = window.getSelection();
    selection?.removeAllRanges();
    selection?.setBaseAndExtent(selectedNode, start, selectedNode, start + 5);
    expect(selection?.toString()).toBe('gamma');

    expect(await harness.append('*')).toBe(false);

    const direct = container.querySelector(
      '[data-differential-direct] .markdown-body',
    );
    const baseline = container.querySelector(
      '[data-differential-baseline] .markdown-body',
    );
    expect(direct?.textContent).toBe(baseline?.textContent);
    expect(direct?.querySelectorAll('em')).toHaveLength(1);
    expect(baseline?.querySelectorAll('em')).toHaveLength(1);
    expect(selection?.toString()).toBe('gamma');
  });

  it.each([
    ['Latin ligature boundary', ['of', 'fice ']],
    ['combining-mark boundary', ['cafe', '\u0301 ']],
    ['Arabic joining boundary', ['الس', 'لام ']],
  ])('preserves glyph shaping across a %s', async (_name, chunks) => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
    for (const chunk of chunks) await harness.append(chunk);

    const baseline = container.querySelector(
      '[data-differential-baseline] .markdown-body',
    );
    const direct = container.querySelector(
      '[data-differential-direct] .markdown-body',
    );
    if (!baseline || !direct) throw new Error('markdown comparison roots did not mount');

    expect(direct.textContent).toBe(baseline.textContent);
    expect(textRangeWidth(direct)).toBeCloseTo(textRangeWidth(baseline), 1);
  });

  it('keeps supplementary code points intact at the direct Text-node limit', async () => {
    const { component: harness, container } = render(DirectMarkdownDifferentialHarness);
    await harness.append('seed ');
    expect(await harness.append(`${'a'.repeat(254)}𐐀b `)).toBe(true);

    const baseline = container.querySelector(
      '[data-differential-baseline] .markdown-body',
    );
    const direct = container.querySelector(
      '[data-differential-direct] .markdown-body',
    );
    const host = direct?.querySelector('[data-streamdown-direct-append-safe]');
    if (!baseline || !direct || !host) {
      throw new Error('markdown comparison roots did not mount');
    }

    expect(direct.textContent).toBe(baseline.textContent);
    expect(textRangeWidth(direct)).toBeCloseTo(textRangeWidth(baseline), 1);
    expect(host.childNodes.length).toBeGreaterThan(2);
    for (const node of host.childNodes) {
      if (!(node instanceof Text) || node.length === 0) continue;
      const first = node.data.charCodeAt(0);
      const last = node.data.charCodeAt(node.length - 1);
      expect(first >= 0xdc00 && first <= 0xdfff).toBe(false);
      expect(last >= 0xd800 && last <= 0xdbff).toBe(false);
    }
  });
});
