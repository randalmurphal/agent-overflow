// Public types for the stick-to-bottom scroll controller.
//
// The controller implementation lives in ./index.svelte.ts; the
// pure per-delivery decision logic lives in ./resolver.ts. This file owns
// the shapes consumers program against: the controller surface, its
// options, the observation-kind hint, and the closed union of programmatic
// write callers.

import type {
  ContentGeometrySample,
  ControlledVirtualizerScrollHost,
  EngineCompensation,
} from '../virtual/types';
import type { ContentWriteCaller, EngineWriteCaller } from './resolver';

/** Snapshot of scroll container geometry shared across ledger, scrollbar, and attribution. */
export interface ScrollMetrics {
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
}

/** Opaque shrink-clamp mark captured before a mutation queues a negative shift. */
export interface ScrollShiftMark {
  readonly clampDelta: number;
  readonly knownTopSeq: number;
  readonly knownAtMark: number | null;
}

/** Semantic category of a programmatic or scrollbar scroll write. */
export type ScrollWriteKind = 'follow' | 'shift' | 'place' | 'reader';

// Every programmatic scrollTop write names its origin AT the single write
// site (`writeFollow` / `writePlacement` / `writeShift`). Trace attribution
// and spring-tick trace sampling both key off it; the closed union keeps a new
// write path from landing without declaring itself here. The contentRO.*
// and engine.* members come from the resolver's decision unions so the
// two cannot drift.
export type ScrollWriteCaller =
  | ContentWriteCaller
  | EngineWriteCaller
  | 'virtualizer.scrollTarget'
  | 'spring.tick'
  | 'spring.overshoot'
  | 'spring.arrive'
  | 'spring.oscillationSnap'
  | 'spring.catchupSnap'
  | 'notifyContentMaybeGrew'
  | 'notifyLiveContentMaybeGrew'
  | 'notifyLiveContentMaybeGrew.arrive'
  | 'forceStick'
  | 'preserveScrollAnchor'
  | 'pauseAutoScroll.release'
  | 'requestBottom'
  | 'requestBottom.yield'
  | 'reconnect.catchup'
  | 'overlayScrollbar'
  | 'activityRun.prepend';

export type ScrollWriteTransport = 'relative' | 'absolute';

/**
 * Classification of every programmatic write caller (`physics`, `kind`,
 * `followOnly`, and `transport`):
 *
 * - `physics: 'program'`: one step of continuous motion, bounded per frame by
 *   the spring's step envelope (velocity cap × catch-up steps), or a
 *   sub-band arrival correction. These may fire on any frame while a
 *   program runs.
 * - `physics: 'placement'`: a one-shot placement. Legitimate at the
 *   moment an operation or delivery authors it; a placement landing on
 *   an arbitrary later frame is the "deferred one-shot write inside a
 *   continuous program" defect class the arbitration work eliminated.
 *
 * Exhaustive over `ScrollWriteCaller` BY TYPE: adding a caller to the
 * union without classifying it here is a compile error. Production code
 * (`chokepoint.ts`) reads `kind` and `transport` from `SCROLL_WRITE_CALLER_META`;
 * the interleaving invariant suite (`scrollInterleavings.test.ts`) derives its
 * bounded-motion set from `physics`.
 */
export interface ScrollWriteCallerMeta {
  readonly physics: 'program' | 'placement';
  readonly kind: ScrollWriteKind;
  /** C3: autonomous follow callers forbidden while escaped. */
  readonly followOnly: boolean;
  /**
   * DOM write transport:
   * - `'relative'`: `scrollBy({ top, behavior: 'instant' })` so macOS WKWebView's
   *   RemoteScrollingTree composes the write additively onto live reader travel.
   * - `'absolute'`: direct `scrollTop = value`, confined to explicit
   *   reader-asked or consented-restore placements (`forceStick`,
   *   `requestBottom`, `overlayScrollbar`).
   */
  readonly transport: ScrollWriteTransport;
}

/**
 * Exhaustive classification of every programmatic write caller.
 *
 * Adding a new member to `ScrollWriteCaller` without classifying it here is a
 * compile error. Both runtime chokepoint checks (`kind`, `transport`, and C3
 * `followOnly`) and the interleaving invariant suite (`physics`) derive from
 * this single table.
 */
export const SCROLL_WRITE_CALLER_META = {
  'contentRO.firstFire': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'contentRO.overshoot': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'contentRO.positiveDelta': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'contentRO.negativeDelta': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'contentRO.negativeDeltaReflow': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'contentRO.oscillationSnap': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'engine.compensation': { physics: 'placement', kind: 'shift', followOnly: false, transport: 'relative' },
  'engine.anchorRedirect': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'virtualizer.scrollTarget': { physics: 'placement', kind: 'place', followOnly: false, transport: 'relative' },
  'spring.tick': { physics: 'program', kind: 'follow', followOnly: true, transport: 'relative' },
  'spring.overshoot': { physics: 'program', kind: 'follow', followOnly: true, transport: 'relative' },
  'spring.arrive': { physics: 'program', kind: 'follow', followOnly: true, transport: 'relative' },
  'spring.oscillationSnap': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'spring.catchupSnap': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  notifyContentMaybeGrew: { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  notifyLiveContentMaybeGrew: { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'notifyLiveContentMaybeGrew.arrive': { physics: 'program', kind: 'follow', followOnly: true, transport: 'relative' },
  forceStick: { physics: 'placement', kind: 'place', followOnly: false, transport: 'absolute' },
  preserveScrollAnchor: { physics: 'placement', kind: 'shift', followOnly: false, transport: 'relative' },
  'pauseAutoScroll.release': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  requestBottom: { physics: 'placement', kind: 'place', followOnly: false, transport: 'absolute' },
  'requestBottom.yield': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  'reconnect.catchup': { physics: 'placement', kind: 'place', followOnly: true, transport: 'relative' },
  overlayScrollbar: { physics: 'placement', kind: 'reader', followOnly: false, transport: 'absolute' },
  'activityRun.prepend': { physics: 'placement', kind: 'shift', followOnly: false, transport: 'relative' },
} as const satisfies Record<ScrollWriteCaller, ScrollWriteCallerMeta>;

type ScrollWriteCallerMetaMap = typeof SCROLL_WRITE_CALLER_META;

/** Autonomous bottom-follow callers; subject to escape and unobserved-upward-travel guards. */
export type FollowWriteCaller = {
  [K in ScrollWriteCaller]: ScrollWriteCallerMetaMap[K]['followOnly'] extends true ? K : never;
}[ScrollWriteCaller];

/** Relative coordinate-frame shift callers (scrollBy). */
export type ShiftWriteCaller = {
  [K in ScrollWriteCaller]: ScrollWriteCallerMetaMap[K]['kind'] extends 'shift' ? K : never;
}[ScrollWriteCaller];

/** Explicit reader-asked or consented-restore absolute placement callers (`scrollTop =`). */
export type AbsolutePlacementCaller = {
  [K in ScrollWriteCaller]: ScrollWriteCallerMetaMap[K]['transport'] extends 'absolute' ? K : never;
}[ScrollWriteCaller];

/** Non-follow, non-shift placement callers (transport selected from `SCROLL_WRITE_CALLER_META`). */
export type PlacementWriteCaller = Exclude<ScrollWriteCaller, FollowWriteCaller | ShiftWriteCaller>;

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
      readonly status: 'redirected';
      readonly top: number;
      readonly actualDelta: number;
      readonly bottom: number;
    }
  | {
      readonly status: 'declined';
      readonly reason: 'escaped' | 'detached' | 'unobserved-travel';
    };

/** Attributed outer-scroller reader gesture emitted by the intent pipeline. */
export interface AttributedReaderInput {
  readonly source: 'wheel' | 'key' | 'touch' | 'pointer' | 'scrollbar';
  readonly direction: -1 | 0 | 1;
}

/** Control port passed to OverlayScrollbar so it never writes scrollTop directly. */
export interface OverlayScrollbarControl {
  begin(): void;
  scrollTo(top: number): void;
  end(atBottom: boolean): void;
}

/**
 * How a `requestBottom` call resolves against the bottom-follow program
 * (a spring glide running, or a structural-append arm holding one ready
 * to start — exactly `autoScrollInFlight()`):
 *
 * - `'claim'`: the READER asked for this placement (a disclosure click,
 *   an explicit toggle). User intent always may retarget the viewport,
 *   so any running program is cancelled, a standing escape ends, and
 *   the bottom is placed instantly.
 * - `'yield'`: the SYSTEM asked (an unasked transaction's restore, a
 *   lease release, a host-layout re-pin). While the reader is escaped
 *   the request writes nothing at all. While the program is engaged
 *   it owns the trip to the bottom — the request hands the fresh
 *   geometry to the live-content path and writes nothing, because a
 *   one-shot absolute write landing mid-glide collapses an animation
 *   the reader is watching into a snap. Otherwise the request places
 *   the bottom directly.
 */
export type RequestBottomTakeover = 'claim' | 'yield';

export type RequestBottomOptions =
  | {
      takeover: 'claim';
      /**
       * Trace attribution for the default placement write. Ignored when
       * `write` is supplied (the callback's own writes carry their tags).
       */
      caller?: AbsolutePlacementCaller;
      /**
       * Custom placement for surfaces whose bottom is not a raw scrollTop
       * write — chat's virtualized timeline places via
       * `scrollToIndex(last, {align:'end'})` + `markAtBottom()` so the
       * engine converges its measurement passes. Runs INSTEAD of the
       * default write once the takeover has resolved to "place now"; the
       * spring-cancel half of a `'claim'` still happens first.
       */
      write?: () => void;
    }
  | {
      takeover: 'yield';
      /**
       * Trace attribution for the default follow write. Ignored when
       * `write` is supplied (the callback's own writes carry their tags).
       */
      caller?: FollowWriteCaller;
      /**
       * Custom placement for surfaces whose bottom is not a raw scrollTop
       * write. Runs only when not escaped, no program is engaged, and no
       * unobserved upward travel is pending on the main thread.
       */
      write?: () => void;
    };

export interface ReconnectScrollRecovery {
  finish(): void;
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
 *   that honors `liveContentActive` and structural-append marks, so a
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

/**
 * Why the warm-up gate last opened for the current cycle — mirrors
 * observers.ts `markWarm`'s reasons ('quiet' | 'failsafe' | 'settled'),
 * plus 'skip' (`skipWarmup()` forced the gate open) and `null` before
 * it has opened since the last `attach()` / `armWarmup()` /
 * restore-reason `forceStick()`. Diagnostic-only — feeds the
 * `timeline.coldload` dev-trace record (see `utils/coldLoadTrace.ts`);
 * no consumer should branch scroll behavior on this value, only
 * `isWarm`.
 */
export type WarmReason = 'quiet' | 'failsafe' | 'settled' | 'skip' | null;

export interface UseStickToBottomController {
  /** True when sticky AND no lease is held. Drives auto-follow gating. */
  readonly isSticky: boolean;
  /**
   * True when the timeline should hide the ScrollToBottomButton: sticky
   * by intent, or geometrically near bottom while not explicitly escaped.
   * User escape wins over the near-bottom band.
   */
  readonly isAtBottom: boolean;
  /**
   * True between `armRestoreSnap()` and the restore that consumes it (or
   * a reader gesture that clears it). The chip hides during that window
   * because the escape then is the controller's own defensive one, not
   * the reader's, and no restored position exists yet to be away from.
   */
  readonly restorePending: boolean;
  /** True when the user has explicitly moved the outer scroller away from bottom. */
  readonly escapedFromLock: boolean;
  /**
   * THE answer for `OverlayScrollbar`'s `ownerDrivenPosition` prop: true
   * while the position belongs to this controller rather than the reader,
   * i.e. until an explicit reader escape. It is `!escapedFromLock`, NOT
   * `isSticky`: `isSticky` also demands `pauseDepth === 0`, and every
   * `preserveViewportBottom` transaction (auto-collapse releases, bulk
   * collapse, restore snaps) runs under a pause lease — so keying the bar's
   * activity fade on `isSticky` made the transaction's own restore write
   * and the browser's shrink-clamp read as reader scrolling, flashing the
   * bar at the bottom the moment a glide ended (2026-08-29). A pause lease
   * is an owner HOLDING the position, which is the opposite of a reader
   * gesture. Escape itself arms on the input event (wheel/key/touch),
   * before the browser dispatches the resulting scroll event, so the first
   * scroll frame of a real gesture already reads true here.
   */
  readonly positionOwnerDriven: boolean;
  /**
   * True once the warm-up gate has cleared — a quiet window of content
   * silence elapsed, FAILSAFE_MS tripped, or an engine-sourced sample
   * carried settle evidence (window fully measured within epsilon of its
   * estimates — the priors-hit revisit) with the typesetting signal
   * settled or absent (the 'settled' fast-path, external geometry source
   * only). Use as a "the measurement cascade has settled" signal:
   * consumers can hide content during the cascade and reveal here to
   * avoid showing the user a brief estimated-size paint before the
   * measured-size correction lands. Reset to false on attach,
   * restore-reason forceStick, and explicit armWarmup() — the latter
   * is the seam for "I'm about to render fundamentally different
   * content (e.g. thread switch) and the DOM update will happen BEFORE
   * my next forceStick / attach call, so reset the gate now."
   */
  readonly isWarm: boolean;
  /**
   * Reports which path last opened the warm-up gate — see `WarmReason`.
   * Purely a reporting surface alongside `isWarm`; consumers should
   * still gate behavior on `isWarm` and only read this for diagnostics.
   */
  readonly warmReason: WarmReason;

  /** Depth-counted lease that suspends auto-scroll until released. */
  pauseAutoScroll(): () => void;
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
  /**
   * A reader-visible auto-scroll is in motion or armed to start: the
   * spring chase is active, or a structural-append mark sits inside its
   * spring window with the glide it licenses not yet begun. Callers that
   * act UNASKED and route through a direct-write restore — the
   * activity-run auto-collapse gate — defer while this is true, because
   * preempting the chase turns an animation the reader is watching into a
   * snap. The settle that ends the chase synthesizes a scrollend, which
   * is already those callers' quiet-moment trigger, so deferral costs
   * nothing.
   */
  autoScrollInFlight(): boolean;
  /**
   * Run an explicit user disclosure action while preserving the user's
   * current follow intent. Sticky users stay pinned to bottom; escaped
   * users keep the clicked anchor at the same viewport position.
   */
  preserveScrollAnchor(anchor: HTMLElement, action: () => void | Promise<void>): Promise<void>;

  /**
   * Place the viewport at the bottom edge, arbitrated against the
   * bottom-follow program (see `RequestBottomTakeover` for the two
   * priorities and `RequestBottomOptions.write` for surfaces that
   * place via their virtualizer). This is the ONE entry point for
   * "put the reader at the bottom" outside the growth pipeline:
   * transaction restores, lease-release re-pins, and host-layout
   * re-pins all route through it instead of carrying their own
   * program-priority guard.
   *
   * The escape rule is structural, not caller discipline: a `'yield'`
   * while `escapedFromLock` writes nothing (no system placement may
   * ever move an escaped reader), and a `'claim'` ends the escape —
   * user intent retargeting the viewport re-establishes bottom follow,
   * with the same intent-state sweep as `forceStick` / `markAtBottom`
   * (which `forceStick` itself now routes through).
   *
   * Beyond escape, this PRESUMES bottom intent — callers still gate on
   * their own "was the reader holding the bottom" predicate
   * (`isAtBottomState` is an intent flag this method sets, so it cannot
   * also be the gate). Pause is not a gate for the placement itself:
   * transaction restores deliberately place while their own lease is
   * held. (A `'yield'` that hands off to the live-content path still
   * runs that path's full gates, so a paused yield mid-program no-ops —
   * the release that ends the pause performs the real re-pin.)
   */
  requestBottom(opts: RequestBottomOptions): void;
  /** Hold bottom-follow across replay; finish after recovered layout commits. */
  beginReconnectRecovery(): ReconnectScrollRecovery;
  /** Classify snapshot measurement as correction until the returned lease is released. */
  beginContentReconciliation(): () => void;

  /** Bind the controller to its scroll container and measured content element. */
  /**
   * Bind the controller to the scroll surface DOM element (and `contentEl`
   * when observing content via ResizeObserver; optional when
   * `externalContentGeometry` is true).
   */
  attach(scrollEl: HTMLElement, contentEl?: HTMLElement): void;
  detach(): void;

  /**
   * Snap to the bottom and resume auto-follow. Two reasons:
   *
   * - `'user'` (default): an explicit bottom-follow action such as the
   *   scroll-to-bottom chip. Always clears `escapedFromLock` and lands
   *   scrollTop at the target.
   * - `'restore'`: a thread-restore-style snap. Honored ONLY if
   *   `armRestoreSnap()` was called since the last user-initiated
   *   escape; otherwise NO-OP. This prevents a stale or duplicated
   *   restore $effect from clobbering an existing user escape with a
   *   snap-to-bottom they didn't ask for (the seq-509 trace bug).
   *
   * Callers writing "user clicked to go to bottom" should pass `'user'`
   * (or nothing). Callers writing "I just landed on this thread and
   * the saved snapshot says bottom" should pass `'restore'` AND have
   * paired their call with an `armRestoreSnap()` from the same
   * thread-switch entry point.
   */
  forceStick(opts?: { reason?: 'user' | 'restore' }): void;
  /**
   * Begin a thread-restore transaction: defensively escape (cancel any
   * spring, drop stale consent, flip to escaped so nothing auto-follows
   * the outgoing thread's geometry during the DOM flush), then arm a
   * one-shot consent for the next `forceStick({reason:'restore'})`.
   * Called by the thread-switch entry point (MessageTimeline's
   * `$effect.pre`) BEFORE the DOM
   * update flushes; the restore $effect consumes the consent after.
   * The consent auto-clears on outer-scroll escape intent (wheel / key /
   * touch / pointer that can reach the chat scroller) and on any
   * user-reason `forceStick()` — the load-bearing distinguisher between
   * "the user is explicitly escaped" and "the entry point defensively
   * escaped while preparing the new thread for restore." The arm and the
   * consume are deliberately separate calls: the consent's whole job is
   * to span the flush window where a user gesture can land, so a single
   * merged restore call could not provide this protection.
   */
  armRestoreSnap(): void;
  /**
   * Drop a restore-snap consent without consuming it as a restore. Every
   * bail path out of a restore transaction owes this call: an armed
   * consent keeps `restorePending` true (chip hidden) and keeps the
   * controller refusing non-restore placements.
   */
  clearRestoreConsent(): void;
  /**
   * Flip intent flags to sticky-bottom WITHOUT writing scrollTop.
   * Use only when the caller has already established bottom geometry
   * or when the timeline is empty and there is no geometry to write.
   */
  markAtBottom(): void;
  /**
   * Drop cached ledger scroll metrics and the observer's previous-height
   * baseline without touching reader intent or warm-up state. Used when a
   * virtualized surface unmounts or transitions to an empty placeholder so
   * stale pre-unmount scrollability cannot outlive the outgoing content and
   * the next content mount takes the initial-fire snap path.
   */
  resetContentGeometry(): void;
  /**
   * The reader left the bottom. Flag-only counterpart to `markAtBottom`.
   *
   * Escape is a reader fact, never derived from a placement: only reader
   * gestures (the intent machine, an overlay-scrollbar drag, a nested
   * clip gesture) and reader-asked navigation (a jump to an item, the
   * mid-thread anchor restore of a position the reader left) may call
   * this. A load, a fill or a restore never writes intent; a prepend that
   * lands under a following reader leaves them following, and asserting
   * escape there is what stranded the chip over a bottom-pinned viewport
   * and froze that state into the thread's scroll snapshot.
   *
   * Also (a) cancels any in-flight spring
   * chase and (b) clears any pending `armRestoreSnap()` consent — a
   * fresh escape invalidates a yet-to-be-consumed restore-snap.
   * `armRestoreSnap()` runs its own defensive escape through the same
   * intent-machine setter BEFORE arming, so its arm survives this clear
   * while any stale consent from an earlier path does not.
   */
  markEscaped(): void;
  /**
   * Re-arm the warm-up gate WITHOUT writing scrollTop or changing
   * intent / escape flags. Sets `isWarm` to false and restarts the
   * QUIET_MS / FAILSAFE_MS timers, exactly as `attach()` and
   * restore-reason `forceStick()` do.
   *
   * The use case is a consumer that needs `isWarm` to be false BEFORE
   * the next DOM flush, where calling `forceStick()` would be wrong
   * because it has unwanted side effects (writes scrollTop, clears
   * escape). Chat's MessageTimeline calls this from `$effect.pre` on
   * thread switch: contentEl and scrollEl don't change across switches
   * (so `attach()` early-returns), and the restore-effect `forceStick()`
   * runs in `$effect` which fires AFTER the DOM update — meaning the
   * first paint of the new thread would otherwise inherit the previous
   * thread's settled `isWarm=true`, defeating the cascade-hide gate.
   */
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
   * (wheel, key, touch, pointer gutter/middle-click, overlay scrollbar).
   */
  readonly readerInputRevision: number;
  /**
   * Author a relative coordinate-frame shift via `scrollBy({ top: delta, behavior: 'instant' })`
   * (e.g. ActivityRun prepend compensation) while keeping the ledger and
   * `downIntentShownEnd` in sync.
   */
  applyRelativeShift(
    delta: number,
    caller: 'activityRun.prepend' | 'preserveScrollAnchor',
    opts?: { skipClampAdjustment?: boolean },
  ): ScrollWriteOutcome;
  /**
   * Port for `OverlayScrollbar` so scrollbar drags, track clicks, and wheel
   * notches route through the single ledger and intent pipeline instead of
   * writing `scrollTop` directly.
   */
  readonly overlayScrollbarControl: OverlayScrollbarControl;
  /**
   * Current bounded position in content coordinates from the position ledger,
   * or null before the first write/observation.
   */
  knownScrollTop(): number | null;
  /**
   * Live scroll position resolved against any pending unacknowledged `scrollBy`
   * shift, for pre-mutation virtualizer anchoring (ResizeObserver / keyed splice).
   */
  liveScrollTopForMutation(): number | null;
  /**
   * Capture a monotonic shrink-clamp mark before a virtualizer queues a
   * negative shift so `applyEngineCompensation` deducts only browser clamps
   * witnessed after that mark (never stale clamps from unrelated shrinks).
   */
  captureShiftMark(): ScrollShiftMark;
  /**
   * Can this controller's scroller still consume `delta`? Read-free when
   * cached metrics are valid; falls back to DOM geometry before first sample.
   */
  canConsumeWheelDelta(delta: number): boolean;
  /**
   * Notify the controller that the consumer's `quietContextSignal`
   * changed — in either direction. On a truthy notify: no-op if already
   * warm or if no content delivery has been seen since the gate was
   * armed; otherwise, when engine-sourced settle evidence is already
   * held (window measured within epsilon — the priors-hit revisit), the
   * gate opens immediately ('settled'); when it isn't, the quiet timer
   * is (re)armed with the geometry-gated window — SETTLED_QUIET_MS once
   * the surface has held still, the conservative QUIET_MS while it is
   * still moving in large steps. On a falsy notify: an armed quiet
   * timer is DISARMED (presence-based signals go true→false when a
   * ChatMarkdown mounts after the timer armed — the settled-by-absence
   * license was withdrawn); with no timer armed it is a no-op.
   *
   * This is the seam for "I just learned async typesetting finished
   * mid-cascade" — the measurements-settle-first / signal-flips-later
   * ordering, where waiting out the original conservative window would
   * delay the reveal for no reason — and its inverse, "typesetting just
   * became possible after all".
   */
  notifyQuietContextSignalChanged(): void;
  /**
   * The timeline engine's compensation entry point. The engine never
   * writes scrollTop itself: TimelineVirtualizer forwards each
   * `EngineCompensation` observation here synchronously (same task as
   * the geometry change it compensates), the resolver's
   * `resolveEngineCompensation` decides, and the write goes through the
   * controller chokepoint (tagged like every controller write). Returns
   * true if a write landed — false only while detached, which needs no
   * follow-up: the engine re-reads the DOM offset from the next scroll
   * event, so an unapplied compensation cannot desync it.
   *
   * Reaches the virtualizer as `virtualizerHost.onCompensation`.
   */
  applyEngineCompensation(
    compensation: EngineCompensation,
    preTop?: number | null,
    clampMark?: ScrollShiftMark | null,
  ): boolean;
  /**
   * Perform a virtualizer-requested imperative scroll (the scrollToIndex
   * convergence passes) through the controller chokepoint, so the write
   * is tagged programmatic and can never be classified as user scroll
   * intent. Intent semantics stay with the caller: flip
   * `markEscaped` / `markAtBottom` alongside the navigation this
   * write serves.
   *
   * Reaches the virtualizer as `virtualizerHost.applyScrollTarget`.
   */
  applyScrollTarget(top: number): void;
  /**
   * The complete virtualizer wiring for this controller:
   * `<TimelineVirtualizer scrollHost={stick.virtualizerHost}>`. Stable for
   * the controller's lifetime. `trackReadingAnchor` answers `!isSticky`;
   * a surface with a different reading-anchor policy spreads this host and
   * replaces only that member.
   */
  readonly virtualizerHost: ControlledVirtualizerScrollHost;
  /**
   * External content-geometry entry (`externalContentGeometry` option):
   * one engine-sourced sample into the same delivery pipeline a contentEl
   * ResizeObserver fire takes — same observation shape, delivered by the
   * virtualizer post-flush (DOM consistent, pre-paint) so the pipeline's
   * geometry reads are live, one frame earlier than the RO and without
   * re-observing an element whose height the engine just wrote. The
   * sample's settle evidence additionally lets the warm gate reveal a
   * priors-hit revisit immediately (see observers.ts).
   *
   * Every consumer subscribes to the virtualizer instance
   * (`TimelineVirtualizerHandle.subscribeContentGeometry`) from an
   * effect ordered AFTER `attach`, because a sample delivered while the
   * controller is detached is lost and the source's dedupe never
   * re-offers it. Delivering while detached is therefore a contract
   * violation: it throws in dev/test and reports + drops in production.
   * The virtualizer deliberately has no fire-and-forget geometry prop —
   * that wiring is what silently lost the pre-attach sample.
   */
  deliverContentGeometry(sample: ContentGeometrySample): void;
}

export interface UseStickToBottomOptions {
  /**
   * Is live content still arriving on this surface? Called per-fire.
   *
   * This does NOT pick animation behavior — autonomous growth while
   * pinned at the bottom always glides (see resolver.ts
   * springGateIsOpen; the cases that must not animate are gated on warm
   * / width-reflow / reduced-motion instead). It answers "is more
   * content imminent?", which drives exactly two things:
   *
   *   - the spring's post-arrival sentinel, which keeps `springActive`
   *     true across inter-chunk gaps so mid-stream negative corrections
   *     stay absorbed instead of snapping;
   *   - `observe('live-content' | 'composer-geometry')`, where a
   *     viewport-height change during active output rides the in-flight
   *     glide but an idle composer resize stays pinned.
   *
   * Defaults to () => false: a surface that supplies none ends its
   * chase at arrival and takes the instant path for nudges.
   *
   * Chat's MessageTimeline and ActivityRun's clip both wire this to
   * `isLiveContentActive(performance.now(), <stamp>,
   * LIVE_CONTENT_ACTIVE_HOLD_MS)` over the pane's stamp.
   */
  liveContentActive?: () => boolean;
  /**
   * Optional consumer-supplied signal that the visible
   * async-typesetting context has settled (e.g. all currently-mounted
   * markdown renderer instances have signaled `onsettled` since the
   * warm gate was last armed). When truthy at the moment
   * `bumpQuietTimer` fires, the warm-gate quiet window is shortened
   * from QUIET_MS to SETTLED_QUIET_MS — we trust there is no late
   * typesetting wave still in flight that could land an RO event after
   * the gate lifts and produce a one-frame flicker. When falsy, the
   * conservative QUIET_MS is preserved.
   *
   * Read per-fire — this is not a subscription. To shorten an existing
   * timer mid-flight (signal flipped truthy AFTER a 100ms bump), the
   * consumer should call `notifyQuietContextSignalChanged()`.
   *
   * Defaults to undefined (preserves existing QUIET_MS behavior for
   * surfaces that have no async-typesetting signal, such as the review
   * pane's ReviewCILogView).
   */
  quietContextSignal?: () => boolean;
  /**
   * Invoked every time the warm-up gate is armed (`attach()`, `armWarmup()`,
   * or `forceStick({ reason: 'restore' })`), so consumers with external
   * typesetting-settled flags (e.g. `anyMarkdownSettledSinceArm`) reset
   * uniformly across every warmup entry point.
   */
  onWarmupArmed?: () => void;
  /**
   * When true, the controller creates NO contentEl ResizeObserver: the
   * consumer's virtualizer is the content-geometry source and delivers
   * `ContentGeometrySample`s through `deliverContentGeometry`. Chat's
   * MessageTimeline sets this — the engine's spacer height IS the content
   * height, so a second observer on the same element would just re-read
   * layout one frame later. Surfaces without a virtualizer (an activity
   * run's nested controller) leave it unset and keep the RO-backed source.
   *
   * The option and `deliverContentGeometry` come as a pair:
   * delivering a sample without the option throws (the RO would
   * double-report every height change).
   */
  externalContentGeometry?: boolean;
  /**
   * When true on an RO-backed surface (ActivityRun's clip), the controller
   * observes both `contentEl` and `scrollEl` for viewport/cap resizes and
   * reuses the cached bottom target and scrollTop on spring frames instead of
   * forcing `scrollHeight`/`clientHeight` reads on every rAF tick. Sentinel
   * arrival checks and write-refusal retries still force a fresh DOM read.
   */
  cacheObservedBottomTarget?: boolean;
  /**
   * Runs after each content-geometry delivery has updated scroll ownership
   * and applied any resulting position write. Use this to feed secondary
   * geometry consumers without attaching another ResizeObserver to the same
   * content subtree. The callback is imperative and does not imply a Svelte
   * subscription.
   */
  onContentGeometryProcessed?: (scrollable: boolean, metrics?: ScrollMetrics) => void;
  /**
   * Every chokepoint write, reported with the browser-rounded readback and
   * semantic kind so virtualizers keep offsets coherent without guessing
   * takeover from raw offset differences.
   */
  onScrollTopWritten?: (top: number, kind?: ScrollWriteKind) => void;
  /**
   * Fired on every attributed outer-scroller reader gesture (never pinch-zoom,
   * plain typing, or nested-scroller gestures). Lets timeline paging/restore
   * share the controller's single attributed input pipeline instead of binding
   * duplicate listeners.
   */
  onAttributedReaderInput?: (input: AttributedReaderInput) => void;
}
