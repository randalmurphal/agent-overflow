import { afterEach, describe, expect, it } from 'vitest';
import { flushSync, tick } from 'svelte';
import { cleanup, render } from '@testing-library/svelte';
import '../../../app.css';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import { makeItem } from '../../../test/helpers/chat';
import { computedSlideOffsetPx } from '../../utils/tailSlide';
import CommandOutput from './CommandOutput.svelte';
import GenericToolCallRow from './GenericToolCallRow.svelte';
import TailClampedText from './TailClampedText.svelte';

const hosts: HTMLElement[] = [];

afterEach(() => {
  cleanup();
  for (const host of hosts.splice(0)) host.remove();
});

function createHost(widthPx = 560): HTMLElement {
  const host = document.createElement('div');
  host.style.cssText = `width:${widthPx}px;`;
  document.body.appendChild(host);
  hosts.push(host);
  return host;
}

describe('streaming graphics surface contracts', () => {
  it('keeps overlay-scroll-surface scrollbar-free without will-change: scroll-position, while pane-scroll-surface keeps it', () => {
    const host = createHost();
    const nested = document.createElement('div');
    nested.className = 'overlay-scroll-surface overflow-y-auto';
    const pane = document.createElement('div');
    pane.className = 'pane-scroll-surface overflow-y-auto';
    host.append(nested, pane);

    const nestedStyle = getComputedStyle(nested);
    const paneStyle = getComputedStyle(pane);

    expect(nestedStyle.scrollbarWidth).toBe('none');
    expect(nestedStyle.willChange).toBe('auto');

    expect(paneStyle.scrollbarWidth).toBe('none');
    expect(paneStyle.willChange).toBe('scroll-position');
  });

  it('clips tool-call rows via overflow: clip without establishing a scroll container', async () => {
    const host = createHost(480);
    const runningTool = makeItem({
      id: 'tool-clip-1',
      kind: 'tool_call',
      status: 'running',
      summary: 'Read src/example.ts',
      meta: JSON.stringify({ toolName: 'Read', input: { file_path: 'src/example.ts' } }),
    });
    const runningCommand = makeItem({
      id: 'cmd-clip-1',
      kind: 'command_output',
      status: 'running',
      summary: 'pnpm test',
      meta: JSON.stringify({ command: 'pnpm test', exitCode: 0, lineCount: 1, preview: '' }),
    });

    render(GenericToolCallRow, { target: host, props: { item: runningTool } });
    render(CommandOutput, { target: host, props: { item: runningCommand } });
    await tick();
    await raf();

    const rows = [
      host.querySelector<HTMLElement>('[data-testid="tool-call-card"]'),
      host.querySelector<HTMLElement>('[data-testid="command-output-row"]'),
    ];
    for (const row of rows) {
      expect(row).not.toBeNull();
      const style = getComputedStyle(row!);
      expect(style.overflowX).toBe('clip');
      expect(style.overflowY).toBe('clip');

      // Append an artificially oversized child and verify the card refuses
      // programmatic scrolling (not a scroll container).
      const probe = document.createElement('div');
      probe.style.cssText = 'width: 1200px; height: 600px;';
      row!.appendChild(probe);
      row!.scrollLeft = 100;
      row!.scrollTop = 100;
      expect(row!.scrollLeft).toBe(0);
      expect(row!.scrollTop).toBe(0);
      probe.remove();
    }
  });

  it('slides TailClampedText with relative top and overflow: clip, never a GPU transform layer', async () => {
    const host = createHost(400);
    host.style.display = 'flex';
    host.style.alignItems = 'flex-start';

    const seed = Array.from({ length: 5 }, (_, i) => `clamped line ${i}`).join('\n');
    const view = render(TailClampedText, {
      target: host,
      props: { text: seed, expanded: false, testId: 'tail-body' },
    });
    await tick();
    await raf();
    await raf(); // calibrate ResizeObserver baseline

    const body = host.querySelector<HTMLElement>('[data-testid="tail-body"]')!;
    const inner = body.firstElementChild as HTMLElement;

    expect(getComputedStyle(body).overflowX).toBe('clip');
    expect(getComputedStyle(body).overflowY).toBe('clip');
    expect(getComputedStyle(inner).position).toBe('relative');

    await view.rerender({ text: `${seed}\nclamped line 5`, expanded: false });
    flushSync();

    let sawSlide = false;
    await waitFor(() => {
      const style = getComputedStyle(inner);
      const offset = computedSlideOffsetPx(style.top);
      expect(style.transform).toBe('none');
      expect(style.willChange).toBe('auto');
      if (offset > 2) sawSlide = true;
      return sawSlide && offset === 0;
    }, 'TailClampedText slid via top and settled without transform');
    expect(sawSlide).toBe(true);

    // Expanding drops the clip and relative positioning cleanly.
    await view.rerender({ text: `${seed}\nclamped line 5`, expanded: true });
    await tick();
    await raf();
    expect(getComputedStyle(body).overflowX).toBe('visible');
    expect(getComputedStyle(body).overflowY).toBe('visible');
    expect(getComputedStyle(inner).position).toBe('static');
    expect(getComputedStyle(inner).transform).toBe('none');
  });
});
