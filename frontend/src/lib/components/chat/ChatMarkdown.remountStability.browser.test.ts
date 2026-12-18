import { render, waitFor } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { RenderResult } from 'mermaid';
import '../../../app.css';
import { raf } from '../../../test/helpers/browserFrames';
import {
  __resetRenderedHeightCachesForTest,
  readMathRenderedHeight,
  readMermaidRenderedHeight,
  writeMathRenderedHeight,
  writeMermaidRenderedHeight,
} from './markdown/renderedHeightCache';
import Host from './StreamdownHostSourceSwapHarness.svelte';

afterEach(() => {
  vi.restoreAllMocks();
  __resetRenderedHeightCachesForTest();
});

const examples = [
  {
    kind: 'math', inner: '[data-streamdown-block-math]', drawing: '.katex',
    first: 'x_{hidden}', next: '\\frac{1}{2}', read: readMathRenderedHeight, seed: writeMathRenderedHeight,
  },
  {
    kind: 'mermaid', inner: '[data-streamdown-mermaid]', drawing: '[data-mermaid-svg] svg',
    first: 'graph LR;hidden-->first', next: 'graph TD;second-->shown',
    read: readMermaidRenderedHeight, seed: writeMermaidRenderedHeight,
  },
] as const;

function surface() {
  const el = document.createElement('div');
  el.style.width = '480px';
  el.className = 'markdown-body';
  document.body.appendChild(el);
  return el;
}

for (const { kind, inner, drawing, first, next, read, seed } of examples) {
  describe(kind + ' block measurements', () => {
    it('keeps a hidden result unmeasured until shown and disconnects a replaced result', async () => {
      const target = surface();
      target.hidden = true;
      const view = render(Host, { target, props: { kind, source: first } });
      await waitFor(() => expect(target.querySelector(drawing)).not.toBeNull(), { timeout: 10_000 });
      await raf();
      await raf();
      expect(target.querySelector(inner)!.getBoundingClientRect().height).toBe(0);
      expect(read(first)).toBeUndefined();
      await view.rerender({ source: next });
      await waitFor(() => expect(view.component.streamdown.pendingAsyncCount).toBe(0));
      await raf();
      await raf();
      expect(read(next)).toBeUndefined();
      target.hidden = false;
      await waitFor(() => expect(read(next)).toBeGreaterThan(0));
      const box = target.querySelector(inner)!.getBoundingClientRect();
      expect(read(next)).toBeCloseTo(box.height, 0);
      expect(read(first)).toBeUndefined();
      expect(target.querySelector('[data-reading-anchor-reflow]')).not.toBeNull();
    });

    it('replaces a stale tall reservation with the result’s natural height', async () => {
      seed(first, 873);
      const target = surface();
      const view = render(Host, { target, props: { kind, source: first } });
      const wrapper = target.querySelector<HTMLElement>('.' + kind + '-host-with-fallback')!;
      expect(wrapper.querySelector('pre')).toBeNull();
      await waitFor(() => expect(target.querySelector(drawing)).not.toBeNull(), { timeout: 10_000 });
      await raf();
      await raf();
      const natural = target.querySelector(inner)!.getBoundingClientRect().height;
      expect(natural).toBeGreaterThan(0);
      expect(natural).toBeLessThan(700);
      expect(wrapper.getBoundingClientRect().height).toBeCloseTo(natural, 0);
      expect(read(first)).toBeCloseTo(natural, 0);
      view.unmount();
      const remount = surface();
      render(Host, { target: remount, props: { kind, source: first } });
      expect(remount.querySelector(drawing)).not.toBeNull();
      expect(remount.querySelector('pre')).toBeNull();
      expect(remount.querySelector(inner)!.getBoundingClientRect().height).toBeCloseTo(natural, 0);
    });
  });
}

it('keeps the drawn diagram while its replacement loads and measures each source once it arrives', async () => {
  const api = (await import('mermaid')).default;
  const old = 'graph LR;one-->old';
  const next = 'graph TD;two-->new';
  const target = surface();
  const view = render(Host, { target, props: { kind: 'mermaid', source: old } });
  await waitFor(() => expect(readMermaidRenderedHeight(old)).toBeGreaterThan(0), { timeout: 10_000 });
  const drawing = target.querySelector('[data-mermaid-svg] svg');
  expect(drawing).not.toBeNull();
  let finish!: (result: RenderResult) => void;
  const pending = new Promise<RenderResult>((resolve) => { finish = resolve; });
  const draw = vi.spyOn(api, 'render').mockReturnValueOnce(pending);
  await view.rerender({ source: next });
  await waitFor(() => expect(draw).toHaveBeenCalledOnce());
  await raf();
  await raf();
  expect(target.querySelector('[data-mermaid-svg] svg')).toBe(drawing);
  expect(readMermaidRenderedHeight(next)).toBeUndefined();
  finish({ svg: '<svg width="240" height="330"><text>new</text></svg>', diagramType: 'flowchart' });
  await waitFor(() => expect(readMermaidRenderedHeight(next)).toBeGreaterThan(0));
  const height = target.querySelector('[data-streamdown-mermaid]')!.getBoundingClientRect().height;
  expect(readMermaidRenderedHeight(next)).toBeCloseTo(height, 0);
  expect(readMermaidRenderedHeight(old)).not.toBe(readMermaidRenderedHeight(next));
});

it('measures a tall diagram after a collapsed column gains width', async () => {
  const target = surface();
  const source = 'flowchart TD; one --> two --> three --> four --> five';
  target.style.width = '0px';
  render(Host, { target, props: { kind: 'mermaid', source } });
  await waitFor(() => expect(target.querySelector('[data-mermaid-svg] svg')).not.toBeNull(), { timeout: 10_000 });
  await raf();
  await raf();
  const result = target.querySelector('[data-streamdown-mermaid]')!;
  const collapsed = result.getBoundingClientRect();
  expect(collapsed.width).toBe(0);
  const premature = readMermaidRenderedHeight(source);
  target.style.width = '480px';
  await raf();
  await raf();
  const opened = result.getBoundingClientRect().height;
  expect(opened).toBeGreaterThan(collapsed.height);
  expect(readMermaidRenderedHeight(source)).toBeCloseTo(opened, 0);
  expect(premature).toBeUndefined();
});
