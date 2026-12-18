// Workflow follow tracks the frontier with its own easing. The installed
// scroller owns input and writes together. Only the chip re-engages follow.
// See docs/architecture/workflow-run-map.md §9.

import { flushSync } from 'svelte';
import { createLifetime, type Lifetime } from '../../utils/lifetime';
import { placeScrollTop, shiftWithContent, travelSinceLayout } from '../../utils/scroll/ledger';
import { TouchDrag } from '../../utils/scroll/readerInput';
import { motionReduced } from '../../utils/reducedMotion';
import {
  BAND_REST_FRACTION,
  canScroll,
  hasSelectionInside,
  inBand,
  isOffscreen,
  maxScrollTop,
  pickAnchor,
  restingScrollTop,
} from './runMapGeometry';

export { BAND_REST_FRACTION };

export const GLIDE_DURATION_MS = 250;
/** §9.12 rate contract: end-to-start spacing for resize recomputation. */
export const RESIZE_MIN_INTERVAL_MS = 100;
// The chip offers a jump exactly when that jump would move the map.
export const MIN_GLIDE_DISTANCE_PX = 1;
const MIN_ANCHOR_DELTA_PX = 0.5;

const UP_KEYS: ReadonlySet<string> = new Set(['PageUp', 'ArrowUp', 'Home']);

export type RunMapScrollCause = 'place' | 'jump' | 'follow' | 'compensate';

export interface RunMapScrollWrite {
  readonly top: number;
  readonly cause: RunMapScrollCause;
}

export interface RunMapFollowDeps {
  /** DOM element of the current follow target; null before it renders. */
  followTargetEl: () => HTMLElement | null;
  /** True when the run opened in a running state (§9.4). */
  followDefault: () => boolean;
  onWrite?: (write: RunMapScrollWrite) => void;
}

export interface RunMapFollow {
  /** Reactive: is follow tracking the frontier right now. */
  readonly engaged: boolean;
  /**
   * Reactive: show the `now ▸` chip — while engaged, when the target is
   * off-screen; while disengaged, only when a click would actually travel.
   */
  readonly chipVisible: boolean;
  /** Chip click: engage follow and glide the target into view. */
  engage(): void;
  /** §9.5 — pre-paint placement. Never animates, whatever motion says. */
  placeOnOpen(): void;
  /** Call when the follow target key changes (frontier advanced, wave folded). */
  onFollowTargetChanged(): void;
  /** §9.7 — run a map-initiated layout mutation holding the reader's anchor. */
  holdAnchor<T>(mutate: () => T): T;
  /** Measure before a model swap. Release once after the same scroller flushes. */
  captureAnchor(): () => void;
  attach(el: HTMLElement): () => void;
}

interface Glide {
  cause: 'follow' | 'jump';
  from: number;
  to: number;
  position: number;
  start: number | null;
}

export function createRunMapFollow(deps: RunMapFollowDeps): RunMapFollow {
  let engaged = $state(false);
  let chipVisible = $state(false);

  let glideFrame: number | null = null;
  let glide: Glide | null = null;

  /** The one pending chip refresh; scroll events coalesce onto it. */
  let scrollFrame: number | null = null;

  const touch = new TouchDrag();

  let installed: { el: HTMLElement; life: Lifetime } | undefined;
  let resizeCooldown: (() => void) | null = null;
  let resizePending = false;

  function writeScrollTop(el: HTMLElement, target: number, motion: 'place' | 'compensate' | Glide): void {
    const before = el.scrollTop;
    // A glide owns only the displacement along its curve. Native travel
    // can reach the surface before the input event cancels this frame.
    const goal = typeof motion === 'string' ? target : before + (target - motion.position);
    const next = Math.max(0, Math.min(maxScrollTop(el), goal));
    if (!Number.isFinite(next)) return;
    if (motion === 'place') placeScrollTop(el, next);
    else shiftWithContent(el, next - before);
    if (typeof motion !== 'string') motion.position += el.scrollTop - before;
    deps.onWrite?.({ top: next, cause: typeof motion === 'string' ? motion : motion.cause });
  }

  function cancelGlide(): void {
    if (glideFrame !== null) cancelAnimationFrame(glideFrame);
    glideFrame = null;
    glide = null;
  }

  function onGlideFrame(ts: number): void {
    glideFrame = null;
    const el = installed?.el;
    if (!el || !glide) {
      glide = null;
      return;
    }
    if (glide.start === null) {
      glide.start = ts;
      glideFrame = requestAnimationFrame(onGlideFrame);
      return;
    }
    const t = Math.min(1, Math.max(0, (ts - glide.start) / GLIDE_DURATION_MS));
    const eased = 1 - (1 - t) ** 3;
    writeScrollTop(el, glide.from + (glide.to - glide.from) * eased, glide);
    if (t < 1) {
      glideFrame = requestAnimationFrame(onGlideFrame);
      return;
    }
    glide = null;
    refreshChip();
  }

  function startGlide(el: HTMLElement, to: number, cause: Glide['cause']): void {
    const from = el.scrollTop;
    if (Math.abs(to - from) < MIN_GLIDE_DISTANCE_PX) {
      cancelGlide();
      refreshChip();
      return;
    }
    const next: Glide = { from, to, cause, start: null, position: from };
    if (motionReduced()) {
      cancelGlide();
      writeScrollTop(el, to, next);
      refreshChip();
      return;
    }
    glide = next;
    if (glideFrame === null) glideFrame = requestAnimationFrame(onGlideFrame);
  }

  /**
   * The one follow decision, shared by every trigger that can move the
   * frontier under the reader (target change, container resize): glide
   * only while engaged, only when the target has left the band, and
   * never out from under a live selection.
   */
  function followBandCheck(): void {
    const el = installed?.el;
    const target = deps.followTargetEl();
    if (!engaged || !el || !target) return;
    if (inBand(el, target) || hasSelectionInside(el)) return;
    startGlide(el, restingScrollTop(el, target), 'follow');
  }

  // ===== Chip =====

  /**
   * Would engaging actually take the reader anywhere?
   *
   * The predicate is TRAVEL, and deliberately neither of the other two rect
   * questions on this surface: `inBand` is NARROWER than "the click would do
   * nothing" (a target sitting visibly below the band still has a rest line to
   * be glided to, so a band test hides a chip that had somewhere to go), and
   * `isOffscreen` is WIDER (a resting position clamped against the end of the
   * document leaves an off-screen target with nowhere to travel, and the click
   * would still do nothing). `restingScrollTop` is the exact number `engage`
   * hands the glide and `MIN_GLIDE_DISTANCE_PX` is the exact threshold the glide
   * refuses to write below, so this is true precisely when a chip click would
   * move the viewport — the affordance and the action cannot drift apart.
   */
  function engageWouldTravel(el: HTMLElement, target: HTMLElement): boolean {
    return Math.abs(restingScrollTop(el, target) - el.scrollTop) >= MIN_GLIDE_DISTANCE_PX;
  }

  function refreshChip(): void {
    // A chip offering to re-engage a follow that cannot write, on a surface
    // with no listeners, is an affordance for nothing.
    const el = installed?.el;
    const target = deps.followTargetEl();
    if (!el || !target) {
      chipVisible = false;
      return;
    }
    // Two different questions, deliberately. While ENGAGED the chip is the
    // recovery from a target that drifted out of sight under a follow that is
    // already on. While DISENGAGED it is an OFFER TO TRAVEL, and an offer that
    // would move nothing must not render: the reader who scrolled back down to
    // the marker is already looking at where a click would put them, and
    // re-engagement on its own has nothing for them to see (§9.10).
    //
    // Hiding it is not a re-engagement (§9.3): `engaged` is untouched here, so
    // the run advancing off-screen brings the same offer straight back.
    chipVisible = engaged ? isOffscreen(el, target) : engageWouldTravel(el, target);
  }

  // ===== Escape (event-sourced only) =====

  function escape(): void {
    const el = installed?.el;
    // Nothing to escape from on a surface that cannot scroll — and the
    // chip that would appear would be pure noise.
    if (!el || !canScroll(el) || !engaged) return;
    engaged = false;
    cancelGlide();
    refreshChip();
  }

  function onWheel(e: WheelEvent): void {
    if (e.ctrlKey || e.deltaY === 0) return;
    if (e.deltaY < 0) escape();
  }

  function onKeydown(e: KeyboardEvent): void {
    if (UP_KEYS.has(e.key)) escape();
  }

  function onTouchStart(e: TouchEvent): void {
    touch.reset(e.touches[0]);
  }

  function onTouchMove(e: TouchEvent): void {
    const dy = touch.move(e.touches[0]);
    if (typeof dy === 'number' && dy > 0) escape();
  }

  function onTouchEnd(): void {
    touch.reset();
  }

  function onPointerDown(e: PointerEvent): void {
    const el = installed?.el;
    if (!el) return;
    if (e.button === 1) {
      // Middle-click autoscroll: always intent, gutter or not.
      escape();
      return;
    }
    if (e.button !== 0 || e.isPrimary === false) return;
    const gutter = el.offsetWidth - el.clientWidth;
    if (gutter <= 0) return;
    const rect = el.getBoundingClientRect();
    const rtl = window.getComputedStyle?.(el).direction === 'rtl';
    const inGutter = rtl ? e.clientX <= rect.left + gutter : e.clientX >= rect.right - gutter;
    if (inGutter) escape();
  }

  /**
   * Scroll events are the one input that never escapes: a programmatic
   * write and a finger are indistinguishable here. Geometry is never
   * intent — it only tells the chip where the target ended up.
   *
   * Coalesced onto a frame: a trackpad flick delivers scroll events far
   * faster than the compositor paints, and every one of them would
   * otherwise cost the chip's three `getBoundingClientRect` reads. The
   * chip answers a question about the CURRENT frame, so measuring once
   * per frame is the whole answer — and the glide's own writes raise
   * scroll events too, which is precisely the burst worth collapsing.
   */
  function onScroll(): void {
    if (scrollFrame !== null) return;
    scrollFrame = requestAnimationFrame(() => {
      scrollFrame = null;
      refreshChip();
    });
  }

  function cancelScrollFrame(): void {
    if (scrollFrame === null) return;
    cancelAnimationFrame(scrollFrame);
    scrollFrame = null;
  }

  // ===== Resize (§9.12) =====

  function runResize(): void {
    resizePending = false;
    refreshChip();
    // While disengaged this writes nothing, deliberately: the reader owns
    // the viewport, and a reflow we did not cause is the browser's to
    // absorb. Re-anchoring it would be a write with no cause they can name.
    followBandCheck();
    // End-to-start spacing: the cooldown starts after the work, so live
    // dragging can never queue recomputation faster than it completes.
    resizeCooldown = installed?.life.timeout(() => {
      resizeCooldown = null;
      if (resizePending) runResize();
    }, RESIZE_MIN_INTERVAL_MS) ?? null;
  }

  function onResize(): void {
    if (resizeCooldown !== null) {
      resizePending = true;
      return;
    }
    runResize();
  }

  // ===== Public surface =====

  function engage(): void {
    if (!installed) return;
    engaged = true;
    const { el } = installed;
    const target = deps.followTargetEl();
    if (target) startGlide(el, restingScrollTop(el, target), 'jump');
    refreshChip();
  }

  function placeOnOpen(): void {
    if (!installed) return;
    engaged = deps.followDefault();
    cancelGlide();
    const { el } = installed;
    const target = deps.followTargetEl();
    writeScrollTop(el, engaged && target ? restingScrollTop(el, target) : 0, 'place');
    refreshChip();
  }

  function onFollowTargetChanged(): void {
    // Whatever the band check decides next, a glide already in flight is aimed
    // at where the PREVIOUS target sat, and that destination no longer
    // describes anything. Cancelling it FIRST — including on the branch where
    // the new target needs no move at all — is §9.6's "retargets, never
    // queues" applied to the case the clause does not spell out: letting the
    // old frames keep easing carries the new target straight back out of the
    // band the check just approved.
    cancelGlide();
    followBandCheck();
    refreshChip();
  }

  /**
   * The anchor is the element straddling (or first below) the viewport
   * top — see `pickAnchor` — whose top edge must not move while the map
   * mutates its own layout. Measured here, restored by the returned
   * function once the layout change has landed.
   *
   * While ENGAGED this compensates nothing: follow owns the viewport
   * (§9.7 is scoped to "while not following"), and holding an anchor
   * against a glide would be two writers fighting over one number.
   *
   * An anchor that left the DOM cannot be restored to anything — the
   * element whose top edge was the reference no longer has one — so the
   * hold is dropped rather than compensated against a stand-in.
   *
   * EVERY release re-measures the chip, including the ones that compensate
   * nothing: a release lands on a layout that is not the one the chip last
   * measured, and growth below the fold moves what a click would do — it raises
   * `maxScrollTop`, unclamping a resting position that was pinned to the end of
   * the document — with no scroll event, no frontier move and no resize to
   * report it. `refreshChip` is a pure re-read of live geometry, so a release
   * that wrote nothing, or a stale one, still states nothing false.
   */
  function captureAnchor(): () => void {
    const surface = installed;
    if (!surface || engaged) return refreshChip;
    const { el } = surface;
    const anchor = pickAnchor(el);
    if (!anchor) return refreshChip;
    const before = anchor.getBoundingClientRect().top;
    const beforeTop = el.scrollTop;
    let released = false;
    const compensate = (): void => {
      if (engaged || installed !== surface || !anchor.isConnected) return;
      // A reader's movement and a content shift both change the screen
      // coordinate. Remove the former, keeping any browser clamp.
      const displacement = anchor.getBoundingClientRect().top - before;
      const top = el.scrollTop;
      const delta = displacement + travelSinceLayout(el, beforeTop, top);
      if (Number.isFinite(delta) && Math.abs(delta) >= MIN_ANCHOR_DELTA_PX) {
        writeScrollTop(el, top + delta, 'compensate');
      }
    };
    return () => {
      // Single-shot for the WRITE: a release is one statement about one delta,
      // and a second call would compensate whatever happened to move since,
      // with a cause no reader could name (§9.1).
      if (!released) {
        released = true;
        compensate();
      }
      refreshChip();
    };
  }

  /**
   * The synchronous form: measure, mutate, restore, all before paint.
   * `flushSync` is what makes it synchronous — Svelte state writes flush on
   * their own schedule, and a restore computed before that flush would
   * compensate a delta that has not happened yet.
   */
  function holdAnchor<T>(mutate: () => T): T {
    const release = captureAnchor();
    const result = flushSync(mutate);
    // An async mutation lands its layout change after the flush, so the
    // compensation would be computed against a layout that has not moved
    // yet — a silently wrong scroll position. Loud beats subtle: split the
    // async work out and call holdAnchor around the state flip.
    if (typeof (result as { then?: unknown } | null)?.then === 'function') {
      throw new Error('runMapFollow.holdAnchor: mutate must be synchronous');
    }
    release();
    return result;
  }

  function detach(): void {
    installed?.life.dispose();
    installed = undefined;
    chipVisible = false;
    resizeCooldown = null;
    resizePending = false;
    touch.reset();
    cancelGlide();
    cancelScrollFrame();
  }

  function attach(el: HTMLElement): () => void {
    detach();
    const life = createLifetime();
    life.listen(el, 'wheel', onWheel, { passive: true });
    life.listen(el, 'keydown', onKeydown, { passive: true });
    life.listen(el, 'touchstart', onTouchStart, { passive: true });
    life.listen(el, 'touchmove', onTouchMove, { passive: true });
    life.listen(el, 'touchend', onTouchEnd, { passive: true });
    life.listen(el, 'touchcancel', onTouchEnd, { passive: true });
    life.listen(el, 'pointerdown', onPointerDown, { passive: true });
    life.listen(el, 'scroll', onScroll, { passive: true });
    life.observe(new ResizeObserver(onResize), el);
    installed = { el, life };
    refreshChip();
    return () => {
      if (installed?.life === life) detach();
    };
  }

  return {
    get engaged() {
      return engaged;
    },
    get chipVisible() {
      return chipVisible;
    },
    engage,
    placeOnOpen,
    onFollowTargetChanged,
    holdAnchor,
    captureAnchor,
    attach,
  };
}
