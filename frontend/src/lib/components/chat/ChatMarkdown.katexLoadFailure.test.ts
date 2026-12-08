import { afterEach, expect, it } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import ChatMarkdown from './ChatMarkdown.svelte';
import { setKatexLoaderForTest } from '../../markdown/render/elements/Math.svelte';

// KaTeX and its stylesheet load lazily with the first math block. A load
// that fails (a dropped chunk request) shows the math as written, and the
// next math block to mount tries the load again.

afterEach(() => {
  setKatexLoaderForTest(null);
});

it('shows math as written when KaTeX fails to load, and loads it on a later mount', async () => {
  let shouldFail = true;
  setKatexLoaderForTest(async () => {
    if (shouldFail) throw new Error('chunk request failed');
    return {
      renderToString: (code: string) => `<span class="katex">${code}</span>`,
    } as typeof import('katex').default;
  });

  const failed = render(ChatMarkdown, { props: { source: 'see $x_{first}$ here', pathRefs: [] } });
  await waitFor(() => expect(failed.container.querySelector('[data-render-failed]')).not.toBeNull());
  expect(failed.container.querySelector('[data-render-failed]')?.textContent).toContain('x_{first}');
  expect(failed.container.querySelector('span.katex')).toBeNull();
  failed.unmount();

  shouldFail = false;
  const recovered = render(ChatMarkdown, { props: { source: 'see $x_{second}$ here', pathRefs: [] } });
  await waitFor(() => expect(recovered.container.querySelector('span.katex')).not.toBeNull());
  expect(recovered.container.querySelector('[data-render-failed]')).toBeNull();
  recovered.unmount();
});
