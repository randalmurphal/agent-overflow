import { describe, expect, it } from 'vitest';
import { MAX_INLINE_BYTES, shouldLazyLoad } from './inlineThreshold';

describe('inlineThreshold', () => {
  describe('MAX_INLINE_BYTES', () => {
    it('is 2048 so the decision stays aligned with the documented guideline', () => {
      // The constant is referenced from comments/tests that assume this
      // exact value — pin it down so a drive-by change doesn't silently
      // shift the threshold for every renderer at once.
      expect(MAX_INLINE_BYTES).toBe(2048);
    });
  });

  describe('shouldLazyLoad', () => {
    it.each([
      ['returns false for an empty string', '', false],
      ['returns false when preview length is under the threshold', 'a'.repeat(100), false],
      ['returns false at the exact threshold boundary (inclusive)', 'a'.repeat(MAX_INLINE_BYTES), false],
      ['returns true one character over the threshold', 'a'.repeat(MAX_INLINE_BYTES + 1), true],
      ['returns true for a large preview', 'x'.repeat(100_000), true],
    ])('%s', (_name, preview, want) => {
      expect(shouldLazyLoad(preview)).toBe(want);
    });
  });
});
