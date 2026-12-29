import type { BottomGeometry, ArrivalCaller, FrameCaller, RecoveryCaller, ScrollWriteOutcome } from './types';
import type { SampledPosition, ScrollGrid } from './position';

export interface SpringWriteRefusalEvent {
  phase: 'latched' | 'healed' | 'abandoned';
  consecutiveRefusals: number;
  requested: number;
  scrollTop: number;
  target: number;
  wedgeMs: number;
}

/** Acceptance of an exact target request that the browser rounded or clamped. */
export interface ArrivalReadback {
  matches(target: number, currentTop: number, tolerancePx?: number): boolean;
  record(target: number, currentTop: number, tolerancePx?: number): void;
  shouldWriteExact(target: number, currentTop: number, tolerancePx?: number): boolean;
  writeExact(caller: ArrivalCaller, target: number, tolerancePx?: number): ScrollWriteOutcome;
  clear(): void;
  invalidateStale(target: number, tolerancePx?: number): void;
}

export interface SpringChaseDeps {
  getScrollEl(): HTMLElement | undefined;
  canFollow(): boolean;
  /** Suspend writes and advance the clock without ending the chase. */
  selectionActive(): boolean;
  /** Prefer cached geometry during a chase. */
  targetScrollTop(): number;
  currentScrollTop(): number;
  /** Atomic live DOM geometry read (target + bounded scrollTop + clamp witness). */
  readBottomGeometry(): BottomGeometry;
  /** Client height for sentinel rebasing; avoids forcing layout when cached. */
  currentClientHeight(): number;
  arrival: ArrivalReadback;
  writeFrame(caller: FrameCaller, position: SampledPosition, target: number, grid: ScrollGrid): ScrollWriteOutcome;
  pinBottom(caller: RecoveryCaller | 'spring.catchupSnap', target: number): ScrollWriteOutcome;
  liveContentActive(): boolean;
  prefersReducedMotion(): boolean;
  scrollGrid(): ScrollGrid;
  forceNextSpringTickTrace(): void;
  /** Monotonic browser shrink-clamp counter from the position ledger. */
  clampSeq(): number;
  reportWriteRefusal(event: SpringWriteRefusalEvent): void;
}

export interface SpringChase {
  start(): void;
  cancel(): void;
  shiftPosition(readback: number): void;
  snapOscillationToBottom(caller: RecoveryCaller, top: number): void;
  isActive(): boolean;
  /** The controller fans one subscription out to its reactive readers. */
  subscribeFlight(update: () => void): () => void;
  token(): number;
  /** CSS pixels per 60Hz-equivalent frame; not the quantized displacement. */
  velocityForTest(): number;
  markTargetChanged(): void;
  markStructuralAppend(): void;
  structuralAppendPending(): boolean;
  clearStructuralAppend(): void;
  /** Mark the latest document-resume epoch handled by a managed catch-up landing. */
  consumeDocumentResume(): void;
  sentinelTarget(): number;
  sentinelClampWitnessed(): boolean;
  refusalLatched(): boolean;
}
