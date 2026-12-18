import { afterEach, describe, expect, it, vi } from 'vitest';
import { tick } from 'svelte';
import type { RenderResult } from 'mermaid';
import { render, waitFor } from '@testing-library/svelte';
import { writeMermaidRenderedHeight } from './markdown/renderedHeightCache';
import StreamdownHostSourceSwapHarness from './StreamdownHostSourceSwapHarness.svelte';

afterEach(() => {
  vi.restoreAllMocks();
});

function drawn(label: string): RenderResult {
  return { svg: '<svg><text>' + label + '</text></svg>', diagramType: 'flowchart' };
}

describe('the currently mounted diagram', () => {
  it('settles with the replacement even while the old draw is pending', async () => {
    const mermaid = (await import('mermaid')).default;
    let finish!: (result: RenderResult) => void;
    const old = new Promise<RenderResult>((resolve) => { finish = resolve; });
    const draw = vi.spyOn(mermaid, 'render').mockResolvedValueOnce(drawn('new')).mockReturnValueOnce(old);
    const current = 'graph LR;new-->current';
    const warm = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: current },
    });
    await waitFor(() => expect(warm.container.querySelector('[data-mermaid-svg] text')?.textContent).toBe('new'));
    warm.unmount();
    const view = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: 'graph LR;old-->delayed' },
    });
    await waitFor(() => expect(draw).toHaveBeenCalledTimes(2));
    const streamdown = view.component.streamdown;
    expect(view.container.querySelector('.mermaid-source-fallback')?.textContent).toBe('graph LR;old-->delayed');
    await view.rerender({ source: current });
    const label = () => view.container.querySelector('[data-mermaid-svg] text')?.textContent;
    expect(label()).toBe('new');
    expect(draw).toHaveBeenCalledTimes(2);
    expect(streamdown.pendingAsyncCount).toBe(0);
    finish(drawn('old'));
    await old;
    await tick();
    expect(label()).toBe('new');
  });

  it('shows the corrected source while its first drawing is pending', async () => {
    const mermaid = (await import('mermaid')).default;
    const error = new Error('bad diagram');
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    let finish!: (result: RenderResult) => void;
    const fixed = new Promise<RenderResult>((resolve) => { finish = resolve; });
    vi.spyOn(mermaid, 'render').mockRejectedValueOnce(error).mockReturnValueOnce(fixed);
    const view = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: 'graph LR;bad-->' },
    });
    await waitFor(() => expect(view.container.querySelector('[data-render-failed]')).not.toBeNull());
    expect(warn).toHaveBeenCalledWith('Mermaid rendering error:', error);
    const source = 'graph LR;good-->now';
    await view.rerender({ source });
    try {
      expect(view.container.querySelector('[data-render-failed]')).toBeNull();
      expect(view.container.querySelector('pre')?.textContent).toBe(source);
    } finally {
      finish(drawn('fixed'));
    }
    await waitFor(() => expect(view.container.querySelector('[data-mermaid-svg] text')?.textContent).toBe('fixed'));
    expect(view.container.querySelector('pre')).toBeNull();
    expect(view.component.streamdown.pendingAsyncCount).toBe(0);
  });

  it('shares an in-flight drawing and gives each mounted copy its own SVG references', async () => {
    const mermaid = (await import('mermaid')).default;
    const draw = vi.spyOn(mermaid, 'render').mockImplementation(async (id) => ({
      diagramType: 'flowchart',
      svg: `<svg id="${id}"><path id="${id}-edge" /></svg>`,
    }));
    const mount = () => render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: 'graph TD;same-->diagram' },
    });
    const first = mount();
    const second = mount();
    await waitFor(() => expect(second.component.streamdown.pendingAsyncCount).toBe(0));
    expect(draw).toHaveBeenCalledOnce();
    const ids = [first, second].map(view => {
      const target = view.container.querySelector('[data-mermaid-svg]')!;
      expect(target.querySelector('path')?.id).toBe(target.id + '-edge');
      return target.id;
    });
    expect(ids[0]).not.toBe(ids[1]);
  });

  it('does no layout for a diagram that left the window while another was drawing', async () => {
    const mermaid = (await import('mermaid')).default;
    let finish!: (result: RenderResult) => void;
    const pending = new Promise<RenderResult>((resolve) => { finish = resolve; });
    const draw = vi.spyOn(mermaid, 'render').mockReturnValueOnce(pending).mockResolvedValue(drawn('last'));
    const first = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: 'graph LR;first-->started' },
    });
    await waitFor(() => expect(draw).toHaveBeenCalledOnce());
    const view = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source: 'graph LR;short-->lived' },
    });
    await tick();
    await view.rerender({ source: 'graph LR;last-->shown' });
    finish(drawn('first'));
    await waitFor(() => expect(first.container.querySelector('[data-mermaid-svg] text')?.textContent).toBe('first'));
    await waitFor(() => expect(view.container.querySelector('[data-mermaid-svg] text')?.textContent).toBe('last'));
    expect(draw.mock.calls.map(([, source]) => source)).toEqual([
      expect.stringContaining('first'), expect.stringContaining('last'),
    ]);
    expect(view.component.streamdown.pendingAsyncCount).toBe(0);
  });

  it('releases an unfinished draw on unmount and ignores a late failure', async () => {
    const mermaid = (await import('mermaid')).default;
    let fail!: (reason: Error) => void;
    const late = new Promise<RenderResult>((_, reject) => { fail = reject; });
    const draw = vi.spyOn(mermaid, 'render').mockReturnValueOnce(late);
    const warn = vi.spyOn(console, 'warn');
    const source = 'graph LR;gone-->lost';
    writeMermaidRenderedHeight(source, 233);
    const view = render(StreamdownHostSourceSwapHarness, {
      props: { kind: 'mermaid', source },
    });
    await waitFor(() => expect(draw).toHaveBeenCalledTimes(1));
    const streamdown = view.component.streamdown;
    const wrapper = view.container.querySelector<HTMLElement>('.mermaid')!;
    expect(wrapper.style.minHeight).toBe('233px');
    expect(wrapper.querySelector('pre')).toBeNull();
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
