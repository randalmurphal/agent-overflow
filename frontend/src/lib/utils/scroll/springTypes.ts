import type { ArrivalCaller, FrameCaller, RecoveryCaller, ScrollWriteOutcome } from './types';
import type { SampledPosition } from './position';
import type { ScrollGrid } from './grid';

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
  matches(target: number, currentTop?: number, tolerancePx?: number): boolean;
  record(target: number, currentTop?: number, tolerancePx?: number): void;
  shouldWriteExact(target: number, currentTop?: number, tolerancePx?: number): boolean;
  writeExact(caller: ArrivalCaller, target: number, tolerancePx?: number): ScrollWriteOutcome;
  clear(): void;
  invalidateStale(target: number, tolerancePx?: number): void;
}

export interface SpringChaseDeps {
  getScrollEl(): HTMLElement | undefined;
  isPaused(): boolean;
  /** Following intent, independent of whether geometry has caught up. */
  isAtBottom(): boolean;
  isEscaped(): boolean;
  /** Suspend writes and advance the clock without ending the chase. */
  selectionActive(): boolean;
  /** Force a native geometry read for sentinel/clamp/refusal arbitration. */
  targetScrollTop(forceLayoutRead?: boolean): number;
  currentScrollTop(forceLayoutRead?: boolean): number;
  /** Atomic live DOM geometry read (target + bounded scrollTop + clamp witness). */
  readBottomGeometry?(): { target: number; scrollTop: number };
  /** Client height for sentinel rebasing; avoids forcing layout when cached. */
  currentClientHeight?(forceLayoutRead?: boolean): number;
  /** True when the surface has no scroller viewport RO pushing resizes, so
   *  sentinel ticks must read live DOM geometry (e.g. ActivityRun). */
  sentinelRequiresGeometryRead?: boolean;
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
  gateOpen(): boolean;
  isActive(): boolean;
  token(): number;
  /** CSS pixels per 60Hz-equivalent frame; not the quantized displacement. */
  velocityForTest(): number;
  requestStop(): void;
  clearStopRequest(): void;
  stopRequested(): boolean;
  markTargetChanged(): void;
  markStructuralAppend(): void;
  structuralAppendPending(): boolean;
  clearStructuralAppend(): void;
  sentinelTarget(): number;
  sentinelClampWitnessed(): boolean;
  refusalLatched(): boolean;
}
