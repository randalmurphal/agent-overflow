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
  return {
    start: el.style.getPropertyValue(PAN_X_FADE_START),
    end: el.style.getPropertyValue(PAN_X_FADE_END),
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

function wideTable(width: number): HTMLElement {
  const wrapper = document.createElement('div');
  wrapper.setAttribute('data-streamdown-table', 't');
  const table = document.createElement('table');
  table.style.width = `${width}px`;
  table.innerHTML = '<tbody><tr><td>cell</td></tr></tbody>';
  wrapper.appendChild(table);
  return wrapper;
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
    const wrapper = wideTable(COLUMN_PX * 3);
    host.appendChild(wrapper);
    observePanXIn([wrapper]);

    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });
    expect(getComputedStyle(wrapper).maskImage).toContain('linear-gradient');
    expect(getComputedStyle(wrapper).overscrollBehaviorX).toBe('contain');
    wrapper.scrollLeft = (wrapper.scrollWidth - wrapper.clientWidth) / 2;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '1', end: '1', attr: true });
    wrapper.scrollLeft = wrapper.scrollWidth;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '1', end: '', attr: true });
  });

  it('gives a block that fits no fade, and clears it when the block stops overflowing', async () => {
    const host = column();
    const narrow = wideTable(COLUMN_PX / 2);
    const wide = wideTable(COLUMN_PX * 2);
    host.append(narrow, wide);
    observePanXIn([host]);

    await expect.poll(() => fade(wide)).toEqual({ start: '', end: '1', attr: true });
    expect(getComputedStyle(wide).maskImage).toContain('linear-gradient');
    expect(getComputedStyle(wide).overscrollBehaviorX).toBe('contain');
    expect(fade(narrow)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(narrow).maskImage).toBe('none');
    expect(getComputedStyle(narrow).overscrollBehaviorX).toBe('auto');

    host.style.width = `${COLUMN_PX * 3}px`;
    await expect.poll(() => fade(wide)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(wide).maskImage).toBe('none');
    expect(getComputedStyle(wide).overscrollBehaviorX).toBe('auto');
  });

  it('follows content that grows inside an unchanged box', async () => {
    const host = column();
    const wrapper = wideTable(COLUMN_PX / 2);
    host.appendChild(wrapper);
    observePanX(wrapper);
    await frames();
    expect(fade(wrapper)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(wrapper).maskImage).toBe('none');

    wrapper.querySelector('table')!.style.width = `${COLUMN_PX * 2}px`;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });
    expect(getComputedStyle(wrapper).maskImage).toContain('linear-gradient');
  });

  it('re-reads a block whose overflow changed without resizing any observed box', async () => {
    const host = column();
    host.innerHTML = '<div class="streamdown-code-host" data-code-unwrapped><pre><code>short</code></pre></div>';
    const pre = host.querySelector('pre')!;
    observePanXIn([host]);
    await frames();
    expect(fade(pre)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(pre).maskImage).toBe('none');

    // A streamed line grows past the edge: one line before and after, so
    // neither the pre nor its inline code reports a resize.
    pre.querySelector('code')!.textContent = 'x'.repeat(400);
    await frames(3);
    expect(fade(pre)).toEqual({ start: '', end: '', attr: false });

    refreshPanX(pre);
    await expect.poll(() => fade(pre)).toEqual({ start: '', end: '1', attr: true });
    expect(getComputedStyle(pre).maskImage).toContain('linear-gradient');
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
    const wrapper = wideTable(COLUMN_PX * 3);
    host.appendChild(wrapper);
    observePanX(wrapper);
    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });

    wrapper.remove();
    await expect.poll(() => unobserve.mock.calls.some(([target]) => target === wrapper)).toBe(true);
    expect(unobserve.mock.calls.some(([target]) => target === wrapper.firstElementChild)).toBe(true);
  });

  it('stops observing a block removed before it was ever laid out', async () => {
    const unobserve = vi.spyOn(ResizeObserver.prototype, 'unobserve');
    const host = column();
    const wrapper = wideTable(COLUMN_PX * 3);
    host.appendChild(wrapper);
    observePanX(wrapper);
    wrapper.remove();

    await expect.poll(() => unobserve.mock.calls.some(([target]) => target === wrapper)).toBe(true);
  });

  it('writes nothing while panning across the middle of a block', async () => {
    const host = column();
    const wrapper = wideTable(COLUMN_PX * 6);
    host.appendChild(wrapper);
    observePanX(wrapper);
    const max = () => wrapper.scrollWidth - wrapper.clientWidth;
    wrapper.scrollLeft = max() * 0.3;
    await expect.poll(() => fade(wrapper)).toEqual({ start: '1', end: '1', attr: true });

    const writes = vi.spyOn(wrapper.style, 'setProperty');
    const setAttr = vi.spyOn(wrapper, 'setAttribute');
    const removeAttr = vi.spyOn(wrapper, 'removeAttribute');
    const toggleAttr = vi.spyOn(wrapper, 'toggleAttribute');
    for (const share of [0.4, 0.5, 0.6]) {
      wrapper.scrollLeft = max() * share;
      await frames(1);
    }
    expect(writes).not.toHaveBeenCalled();
    expect(setAttr).not.toHaveBeenCalled();
    expect(removeAttr).not.toHaveBeenCalled();
    expect(toggleAttr).not.toHaveBeenCalled();
  });

  it('clears what an attachment wrote when it is detached', async () => {
    const host = column();
    const wrapper = wideTable(COLUMN_PX * 3);
    host.appendChild(wrapper);
    const detach = panXFade(wrapper);
    await expect.poll(() => fade(wrapper)).toEqual({ start: '', end: '1', attr: true });

    detach();
    expect(fade(wrapper)).toEqual({ start: '', end: '', attr: false });
    expect(getComputedStyle(wrapper).maskImage).toBe('none');
    wrapper.scrollLeft = wrapper.scrollWidth;
    await frames();
    expect(fade(wrapper)).toEqual({ start: '', end: '', attr: false });
  });

  it('does nothing once the last install is released', async () => {
    const extra = installPanXFade();
    extra();
    extra();
    const host = column();
    const first = wideTable(COLUMN_PX * 3);
    host.appendChild(first);
    observePanX(first);
    await expect.poll(() => fade(first)).toEqual({ start: '', end: '1', attr: true });

    release();
    const second = wideTable(COLUMN_PX * 3);
    host.appendChild(second);
    observePanX(second);
    await frames();
    expect(fade(second)).toEqual({ start: '', end: '', attr: false });
  });
});
