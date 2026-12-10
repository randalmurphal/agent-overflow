import { describe, expect, it } from 'vitest';
import { formatAttachmentSize } from './attachment';

describe('formatAttachmentSize', () => {
  it('reads bytes, then binary KB and MB with one decimal', () => {
    expect(formatAttachmentSize(0)).toBe('0 B');
    expect(formatAttachmentSize(1023)).toBe('1023 B');
    expect(formatAttachmentSize(1024)).toBe('1.0 KB');
    expect(formatAttachmentSize(2_048)).toBe('2.0 KB');
    expect(formatAttachmentSize(1024 * 1024 - 1)).toBe('1024.0 KB');
    expect(formatAttachmentSize(2_097_152)).toBe('2.0 MB');
  });
});
