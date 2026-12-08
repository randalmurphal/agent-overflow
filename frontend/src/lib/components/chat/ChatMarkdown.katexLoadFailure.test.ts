import { expect, it, vi } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';

// KaTeX and its stylesheet load lazily with the first math block. A load
// that fails (a dropped chunk request) shows the math as written, and the
// next math block to mount tries the load again.

const load = vi.hoisted(() => ({ fail: true }));
vi.mock('katex/dist/katex.min.css', () => {
  if (load.fail) throw new Error('chunk request failed');
  return {};
});
vi.mock('katex', () => ({
  default: { renderToString: (code: string) => `<span class="katex">${code}</span>` },
}));

import ChatMarkdown from './ChatMarkdown.svelte';

it('shows math as written when KaTeX fails to load, and loads it on a later mount', async () => {
  const failed = render(ChatMarkdown, { props: { source: 'see $x_{first}$ here', pathRefs: [] } });
  await waitFor(() => expect(failed.container.querySelector('[data-render-failed]')).not.toBeNull());
  expect(failed.container.querySelector('[data-render-failed]')?.textContent).toContain('x_{first}');
  expect(failed.container.querySelector('span.katex')).toBeNull();
  failed.unmount();

  load.fail = false;
  const recovered = render(ChatMarkdown, { props: { source: 'see $x_{second}$ here', pathRefs: [] } });
  await waitFor(() => expect(recovered.container.querySelector('span.katex')).not.toBeNull());
  expect(recovered.container.querySelector('[data-render-failed]')).toBeNull();
  recovered.unmount();
});
