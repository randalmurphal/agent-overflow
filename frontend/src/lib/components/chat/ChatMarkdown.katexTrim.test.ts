import { afterEach, expect, it, vi } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import ChatMarkdown from './ChatMarkdown.svelte';
import { setKatexLoaderForTest } from '../../markdown/render/elements/Math.svelte';
import { trimColdCaches } from '../../stores/idleCacheTrim';

// KaTeX output is cached so a remounted math block paints in its first
// frame. An idle trim keeps a warm floor of it; a hidden page keeps none,
// since KaTeX renders it again synchronously.

afterEach(() => {
  setKatexLoaderForTest(null);
});

it('keeps rendered math across an idle trim and drops it on a hidden one', async () => {
  const renderToString = vi.fn((code: string) => `<span class="katex">${code}</span>`);
  setKatexLoaderForTest(async () => ({ renderToString }) as unknown as typeof import('katex').default);

  async function mount(): Promise<void> {
    const view = render(ChatMarkdown, { props: { source: 'see $x_{trim}$ here', pathRefs: [] } });
    await waitFor(() => expect(view.container.querySelector('span.katex')).not.toBeNull());
    view.unmount();
  }

  await mount();
  expect(renderToString).toHaveBeenCalledTimes(1);
  await mount();
  expect(renderToString).toHaveBeenCalledTimes(1);

  trimColdCaches('idle');
  await mount();
  expect(renderToString).toHaveBeenCalledTimes(1);

  trimColdCaches('hidden');
  await mount();
  expect(renderToString).toHaveBeenCalledTimes(2);
});
