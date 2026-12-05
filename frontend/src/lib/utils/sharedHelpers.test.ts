import { describe, expect, it } from 'vitest';
import { escapeHtml } from './html';
import { clamp } from './math';

describe('escapeHtml', () => {
  it('returns clean text and escapes each HTML special character in one pass', () => {
    expect(escapeHtml('plain text')).toBe('plain text');
    expect(escapeHtml('&<>"\'')).toBe('&amp;&lt;&gt;&quot;&#39;');
    expect(escapeHtml('&amp;')).toBe('&amp;amp;');
    expect(escapeHtml(null)).toBe('');
    expect(escapeHtml(undefined)).toBe('');
    expect(escapeHtml(42)).toBe('42');
  });
});

describe('clamp', () => {
  it('clamps to the bounds and pins inverted bounds to the minimum', () => {
    expect(clamp(5, 0, 10)).toBe(5);
    expect(clamp(-1, 0, 10)).toBe(0);
    expect(clamp(11, 0, 10)).toBe(10);
    expect(clamp(5, 8, 2)).toBe(8);
    expect(clamp(NaN, 0, 10)).toBeNaN();
    expect(clamp(5, NaN, 10)).toBeNaN();
    expect(clamp(5, 0, NaN)).toBeNaN();
    expect(clamp(NaN, 8, 2)).toBe(8);
    expect(clamp(Infinity, -Infinity, Infinity)).toBe(Infinity);
  });
});
