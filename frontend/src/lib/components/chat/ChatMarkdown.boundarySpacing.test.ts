import { describe, expect, it } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import ChatMarkdown from './ChatMarkdown.svelte';

// The split roots need an explicit gap only for adjacent paragraphs.
// The browser test measures it. Here we check the actual renderer edges.
describe('<ChatMarkdown> streaming boundary spacing seam', () => {
  it('marks the committed prefix and the volatile tail as adjacent siblings', async () => {
    const { container } = render(ChatMarkdown, {
      props: {
        source: 'Paragraph one.\n\nParagraph two starting…',
        streaming: true,
      },
    });
    const body = container.querySelector('.markdown-body');
    expect(body).not.toBeNull();

    await waitFor(() => {
      expect(body!.querySelector('.md-committed')).not.toBeNull();
      expect(body!.querySelector('.md-volatile')).not.toBeNull();
    });

    const committedEl = body!.querySelector('.md-committed')!;
    const volatileEl = body!.querySelector('.md-volatile')!;
    // The seam rule needs the volatile tail to be the immediately-following
    // sibling of the committed prefix...
    expect(committedEl.nextElementSibling).toBe(volatileEl);
    expect(committedEl.textContent).toContain('Paragraph one');
    expect(volatileEl.textContent).toContain('Paragraph two');
    expect(committedEl).toHaveAttribute('data-sd-ends-paragraph');
    expect(committedEl.lastElementChild?.tagName).toBe('P');
    expect(volatileEl.firstElementChild?.tagName).toBe('P');
    expect(committedEl.firstElementChild).toHaveAttribute('data-sd-first-block');
    expect(volatileEl.firstElementChild).toHaveAttribute('data-sd-first-block');
    expect(committedEl.lastElementChild).not.toHaveClass('sd-volatile-paragraph');
    expect(volatileEl.firstElementChild).toHaveClass('sd-volatile-paragraph');
    expect(volatileEl.firstElementChild).not.toHaveClass('sd-paragraph-gap');
    expect(committedEl.firstElementChild).toHaveAttribute('data-sd-trim-first-block');
    expect(committedEl.lastElementChild).not.toHaveAttribute('data-sd-trim-last-block');
    expect(volatileEl.firstElementChild).not.toHaveAttribute('data-sd-trim-first-block');
    expect(volatileEl.lastElementChild).toHaveAttribute('data-sd-trim-last-block');
  });

  // A heading starts a new Streamdown. A live list can already be beside
  // the paragraph in the committed root. Both supply their own top margin.
  it.each([
    { kind: 'heading', source: 'Paragraph one.\n\n## A heading being typed', tag: 'H2' },
    { kind: 'list', source: 'Paragraph one.\n\n- bullet one\n- bullet tw', tag: 'UL' },
  ])('keeps the intrinsic margin above a $kind after a paragraph', async ({ source, tag }) => {
    const { container } = render(ChatMarkdown, { props: { source, streaming: true } });
    const block = container.querySelector(`.markdown-body ${tag}`);
    await waitFor(() => expect(block).toHaveAttribute('data-sd-trim-last-block'));
    expect(block).not.toHaveAttribute('data-sd-trim-first-block');
    expect(block).not.toHaveClass('sd-paragraph-gap');
  });

  it('moves the paragraph edge as live rows join and leave the committed root', async () => {
    const source = 'Paragraph one.\n\n';
    const { container, rerender } = render(ChatMarkdown, {
      props: { source: source + 'Next', streaming: true },
    });
    const committed = container.querySelector('.md-committed')!;
    await waitFor(() => expect(committed).toHaveAttribute('data-sd-ends-paragraph'));
    await rerender({ source: source + '- one\n- two' });
    await waitFor(() => expect(committed.lastElementChild?.tagName).toBe('UL'));
    expect(committed).not.toHaveAttribute('data-sd-ends-paragraph');
    await rerender({ source: source + 'Revised' });
    await waitFor(() => expect(committed).toHaveAttribute('data-sd-ends-paragraph'));
    expect(committed.lastElementChild?.tagName).toBe('P');
  });

  it('excludes a paragraph rendered as math from the paragraph gap', async () => {
    const { container } = render(ChatMarkdown, {
      props: {
        source: '$$ x + y $$\n\nA paragraph still growing',
        streaming: true,
      },
    });
    const body = container.querySelector('.markdown-body')!;

    await waitFor(() => {
      expect(body.querySelector('.md-committed')).not.toBeNull();
      expect(body.querySelector('.md-volatile')).not.toBeNull();
    });

    const committed = body.querySelector('.md-committed')!;
    expect(committed).not.toHaveAttribute('data-sd-ends-paragraph');
    expect(committed.lastElementChild?.tagName).not.toBe('P');
    expect(body.querySelector('.md-volatile')?.firstElementChild?.tagName).toBe('P');
  });

  it('moves a closed list out of the volatile tail before the next block grows', async () => {
    const { container } = render(ChatMarkdown, {
      props: {
        source: '- first item\n- second item\n\n| Partial table | still growing',
        streaming: true,
      },
    });
    const body = container.querySelector('.markdown-body')!;

    await waitFor(() => {
      expect(body.querySelector('.md-committed')).not.toBeNull();
      expect(body.querySelector('.md-volatile')).not.toBeNull();
    });

    const committed = body.querySelector('.md-committed')!;
    const volatile = body.querySelector('.md-volatile')!;
    expect(volatile.firstElementChild).toHaveAttribute('data-sd-first-block');
    expect(committed.querySelector('ul')?.textContent).toContain('first item');
    expect(committed.textContent).toContain('second item');
    expect(committed.textContent).not.toContain('Partial table');
    expect(volatile.textContent).toContain('Partial table');
    expect(volatile.textContent).not.toContain('first item');
  });

  it('renders a single committed container with no volatile seam once settled', async () => {
    const { container } = render(ChatMarkdown, {
      props: { source: 'Paragraph one.\n\nParagraph two.', streaming: false },
    });
    const body = container.querySelector('.markdown-body')!;

    await waitFor(() => {
      expect(body.querySelector('.md-committed')).not.toBeNull();
    });
    // Settled: one container, no volatile tail → the seam rule can't match,
    // so settled messages keep the plain `p + p` spacing.
    expect(body.querySelector('.md-volatile')).toBeNull();
    const committed = body.querySelector('.md-committed')!;
    expect(committed.firstElementChild).toHaveAttribute('data-sd-trim-first-block');
    expect(committed.lastElementChild).toHaveAttribute('data-sd-trim-last-block');
    const paragraphs = committed.querySelectorAll('p');
    expect(paragraphs).toHaveLength(2);
    expect(paragraphs[0]).not.toHaveClass('sd-paragraph-gap');
    expect(paragraphs[1]).toHaveClass('sd-paragraph-gap');
  });

  it('does not mark a committed prefix before the first block commits', async () => {
    const { container } = render(ChatMarkdown, {
      props: { source: 'Just one unfinished paragraph', streaming: true },
    });
    const body = container.querySelector('.markdown-body')!;

    await waitFor(() => {
      expect(body.querySelector('.md-volatile')).not.toBeNull();
    });
    // No committed prefix yet → only the volatile tail. The seam rule
    // requires a preceding .md-committed, so it can't add a stray top gap to
    // the very first streamed block.
    expect(body.querySelector('.md-committed')).toBeNull();
    const volatile = body.querySelector('.md-volatile')!;
    expect(volatile.firstElementChild).toHaveAttribute('data-sd-trim-first-block');
    expect(volatile.lastElementChild).toHaveAttribute('data-sd-trim-last-block');
  });
});
