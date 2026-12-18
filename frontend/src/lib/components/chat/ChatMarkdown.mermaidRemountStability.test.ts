import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { tick } from 'svelte';
import type { RenderResult } from 'mermaid';
import { render, waitFor } from '@testing-library/svelte';
import {
  readMermaidRenderedHeight,
  writeMermaidRenderedHeight,
} from './markdown/renderedHeightCache';
import {
  FAKE_INNER_HEIGHT,
  FAKE_OUTER_HEIGHT,
  FAKE_SOURCE_SWAP_HEIGHT,
  FAKE_STALE_RETRY_HEIGHT,
  installRenderedHeightGeometryStubs,
  insertRenderedMermaidSvg,
  overrideAnimationFrameWithManualFlush,
  overrideAnimationFrameWithTimeout,
  overrideOffsetHeight,
  resetRenderedHeightTestOverrides,
} from './renderedHeightTestHelpers';
import ChatMarkdownRemountHarness from './ChatMarkdownRemountHarness.svelte';
import StreamdownHostSourceSwapHarness from './StreamdownHostSourceSwapHarness.svelte';

// Mermaid counterpart to `ChatMarkdown.remountStability.test.ts`.
// The root invariant is the same: once a diagram has rendered, remounts
// of the same source should start with a cached rendered-height pin
// instead of revisiting the source-fallback/empty-SVG transient.

let restoreGeometryStubs: (() => void) | undefined;

// The mermaid island imports `mermaid` on mount and no test waits for it;
// load it here so that import settles inside this file.
beforeAll(async () => {
  restoreGeometryStubs = installRenderedHeightGeometryStubs();
  await import('mermaid');
});

afterAll(() => {
  resetRenderedHeightTestOverrides();
  restoreGeometryStubs?.();
});

afterEach(() => {
  vi.restoreAllMocks();
  resetRenderedHeightTestOverrides();
});

describe('<ChatMarkdown> mermaid host: cached min-height emitted on mount', () => {
  it("emits --mermaid-cached-min-h on the wrapper when the cache already has the source's height", async () => {
    const diagramSource = 'graph TD\n  A[seeded-height] --> B[end]';
    const seededHeight = 873;
    writeMermaidRenderedHeight(diagramSource, seededHeight);

    const r = render(ChatMarkdownRemountHarness, {
      props: { source: '```mermaid\n' + diagramSource + '\n```', show: true },
    });

    await waitFor(() => {
      expect(r.container.querySelector('.mermaid-host-with-fallback')).not.toBeNull();
    });

    const wrapper = r.container.querySelector(
      '.mermaid-host-with-fallback',
    ) as HTMLElement;
    expect(wrapper.getAttribute('data-mermaid-source')).toBe(diagramSource);
    expect(wrapper.style.getPropertyValue('--mermaid-cached-min-h')).toBe(
      `${seededHeight}px`,
    );

    r.unmount();
  });

  it('does not emit the variable when the cache has no entry for this source', async () => {
    const diagramSource = 'graph LR\n  P[unseeded-height] --> Q[end]';

    const r = render(ChatMarkdownRemountHarness, {
      props: { source: '```mermaid\n' + diagramSource + '\n```', show: true },
    });

    await waitFor(() => {
      expect(r.container.querySelector('.mermaid-host-with-fallback')).not.toBeNull();
    });

    const wrapper = r.container.querySelector(
      '.mermaid-host-with-fallback',
    ) as HTMLElement;
    expect(wrapper.style.getPropertyValue('--mermaid-cached-min-h')).toBe('');

    r.unmount();
  });

  it('measure path writes the inner [data-streamdown-mermaid] offsetHeight once the SVG lands', async () => {
    const diagramSource = 'graph TD\n  C[measure-inner-mermaid] --> D[end]';
    expect(readMermaidRenderedHeight(diagramSource)).toBeUndefined();

    const r = render(ChatMarkdownRemountHarness, {
      props: { source: '```mermaid\n' + diagramSource + '\n```', show: true },
    });

    await waitFor(() => {
      expect(r.container.querySelector('.mermaid-host-with-fallback')).not.toBeNull();
    });

    const wrapper = r.container.querySelector(
      '.mermaid-host-with-fallback',
    ) as HTMLElement;
    expect(wrapper.hasAttribute('data-reading-anchor-reflow')).toBe(true);
    insertRenderedMermaidSvg(wrapper);

    await waitFor(() => {
      expect(readMermaidRenderedHeight(diagramSource)).toBe(FAKE_INNER_HEIGHT);
    });

    r.unmount();
  });

  it('retries a zero-height SVG-ready read and uses the positive inner height on remount', async () => {
    overrideAnimationFrameWithTimeout();
    let innerHeightReads = 0;
    overrideOffsetHeight(function (this: HTMLElement) {
      if (this.hasAttribute?.('data-streamdown-mermaid')) {
        innerHeightReads += 1;
        return innerHeightReads === 1 ? 0 : FAKE_INNER_HEIGHT;
      }
      if (this.classList?.contains('mermaid-host-with-fallback')) {
        return FAKE_OUTER_HEIGHT;
      }
      return 0;
    });

    const diagramSource = 'graph TD\n  E[layout-settles] --> F[end]';
    expect(readMermaidRenderedHeight(diagramSource)).toBeUndefined();

    const r = render(ChatMarkdownRemountHarness, {
      props: { source: '```mermaid\n' + diagramSource + '\n```', show: true },
    });

    await waitFor(() => {
      expect(r.container.querySelector('.mermaid-host-with-fallback')).not.toBeNull();
    });

    const wrapper = r.container.querySelector(
      '.mermaid-host-with-fallback',
    ) as HTMLElement;
    insertRenderedMermaidSvg(wrapper);

    await waitFor(() => {
      expect(readMermaidRenderedHeight(diagramSource)).toBe(FAKE_INNER_HEIGHT);
    });
    expect(innerHeightReads).toBeGreaterThan(1);

    await r.rerender({
      source: '```mermaid\n' + diagramSource + '\n```',
      show: false,
    });
    await r.rerender({
      source: '```mermaid\n' + diagramSource + '\n```',
      show: true,
    });

    const remountedWrapper = r.container.querySelector(
      '.mermaid-host-with-fallback',
    ) as HTMLElement | null;
    expect(remountedWrapper).not.toBeNull();
    expect(
      remountedWrapper!.style.getPropertyValue('--mermaid-cached-min-h'),
    ).toBe(`${FAKE_INNER_HEIGHT}px`);

    r.unmount();
  });

  it('cancels a delayed zero-height measurement when the mermaid source changes before retry', async () => {
    const frame = overrideAnimationFrameWithManualFlush();
    let innerHeightReads = 0;
    overrideOffsetHeight(function (this: HTMLElement) {
      if (this.hasAttribute?.('data-streamdown-mermaid')) {
        innerHeightReads += 1;
        if (innerHeightReads === 1) return 0;
        if (innerHeightReads === 2) return FAKE_SOURCE_SWAP_HEIGHT;
        return FAKE_STALE_RETRY_HEIGHT;
      }
      if (this.classList?.contains('mermaid-host-with-fallback')) {
        return FAKE_OUTER_HEIGHT;
      }
      return 0;
    });

    const oldSource = 'graph TD\n  Old[delayed retry] --> End[end]';
    const newSource = 'graph TD\n  New[delayed retry] --> End[end]';
    const r = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: oldSource },
    });

    await waitFor(() => {
      expect(r.container.querySelector('.mermaid-host-with-fallback')).not.toBeNull();
    });

    const wrapper = r.container.querySelector(
      '.mermaid-host-with-fallback',
    ) as HTMLElement;
    insertRenderedMermaidSvg(wrapper);
    await waitFor(() => {
      expect(innerHeightReads).toBe(1);
    });

    await r.rerender({ kind: 'mermaid', source: newSource });
    await waitFor(() => {
      expect(readMermaidRenderedHeight(newSource)).toBe(FAKE_SOURCE_SWAP_HEIGHT);
    });

    frame.flushAll();

    expect(readMermaidRenderedHeight(oldSource)).toBeUndefined();
    expect(readMermaidRenderedHeight(newSource)).toBe(FAKE_SOURCE_SWAP_HEIGHT);

    r.unmount();
  });
});

function drawn(label: string): RenderResult {
  return { svg: '<svg><text>' + label + '</text></svg>', diagramType: 'flowchart' };
}

describe('the currently mounted diagram', () => {
  it('settles with the replacement even while the old draw is pending', async () => {
    const mermaid = (await import('mermaid')).default;
    let finish!: (result: RenderResult) => void;
    const old = new Promise<RenderResult>((resolve) => { finish = resolve; });
    const draw = vi.spyOn(mermaid, 'render').mockReturnValueOnce(old).mockResolvedValue(drawn('new'));
    const view = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: 'graph LR;old-->delayed' },
    });
    await waitFor(() => expect(draw).toHaveBeenCalledTimes(1));
    const streamdown = view.component.streamdown;
    await view.rerender({ source: 'graph LR;new-->current' });
    const label = () => view.container.querySelector('[data-mermaid-svg] text')?.textContent;
    await waitFor(() => expect(label()).toBe('new'));
    expect(streamdown.pendingAsyncCount).toBe(0);
    finish(drawn('old'));
    await old;
    await tick();
    expect(label()).toBe('new');
  });

  it('releases an unfinished draw on unmount and ignores a late failure', async () => {
    const mermaid = (await import('mermaid')).default;
    let fail!: (reason: Error) => void;
    const late = new Promise<RenderResult>((_, reject) => { fail = reject; });
    const draw = vi.spyOn(mermaid, 'render').mockReturnValueOnce(late);
    const warn = vi.spyOn(console, 'warn');
    const view = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: 'graph LR;gone-->lost' },
    });
    await waitFor(() => expect(draw).toHaveBeenCalledTimes(1));
    const streamdown = view.component.streamdown;
    expect(streamdown.pendingAsyncCount).toBe(1);
    view.unmount();
    expect(streamdown.pendingAsyncCount).toBe(0);
    const error = new Error('discarded draw');
    fail(error);
    await expect(late).rejects.toBe(error);
    await tick();
    expect(warn).not.toHaveBeenCalledWith('Mermaid rendering error:', error);
  });
});
