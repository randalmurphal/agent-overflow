import { describe, expect, it } from 'vitest';
import { truncateEnd, truncateMiddle } from './truncate';

describe('truncateMiddle', () => {
  it('leaves anything that already fits alone', () => {
    expect(truncateMiddle('/repos/alpha', 12)).toBe('/repos/alpha');
    expect(truncateMiddle('', 8)).toBe('');
  });

  it('drops the middle, keeping both ends of the path', () => {
    const got = truncateMiddle('/home/u/repos/agent-overflow/frontend', 20);
    expect(got).toHaveLength(20);
    expect(got.startsWith('/home/u/re')).toBe(true);
    expect(got.endsWith('frontend')).toBe(true);
    expect(got).toContain('\u2026');
  });

  it('never returns more than max, ellipsis included', () => {
    for (const max of [4, 5, 6, 7, 12, 33]) {
      expect(truncateMiddle('x'.repeat(200), max).length).toBe(max);
    }
  });

  it('returns the value whole when there is no room to say anything', () => {
    // Below four characters the result would be punctuation, not a hint.
    expect(truncateMiddle('/repos/alpha', 3)).toBe('/repos/alpha');
  });
});

describe('truncateEnd', () => {
  it('leaves a value of max characters or fewer whole', () => {
    expect(truncateEnd('abc', 100)).toBe('abc');
    expect(truncateEnd('abcd', 4)).toBe('abcd');
    expect(truncateEnd('', 0)).toBe('');
  });

  it('keeps the first max characters and marks the cut', () => {
    expect(truncateEnd('abcdefghij', 4)).toBe('abcd…');
    expect(truncateEnd('abcde', 4)).toBe('abcd…');
    const long = 'a'.repeat(250);
    expect(truncateEnd(long, 200)).toBe(`${'a'.repeat(200)}…`);
  });
});
