import { afterEach, expect, it, vi } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import ChatMarkdown from './ChatMarkdown.svelte';
import { setMermaidLoaderForTest } from '../../markdown/render/elements/Mermaid.svelte';
import { trimColdCaches } from '../../stores/idleCacheTrim';

// Rendered Mermaid SVGs are cached so remounts stay warm across an idle trim,
// and cleared completely when the page hides so multi-MB SVG strings release.

afterEach(() => {
  setMermaidLoaderForTest(null);
});

it('keeps rendered Mermaid SVG across idle/busy trims and drops it on hidden trim', async () => {
  const renderDiagram = vi.fn(async (id: string) => ({
    svg: `<svg id="${id}" viewBox="0 0 10 10"><g>diagram</g></svg>`,
  }));
  const initialize = vi.fn();
  const detectType = vi.fn(() => 'flowchart-v2');
  setMermaidLoaderForTest(async () => ({
    initialize,
    detectType,
    render: renderDiagram,
  }) as unknown as typeof import('mermaid').default);

  async function mount(): Promise<void> {
    const view = render(ChatMarkdown, {
      props: { source: '```mermaid\ngraph TD\n  A --> B\n```', pathRefs: [] },
    });
    await waitFor(() =>
      expect(view.container.querySelector('[data-mermaid-svg] g')).not.toBeNull(),
    );
    view.unmount();
  }

  await mount();
  expect(renderDiagram).toHaveBeenCalledTimes(1);
  await mount();
  expect(renderDiagram).toHaveBeenCalledTimes(1);

  trimColdCaches('idle');
  await mount();
  expect(renderDiagram).toHaveBeenCalledTimes(1);

  trimColdCaches('busy');
  await mount();
  expect(renderDiagram).toHaveBeenCalledTimes(1);

  trimColdCaches('hidden');
  await mount();
  expect(renderDiagram).toHaveBeenCalledTimes(2);
});
