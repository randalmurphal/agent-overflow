import { afterEach, expect, it } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import ChatMarkdown from './ChatMarkdown.svelte';
import { writeMathRenderedHeight } from './markdown/renderedHeightCache';
import StreamdownHostSourceSwapHarness from './StreamdownHostSourceSwapHarness.svelte';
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
    };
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

it('releases the current formula while the shared KaTeX import is still pending', async () => {
  let finish!: () => void;
  const loaded = new Promise<void>((resolve) => { finish = resolve; });
  setKatexLoaderForTest(async () => {
    await loaded;
    return { renderToString: () => '<span class="katex">done</span>' };
  });
  writeMathRenderedHeight('x_{before}', 122);
  const view = render(StreamdownHostSourceSwapHarness, {
    props: { kind: 'math', source: 'x_{before}' },
  });
  const wrapper = view.container.querySelector<HTMLElement>('.math-display')!;
  expect(wrapper.style.minHeight).toBe('122px');
  expect(wrapper.querySelector('pre')).toBeNull();
  const streamdown = view.component.streamdown;
  expect(streamdown.pendingAsyncCount).toBe(1);
  view.unmount();
  const pending = streamdown.pendingAsyncCount;
  const next = render(StreamdownHostSourceSwapHarness, {
    props: { kind: 'math', source: 'x_{after}' },
  });
  expect(next.container.querySelector('.math-source-fallback')?.textContent).toBe('x_{after}');
  finish();
  await waitFor(() => expect(next.container.querySelector('.katex')?.textContent).toBe('done'));
  expect(pending).toBe(0);
  expect(streamdown.pendingAsyncCount).toBe(0);
  expect(next.component.streamdown.pendingAsyncCount).toBe(0);
});
