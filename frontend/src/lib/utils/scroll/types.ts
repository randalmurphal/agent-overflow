// Public types for the stick-to-bottom scroll controller.
//
// The controller implementation lives in ./index.svelte.ts; the
// pure per-delivery decision logic lives in ./resolver.ts. This file owns
// the shapes consumers program against: the controller surface, its
// options, the observation-kind hint, and the closed union of programmatic
// write callers.

import type {
  ContentGeometrySample,
  EngineCompensation,
  TimelineVirtualizerHandle,
  ScrollToIndexAlign,
} from '../virtual/types';
import type { ScrollShiftMark } from './ledgerMath';
import type { ScrollbarGeometry } from './overlayScrollbar';
import type { ContentWriteCaller } from './resolver';

export interface BottomGeometry {
  target: number;
  scrollTop: number;
}

export interface ScrollMetrics {
  readonly scrollTop: number;
  readonly scrollHeight: number;
  readonly clientHeight: number;
}

export type ScrollOwner = 'following' | 'reading' | 'restoring';

export type ScrollWriteKind = 'follow' | 'shift' | 'place' | 'reader';

// Each operation takes only its own callers. Trace labels never choose DOM behavior.
export type FrameCaller = 'spring.tick' | 'spring.overshoot';
export type ArrivalCaller = 'spring.arrive' | 'notifyLiveContentMaybeGrew.arrive';
export type RecoveryCaller = 'spring.oscillationSnap' | 'contentRO.oscillationSnap';
export type PinCaller =
  | ContentWriteCaller
  | 'engine.anchorRedirect'
  | 'spring.oscillationSnap'
  | 'spring.catchupSnap'
  | 'notifyContentMaybeGrew'
  | 'notifyLiveContentMaybeGrew'
  | 'repinBottom'
  | 'reconnect.catchup';
export type ShiftWriteCaller = 'engine.compensation' | 'preserveScrollAnchor' | 'activityRun.prepend';
export type BottomClaimCaller = 'jumpToBottom' | 'restoreBottom';
export type FollowBlock = 'escaped' | 'pending-travel';
export type FollowWriteCaller = FrameCaller | ArrivalCaller | PinCaller;
export type ScrollWriteCaller = FollowWriteCaller | ShiftWriteCaller | BottomClaimCaller | 'overlayScrollbar' | 'virtualizer.scrollTarget';

/** Discriminated outcome returned by chokepoint / port writes so virtualizers
 * and callers know what actually landed instead of inferring takeover from offsets. */
export type ScrollWriteOutcome =
  | {
      readonly status: 'applied';
      readonly kind: ScrollWriteKind;
      readonly top: number;
      readonly actualDelta: number;
    }
  | {
      readonly status: 'declined';
      readonly reason: 'detached' | FollowBlock;
    };

/** Attributed outer-scroller reader gesture emitted by the intent pipeline. */
export interface AttributedReaderInput {
  readonly source: 'wheel' | 'key' | 'touch' | 'pointer' | 'scrollbar';
  readonly direction: -1 | 0 | 1;
}

/** Control port passed to OverlayScrollbar so it never writes scrollTop directly. */
export interface OverlayScrollbarControl {
  readonly geometry: Pick<ScrollbarGeometry, 'scrollable' | 'subscribe'>;
  /** Suppress reader activity while the owner moves its own position. */
  readonly following: boolean;
  /** Include any held displacement before sampling the range for input. */
  restoreRange(): void;
  begin(): void;
  scrollTo(top: number): void;
  end(atBottom: boolean): void;
}

// A virtualized list can have an end beyond its current DOM extent.
export interface VirtualEnd {
  list: Pick<TimelineVirtualizerHandle, 'scrollToIndex'>;
  lastIndex: number;
}

// Numbers name absolute offsets in the full range. A placement based
// on the current viewport must measure after any held shift is applied.
export type ScrollDestination = number | (() => number);

export interface ScrollCorrection extends EngineCompensation {
  /** Current scrollTop destination, including header and intervening travel. */
  target: number;
}

export type ScrollWriteListener = (top: number, kind: ScrollWriteKind) => void;

/** A correction can move the viewport with or without a change in measured geometry. */
export type ContentGeometryListener = (sample: ContentGeometrySample, shift?: 'only' | 'also') => void;

export interface VirtualizerConnection {
  /** Current viewport in the frame the host accepted for this event. */
  readonly handleScroll: (top: number) => void;
  /** Sample the reading line before a resize can precede the first scroll. */
  readonly beginReading: () => void;
  /** Restore the full range before computing a navigation target. */
  readonly restoreRange: () => void;
  readonly noteScrollTopWritten: ScrollWriteListener;
  /** Replay the current complete sample, then report changes after flush. */
  readonly subscribeContentGeometry: (onSample: ContentGeometryListener) => () => void;
}

// Function properties keep compensation parameters contravariant. The
// controller must accept every kind of geometry change from the adapter.
export interface ControlledVirtualizerScrollHost {
  readonly kind: 'controlled';
  /** One list lifetime. Register the write listener before replaying geometry. */
  readonly connect: (list: VirtualizerConnection) => () => void;
  /** Resolve a range-dependent target after releasing any held correction. */
  readonly applyScrollTarget: (to: ScrollDestination) => void;
  /** Use the first pre-layout sample for all changes in the same flush. */
  readonly captureShiftMark: (preTop: number) => ScrollShiftMark;
  readonly onCompensation: (change: ScrollCorrection, mark: ScrollShiftMark) => ScrollWriteOutcome;
  /** Authoritative bounded scroll position from the position ledger, so a
   * pre-commit scroll event never recenters the window to a stale offset. */
  readonly knownScrollTop: () => number | null;
  /** Changes when the controller accepts a sample, even at the same offset. */
  readonly positionRevision: () => number;
  /** Live position resolved against any pending unacked `scrollBy` shift,
   * for pre-mutation anchoring and measurement classification. */
  readonly liveScrollTopForMutation: () => number | null;
  /** Monotonic reader-input revision; a change cancels an in-flight
   * `scrollToIndex` convergence. */
  readonly readerInputRevision: () => number;
  /** The owner pins the bottom and handles growth there. */
  readonly followsBottom: () => boolean;
}

export interface StandaloneListConnection extends VirtualizerConnection {
  /** Align a mounted descendant as its row finishes measuring. */
  scrollToElement(target: HTMLElement, align: number | 'nearest'): void;
  /** Residual movement of a more specific reading point after row layout. */
  preserveScrollAnchor(delta: number): void;
}

// Standalone documents use DOM offsets. Only the controller has a ledger,
// with a pre-layout clamp mark and a separate live position.
export interface StandaloneVirtualizerScrollHost {
  readonly kind: 'standalone';
  readonly applyScrollTarget: ControlledVirtualizerScrollHost['applyScrollTarget'];
  readonly connect: (list: StandaloneListConnection) => () => void;
  readonly trackReadingAnchor?: (offset?: number) => boolean;
  readonly readerInputRevision: ControlledVirtualizerScrollHost['readerInputRevision'];
  readonly watchReaderInput: (scroller: HTMLElement) => () => void;
  readonly publishScroll: (top: number) => void;
  /** Move from the live DOM offset. The browser may have absorbed part of a shrink. */
  readonly onCompensation?: (change: ScrollCorrection, liveTop: number) => void;
}

export type VirtualizerScrollHost =
  | ControlledVirtualizerScrollHost
  | StandaloneVirtualizerScrollHost;

export type ReadingPosition = ScrollDestination | {
  list: Pick<TimelineVirtualizerHandle, 'scrollToIndex'>;
  index: number;
  align?: ScrollToIndexAlign;
  offset?: number;
};

export type CatchupLandingDecision = 'none' | 'snap' | 'glide';

export interface ReconnectScrollRecovery {
  finish(options?: { hadChange?: boolean }): CatchupLandingDecision;
  cancel(): void;
}

/**
 * Source hint for `observe(kind)` — what kind of geometry/content event
 * the caller witnessed. The controller maps kinds onto its two internal
 * notify paths:
 *
 * - `'content'` / `'host-layout'` → escape-aware instant re-pin
 *   (composer padding, pane reorder, sidebar/terminal layout settles).
 * - `'live-content'` / `'composer-geometry'` → the live-capable path
 *   that honors recent content and structural-append marks, so a
 *   viewport-height change during active output can ride an in-flight
 *   glide instead of snapping through it (falls back to the same instant
 *   re-pin when nothing is streaming — an idle composer resize).
 *
 * MessageTimeline's pane-facing adapter overrides `'host-layout'` to
 * re-pin and revalidate its virtualizer geometry; the raw controller
 * mapping is the correct fallback for surfaces without one.
 */
export type ScrollObservationKind =
  | 'content'
  | 'live-content'
  | 'composer-geometry'
  | 'host-layout';

/** Diagnostic only. Consumers use isWarm to read the measurement gate. */
export type WarmReason = 'quiet' | 'failsafe' | 'settled' | 'skip' | null;

export type ScrollContent = HTMLElement | 'virtualizer';

export interface UseStickToBottomController {
  /** Follow survives a pause. Restore suppresses both follow and the jump button. */
  readonly owner: ScrollOwner;
  /** The controller may follow when ownership is 'following' and no lease is held. */
  readonly isSticky: boolean;
  /** The current content's measurement warm-up has finished. */
  readonly isWarm: boolean;
  readonly warmReason: WarmReason;

  /** Depth-counted lease that suspends auto-scroll until released. */
  pauseAutoScroll(): () => void;
  /** Accept movement such as keyboard focus that preceded a reader's layout
   * command. Movement during the operation still belongs to the reader. */
  beginReaderLayout(): void;
  /**
   * Notify the controller that geometry or content may have changed in a
   * way its own observers cannot see (composer padding, pane reorder,
   * live content advancing without a usable contentRO delta). The kind
   * is a source hint that picks the response path — see
   * `ScrollObservationKind`. Escape/pause/user-intent aware: never
   * yanks a user who scrolled away.
   */
  observe(kind: ScrollObservationKind): void;
  /**
   * Mark the next near-term content growth as append-like structural
   * transcript growth. This lets command/tool row batches spring-follow
   * instead of snapping, without making unrelated idle layout reflows
   * spring-eligible.
   */
  markStructuralContentPending(): void;
  /** An active chase or an append waiting to start one. */
  autoScrollInFlight(): boolean;
  /**
   * Run an explicit user disclosure action while preserving the user's
   * current follow intent. Sticky users stay pinned to bottom; escaped
   * users keep the clicked anchor at the same viewport position.
   */
  preserveScrollAnchor(anchor: HTMLElement, action: () => void | Promise<void>): Promise<void>;

  /** A reader's toggle places its new end immediately. Automatic layout
   * retains any glide. Neither may reacquire follow after native travel. */
  repinBottom(end?: VirtualEnd & { source: 'reader' | 'automatic' }): void;
  /** Explicit navigation or opening a new surface at its end. */
  jumpToBottom(end?: VirtualEnd): void;
  /** A draft or edit replaces the old tail before the new one exists. */
  followReplacement(): void;
  /** Navigate to a reading position, ending follow before placing the destination. */
  readAt(position: ReadingPosition): void;
  /** Start reading at the current position. */
  stopFollowing(): void;
  /** Reset measurement and withhold follow for the new thread. Input cancels the restore. */
  beginRestore(): void;
  finishRestore(destination: 'empty' | 'bottom'): void;
  cancelRestore(): void;

  /** Hold bottom-follow across replay; finish after recovered layout commits. */
  beginReconnectRecovery(): ReconnectScrollRecovery;
  /** Classify snapshot measurement as correction until the returned lease is released. */
  beginContentReconciliation(): () => void;

  /** A virtualizer supplies geometry through its host. Element content uses ResizeObserver. */
  attach(scrollEl: HTMLElement, content: ScrollContent): void;
  detach(): void;
  /** Forget the outgoing content's range and observer baseline. */
  resetContentGeometry(): void;
  /** Hide the new content's first measurement cascade before the DOM flush. */
  armWarmup(): void;
  /**
   * Force the warm-up gate open immediately. Use when the caller knows
   * there is no measurement cascade to hide — e.g. the placeholder →
   * materialized transition where the timeline was empty.
   */
  skipWarmup(): void;
  /**
   * True while the reader is actively scrolling, dragging, touching, or
   * coasting through momentum on this surface. Geometry-mutating quiet work
   * stands down while this is true so housekeeping never lands mid-fling.
   */
  readerScrollActive(): boolean;
  /**
   * Monotonic counter bumped on every attributed outer-scroller reader input
   * (wheel, key, touch, pointer gutter/middle-click, overlay scrollbar)
   * and on explicit reading requests, including a disclosure that holds
   * a reader's anchor.
   */
  readonly readerInputRevision: number;
  /** Apply the remaining row displacement measured after layout and any browser clamp. */
  applyMeasuredShift(delta: number): ScrollWriteOutcome;
  /**
   * Port for `OverlayScrollbar` so scrollbar drags, track clicks, and wheel
   * notches route through the single ledger and intent pipeline instead of
   * writing `scrollTop` directly.
   */
  readonly overlayScrollbarControl: OverlayScrollbarControl;
  /**
   * Live scroll position resolved against any pending unacknowledged `scrollBy`
   * shift, for pre-mutation virtualizer anchoring (ResizeObserver / keyed splice).
   */
  liveScrollTopForMutation(): number | null;
  /** Reevaluate the warm-up gate after a renderer starts or finishes layout. */
  notifyQuietContextSignalChanged(): void;
  /**
   * The complete virtualizer wiring for this controller:
   * `<TimelineVirtualizer scrollHost={stick.virtualizerHost}>`. Stable for
   * the controller's lifetime. A surface can override followsBottom if
   * it also holds the bottom during a temporary pause.
   */
  readonly virtualizerHost: ControlledVirtualizerScrollHost;
}

export interface UseStickToBottomOptions {
  /**
   * Monotonic time of the last content advance in this scroller's scope.
   * The controller bounds how long a quiet stream keeps a chase alive.
   * Content growth itself can still glide after a long pause.
   */
  lastLiveContentAt?: () => number | undefined;
  /**
   * False waits for typesetting. True allows early reveal with stable
   * geometry. Omit for surfaces with no typesetter. Notify the controller
   * when the signal changes between measurements.
   */
  quietContextSignal?: () => boolean;
  /** Clear the consumer's typesetting evidence for each new measurement cycle. */
  onWarmupArmed?: () => void;
  /** Runs after the list's sample is processed. Undefined on list removal. */
  onVirtualGeometry?: (sample: ContentGeometrySample | undefined) => void;
  /** The element owner's post-layout sample, including cap changes. */
  onElementGeometry?: (metrics: ScrollMetrics) => void;
  /** The raw event-time position of non-virtual content, after intent. */
  onElementScroll?: (top: number) => void;
  /**
   * Every chokepoint write, reported with the browser-rounded readback and
   * semantic kind so virtualizers keep offsets coherent without guessing
   * takeover from raw offset differences.
   */
  onScrollTopWritten?: (top: number, kind: ScrollWriteKind) => void;
  /**
   * Fired on every attributed outer-scroller reader gesture (never pinch-zoom,
   * plain typing, or nested-scroller gestures). Lets timeline paging/restore
   * share the controller's single attributed input pipeline instead of binding
   * duplicate listeners.
   */
  onAttributedReaderInput?: (input: AttributedReaderInput) => void;
  /** Native travel (including momentum) and overlay drag landings.
   * Excludes layout compensation, browser clamps and animated writes. */
  onViewportTravel?: (top: number, delta: number) => void;
}
