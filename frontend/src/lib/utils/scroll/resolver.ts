// Pure decision core for the sticky-bottom scroll controller
// (scroll/index.svelte.ts). Stage 2 of the scroll
// re-architecture (docs/architecture/scroll-rearchitecture-plan.md):
// the controller gathers observations (DOM reads, sampled options,
// clocks) and applies effects (scrollTop writes, spring lifecycle,
// intent flags); every DECISION about a content-resize delivery lives
// here as a pure function so the full state × observation matrix is
// unit-testable without timer choreography.
//
// Contract with the controller:
// - At most ONE write per delivery. The legacy controller could write
//   twice per ResizeObserver delivery (overshoot snap, then pin) — both
//   writes always carried the same cached bottom target, so collapsing
//   them is value-identical; only the intermediate token/trace pair
//   disappears. The caller label on the collapsed write is the label
//   of the LAST branch that would have written, i.e. the write that
//   actually landed.
// - The reducer never reads the DOM or the clock. Anything time- or
//   layout-dependent is sampled into the observation by the controller.

// Spring arrival band: distance ≤1px from target counts as "at target".
// Shared by the overshoot guard here, the spring's arrival check, and
// the exact-arrival write suppression in the controller.
export const ARRIVAL_DISTANCE_PX = 1;

/** Recovery is the only growth boundary allowed to skip a large glide.
 * Compare content growth, not viewport shrinkage (e.g. the keyboard). */
export function resolveReconnectCatchup(input: {
  eligible: boolean;
  growth: number;
  distance: number;
  viewport: number;
  reducedMotion: boolean;
}): 'none' | 'snap' | 'glide' {
  if (!input.eligible || input.viewport <= 0 || input.growth <= 0 || input.distance <= ARRIVAL_DISTANCE_PX) return 'none';
  return input.growth > input.viewport || input.reducedMotion ? 'snap' : 'glide';
}

// Auto-follow landing band: a down gesture that asked for more travel than
// this may land within this many pixels of the bottom and re-stick (a
// smaller one must reach the bottom clamp; see `downLandingTolerancePx` in
// intent.ts). The same tolerance decides "the DOM is already pinned" for the
// engine compensation resolver's anchor-redirect. Tolerates row-height
// estimation and scrollTop rounding that routinely land 1-3px short during
// streaming.
export const AUTO_FOLLOW_BOTTOM_EPSILON_PX = 4;

// Idle re-pin deadband. Once the spring has settled (no spring active) and
// scrollTop is already within this many px of the bottom target, a nonzero
// content-height delta is treated as fractional-DPR wobble — not real growth —
// and the re-pin is skipped, breaking the idle viewport-vibration limit cycle
// at its source. Value: large enough to clear the observed ~2px idle flip with
// margin, small enough to stay well below the ≥~line-height gap of genuine
// catch-up growth. Defined AS AUTO_FOLLOW_BOTTOM_EPSILON_PX — "close enough
// to count as at-bottom" and "close enough not to fight a wobble" are the
// same tolerance, and the alias keeps them from drifting apart. Full
// mechanism (fractional-DPR X.5-boundary height flip → moving target →
// self-sustaining ±2px cycle) + the capture it was root-caused from:
// docs/architecture/settle-flicker-analysis.md.
//
// Carried as an explicit reducer branch per the Stage-2 plan; deletable
// later only with a fresh idle fractional-DPR capture proving the flip
// driver is gone.
export const IDLE_REPIN_DEADBAND_PX = AUTO_FOLLOW_BOTTOM_EPSILON_PX;

// Overshoot magnitude at which the delivery resolver snaps scrollTop
// instantly even while a spring chase is in flight. Second policy
// consumer: the controller's live-content observation path (internal
// notifyLiveContentMaybeGrew) mirrors the same absorb-below/snap-above
// split for its structural nudges — a
// change here applies to both. Small overshoots
// (≤ this) come from transient streamdown re-renders —
// parseIncompleteMarkdown auto-balancing unclosed code fences /
// backticks / lists momentarily shrinks scrollHeight by a handful of
// pixels — and snapping for them produced the user-visible "viewport
// jumps upward then springs back" regression on plain-text streams.
// Large overshoots (virtualizer measurement mis-corrections, content
// collapse) still snap instantly so the user doesn't watch the viewport
// drift down across many frames.
export const SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX = 50;

/** |a - b| within the shared 1px arrival band. */
export function withinArrivalBand(a: number, b: number): boolean {
  return Math.abs(a - b) <= ARRIVAL_DISTANCE_PX;
}

// Controller state the delivery decision depends on, sampled at the top
// of the ResizeObserver callback.
export interface ResolverState {
  /** Intent flag: "we want to be glued to the bottom" (isAtBottomState). */
  isAtBottom: boolean;
  /** Geometric ≤70px near-bottom band (isNearBottomState, post-refresh). */
  isNearBottom: boolean;
  /** User explicitly escaped bottom follow. */
  escaped: boolean;
  /** An auto-scroll pause lease is held (pauseDepth > 0). */
  paused: boolean;
  /** Warm-up (quiescence) gate has cleared. */
  warm: boolean;
  /**
   * A spring chase or sentinel is in flight (the controller's
   * `springToken !== 0`; sampled by `resolverStateSnapshot` in
   * scroll/index.svelte.ts).
   */
  springActive: boolean;
  /** setEscapedFromLock(true) requested the spring to stop. */
  springStopRequested: boolean;
  /**
   * The structural-append one-shot window is open (spring.
   * structuralAppendPending(): a wire append / reveal release armed
   * within the last 250ms). The append's growth is owed a glide, so
   * bottom-seeking instant writes must yield — see the anchor-redirect
   * tier in resolveEngineCompensation.
   */
  structuralAppendPending: boolean;
  /**
   * Bottom target captured when the spring sentinel was first entered,
   * rebased by the sampler for any clientHeight change since entry (so
   * comparing it against the current target compares CONTENT heights —
   * a viewport resize mid-sentinel must not make an appended row look
   * like an oscillation restore); -1 when not sentinel-idle. Drives the
   * stranded-oscillation recovery.
   */
  sentinelEntryTarget: number;
  /**
   * Clamp evidence from the provenance ledger
   * (spring.sentinelClampWitnessed()): unexplained scrollTop movement —
   * beyond the last authored write's readback / last classified user
   * scroll — was witnessed since the sentinel entered. The
   * stranded-oscillation recovery requires it: a baseline match alone
   * is a numeric shape an authored head-splice displacement also
   * produces, and snapping for one stomps the glide its hidden growth
   * is owed (bug-report-20260801T213259Z). Always false when no
   * sentinel is armed.
   */
  sentinelClampWitnessed: boolean;
}

// Per-delivery inputs the controller samples alongside the state. The
// clock-dependent option read (the reduced-motion media query) is
// sampled once per delivery so the decision is reproducible.
export interface ContentDeltaObservation {
  kind: 'delta';
  /** Nonzero contentRO height delta (zero deltas never reach the resolver). */
  delta: number;
  /** scrollTop read at delivery time, before any write this decision makes. */
  scrollTop: number;
  /** Bottom target (scrollHeight - clientHeight), cached once per delivery. */
  target: number;
  /**
   * A content-column width change is active (this delivery or within the
   * reflow settle window): the height delta is layout correction for
   * already-rendered content, so it sync-pins even in spring mode.
   */
  widthReflowActive: boolean;
  /**
   * A displaced pinned-remeasure redirect landed within the last settle
   * window (the controller's `applyEngineCompensation` opened it when an
   * `engine.anchorRedirect` write had to recover a pinned viewport from a
   * large remeasure displacement): the surface is mid measurement-
   * correction wave, so a height delta is layout correction for
   * already-rendered content — same classification as `widthReflowActive`,
   * same effect (sync-pin, never glide). Positive signal carried by the
   * correction itself, deliberately NOT a liveness/recency guess (see the
   * springGateIsOpen comment on why those were rejected).
   */
  pinnedRemeasureActive: boolean;
  /** OS prefers-reduced-motion OR the app's low-power setting — the
   * controller feeds this from its combined motionReduced() gate. */
  prefersReducedMotion: boolean;
}

// The very first contentRO fire after attach has no height baseline:
// snap to bottom if the intent flags say so (matches upstream's
// `initial` behavior when isAtBottom starts true). Note there is
// deliberately NO pause gate on this path — a lease held across attach
// must not leave the first paint mid-thread.
export interface ContentFirstObservation {
  kind: 'first';
}

export type ContentObservation = ContentDeltaObservation | ContentFirstObservation;

export type ContentWriteCaller =
  | 'contentRO.firstFire'
  | 'contentRO.overshoot'
  | 'contentRO.positiveDelta'
  | 'contentRO.negativeDelta'
  | 'contentRO.negativeDeltaReflow'
  | 'contentRO.oscillationSnap';

// An overshoot correction can precede a glide in the same delivery.
// Every other synchronous pin settles the delivery on its own.
export type ContentDecision =
  | { pin: ContentWriteCaller | null; spring: null; setIsAtBottom: boolean }
  | { pin: 'contentRO.overshoot' | null; spring: 'start'; setIsAtBottom: boolean }
  | { pin: 'contentRO.overshoot' | null; spring: 'retarget'; setIsAtBottom: true };

// Growth follows intent even when the last streaming stamp has expired.
// Mount and reflow gates belong to the delivery that knows what changed.
export interface SpringGateInputs {
  springStopRequested: boolean;
  paused: boolean;
  isAtBottom: boolean;
  escaped: boolean;
  /** OS prefers-reduced-motion OR the app's low-power setting. */
  prefersReducedMotion: boolean;
}

export function springGateIsOpen(s: SpringGateInputs): boolean {
  return !s.springStopRequested
    && !s.paused
    && s.isAtBottom
    && !s.escaped
    && !s.prefersReducedMotion;
}

// Stranded-at-bottom oscillation: a row ABOVE the viewport transiently
// shrank and regrew while the spring sat sentinel-idle at the bottom —
// a windowing remount/remeasure of a replaced element, e.g. an image
// user-message row scrolled out of the live window. The virtualizer
// sizes its container explicitly (`contain: size` + `height:
// <totalSize>px`), so the dip is the contentEl height the controller
// observes. While pinned
// at the exact bottom, the browser SYNCHRONOUSLY clamps scrollTop down
// during the dip (a native operation no write gate can see); the regrow
// restores the target to exactly the sentinel-entry value, leaving
// scrollTop stranded below the restored bottom. Recovery is an instant
// snap — a spring chase for zero net content change is a visible
// artifact. Genuine new growth (target beyond the sentinel entry) still
// spring-chases, and active chases are untouched. The arrival-band
// stranded check ignores sub-pixel rounding between the browser-rounded
// scrollTop readback and the computed target.
//
// The clamp is EVIDENCED, not inferred: `sentinelClampWitnessed` comes
// from the provenance ledger (the chokepoint's authored-write readback
// plus classified user scrolls), which witnessed scrollTop at a value no
// write explains. Requiring it keeps authored displacements with the
// same numeric shape — a head-splice compensation holding its anchor
// while the hidden growth is owed a glide — out of the snap
// (bug-report-20260801T213259Z).
//
// Call-site map: ONLY the delivery resolver uses this predicate
// (synchronous, same-frame recovery — rAF callbacks fire BEFORE
// ResizeObserver callbacks within a frame, so RO-side recovery is the
// one that avoids painting the stranded frame;
// bug-report-20260615T182227Z was the ~37px one-frame jolt of the late
// tick-side snap). The spring tick's rAF-side recovery DELIBERATELY
// keeps its own inline check with different semantics: it triggers on
// exact inequality (`current !== target`) filtered by arrival-readback
// acceptance, not this predicate's 1px stranded band — engines that
// reject an exact max-scrollTop write by one CSS pixel must not
// re-snap every sentinel tick. Do not "unify" the two without
// reconciling that difference. The tick side survives Stage 2 as the
// fallback for strand-and-restore cycles that produce no contentRO
// delivery (clientHeight-driven target moves, forced-layout clamps
// with net-zero height delta); whether it can be deleted outright is a
// Stage-2 UNKNOWN awaiting capture evidence (plan §3).
export function isSentinelOscillationStranded(s: {
  springActive: boolean;
  sentinelEntryTarget: number;
  sentinelClampWitnessed: boolean;
  isAtBottom: boolean;
  escaped: boolean;
  paused: boolean;
  scrollTop: number;
  target: number;
}): boolean {
  return s.springActive
    && s.sentinelEntryTarget >= 0
    && s.sentinelClampWitnessed
    && s.isAtBottom
    && !s.escaped
    && !s.paused
    && withinArrivalBand(s.target, s.sentinelEntryTarget)
    && !withinArrivalBand(s.scrollTop, s.sentinelEntryTarget);
}

export function resolveContentDelivery(
  state: ResolverState,
  obs: ContentObservation,
): ContentDecision {
  if (obs.kind === 'first') {
    return {
      pin: state.isAtBottom && !state.escaped ? 'contentRO.firstFire' : null,
      spring: null,
      setIsAtBottom: false,
    };
  }

  const { delta, scrollTop, target } = obs;
  if (state.escaped || state.paused) return { pin: null, spring: null, setIsAtBottom: false };

  // A running spring absorbs small corrections. A large collapse must
  // immediately put the viewport back inside the new range.
  const overshoot = scrollTop - target;
  const pin = overshoot > ARRIVAL_DISTANCE_PX
    && (!state.springActive || overshoot > SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX)
    ? 'contentRO.overshoot' : null;

  if (!pin && isSentinelOscillationStranded({
    springActive: state.springActive,
    sentinelEntryTarget: state.sentinelEntryTarget,
    sentinelClampWitnessed: state.sentinelClampWitnessed,
    isAtBottom: state.isAtBottom,
    escaped: state.escaped,
    paused: state.paused,
    scrollTop,
    target,
  })) {
    return { pin: 'contentRO.oscillationSnap', spring: null, setIsAtBottom: false };
  }

  // Ignore fractional content-box wobble at rest. A shrink near the
  // bottom can restore follow intent even if the reader was just off it.
  const shrink = delta < 0 && (state.isAtBottom || state.isNearBottom);
  const growth = delta > 0 && state.isAtBottom;
  if ((!shrink && !growth) || (!state.springActive && Math.abs(overshoot) <= IDLE_REPIN_DEADBAND_PX)) {
    return { pin, spring: null, setIsAtBottom: false };
  }

  const reflow = obs.widthReflowActive || obs.pinnedRemeasureActive;
  // Replacing a long tail can move the bottom ahead while total height shrinks.
  const append = state.structuralAppendPending && target - scrollTop > ARRIVAL_DISTANCE_PX;
  if ((growth || append) && state.warm && !reflow && springGateIsOpen({
    springStopRequested: state.springStopRequested,
    paused: state.paused,
    isAtBottom: state.isAtBottom,
    escaped: state.escaped,
    prefersReducedMotion: obs.prefersReducedMotion,
  })) {
    return { pin, spring: 'start', setIsAtBottom: shrink };
  }

  if (growth) return { pin: 'contentRO.positiveDelta', spring: null, setIsAtBottom: false };
  // A shrink can be the correction half of an append. Keep the glide
  // unless layout requires an immediate pin.
  if (state.springActive && !reflow) return { pin, spring: 'retarget', setIsAtBottom: true };
  return {
    pin: obs.widthReflowActive ? 'contentRO.negativeDeltaReflow' : 'contentRO.negativeDelta',
    spring: null,
    setIsAtBottom: true,
  };
}

export type EngineWriteCaller = 'engine.compensation' | 'engine.anchorRedirect';

export interface EngineCompensationObservation {
  /** What moved: an above-viewport remeasure or a head splice. */
  kind: 'remeasure-above' | 'head-splice';
  /** Absolute target offset the engine computed (current offset + delta). */
  target: number;
  /** Live DOM scrollTop at delivery. */
  scrollTop: number;
  /** The controller's own bottom pin target (scrollHeight - clientHeight). */
  bottomTarget: number;
}

export function resolveEngineCompensation(
  state: ResolverState,
  obs: EngineCompensationObservation,
): EngineWriteCaller {
  if (obs.kind === 'head-splice') {
    return 'engine.compensation';
  }
  if (!state.warm || !state.isAtBottom || state.escaped || state.paused) {
    return 'engine.compensation';
  }
  const domAlreadyPinned =
    obs.bottomTarget - obs.scrollTop <= AUTO_FOLLOW_BOTTOM_EPSILON_PX;
  const movesAwayFromBottom =
    obs.bottomTarget - obs.target > AUTO_FOLLOW_BOTTOM_EPSILON_PX;
  // Remeasurement may displace an idle pinned reader far from the new
  // bottom. Redirect that correction, but preserve remaining glide distance
  // during an append or an active chase away from the bottom.
  if (
    (domAlreadyPinned || !state.springActive)
    && movesAwayFromBottom
    && !state.structuralAppendPending
  ) {
    return 'engine.anchorRedirect';
  }
  return 'engine.compensation';
}
