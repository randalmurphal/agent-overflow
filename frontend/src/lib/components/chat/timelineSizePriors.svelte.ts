// Per-thread row-size priors: persistence and thread-switch replay for
// MessageTimeline's windowing engine. Resolves the incoming thread's
// `RowEstimate` before the virtualizer remounts. Capture measured sizes
// at warm-up, during quiet work and before leaving the thread.
//
// Priors are keyed per-row by content signature (nodeSignature), not by
// position — see utils/virtual/priors.ts's header for why a whole-window
// positional key made restart replay nearly inert. That per-row model is
// also what makes priors survive an app restart: installSizePriorsPersistence
// (below) wires a localStorage-backed adapter into priors.ts at module
// scope, so a thread's measured sizes outlive the session, not just a
// same-run thread switch.

import { untrack } from 'svelte';
import type {
  PaneSession,
  RowUiRegistry,
  ScrollHost,
  TimelineSource,
} from '../../stores/threadPaneRoles';
import {
  createRowEstimate,
  getThreadSizePriors,
  hasThreadSizePriorsInMemory,
  latestSizePriors,
  setThreadSizePriors,
  sizePriorsAtGeometry,
} from '../../utils/virtual/priors';
import type { SizePriorsBucket, SizePriorsGeometry } from '../../utils/virtual/priors';
import { installSizePriorsPersistence } from '../../utils/virtual/priorsStorage';
import type { RowEstimate, TimelineVirtualizerHandle } from '../../utils/virtual/types';
import { timelineNodeKey, type TimelineNode } from '../../utils/subagentGrouping';
import type { Item } from '../../types/models';
import { ACTIVITY_RUN_CAP_REM_PX } from '../../utils/activityRunClip';
import { nodeSignature } from '../../utils/timelineStructureSignature';
import { isAgentMessageItem } from '../../utils/agentMessage';

// Module scope, not inside createTimelineSizePriors: this must run once,
// before any pane's timeline mounts, in both the embedded webview and
// `agent-overflow --connect` browser mode. installSizePriorsPersistence
// is itself idempotent, so re-importing this module elsewhere is safe.
installSizePriorsPersistence();

// Flat fallback row estimate for the windowing engine. Real sizes come
// from the virtualizer's per-row ResizeObserver; estimates only place
// unmeasured rows before their first measurement lands (priors → kind
// table → this default; see utils/virtual/priors.ts). A floor like the
// kind table below, for the same asymmetry.
const ESTIMATED_ROW_SIZE = 40;
// Cold-thread (priors-miss) placement estimates keyed by rendered node
// kind — leaf rows use their item kind, structural rows their node
// kind (timelineRowEstimateKind below). Estimates never decide what a
// row renders, only where unmeasured rows sit until measured — and the
// two error directions cost differently. OVERSHOOT shrinks totalSize
// when the real measurement lands: the scrollbar dips, and while
// pinned at the exact bottom the browser synchronously clamps
// scrollTop down (the remount-collapse class
// remountReturn.browser.test.ts polices). UNDERSHOOT only grows
// totalSize, which the engine's remeasure-above compensation absorbs
// invisibly; its cost is a few extra transiently mounted rows on a
// cold thread switch. So these are FLOORS, not averages: the measured
// 1-line rendered height per kind (real-Chromium probe, default
// settings, 800px pane), derated ~20% so smaller font settings stay
// under. Warm switches replay exact priors and never touch this table.
const ROW_KIND_ESTIMATE_PX: Readonly<Record<string, number>> = {
  user_text: 72,
  assistant_text: 44,
  thinking: 30,
  tool_call: 20,
  tool_completion: 20,
  error: 42,
  notification: 24,
  api_retry: 24,
  // Label line + the shortest possible one-line monospaced output block.
  command_result: 44,
  read_group: 20,
  group: 36,
  wait_group: 36,
};

/**
 * Floor for a collapsed run: the header line plus the row shell's vertical
 * spacing, measured at 38px in real Chromium at default settings and
 * derated like the kind table above.
 */
const ACTIVITY_RUN_HEADER_PX = 30;
/**
 * Floor for an expanded run: its rows at the tightest kind height in the
 * table, capped at the clip's own ceiling. Deliberately a floor, matching
 * the rest of this table — an estimate that overshoots pushes real content
 * off the bottom of the placement, which reads worse than a short row that
 * grows on measure.
 */
const ACTIVITY_RUN_ROW_FLOOR_PX = 20;

// A capture walks the whole window. Limit cache refreshes for repeated
// changes while the list is quiet. Warm-up, switch and unmount captures
// have their own triggers and never wait for this interval.
const INTERIM_PRIORS_MIN_INTERVAL_MS = 250;

/**
 * The clip's real ceiling right now. The cap is a `min()` of a viewport half
 * and a rem height (utils/activityRunClip.ts), so which half wins depends on
 * the window; taking the rem half unconditionally would overestimate every
 * long run on a short viewport — turning this floor into a ceiling-breaker
 * that shrinks total geometry when the measurement lands.
 */
function activityRunCapFloorPx(): number {
  return Math.min(window.innerHeight / 2, ACTIVITY_RUN_CAP_REM_PX);
}

const NON_LITERAL_FENCE = /^(?:mermaid|math|latex|tex|katex)(?:\s|$)/i;

/**
 * Conservative height lower bound (px) for unmeasured `assistant_text` rows
 * carrying fenced code blocks or multi-paragraph prose. Uses minimum font-size
 * line-height constants (11px per literal code line, 24px per fence chrome,
 * 12px per prose paragraph) so the estimate stays safely at or below the real
 * rendered height while preventing the virtualizer from over-mounting offscreen
 * code-heavy turns before their first measurement (which would otherwise fire
 * offscreen `HighlightCode` RPCs on cold open).
 */
function assistantTextHeightFloorPx(summary: string): number | undefined {
  if (summary.length < 200 || /<details\b/i.test(summary)) return undefined;
  let fence = '';
  let literal = false;
  let inMath = false;
  let inDef = false;
  let inProse = false;
  let codeBlocks = 0;
  let codeLines = 0;
  let proseBlocks = 0;
  for (const line of summary.split('\n')) {
    const t = line.trimStart();
    if (!fence) {
      if (t.startsWith('$$')) {
        if (t.length === 2 || !t.slice(2).includes('$$')) inMath = !inMath;
        inProse = inDef = false;
        continue;
      }
      if (inMath) continue;
      const fm = /^(`{3,}|~{3,})(.*)$/.exec(t);
      if (fm && (fm[1][0] !== '`' || !fm[2].includes('`'))) {
        fence = fm[1];
        literal = !NON_LITERAL_FENCE.test(fm[2].trimStart());
        if (literal) codeBlocks++;
        inProse = inDef = false;
        continue;
      }
      if (!t) inProse = inDef = false;
      else if (inDef) continue;
      else if (line.length - t.length <= 3 && /^\[[^\]]+\]:/.test(t)) { inProse = false; inDef = true; }
      else if (t[0] === '<') inProse = false;
      else if (!inProse) { inProse = true; proseBlocks++; }
    } else if (t.startsWith(fence) && t.slice(fence.length).replaceAll(fence[0], '').trim() === '') {
      fence = '';
      literal = false;
    } else if (literal) {
      codeLines++;
    }
  }
  const floor = codeLines * 11 + codeBlocks * 24 + proseBlocks * 12;
  return floor > ROW_KIND_ESTIMATE_PX.assistant_text ? floor : undefined;
}

/**
 * Estimate for a node the kind table cannot price, or undefined to fall back
 * to it.
 *
 * A run has no single typical height: the
 * same `runId` is a chip one moment and a capped clip the next, and one kind
 * entry would be wrong by ~20× in one of the two states, which lands
 * fast-scroll placement badly through unmeasured runs. Pure and exported so
 * the state dependence is testable without a pane.
 */
export function timelineRowStructuralSizeFor(
  node: TimelineNode | undefined,
  currentItem?: (id: string) => Item | undefined,
): number | undefined {
  if (node?.kind === 'leaf') {
    // An agent's user_text has the height of a tool row.
    if (isAgentMessageItem(node.item)) return ROW_KIND_ESTIMATE_PX.tool_call;
    // AssistantMessage shows neither body nor timestamp before the first
    // text. Pinning to a full line would clamp back on measurement. The
    // leaf can outlive its original empty summary.
    if (node.item.kind === 'assistant_text') {
      const item = currentItem?.(node.item.id) ?? node.item;
      if (!/\S/.test(item.summary)) return 0;
      return assistantTextHeightFloorPx(item.summary);
    }
    return undefined;
  }
  if (node?.kind !== 'activity_run') return undefined;
  // The header is unconditional, so a run is its header plus a clip when it has
  // one — and `collapsed` is exactly whether it has one, liveness already folded
  // in by the registry. Pricing a run that renders a clip as header-only would
  // place a fast scroll past a row that is, right now, the tallest thing on the
  // screen.
  if (node.collapsed) return ACTIVITY_RUN_HEADER_PX;
  const clip = Math.min(
    activityRunCapFloorPx(),
    node.mountedRows * ACTIVITY_RUN_ROW_FLOOR_PX,
  );
  return ACTIVITY_RUN_HEADER_PX + clip;
}

export interface TimelineSizePriorsOptions {
  getPane(): PaneSession & RowUiRegistry & ScrollHost & Pick<TimelineSource, 'getItemById'>;
  getListRef(): TimelineVirtualizerHandle | undefined;
  getRevealedNodes(): TimelineNode[];
  getScrollSurfaceContentWidth(): number;
  /**
   * `stores/settings.svelte.ts#typographySignature` in production. Injected
   * like the width above so this module stays testable with a fake: the two
   * together are the bucket's geometry key.
   */
  getTypographySignature(): string;
  getRestoredThreadId(): string | null;
}

/**
 * Diagnostic summary of the current mount's priors replay, read at the
 * warm edge by the cold-load trace (utils/coldLoadTrace.ts). `validity`
 * stays 'pending' until the first `at()` call runs the lazy-once check;
 * 'geometry-mismatch' means the entry holds no bucket for this mount's
 * GEOMETRY — width and typography signature both, so a font or display
 * setting changed since capture reports it the same way a resized pane
 * does;
 * 'replayed-trusted-width' means the most recently captured bucket was
 * taken unchecked because the surface had not reported a width yet at
 * first use (see the memo in `buildRowEstimate`). `rowsResolved` counts
 * prior hits, including re-consultations of the same row across
 * structural recomputes — an indicative volume, not a distinct-row count.
 */
export interface SizePriorsReplayStats {
  source: 'none' | 'memory' | 'storage';
  validity:
    | 'no-entry'
    | 'pending'
    | 'replayed'
    | 'replayed-trusted-width'
    | 'geometry-mismatch'
    | 'expansion-mismatch';
  rowsResolved: number;
}

export interface TimelineSizePriors {
  /** Reactive — the template binds `estimate={sizePriors.rowEstimate}`. */
  readonly rowEstimate: RowEstimate | undefined;
  /**
   * Capture now, subject only to the O(1) total-size gate. The settle
   * edge uses it, as do tests that want a capture at a known moment.
   */
  maybePersistSizePriors(): void;
  beginMeasurements(): (node: TimelineNode, height: number) => void;
  /**
   * Capture for a final edge (switch-away, unmount): neither the rate
   * bound nor the total-size gate may refuse it, because a signature can
   * change while the geometry stays put and this is the last capture the
   * thread gets.
   */
  persistSizePriorsFinal(): void;
  /** Rate-limited refresh for the quiet-work pass. */
  maybePersistSizePriorsInterim(): void;
  resolveRowEstimateOnThreadEdge(threadId: string | null): void;
  captureOnWarmRisingEdge(warm: boolean): void;
  /** Non-reactive snapshot — see SizePriorsReplayStats. */
  replayStats(): SizePriorsReplayStats;
}

interface SizePriorsRowEstimateBuild {
  stats: SizePriorsReplayStats;
  estimate: RowEstimate;
}

const NO_REPLAY_STATS: SizePriorsReplayStats = {
  source: 'none',
  validity: 'no-entry',
  rowsResolved: 0,
};

export function createTimelineSizePriors(
  options: TimelineSizePriorsOptions,
): TimelineSizePriors {
  let rowEstimate = $state<RowEstimate | undefined>(undefined);
  let rowEstimateThreadId: string | null = null;
  // Diagnostics for the CURRENT mount's replay — plain (non-reactive)
  // state: it is read imperatively at the warm edge, mutated from inside
  // the rowPrior closure, and must never add reactive deps to the
  // engine's estimate path.
  let currentReplayStats: SizePriorsReplayStats = NO_REPLAY_STATS;

  // A cheap reason to skip an interim scan. Equal totals cannot prove
  // every signature is current, so the final capture always runs.
  let lastPersistedTotalSize = -1;
  let lastWarmForCapture = false;
  let lastInterimCaptureEndedAt: number | null = null;

  // Leaf resolver for `nodeSignature`. Untracked: item boxes are
  // `$state.raw`, and this runs inside the virtualizer's `$derived`
  // estimate path and the warm-edge `$effect`, where a tracked read would
  // re-run the estimate on every streaming delta.
  const currentItem = (itemId: string): Item | undefined =>
    untrack(() => options.getPane().getItemById(itemId));

  // Kind resolver for the estimate fallback. Reads live `revealedNodes`,
  // so it needs no remap across head splices (the per-row prior lookup
  // below reads live data the same way — neither carries index-keyed
  // state across a splice).
  function timelineRowEstimateKind(index: number): string | undefined {
    const node = options.getRevealedNodes()[index];
    if (!node) return undefined;
    return node.kind === 'leaf' ? node.item.kind : node.kind;
  }

  function timelineRowStructuralSize(index: number): number | undefined {
    return timelineRowStructuralSizeFor(options.getRevealedNodes()[index], currentItem);
  }

  // One continuous scroll can cross many windows between captures. Keep
  // the last actual measurement with the content and layout that earned it.
  // A structural pass rewraps unchanged runs but reuses their children.
  function observationKey(node: TimelineNode) {
    return node.kind === 'activity_run' ? node.children : node;
  }

  let observations: {
    geometry: SizePriorsGeometry;
    expansionSig: string;
    rows: WeakMap<ReturnType<typeof observationKey>, { signature: string; height: number }>;
  } | undefined;

  function atCurrentLayout() {
    const width = Math.round(options.getScrollSurfaceContentWidth());
    const typography = options.getTypographySignature();
    const expansionSig = options.getPane().expansionSignature();
    if (
      !observations ||
      observations.geometry.width !== width ||
      observations.geometry.typography !== typography ||
      observations.expansionSig !== expansionSig
    ) {
      observations = { geometry: { width, typography }, expansionSig, rows: new WeakMap() };
    }
    return observations;
  }

  function beginMeasurements() {
    const { rows } = atCurrentLayout();
    return (node: TimelineNode, height: number) => {
      rows.set(observationKey(node), { signature: nodeSignature(node, currentItem), height });
    };
  }

  // The store replaces a whole bucket. Preserve prior measurements of
  // offscreen rows only for the same layout and live content signatures.
  // An empty measurement pass cannot replace a usable bucket.
  function capture(final: boolean): void {
    const pane = options.getPane();
    // Priors stay keyed per THREAD (row sizes are a property of the
    // content, deliberately shared across surfaces showing it); the
    // restored-guard compares the pane's scroll-state key, which is what
    // the restore module records.
    const threadId = pane.threadId || null;
    const listRef = options.getListRef();
    if (!threadId || !listRef || options.getRestoredThreadId() !== pane.scrollStateKey) return;
    const totalSize = listRef.getTotalSize();
    if (!final && totalSize === lastPersistedTotalSize) return;
    lastPersistedTotalSize = totalSize;

    const { geometry, expansionSig, rows: observed } = atCurrentLayout();
    const previous = getThreadSizePriors(threadId);
    const previousBucket = previous ? sizePriorsAtGeometry(previous, geometry) : undefined;
    const carry =
      previousBucket && previousBucket.expansionSig === expansionSig
        ? previousBucket.rows
        : undefined;
    const mounted = listRef.mountedSizes();
    const rows = new Map<string, number>();
    for (const node of options.getRevealedNodes()) {
      const signature = nodeSignature(node, currentItem);
      const report = observed.get(observationKey(node));
      // A mounted row can settle at the same height without another report.
      const size = mounted.get(timelineNodeKey(node))
        ?? (report?.signature === signature ? report.height : carry?.get(signature));
      if (size !== undefined && size >= 0) rows.set(signature, size);
    }
    if (rows.size === 0) return;
    setThreadSizePriors(threadId, geometry, { expansionSig, rows });
  }

  function maybePersistSizePriors(): void {
    capture(false);
  }

  // The final edges skip the size gate. A row can change signature
  // without changing height (a turn end upserts the last assistant row's
  // status and updatedAt; a window sync page replaces rows with equal
  // content), and a gated capture would leave the stored signature
  // stale. The next open would then miss that row, estimate it from the
  // kind table, and take the quiet path instead of settling on first
  // paint. Nothing after this edge captures for the thread, so the slice
  // is worth it.
  function persistSizePriorsFinal(): void {
    capture(true);
  }

  function maybePersistSizePriorsInterim(): void {
    if (
      lastInterimCaptureEndedAt !== null
      && Date.now() - lastInterimCaptureEndedAt < INTERIM_PRIORS_MIN_INTERVAL_MS
    ) return;
    maybePersistSizePriors();
    // Stamped after the work, so a slow capture spaces itself out rather
    // than queueing the next one behind its own cost. Stamped even when
    // the size gate no-ops: the check itself is what was rate-bounded.
    lastInterimCaptureEndedAt = Date.now();
  }

  // Resolve the row estimate for the INCOMING thread before the
  // {#key pane.threadId} block remounts the <TimelineVirtualizer>. The
  // virtualizer configures its engine once at construction, and
  // $effect.pre runs before DOM flush, so `rowEstimate` is settled by the
  // time the remount reads it. Gated on the threadId edge: mid-thread
  // revision/width churn must not recompute it (the mounted virtualizer
  // ignores a changed `estimate` anyway), and the same-thread revert flow
  // keeps threadId constant so it never remounts.
  function resolveRowEstimateOnThreadEdge(threadId: string | null): void {
    if (threadId === rowEstimateThreadId) return;
    rowEstimateThreadId = threadId;
    observations = undefined;
    lastPersistedTotalSize = -1;
    lastInterimCaptureEndedAt = null;
    if (threadId) {
      const build = untrack(() => buildRowEstimate(threadId));
      currentReplayStats = build.stats;
      rowEstimate = build.estimate;
    } else {
      currentReplayStats = NO_REPLAY_STATS;
      rowEstimate = undefined;
    }
  }

  // Fetching the stored entry is cheap and layout-independent (it may
  // lazily hydrate from localStorage), so it happens eagerly here.
  // SELECTING the geometry bucket and checking its expansionSig is
  // deliberately deferred to the first `at()` call instead: this function
  // runs in $effect.pre, before the virtualizer remounts, and on a fresh
  // app boot the scroll surface has not been laid out yet, so
  // `getScrollSurfaceContentWidth()` would read 0 here and selecting
  // eagerly would spuriously refuse EVERY restart replay (a laid-out pane
  // never captures a bucket at width 0).
  //
  // Deferral alone is not enough, though: the width signal is RO-only
  // (scrollSurfaceWidth.ts's async-delivery rule), and the engine's FIRST
  // `at()` calls run synchronously when the virtualizer mounts with data
  // (sizes.ts's updateLength consults estimates eagerly for the spacer
  // height). On boot, whichever lands first — the surface RO's initial
  // width delivery or the item fetch's WS response — is a machine-speed
  // race, so the first `at()` can still legitimately see width 0. A width
  // of 0 is "layout hasn't reported yet", not a real wrap point, so the
  // memo takes the MOST RECENTLY CAPTURED bucket in that case rather than
  // refusing the entry: window geometry restores across restarts, so the
  // last width the reader saw is almost always the one about to be
  // reported, and when it isn't the per-row ResizeObserver corrects the
  // replayed heights behind the warm-up gate, which is strictly better
  // than guaranteeing the full cascade. The decision is latched either way
  // so every row in the mount resolves consistently.
  //
  // The TYPOGRAPHY half of the key is read at the same moment and has no
  // such race: it is a settings read, available synchronously from the
  // first `at()` call, so a font or display-setting change is an exact
  // bucket miss rather than a trusted replay. The trusted-latest path
  // above is therefore the one place a bucket measured under different
  // typography can still be replayed — the surface has reported no width
  // at all there, so there is no geometry to match in the first place.
  function buildRowEstimate(threadId: string): SizePriorsRowEstimateBuild {
    const inMemory = hasThreadSizePriorsInMemory(threadId);
    const entry = getThreadSizePriors(threadId);
    const stats: SizePriorsReplayStats = {
      source: entry ? (inMemory ? 'memory' : 'storage') : 'none',
      validity: entry ? 'pending' : 'no-entry',
      rowsResolved: 0,
    };
    let valid: boolean | undefined;
    let bucket: SizePriorsBucket | undefined;

    function rowPrior(index: number): number | undefined {
      if (!entry) return undefined;
      if (valid === undefined) {
        const width = Math.round(options.getScrollSurfaceContentWidth());
        const trustedWidth = width === 0;
        const candidate = trustedWidth
          ? latestSizePriors(entry)
          : sizePriorsAtGeometry(entry, {
              width,
              typography: options.getTypographySignature(),
            });
        if (!candidate) {
          valid = false;
          stats.validity = 'geometry-mismatch';
        } else if (candidate.expansionSig !== untrack(() => options.getPane().expansionSignature())) {
          valid = false;
          stats.validity = 'expansion-mismatch';
        } else {
          valid = true;
          bucket = candidate;
          stats.validity = trustedWidth ? 'replayed-trusted-width' : 'replayed';
        }
      }
      if (!valid || !bucket) return undefined;
      const node = options.getRevealedNodes()[index];
      if (!node) return undefined;
      const size = bucket.rows.get(nodeSignature(node, currentItem));
      if (size !== undefined) stats.rowsResolved += 1;
      return size;
    }

    return {
      stats,
      estimate: createRowEstimate({
        rowPrior,
        structuralSize: timelineRowStructuralSize,
        kindOf: timelineRowEstimateKind,
        kindHeights: ROW_KIND_ESTIMATE_PX,
        defaultSize: ESTIMATED_ROW_SIZE,
      }),
    };
  }

  // Capture settled measurements even on a thread that never scrolls.
  // Reading the rows must not subscribe this effect to content changes.
  function captureOnWarmRisingEdge(warm: boolean): void {
    const rising = warm && !lastWarmForCapture;
    lastWarmForCapture = warm;
    if (rising) untrack(() => maybePersistSizePriors());
  }

  return {
    get rowEstimate() {
      return rowEstimate;
    },
    maybePersistSizePriors,
    beginMeasurements,
    persistSizePriorsFinal,
    maybePersistSizePriorsInterim,
    resolveRowEstimateOnThreadEdge,
    captureOnWarmRisingEdge,
    replayStats: () => currentReplayStats,
  };
}
