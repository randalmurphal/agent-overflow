import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { installDocumentResumeTracking, msSinceDocumentResume, setDocumentResumeAtForTest } from './documentResume';

function showDocument(state: DocumentVisibilityState): void {
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
  document.dispatchEvent(new Event('visibilitychange'));
}

describe('document resume tracking', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['performance'] });
    setDocumentResumeAtForTest(null);
  });

  afterEach(() => {
    delete (document as { visibilityState?: unknown }).visibilityState;
    vi.useRealTimers();
  });

  it('records when the document returns to view, not when it hides', () => {
    installDocumentResumeTracking();

    showDocument('hidden');
    expect(msSinceDocumentResume()).toBe(Number.POSITIVE_INFINITY);
    vi.advanceTimersByTime(100);
    showDocument('visible');
    expect(msSinceDocumentResume()).toBe(0);
    vi.advanceTimersByTime(40);
    expect(msSinceDocumentResume()).toBe(40);
  });
});
