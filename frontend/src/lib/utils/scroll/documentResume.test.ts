import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { trackLiveListeners } from '../../../test/helpers/liveListeners';
import { installDocumentResumeTracking, msSinceDocumentResume } from './documentResume';

function showDocument(state: DocumentVisibilityState): void {
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
  document.dispatchEvent(new Event('visibilitychange'));
}

describe('document resume tracking', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['performance'] });
  });

  afterEach(() => {
    delete (document as { visibilityState?: unknown }).visibilityState;
    vi.useRealTimers();
  });

  // Each test starts from the store's reset. The second run proves the reset
  // released the first run's listener (else it records this resume) and its
  // install latch (else nothing is installed).
  it.each(['first', 'second'])('installs one document listener however many springs ask (%s run)', () => {
    showDocument('visible');
    expect(msSinceDocumentResume(), 'no listener survives an earlier test').toBe(Number.POSITIVE_INFINITY);
    const tracker = trackLiveListeners(document);

    installDocumentResumeTracking();
    installDocumentResumeTracking();

    expect(tracker.live()).toBe(1);
    tracker.restore();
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
