import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import '../../app.css';
import {
  installPanXFade,
  observePanX,
  observePanXIn,
  panXFade,
  PAN_X_FADE_ATTR,
  PAN_X_FADE_END,
  PAN_X_FADE_START,
  refreshPanX,
} from './panXFade';

const COLUMN_PX = 240;

function frames(count = 2): Promise<void> {
  return new Promise((resolve) => {
    const step = (left: number) => (left === 0 ? resolve() : requestAnimationFrame(() => step(left - 1)));
    step(count);
  });
}

function fade(el: HTMLElement): { start: string; end: string; attr: boolean } {
  const frame = el.parentElement;
  return {
    start: frame?.style.getPropertyValue(PAN_X_FADE_START) ?? '',
    end: frame?.style.getPropertyValue(PAN_X_FADE_END) ?? '',
    attr: el.hasAttribute(PAN_X_FADE_ATTR),
  };
}

function column(): HTMLElement {
  const host = document.createElement('div');
  host.className = 'markdown-body';
  host.style.width = `${COLUMN_PX}px`;
  document.body.appendChild(host);
  return host;
}

function wideTable(width: number): { frame: HTMLElement; wrapper: HTMLElement } {
  const frame = document.createElement('div');
  frame.className = 'pan-x-frame';
  const wrapper = document.createElement('div');
  wrapper.setAttribute('data-streamdown-table', 't');
  const table = document.createElement('table');
  table.style.width = `${width}px`;
  table.innerHTML = '<tbody><tr><td>cell</td></tr></tbody>';
  wrapper.appendChild(table);
  frame.appendChild(wrapper);
  return { frame, wrapper };
}

let release: () => void = () => {};

beforeEach(() => {
  document.body.innerHTML = '';
  release = installPanXFade();
});

afterEach(() => {
  release();
  vi.restoreAllMocks();
});

/** A `.pan-x` box `width` CSS px wide holding content `overflow` px wider,
 * under `zoom` (how Chromium applies page zoom). */
function zoomedBox(zoom: string, width: number, overflow: number): HTMLElement {
  const host = document.body.appendChild(document.createElement('div'));
  host.className = 'pan-x-frame';
  host.style.zoom = zoom;
  const box = host.appendChild(document.createElement('div'));
  box.className = 'pan-x';
  box.style.width = `${width}px`;
  const content = box.appendChild(document.createElement('div'));
  content.style.cssText = `width: ${width + overflow}px; height: 10px`;
  return box;
}

describe('pan-x fade under page zoom', () => {
  // Chromium reports a fractional scrollLeft against integer scrollWidth and
  // clientWidth: panned to the end it stops short of (or past) the integer
  // range, and a fraction of a pixel of overflow reads as a 1px range.
  it.each([
    ['1.1', 13.7],
    ['1.25', 13.7],
    ['1.25', 250.45],
  ])('clears the end fade at the end of the range at zoom %s (overflow %spx)', async (zoom, overflow) => {
    const box = zoomedBox(zoom, 150, overflow);
    observePanX(box);
    await expect.poll(() => fade(box)).toEqual({ start: '', end: '1', attr: true });
    box.scrollLeft = box.scrollWidth;
    await expect.poll(() => fade(box)).toEqual({ start: '1', end: '', attr: true });
  });

  it.each([
    ['1', 0.3],
    ['1.5', 0.5],
  ])('gives a box overflowing by a fraction of a pixel no fade at zoom %s', async (zoom, overflow) => {
    const box = zoomedBox(zoom, 157.3, overflow);
    observePanX(box);
    expect(box.scrollWidth - box.clientWidth, 'the engine reports a 1px range').toBe(1);
    await frames();
    expect(fade(box)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(box).maskImage).toBe('none');
  });
});

describe('pan-x fade', () => {
  it('fades an inserted block that overflows and follows its scroll', async () => {
    const host = column();
    const { frame, wrapper } = wideTable(COLUMN_PX * 3);
    host.appendChild(frame);
    observePanXIn([frame]);

    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });
    // Dead scroller writes are dropped: custom properties live only on .pan-x-frame.
    expect(wrapper.style.getPropertyValue(PAN_X_FADE_START)).toBe('');
    expect(wrapper.style.getPropertyValue(PAN_X_FADE_END)).toBe('');
    expect(getComputedStyle(wrapper).maskImage).toBe('none');
    expect(getComputedStyle(frame, '::after').backgroundImage).toContain('linear-gradient');
    expect(getComputedStyle(frame, '::after').width).toBe('24px');
    expect(getComputedStyle(wrapper).overscrollBehaviorX).toBe('contain');
    wrapper.scrollLeft = (wrapper.scrollWidth - wrapper.clientWidth) / 2;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '1', end: '1', attr: true });
    expect(getComputedStyle(frame, '::before').width).toBe('24px');
    expect(getComputedStyle(frame, '::after').width).toBe('24px');
    wrapper.scrollLeft = wrapper.scrollWidth;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '1', end: '', attr: true });
    expect(getComputedStyle(frame, '::before').width).toBe('24px');
    expect(getComputedStyle(frame, '::after').content).toBe('none');
  });

  it('gives a block that fits no fade, and clears it when the block stops overflowing', async () => {
    const host = column();
    const { frame: narrowFrame, wrapper: narrow } = wideTable(COLUMN_PX / 2);
    const { frame: wideFrame, wrapper: wide } = wideTable(COLUMN_PX * 2);
    host.append(narrowFrame, wideFrame);
    observePanXIn([host]);

    await expect.poll(() => fade(wide)).toEqual({ start: '', end: '1', attr: true });
    expect(getComputedStyle(wide).maskImage).toBe('none');
    expect(getComputedStyle(wideFrame, '::after').backgroundImage).toContain('linear-gradient');
    expect(getComputedStyle(wide).overscrollBehaviorX).toBe('contain');
    expect(fade(narrow)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(narrow).maskImage).toBe('none');
    expect(getComputedStyle(narrowFrame, '::after').content).toBe('none');
    expect(getComputedStyle(narrow).overscrollBehaviorX).toBe('auto');

    host.style.width = `${COLUMN_PX * 3}px`;
    await expect.poll(() => fade(wide)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(wide).maskImage).toBe('none');
    expect(getComputedStyle(wideFrame, '::after').content).toBe('none');
    expect(getComputedStyle(wide).overscrollBehaviorX).toBe('auto');
  });

  it('follows content that grows inside an unchanged box', async () => {
    const host = column();
    const { frame, wrapper } = wideTable(COLUMN_PX / 2);
    host.appendChild(frame);
    observePanX(wrapper);
    await frames();
    expect(fade(wrapper)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(frame, '::after').content).toBe('none');

    wrapper.querySelector('table')!.style.width = `${COLUMN_PX * 2}px`;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });
    expect(getComputedStyle(wrapper).maskImage).toBe('none');
    expect(getComputedStyle(frame, '::after').backgroundImage).toContain('linear-gradient');
  });

  it('re-reads a block whose overflow changed without resizing any observed box', async () => {
    const host = column();
    host.innerHTML = '<div class="streamdown-code-host" data-code-unwrapped><div class="pan-x-frame pan-x-frame-code"><pre><code>short</code></pre></div></div>';
    const frame = host.querySelector<HTMLElement>('.pan-x-frame')!;
    const pre = host.querySelector('pre')!;
    observePanXIn([host]);
    await frames();
    expect(fade(pre)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(frame, '::after').content).toBe('none');

    // A streamed line grows past the edge: one line before and after, so
    // neither the pre nor its inline code reports a resize.
    pre.querySelector('code')!.textContent = 'x'.repeat(400);
    await frames(3);
    expect(fade(pre)).toEqual({ start: '', end: '', attr: false });

    refreshPanX(pre);
    await expect.poll(() => fade(pre)).toEqual({ start: '', end: '1', attr: true });
    expect(getComputedStyle(pre).maskImage).toBe('none');
    expect(getComputedStyle(frame, '::after').backgroundImage).toContain('linear-gradient');
  });

  it('leaves wrapped code alone when its streamed lines are refreshed', async () => {
    const host = column();
    host.innerHTML = '<div class="streamdown-code-host"><pre><code>short</code></pre></div>';
    const pre = host.querySelector('pre')!;
    observePanXIn([host]);
    await frames();
    const unobserve = vi.spyOn(ResizeObserver.prototype, 'unobserve');
    const observe = vi.spyOn(ResizeObserver.prototype, 'observe');
    refreshPanX(pre);
    expect(unobserve).not.toHaveBeenCalled();
    expect(observe).not.toHaveBeenCalled();
  });

  it('stops observing a block once it leaves the document', async () => {
    const unobserve = vi.spyOn(ResizeObserver.prototype, 'unobserve');
    const host = column();
    const { frame, wrapper } = wideTable(COLUMN_PX * 3);
    host.appendChild(frame);
    observePanX(wrapper);
    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });

    frame.remove();
    await expect.poll(() => unobserve.mock.calls.some(([target]) => target === wrapper)).toBe(true);
    expect(unobserve.mock.calls.some(([target]) => target === wrapper.firstElementChild)).toBe(true);
  });

  it('stops observing a block removed before it was ever laid out', async () => {
    const unobserve = vi.spyOn(ResizeObserver.prototype, 'unobserve');
    const host = column();
    const { frame, wrapper } = wideTable(COLUMN_PX * 3);
    host.appendChild(frame);
    observePanX(wrapper);
    frame.remove();

    await expect.poll(() => unobserve.mock.calls.some(([target]) => target === wrapper)).toBe(true);
  });

  it('writes nothing while panning across the middle of a block', async () => {
    const host = column();
    const { frame, wrapper } = wideTable(COLUMN_PX * 6);
    host.appendChild(frame);
    observePanX(wrapper);
    const max = () => wrapper.scrollWidth - wrapper.clientWidth;
    wrapper.scrollLeft = max() * 0.3;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '1', end: '1', attr: true });

    const writes = vi.spyOn(frame.style, 'setProperty');
    const scrollerWrites = vi.spyOn(wrapper.style, 'setProperty');
    const setAttr = vi.spyOn(wrapper, 'setAttribute');
    const removeAttr = vi.spyOn(wrapper, 'removeAttribute');
    const toggleAttr = vi.spyOn(wrapper, 'toggleAttribute');
    for (const share of [0.4, 0.5, 0.6]) {
      wrapper.scrollLeft = max() * share;
      await frames(1);
    }
    expect(writes).not.toHaveBeenCalled();
    expect(scrollerWrites).not.toHaveBeenCalled();
    expect(setAttr).not.toHaveBeenCalled();
    expect(removeAttr).not.toHaveBeenCalled();
    expect(toggleAttr).not.toHaveBeenCalled();
  });

  it('matches the nearest surface ground (--pan-x-fade-bg) on bg-surface-1 hosts and insets only bordered code blocks', async () => {
    const surface0Host = column();
    surface0Host.classList.add('bg-surface-0');
    const surface1Host = column();
    surface1Host.classList.add('bg-surface-1');

    const { frame: f0, wrapper: w0 } = wideTable(COLUMN_PX * 3);
    const { frame: f1, wrapper: w1 } = wideTable(COLUMN_PX * 3);
    surface0Host.appendChild(f0);
    surface1Host.appendChild(f1);

    // Bordered code block and borderless numbered code block inside bg-surface-1.
    const borderedCode = document.createElement('div');
    borderedCode.className = 'streamdown-code-host';
    borderedCode.setAttribute('data-code-unwrapped', '');
    borderedCode.innerHTML = `<div class="pan-x-frame pan-x-frame-code"><pre><code>${'x'.repeat(200)}</code></pre></div>`;
    surface1Host.appendChild(borderedCode);

    const numberedCode = document.createElement('div');
    numberedCode.className = 'streamdown-code-host';
    numberedCode.setAttribute('data-code-unwrapped', '');
    numberedCode.innerHTML = `<div class="md-code-numbered"><div class="md-code-line-numbers">1</div><div class="pan-x-frame pan-x-frame-code"><pre><code>${'y'.repeat(200)}</code></pre></div></div>`;
    surface1Host.appendChild(numberedCode);

    observePanXIn([surface0Host, surface1Host]);
    await expect.poll(() => fade(w0).end).toBe('1');
    await expect.poll(() => fade(w1).end).toBe('1');
    const borderedFrame = borderedCode.querySelector<HTMLElement>('.pan-x-frame-code')!;
    const numberedFrame = numberedCode.querySelector<HTMLElement>('.pan-x-frame-code')!;
    await expect.poll(() => borderedFrame.hasAttribute('data-pan-x-fade-end')).toBe(true);
    await expect.poll(() => numberedFrame.hasAttribute('data-pan-x-fade-end')).toBe(true);

    const bg0 = getComputedStyle(surface0Host).backgroundColor;
    const bg1 = getComputedStyle(surface1Host).backgroundColor;
    expect(bg0).not.toBe(bg1);
    expect(getComputedStyle(f0, '::after').backgroundImage).toContain(bg0);
    expect(getComputedStyle(f1, '::after').backgroundImage).toContain(bg1);

    // Code blocks inside bg-surface-1 still fade into --code-block and inset
    // 1px only when the pre carries its 1px border (0px on numbered excerpts).
    const codeProbe = document.createElement('div');
    codeProbe.style.backgroundColor = 'var(--code-block)';
    document.body.appendChild(codeProbe);
    const codeBg = getComputedStyle(codeProbe).backgroundColor;
    expect(getComputedStyle(borderedFrame, '::after').backgroundImage).toContain(codeBg);
    expect(getComputedStyle(borderedFrame, '::after').top).toBe('1px');
    expect(getComputedStyle(borderedFrame, '::after').right).toBe('1px');
    expect(getComputedStyle(numberedFrame, '::after').top).toBe('0px');
    expect(getComputedStyle(numberedFrame, '::after').right).toBe('0px');
  });

  it('clears what an attachment wrote when it is detached', async () => {
    const host = column();
    const { frame, wrapper } = wideTable(COLUMN_PX * 3);
    host.appendChild(frame);
    const detach = panXFade(wrapper);
    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });

    detach();
    expect(fade(wrapper)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(wrapper).maskImage).toBe('none');
    expect(getComputedStyle(frame, '::after').content).toBe('none');
    wrapper.scrollLeft = wrapper.scrollWidth;
    await frames();
    expect(fade(wrapper)).toEqual({ start: '', end: '', attr: false });
  });

  it('does nothing once the last install is released', async () => {
    const extra = installPanXFade();
    extra();
    extra();
    const host = column();
    const { frame: firstFrame, wrapper: first } = wideTable(COLUMN_PX * 3);
    host.appendChild(firstFrame);
    observePanX(first);
    await expect.poll(() => fade(first)).toEqual({ start: '', end: '1', attr: true });

    release();
    const { frame: secondFrame, wrapper: second } = wideTable(COLUMN_PX * 3);
    host.appendChild(secondFrame);
    observePanX(second);
    await frames();
    expect(fade(second)).toEqual({ start: '', end: '', attr: false });
  });
});
