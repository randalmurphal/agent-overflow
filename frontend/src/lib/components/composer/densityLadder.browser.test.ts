// measureDensity against real layout: what each rung's own box allows.
import { expect, it } from 'vitest';
import { measureDensity } from './densityLadder';

const RUNGS = ['roomy', 'mid', 'dense'] as const;

it('checks a roomier rung against that rung\'s own end padding', () => {
  const style = document.createElement('style');
  style.textContent = `
    [data-ladder-probe] { display: flex; box-sizing: border-box; width: 200px; padding-inline: 12px; }
    [data-ladder-probe][data-density='dense'] { padding-inline: 6px; }
    [data-ladder-probe] > span { flex: none; width: 179px; height: 10px; }
  `;
  const el = document.createElement('div');
  el.dataset.ladderProbe = '';
  el.dataset.density = 'dense';
  el.append(document.createElement('span'));
  document.head.append(style);
  document.body.append(el);
  try {
    // The child fits the dense rung's 188px. In the roomier rungs' 176px it
    // ends 3px into the end padding, which scrollWidth does not report.
    expect(el.scrollWidth).toBe(el.clientWidth);
    expect(measureDensity(el, RUNGS)).toBe('dense');
    expect(el).toHaveAttribute('data-density', 'dense');
  } finally {
    el.remove();
    style.remove();
  }
});

function mountProbe(css: string, build: (el: HTMLElement) => void): { el: HTMLElement; dispose: () => void } {
  const style = document.createElement('style');
  style.textContent = `
    [data-ladder-probe] { display: flex; box-sizing: border-box; width: 200px; padding-inline: 12px; }
    [data-ladder-probe][data-density='dense'] { padding-inline: 6px; }
    ${css}
  `;
  const el = document.createElement('div');
  el.dataset.ladderProbe = '';
  build(el);
  document.head.append(style);
  document.body.append(el);
  return { el, dispose: () => { el.remove(); style.remove(); } };
}

function span(className = ''): HTMLSpanElement {
  const child = document.createElement('span');
  child.className = className;
  return child;
}

it.each([
  ['on screen', 'auto'],
  ['wholly left of the window', '-400px'],
])('keeps the roomiest rung beside a child with no box, %s', (_where, left) => {
  const { el, dispose } = mountProbe(`
    [data-ladder-probe] { position: fixed; top: 0; left: ${left}; }
    [data-ladder-probe] > .fill { flex: none; width: 100px; height: 10px; }
    [data-ladder-probe] > .none { display: none; }
  `, (row) => row.append(span('fill'), span('none')));
  try {
    if (left !== 'auto') expect(el.getBoundingClientRect().right).toBeLessThan(0);
    expect(measureDensity(el, RUNGS)).toBe('roomy');
  } finally {
    dispose();
  }
});

it.each([
  ['on screen', 'auto'],
  ['wholly left of the window', '-400px'],
])('measures the boxes inside a display: contents child, %s', (_where, left) => {
  const { el, dispose } = mountProbe(`
    [data-ladder-probe] { position: fixed; top: 0; left: ${left}; }
    [data-ladder-probe] > .group { display: contents; }
    [data-ladder-probe] .wide { flex: none; width: 179px; height: 10px; }
  `, (row) => {
    const group = span('group');
    group.append(span('wide'));
    row.append(group);
  });
  try {
    // As in the first test: the grouped child ends 3px into the roomier
    // rungs' end padding, which scrollWidth does not report, and only the
    // dense rung holds it.
    expect(el.scrollWidth).toBe(el.clientWidth);
    expect(measureDensity(el, RUNGS)).toBe('dense');
    el.querySelector<HTMLElement>('.wide')!.style.width = '170px';
    expect(measureDensity(el, RUNGS)).toBe('roomy');
  } finally {
    dispose();
  }
});
