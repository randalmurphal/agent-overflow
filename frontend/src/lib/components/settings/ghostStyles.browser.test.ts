// Real-Chromium suite for the settings ghost classes: a list choice is
// drawn in the text color, a short action in the hint color. Each class
// carries one text color, so the stylesheet's order decides nothing.

import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { GHOST_BUTTON_CLASS, GHOST_OPTION_CLASS } from './styles';

const made: HTMLElement[] = [];

afterEach(() => {
  for (const el of made.splice(0)) el.remove();
});

function colorOf(className: string): string {
  const el = document.createElement('button');
  el.className = className;
  el.textContent = 'WEB · Web';
  document.body.appendChild(el);
  made.push(el);
  return getComputedStyle(el).color;
}

describe('the settings ghost classes', () => {
  it('draw a list choice in the text color and a short action in the hint color', () => {
    const text = colorOf('text-fg');
    const hint = colorOf('text-fg-hint');
    expect(text).not.toBe(hint);
    expect(colorOf(GHOST_OPTION_CLASS)).toBe(text);
    expect(colorOf(GHOST_BUTTON_CLASS)).toBe(hint);
  });
});
