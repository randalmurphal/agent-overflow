// Tracks the moment the document last returned to visibility. The spring's
// chase-distance clamp uses this as one of its two discontinuity signals
// (the other is the observed rAF gap on the current tick): a chase that
// starts fresh shortly after visibilitychange → visible may clamp a
// larger-than-viewport backlog, while a chase during normal visible
// operation never clamps — a >viewport structural mount (diff card, big
// command flush) is spring-routed by design during live follow
// (resolver.ts positiveWillPin) and must keep its full bounded glide.
//
// One document-level listener for the page, installed lazily by the first
// spring factory. Clock goes through nowMs so tests share the mocked
// performance.now the rAF harnesses drive.
import { nowMs } from '../clock';
import { createStore } from '../store.svelte';

const store = createStore();
const lastResumeAt = store.value<number | null>(() => null);
const resumeSeq = store.value(() => 0);
const installed = store.value(() => false);

export function installDocumentResumeTracking(): void {
  if (installed.current || typeof document === 'undefined') return;
  installed.current = true;
  store.lifetime.listen(document, 'visibilitychange', () => {
    if (document.visibilityState === 'visible') {
      lastResumeAt.current = nowMs();
      resumeSeq.current += 1;
    }
  });
}

export function msSinceDocumentResume(): number {
  const at = lastResumeAt.current;
  return at === null ? Number.POSITIVE_INFINITY : nowMs() - at;
}

export function documentResumeSeq(): number {
  return resumeSeq.current;
}

export function setDocumentResumeAtForTest(value: number | null): void {
  lastResumeAt.current = value;
  if (value !== null) resumeSeq.current += 1;
}
