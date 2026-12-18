import { render, waitFor } from '@testing-library/svelte';
import { waitFor as waitForFrame } from '../../../test/helpers/browserFrames';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import ChatMarkdown from './ChatMarkdown.svelte';
import { installPanXFade } from '../../utils/panXFade';

// Real-Chromium geometry for blocks that can be wider than their column.
// The contract is "pan inside the block's own box, never clip, and change
// nothing for a block that fits", which happy-dom's zero geometry cannot
// prove. The fade is a mask whose two factors utils/panXFade.ts writes from
// the box's scroll position: 0 while nothing overflows, 1 (the full 1.5rem)
// on each side that has content left to reveal.

const COLUMN_PX = 320;

const WIDE_TABLE = [
  '| Name | Description | Severity | Recommendation | Owner |',
  '| --- | --- | --- | --- | --- |',
  '| alpha | Something fairly long here | High | Do the thing | randy |',
  '| beta | short | Low | Nothing | x |',
].join('\n');

const NARROW_TABLE = ['| A | B |', '| --- | --- |', '| 1 | 2 |'].join('\n');

const LONG_LINE =
  'const veryLongVariableName = someFunction(argumentOne, argumentTwo, argumentThree, argumentFour);';

function mount(source: string) {
  const column = document.createElement('div');
  column.style.width = `${COLUMN_PX}px`;
  column.className = 'markdown-body';
  document.body.appendChild(column);
  const view = render(ChatMarkdown, {
    target: column,
    props: { source, pathRefs: [] },
  });
  return { column, view };
}

function fadeWidths(el: Element): { start: string; end: string } {
  const cs = getComputedStyle(el.parentElement ?? el);
  return {
    start: cs.getPropertyValue('--pan-x-fade-start').trim(),
    end: cs.getPropertyValue('--pan-x-fade-end').trim(),
  };
}

let releaseFade: () => void = () => {};
beforeAll(() => {
  releaseFade = installPanXFade();
});
afterAll(() => releaseFade());

beforeEach(() => {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none', 'keyword']);
  document.body.innerHTML = '';
});

describe('wide markdown tables', () => {
  it('pans inside the wrapper instead of overflowing the column', async () => {
    const { column } = mount(WIDE_TABLE);
    const wrapper = await waitFor(() => {
      const found = column.querySelector<HTMLElement>('[data-streamdown-table]');
      expect(found).not.toBeNull();
      return found!;
    });
    const table = wrapper.querySelector('table')!;

    expect(getComputedStyle(wrapper).overflowX).toBe('auto');
    expect(wrapper.getBoundingClientRect().width).toBeLessThanOrEqual(COLUMN_PX);
    expect(table.getBoundingClientRect().width).toBeGreaterThan(COLUMN_PX);
    expect(wrapper.scrollWidth).toBeGreaterThan(wrapper.clientWidth);

    // Fade at the far edge only while resting at the start ...
    await waitFor(() => expect(fadeWidths(wrapper)).toEqual({ start: '0', end: '1' }));
    expect(wrapper.hasAttribute('data-pan-x-fade')).toBe(true);
    expect(getComputedStyle(wrapper).maskImage).toBe('none');
    expect(getComputedStyle(wrapper).overscrollBehaviorX).toBe('contain');
    const frame = wrapper.parentElement!;
    expect(frame.classList.contains('pan-x-frame')).toBe(true);
    expect(frame.hasAttribute('data-pan-x-fade-start')).toBe(false);
    expect(frame.hasAttribute('data-pan-x-fade-end')).toBe(true);
    expect(getComputedStyle(frame, '::after').backgroundImage).toContain('linear-gradient');
    expect(getComputedStyle(frame, '::after').width).toBe('24px');
    expect(getComputedStyle(frame, '::before').content).toBe('none');
    // ... at both edges mid-pan ...
    wrapper.scrollLeft = (wrapper.scrollWidth - wrapper.clientWidth) / 2;
    await waitFor(() => expect(fadeWidths(wrapper)).toEqual({ start: '1', end: '1' }));
    expect(frame.hasAttribute('data-pan-x-fade-start')).toBe(true);
    expect(frame.hasAttribute('data-pan-x-fade-end')).toBe(true);
    expect(getComputedStyle(frame, '::before').backgroundImage).toContain('linear-gradient');
    expect(getComputedStyle(frame, '::after').backgroundImage).toContain('linear-gradient');
    // ... and at the near edge only once scrolled to the end.
    wrapper.scrollLeft = wrapper.scrollWidth;
    await waitFor(() => expect(fadeWidths(wrapper)).toEqual({ start: '1', end: '0' }));
    expect(wrapper.hasAttribute('data-pan-x-fade')).toBe(true);
    expect(frame.hasAttribute('data-pan-x-fade-start')).toBe(true);
    expect(frame.hasAttribute('data-pan-x-fade-end')).toBe(false);
    expect(getComputedStyle(frame, '::after').content).toBe('none');
  });

  it('leaves a table that fits without a scroller, mask, or overscroll containment', async () => {
    const { column } = mount(NARROW_TABLE);
    const wrapper = await waitFor(() => {
      const found = column.querySelector<HTMLElement>('[data-streamdown-table]');
      expect(found).not.toBeNull();
      return found!;
    });
    expect(wrapper.scrollWidth).toBe(wrapper.clientWidth);
    expect(fadeWidths(wrapper)).toEqual({ start: '0', end: '0' });
    expect(wrapper.hasAttribute('data-pan-x-fade')).toBe(false);
    expect(getComputedStyle(wrapper).maskImage).toBe('none');
    expect(getComputedStyle(wrapper).overscrollBehaviorX).toBe('auto');
  });
});

describe('fenced code line wrapping', () => {
  it('wraps by default and pans once the block is unwrapped', async () => {
    const { column } = mount('```\n' + LONG_LINE + '\n```');
    // A language-less fence settles synchronously into static HTML.
    const button = await waitFor(() => {
      const found = column.querySelector<HTMLButtonElement>('button[data-static-code-wrap]');
      expect(found).not.toBeNull();
      return found!;
    });
    const pre = column.querySelector<HTMLElement>('.streamdown-code-host pre')!;
    expect(getComputedStyle(pre).whiteSpace).toBe('pre-wrap');
    expect(pre.scrollWidth).toBe(pre.clientWidth);
    expect(pre.getBoundingClientRect().height).toBeGreaterThan(
      parseFloat(getComputedStyle(pre).lineHeight) * 1.5,
    );

    button.click();

    await waitFor(() => expect(getComputedStyle(pre).whiteSpace).toBe('pre'));
    expect(getComputedStyle(pre).overflowX).toBe('auto');
    expect(pre.scrollWidth).toBeGreaterThan(pre.clientWidth);
    expect(pre.getBoundingClientRect().width).toBeLessThanOrEqual(COLUMN_PX);
    // A MutationObserver can resume the test inside the resize delivery
    // that shows the fade. Check it on a frame before clicking again.
    await waitForFrame(() => fadeWidths(pre).end === '1', 'the unwrapped line to show its end fade');
    expect(fadeWidths(pre)).toEqual({ start: '0', end: '1' });
    expect(pre.hasAttribute('data-pan-x-fade')).toBe(true);
    expect(getComputedStyle(pre).maskImage).toBe('none');
    const codeFrame = pre.parentElement!;
    expect(codeFrame.classList.contains('pan-x-frame')).toBe(true);
    expect(codeFrame.hasAttribute('data-pan-x-fade-end')).toBe(true);
    expect(getComputedStyle(codeFrame, '::after').backgroundImage).toContain('linear-gradient');

    button.click();
    await waitFor(() => expect(getComputedStyle(pre).whiteSpace).toBe('pre-wrap'));
    expect(pre.scrollWidth).toBe(pre.clientWidth);
    await waitFor(() => expect(fadeWidths(pre)).toEqual({ start: '0', end: '0' }));
    expect(pre.hasAttribute('data-pan-x-fade')).toBe(false);
    expect(codeFrame.hasAttribute('data-pan-x-fade-start')).toBe(false);
    expect(codeFrame.hasAttribute('data-pan-x-fade-end')).toBe(false);
    expect(getComputedStyle(pre).maskImage).toBe('none');
  });
});
