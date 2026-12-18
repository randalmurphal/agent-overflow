// Keep the activity cap independent of content the reader opened.
// See docs/architecture/activity-runs.md for the disclosure contract.

import type { ScrollMetrics } from './scroll/overlayScrollbar';
import { createAnimationFrameBatcher } from './animationFrameBatcher';
import { createLifetime } from './lifetime';

const clipResizeFrames = createAnimationFrameBatcher('activity-run-clip', 'dom-update');

function declaredCollapsedLines(body: HTMLElement): number {
  const raw = body.getAttribute('data-collapsed-lines');
  if (!raw) return 0;
  const parsed = Number(raw);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 0;
}

/**
 * Activity rows the cap admits before a run starts scrolling in place.
 *
 * The number the cap is FOR — the cap is a height only because CSS has no
 * "eight rows" unit and activity rows are not one height. Change this to
 * change how much activity a run shows.
 */
export const ACTIVITY_RUN_CAP_ROWS = 8;

/**
 * A typical activity row, in rem.
 *
 * Not the tightest row: `ROW_KIND_ESTIMATE_PX` prices a bare one-line
 * `tool_call` near 25px because it is a placement FLOOR, and sizing the cap
 * off a floor would show a third fewer rows than it promises. Real runs mix
 * those with thinking rows, rows carrying a preview line, and the margins
 * between them, which measures closer to 36px at default settings.
 *
 * In rem so the cap tracks the font-size setting — a reader on large text
 * gets eight rows too, not eight rows' worth of last year's pixels.
 */
export const ACTIVITY_RUN_ROW_REM = 2.25;

export const ACTIVITY_RUN_CAP_REM = ACTIVITY_RUN_CAP_ROWS * ACTIVITY_RUN_ROW_REM;

/**
 * Base cap, before any expansion.
 *
 * The `50vh` half is the short-viewport guard, and only it: at the row cap
 * above it wins below a ~576px window, where eight rows would be most of the
 * conversation. Whichever half wins, the run is a window onto activity rather
 * than the whole screen.
 */
export const ACTIVITY_RUN_CAP_CSS = `min(50vh, ${ACTIVITY_RUN_CAP_REM}rem)`;

/**
 * The rem half of the cap in px, assuming a 16px root.
 *
 * For placement ESTIMATES only (`timelineSizePriors.svelte.ts`), which is why
 * the assumption is tolerable: a larger root font makes this an
 * underestimate, and an under-estimated row only grows when it measures,
 * which the engine's remeasure-above compensation absorbs invisibly. It is
 * here rather than there so the number cannot drift from the cap it describes.
 */
export const ACTIVITY_RUN_CAP_REM_PX = ACTIVITY_RUN_CAP_REM * 16;

export function activityRunClipMaxHeight(expandedPx: number): string {
  if (expandedPx <= 0) return ACTIVITY_RUN_CAP_CSS;
  return `calc(${ACTIVITY_RUN_CAP_CSS} + ${expandedPx}px)`;
}

/**
 * The px the base cap is lifted by, read back from `clip`'s inline
 * `max-height`. Tests read it; the observer below is the writer.
 */
export function activityRunClipLiftPx(clip: HTMLElement): number {
  // The browser may reorder the calc's terms on readback; the lift is its
  // only px literal.
  const match = /(-?[\d.]+)px/.exec(clip.style.maxHeight);
  return match ? Number(match[1]) : 0;
}

/**
 * A body's laid-out height. Fractional: `offsetHeight` rounds, and a lift
 * rounded against a fractional clamp baseline left the clip a pixel taller
 * than the growth it was matching.
 */
function boxHeight(el: HTMLElement): number {
  return el.getBoundingClientRect().height;
}

export interface ActivityRunDisclosureBodies {
  /**
   * Bodies revealed by an expanded disclosure, minus any nested inside
   * another expanded body (a tool row inside an expanded subagent card is
   * already accounted for by its ancestor's height — counting both would
   * lift the cap twice for one expansion).
   */
  expanded: HTMLElement[];
  /**
   * Bodies of collapsed disclosures still in the DOM — the always-mounted
   * kind, showing its clamped preview. Mount-on-expand bodies are simply
   * absent while collapsed and never appear here.
   */
  collapsed: HTMLElement[];
}

/**
 * Every disclosure body inside `clip`, classified by its trigger's state.
 *
 * Ids are resolved WITHIN the clip, never through `document`: a body
 * outside this run must not lift this run's cap, and a stale
 * `aria-controls` pointing at a since-unmounted id resolves to nothing
 * instead of to whatever else claimed that id.
 */
export function activityRunDisclosureBodies(clip: Element): ActivityRunDisclosureBodies {
  // A body is expanded when ANY trigger pointing at it says so — two
  // triggers for one body only happens transiently, and the expanded answer
  // is the one the reader acted on.
  const states = new Map<string, boolean>();
  for (const trigger of clip.querySelectorAll('[aria-controls]')) {
    const state = trigger.getAttribute('aria-expanded');
    // Not a disclosure (a combobox or menu trigger also carries
    // aria-controls, without a two-state expanded contract on a body).
    if (state !== 'true' && state !== 'false') continue;
    const id = trigger.getAttribute('aria-controls');
    if (!id) continue;
    states.set(id, (states.get(id) ?? false) || state === 'true');
  }
  const expanded: HTMLElement[] = [];
  const collapsed: HTMLElement[] = [];
  for (const [id, isExpanded] of states) {
    const body = clip.querySelector(`[id="${CSS.escape(id)}"]`);
    if (body instanceof HTMLElement) (isExpanded ? expanded : collapsed).push(body);
  }
  return {
    expanded: expanded.filter(
      (body) => !expanded.some((other) => other !== body && other.contains(body)),
    ),
    collapsed,
  };
}

// A collapsed preview can grow before expansion. Once open, only the
// same body's last measurement is a valid baseline. An unmounted body
// contributes nothing when closed.
export class ActivityRunLift {
  readonly #previews = new WeakMap<HTMLElement, number>();

  recordPreviews(bodies: readonly HTMLElement[]): void {
    for (const body of bodies) this.#previews.set(body, boxHeight(body));
  }

  #baseline(body: HTMLElement, height: number): number {
    // A line clamp follows the content even if it kept growing while open.
    const lines = declaredCollapsedLines(body);
    if (lines > 0) {
      const lineHeight = Number.parseFloat(getComputedStyle(body).lineHeight);
      if (Number.isFinite(lineHeight)) return Math.min(height, lines * lineHeight);
    }
    return this.#previews.get(body) ?? 0;
  }

  expandedHeight(bodies: readonly HTMLElement[]): number {
    let total = 0;
    for (const body of bodies) {
      const height = boxHeight(body);
      total += Math.max(0, height - this.#baseline(body, height));
    }
    return total;
  }
}

/**
 * The clip has one range box, observed by both scroll drivers. Its inner
 * flow root contains the mounted rows and their margins. A row can mount
 * already expanded, so watch direct child changes as well as toggles.
 */
export function observeActivityRunExpansion(clip: HTMLElement): () => void {
  const range = clip.firstElementChild as HTMLElement;
  const rows = range.firstElementChild as HTMLElement;
  const life = createLifetime();
  const lift = new ActivityRunLift();
  let applied = 0;
  let minimum = 0;
  let expanded: HTMLElement[];
  let previews: HTMLElement[];
  let sizes: ResizeObserver | undefined;

  // A text edit can make WebKit lay out removals before new styles.
  // Keep the last full height until both the range and its cap can
  // shrink in one layout. The inner rows still measure naturally.
  function reserve(height: number): void {
    if (height === minimum) return;
    minimum = height;
    range.style.minHeight = height ? `${height}px` : '';
  }

  function apply(px: number): void {
    reserve(px > 0 ? boxHeight(rows) : 0);
    if (px === applied) return;
    applied = px;
    clip.style.maxHeight = activityRunClipMaxHeight(px);
  }

  function measure(): void {
    lift.recordPreviews(previews);
    apply(lift.expandedHeight(expanded));
  }

  // Changes that resize an observed ancestor wait for the next frame.
  let deferred: number | null = null;
  life.add(() => {
    if (deferred !== null) clipResizeFrames.cancel(deferred);
  });
  function resize(entries: ResizeObserverEntry[]): void {
    if (life.disposed) return;
    // Growth already fits. Reserve it before a collapse can take it
    // back, without changing any observed box during this delivery.
    for (const entry of entries) {
      if (entry.target === rows && applied && entry.contentRect.height > minimum) {
        reserve(entry.contentRect.height);
      }
    }
    if (deferred !== null) return;
    deferred = clipResizeFrames.request(() => {
      deferred = null;
      measure();
    });
  }

  const toggles = { subtree: true, attributeFilter: ['aria-expanded'] };
  const changes = life.observe(new MutationObserver((records) => {
    if (records.some((r) => r.type === 'attributes' || r.target === rows)) {
      changes.disconnect();
      changes.observe(clip, toggles);
      retarget();
    }
    // Refit before the toggle's anchor hold reads geometry. Payload
    // arrivals inside an open body also need their lift in this paint.
    if (expanded.length) measure();
    else apply(0);
  }), clip, toggles);

  function watchSize(body: HTMLElement): void {
    if (sizes) sizes.observe(body);
    else sizes = life.observe(new ResizeObserver(resize), body);
  }

  function retarget(): void {
    sizes?.disconnect();
    const bodies = activityRunDisclosureBodies(clip);
    expanded = bodies.expanded;
    previews = bodies.collapsed.filter((body) => declaredCollapsedLines(body) === 0);
    changes.observe(rows, { childList: true });
    for (const body of previews) watchSize(body);
    if (expanded.length) watchSize(rows);
    for (const body of expanded) {
      watchSize(body);
      // Ignore the reasoning tail's per-frame transform.
      changes.observe(body, { childList: true, characterData: true, subtree: true });
    }
  }

  // First measurement comes from the observer, outside the mount flush.
  retarget();
  return life.dispose;
}

/**
 * Runway above the window that reads as "the reader reached the top". A few
 * rows, so the next chunk is in the DOM before they meet the boundary rather
 * than after — the same reason the conversation prefetches older history
 * instead of waiting for the wall.
 */
const MOUNT_EARLIER_PREFETCH_PX = 96;

/**
 * Should the run mount its next older chunk, because the reader scrolled to
 * the top of the window and there is more above it?
 *
 * Requires the clip to be scrollable by more than the runway, which is what
 * keeps this from overriding `activityRunWindowRows`: a window whose rows all
 * fit under the cap rests at a `scrollTop` already inside the zone, and
 * without the guard it would page in chunk after chunk at mount time until the
 * content overflowed — mounting rows nobody asked for, which is the one thing
 * the window exists to prevent. Not scrollable means there was no gesture to
 * act on, and the boundary button is still there.
 *
 * Terminates without needing a re-entrancy flag to do the real work: prepend
 * compensation puts `scrollTop` back above the rows it just added, and a chunk
 * is several clip heights, so one mount takes the reader out of the zone. When
 * a short remainder does not, `hiddenEarlier` hits 0 and the boundary is gone.
 */
export function activityRunShouldMountEarlier(
  metrics: ScrollMetrics,
  hiddenEarlier: number,
): boolean {
  if (hiddenEarlier <= 0) return false;
  if (metrics.scrollHeight - metrics.clientHeight <= MOUNT_EARLIER_PREFETCH_PX) return false;
  return metrics.scrollTop <= MOUNT_EARLIER_PREFETCH_PX;
}

/**
 * Sub-pixel slack for "at the bottom". A fractional row height leaves a
 * scroller resting at its end short by a fraction of a pixel.
 */
const AT_BOTTOM_EPSILON_PX = 1;

/** Is the clip resting on its last row? */
export function activityRunAtBottom(metrics: ScrollMetrics): boolean {
  return metrics.scrollHeight - metrics.scrollTop - metrics.clientHeight
    <= AT_BOTTOM_EPSILON_PX;
}

/**
 * The mounted wrapper for run row `index`, or null when that row is outside
 * the mount window.
 *
 * Rows are addressed by index rather than by item id because only leaf rows
 * carry `data-item-id` — a jump into a subagent card inside a run has to
 * resolve to the card, which owns no id attribute of its own.
 */
export function activityRunChildElement(clip: Element, index: number): HTMLElement | null {
  const found = clip.querySelector(`[data-run-child="${index}"]`);
  return found instanceof HTMLElement ? found : null;
}

/**
 * Whether `row` is entirely inside `clip`'s viewport.
 *
 * Separate from the centering below because the two are combined by a policy
 * that depends on the jump, not on the geometry: a jump that RELOCATED the
 * mount window has to place its target (the offset it inherited pointed at
 * different rows, so wherever the target landed is an accident), while a jump
 * the window already covered must leave a visible target alone — the reader is
 * looking at those rows, and nudging them would be the jump fighting them.
 */
export function activityRunRowFullyVisible(clip: HTMLElement, row: HTMLElement): boolean {
  const top = row.getBoundingClientRect().top - clip.getBoundingClientRect().top;
  return top >= 0 && top + row.offsetHeight <= clip.clientHeight;
}

/**
 * `scrollTop` that centers `row` in `clip`. Floored at 0; the browser clamps
 * the other end, so a row near either edge lands as close to centered as the
 * run allows.
 */
export function activityRunCenteredScrollTop(clip: HTMLElement, row: HTMLElement): number {
  const top = row.getBoundingClientRect().top - clip.getBoundingClientRect().top;
  const contentTop = clip.scrollTop + top;
  return Math.max(0, contentTop - Math.max(0, (clip.clientHeight - row.offsetHeight) / 2));
}
