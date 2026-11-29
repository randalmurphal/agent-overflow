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
