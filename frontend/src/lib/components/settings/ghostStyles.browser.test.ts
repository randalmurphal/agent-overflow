// Real-Chromium suite for the settings ghost classes: a list choice is
// drawn in the text color, a short action in the body-copy color, a tier
// above the hints beside it, and dimmed only while it is disabled. Each
// class carries one text color, so the stylesheet's order decides nothing.

import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { GHOST_BUTTON_CLASS, GHOST_OPTION_CLASS } from './styles';

const made: HTMLElement[] = [];

afterEach(() => {
  for (const el of made.splice(0)) el.remove();
});

function makeButton(className: string, disabled = false): HTMLButtonElement {
  const el = document.createElement('button');
  el.className = className;
  el.disabled = disabled;
  el.textContent = 'WEB · Web';
  document.body.appendChild(el);
  made.push(el);
  return el;
}

function colorOf(className: string): string {
  return getComputedStyle(makeButton(className)).color;
}

describe('the settings ghost classes', () => {
  it('draw a list choice in the text color and a short action in the body-copy color, not the hint color', () => {
    const text = colorOf('text-fg');
    const muted = colorOf('text-fg-muted');
    const hint = colorOf('text-fg-hint');
    expect(new Set([text, muted, hint]).size).toBe(3);
    expect(colorOf(GHOST_OPTION_CLASS)).toBe(text);
    expect(colorOf(GHOST_BUTTON_CLASS)).toBe(muted);
  });

  it('dim an action only while it is disabled', () => {
    expect(getComputedStyle(makeButton(GHOST_BUTTON_CLASS)).opacity).toBe('1');
    expect(getComputedStyle(makeButton(GHOST_BUTTON_CLASS, true)).opacity).toBe('0.5');
  });
});
