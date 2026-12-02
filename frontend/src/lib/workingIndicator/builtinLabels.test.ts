import { describe, expect, it } from 'vitest';
import { BUILTIN_WORKING_LABELS, MAX_BUILTIN_WORKING_LABEL_LENGTH } from './builtinLabels';

describe('BUILTIN_WORKING_LABELS', () => {
  it('contains unique, trimmed, non-empty labels within the compact length budget', () => {
    expect(BUILTIN_WORKING_LABELS.length).toBeGreaterThan(0);
    const seen = new Set<string>();
    for (const label of BUILTIN_WORKING_LABELS) {
      expect(label.trim(), label).toBe(label);
      expect(label.length, label).toBeGreaterThan(0);
      expect(label.length, `${label} exceeds ${MAX_BUILTIN_WORKING_LABEL_LENGTH} chars`).toBeLessThanOrEqual(
        MAX_BUILTIN_WORKING_LABEL_LENGTH,
      );
      expect(seen.has(label.toLowerCase()), `duplicate label: ${label}`).toBe(false);
      seen.add(label.toLowerCase());
    }
  });
});
