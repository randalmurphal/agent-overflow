// Layout can request a pin or a chase. It cannot change who owns the viewport.
// The controller samples layout and time before calling these pure functions.

// Spring arrival band: distance ≤1px from target counts as "at target".
// Shared by the overshoot guard here, the spring's arrival check, and
// the exact-arrival write suppression in the controller.
export const ARRIVAL_DISTANCE_PX = 1;

// Maximum distance a resume or reconnect catch-up glides instead of snapping
// cleanly to the bottom (~4-6 lines, capped at 25% of the usable viewport).
export const CATCHUP_GLIDE_MAX_PX = 160;
export const CATCHUP_GLIDE_MAX_VIEWPORT_RATIO = 0.25;

export function catchupGlideLimitPx(viewport: number): number {
  if (viewport <= 0) return 0;
  return Math.min(CATCHUP_GLIDE_MAX_PX, viewport * CATCHUP_GLIDE_MAX_VIEWPORT_RATIO);
}

/**
 * Decide how a following surface lands after a reconnect or background-resume
 * catch-up epoch settles. Requires either content growth or structural/chase
 * change so pure viewport shrinkage (e.g. the keyboard) never glides. Glides
 * only when the measured distance to the bottom fits within a few lines;
 * snaps cleanly for larger distances or reduced motion.
 */
export function resolveReconnectCatchup(input: {
  eligible: boolean;
  growth: number;
  distance: number;
  viewport: number;
  reducedMotion: boolean;
  hadChange?: boolean;
}): 'none' | 'snap' | 'glide' {
  if (
    !input.eligible
    || input.viewport <= 0
    || (input.growth <= 0 && !input.hadChange)
    || input.distance <= ARRIVAL_DISTANCE_PX
  ) return 'none';
  return input.distance > catchupGlideLimitPx(input.viewport) || input.reducedMotion
    ? 'snap'
    : 'glide';
}

// Auto-follow landing band: a down gesture that asked for more travel than
// this may land within this many pixels of the bottom and re-stick (a
// smaller one must reach the bottom clamp; see `downLandingTolerancePx` in
// intent.ts). The same tolerance decides "the DOM is already pinned" for the
// engine compensation resolver's anchor-redirect. Tolerates row-height
// estimation and scrollTop rounding that routinely land 1-3px short during
// streaming.
export const AUTO_FOLLOW_BOTTOM_EPSILON_PX = 4;

// Ignore fractional-DPR content-box wobble while resting at the bottom.
export const IDLE_REPIN_DEADBAND_PX = AUTO_FOLLOW_BOTTOM_EPSILON_PX;

// A spring absorbs small stream reflows. Large collapses land immediately.
export const SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX = 50;

/** |a - b| within the shared 1px arrival band. */
export function withinArrivalBand(a: number, b: number): boolean {
  return Math.abs(a - b) <= ARRIVAL_DISTANCE_PX;
}

// Controller state the delivery decision depends on, sampled at the top
// of the ResizeObserver callback.
export interface ResolverState {
  following: boolean;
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
  /** Height change in px. A committed shift can leave total height unchanged. */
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
   * same effect (sync-pin, never glide).
   */
  pinnedRemeasureActive: boolean;
  /** OS prefers-reduced-motion OR the app's low-power setting — the
   * controller feeds this from its combined motionReduced() gate. */
  prefersReducedMotion: boolean;
}

// Attach has no prior height. A following surface opens at its end
// even if a layout pause spans the first paint.
export interface ContentFirstObservation {
  kind: 'first';
}

export type ContentObservation = ContentDeltaObservation | ContentFirstObservation;

export type ContentWriteCaller =
  | 'contentRO.firstFire'
  | 'contentRO.overshoot'
  | 'contentRO.positiveDelta'
  | 'contentRO.sameHeightShift'
  | 'contentRO.negativeDelta'
  | 'contentRO.negativeDeltaReflow'
  | 'contentRO.oscillationSnap';

// An overshoot correction can precede a glide in the same delivery.
// Every other synchronous pin settles the delivery on its own.
export type ContentDecision =
  | { pin: ContentWriteCaller | null; spring: null }
  | { pin: 'contentRO.overshoot' | null; spring: 'start' | 'retarget' };

export function resolveContentDelivery(
  state: ResolverState,
  obs: ContentObservation,
): ContentDecision {
  if (obs.kind === 'first') {
    return {
      pin: state.following ? 'contentRO.firstFire' : null,
      spring: null,
    };
  }

  const { delta, scrollTop, target } = obs;
  if (!state.following || state.paused) return { pin: null, spring: null };

  // A running spring absorbs small corrections. A large collapse must
  // immediately put the viewport back inside the new range.
  const overshoot = scrollTop - target;
  const pin = overshoot > ARRIVAL_DISTANCE_PX
    && (!state.springActive || overshoot > SPRING_OVERSHOOT_INSTANT_SNAP_THRESHOLD_PX)
    ? 'contentRO.overshoot' : null;

  // Only a witnessed native clamp can strand a parked spring across
  // shrink and regrowth. A head splice can produce the same distances.
  if (!pin && state.springActive && state.sentinelEntryTarget >= 0
    && state.sentinelClampWitnessed
    && withinArrivalBand(target, state.sentinelEntryTarget)
    && !withinArrivalBand(scrollTop, state.sentinelEntryTarget)) {
    return { pin: 'contentRO.oscillationSnap', spring: null };
  }

  if (!state.springActive && Math.abs(overshoot) <= IDLE_REPIN_DEADBAND_PX) {
    return { pin, spring: null };
  }

  const growth = delta > 0;
  const reflow = obs.widthReflowActive || obs.pinnedRemeasureActive;
  // Replacing a long tail can move the bottom ahead while total height shrinks.
  const append = state.structuralAppendPending && target - scrollTop > ARRIVAL_DISTANCE_PX;
  if ((growth || append) && state.warm && !reflow && !obs.prefersReducedMotion) {
    return { pin, spring: 'start' };
  }

  if (growth) return { pin: 'contentRO.positiveDelta', spring: null };
  // A shrink can be the correction half of an append. Keep the glide
  // unless layout requires an immediate pin.
  if (state.springActive && !reflow) return { pin, spring: 'retarget' };
  if (delta === 0) return { pin: 'contentRO.sameHeightShift', spring: null };
  return {
    pin: obs.widthReflowActive ? 'contentRO.negativeDeltaReflow' : 'contentRO.negativeDelta',
    spring: null,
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
  if (!state.warm || !state.following || state.paused) {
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
