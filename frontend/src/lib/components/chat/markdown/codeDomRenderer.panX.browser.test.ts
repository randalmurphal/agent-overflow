// A streamed line can widen an unwrapped code block's scroll range without
// resizing any box the pan-x fade observes, so the renderer that writes the
// line tells the fade to read the block again (utils/panXFade.ts).
import { afterEach, beforeEach, expect, it } from 'vitest';
import '../../../../app.css';
import {
  installPanXFade,
  observePanX,
  PAN_X_FADE_ATTR,
  PAN_X_FADE_END,
  PAN_X_FADE_START,
} from '../../../utils/panXFade';
import { CodeDomRenderer } from './codeDomRenderer';

let release: () => void = () => {};

beforeEach(() => {
  release = installPanXFade();
});

afterEach(() => {
  release();
  document.body.innerHTML = '';
});

function unwrappedCode(): { frame: HTMLElement; pre: HTMLElement; code: HTMLElement } {
  const body = document.body.appendChild(document.createElement('div'));
  body.className = 'markdown-body';
  body.style.width = '240px';
  const host = body.appendChild(document.createElement('div'));
  host.className = 'streamdown-code-host';
  host.setAttribute('data-code-unwrapped', '');
  const frame = host.appendChild(document.createElement('div'));
  frame.className = 'pan-x-frame pan-x-frame-code';
  const pre = frame.appendChild(document.createElement('pre'));
  const code = pre.appendChild(document.createElement('code'));
  return { frame, pre, code };
}

function fade(el: HTMLElement): { start: string; end: string; attr: boolean } {
  const frame = el.parentElement;
  return {
    start: frame?.style.getPropertyValue(PAN_X_FADE_START) ?? '',
    end: frame?.style.getPropertyValue(PAN_X_FADE_END) ?? '',
    attr: el.hasAttribute(PAN_X_FADE_ATTR),
  };
}

function frames(count = 3): Promise<void> {
  return new Promise((resolve) => {
    const step = (left: number) => (left === 0 ? resolve() : requestAnimationFrame(() => step(left - 1)));
    step(count);
  });
}

it('fades a code block once an appended line overflows it, and clears it when a replace fits again', async () => {
  const { frame, pre, code } = unwrappedCode();
  const renderer = new CodeDomRenderer('short');
  renderer.mount(code);
  observePanX(pre);
  await frames();
  expect(fade(pre)).toEqual({ start: '', end: '', attr: false });
  expect(getComputedStyle(pre).maskImage).toBe('none');
  expect(getComputedStyle(frame, '::after').content).toBe('none');

  renderer.append(` ${'wide '.repeat(80)}`);
  expect(pre.scrollWidth).toBeGreaterThan(pre.clientWidth);
  await expect.poll(() => fade(pre)).toEqual({ start: '', end: '1', attr: true });
  expect(getComputedStyle(pre).maskImage).toBe('none');
  expect(getComputedStyle(frame, '::after').backgroundImage).toContain('linear-gradient');
  expect(getComputedStyle(frame, '::after').width).toBe('24px');

  renderer.replace('short');
  expect(pre.scrollWidth).toBe(pre.clientWidth);
  await expect.poll(() => fade(pre)).toEqual({ start: '', end: '', attr: false });
  expect(getComputedStyle(pre).maskImage).toBe('none');
  expect(getComputedStyle(frame, '::after').content).toBe('none');
});
