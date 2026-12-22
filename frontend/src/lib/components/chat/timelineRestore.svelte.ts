// MessageTimeline reuses its scroller across threads. The switch edge
// establishes ownership before rendering. A saved position or an explicit
// jump can land only in the pane and generation where it started.

import { tick, untrack } from 'svelte';
import type {
  PaneSession,
  TimelineSource,
  TimelineWindow,
  ScrollHost,
} from '../../stores/threadPaneRoles';
import type { UseStickToBottomController } from '../../utils/scroll/index.svelte';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
import type { TimelineNode } from '../../utils/subagentGrouping';
import { addToast } from '../../stores/toast.svelte';
import {
  getThreadScrollSnapshot,
  setThreadScrollSnapshot,
  type ScrollSnapshot,
} from '../../utils/threadScrollSnapshots';
import { extractClaudeTaskID } from '../../utils/claudeTaskMeta';
import { isHideableCommandBell } from '../../utils/notificationFilter';
import { revealActivityRunItem } from '../../utils/activityRunWindow';
import { captureTimelineAnchor, type ResolvedTimelineNode } from './timelineScroll';
import { isUiRenderTraceEnabled, recordUiTrace } from '../../utils/uiRenderTrace';
import { reportFrontendDiagnostic } from '../../utils/frontendErrorCapture';
import type { LoadUntilItemResult } from '../../stores/threadPaneShared';

export interface TimelineRestoreOptions {
  getPane(): PaneSession & TimelineSource & TimelineWindow & ScrollHost;
  stick: UseStickToBottomController;
  getListRef(): TimelineVirtualizerHandle | undefined;
  getScrollEl(): HTMLDivElement | undefined;
  getRevealedNodes(): TimelineNode[];
  getGroupedNodes(): TimelineNode[];
  windowVerified(): boolean;
  /** The node of `nodes` that shows `itemId` (`resolveVisibleTimelineNode`). */
  resolveTimelineNode(itemId: string, nodes: readonly TimelineNode[]): ResolvedTimelineNode | null;
  /** Unmount is the last chance to capture this thread's measured rows. */
  persistSizePriorsExact(): void;
  /** Wired to module 3's `resetGates` (both auto-load gates' `.reset()`). */
  resetAutoLoadGates(): void;
}

type RestoreEdge =
  | { kind: 'unseen' }
  | { kind: 'placeholder'; generation: number }
  | { kind: 'thread'; key: string; generation: number };

function isSameRestoreEdge(a: RestoreEdge, b: RestoreEdge): boolean {
  if (a.kind === 'placeholder' && b.kind === 'placeholder') {
    return a.generation === b.generation;
  }
  if (a.kind === 'thread' && b.kind === 'thread') {
    return a.key === b.key && a.generation === b.generation;
  }
  return false;
}

/** How an explicit jump ended; see `scrollToItem`. */
type JumpOutcome = 'issued' | 'withheld' | 'missing' | 'failed' | 'superseded' | 'cancelled' | 'unresolved';

/** Lookups a jump repeats while window cuts keep superseding them. */
const JUMP_LOOKUP_ATTEMPTS = 3;

export interface TimelineRestore {
  /** Reactive — read in the restore `$effect` and the listRef-bind trace. */
  readonly restoredThreadId: string | null;
  /** Returns the claim to call immediately before the page jump lands. */
  beginNavigation(): () => boolean;
  /** Binds a withdrawal to the request that just started. */
  captureWithdrawal(): () => boolean;
  /** Start a viewport hold: ends older holds, never a navigation. */
  beginHold(): AbortSignal;
  /** Reader input on the scroller: an explicit jump still loading yields to it. */
  noteReaderGesture(): void;
  /** Teardown: ends every navigation and hold. */
  invalidateRestore(): void;
  saveScrollSnapshot(): void;
  handleSwitchEdgePre(nextThreadId: string | null, nextSwitchGeneration: number): void;
  maybeRestoreAfterFlush(): void;
  scrollToItem(id: string): Promise<boolean>;
  saveSnapshotOnDestroy(): void;
}

export function createTimelineRestore(options: TimelineRestoreOptions): TimelineRestore {
  let restoredThreadId: string | null = $state(null);
  // A forced reload can change generation without changing the thread.
  let edge: RestoreEdge = { kind: 'unseen' };
  // A layout hold may start while navigation is loading. Only a navigation
  // that actually lands supersedes the hold. Reader input ends both.
  let navigationToken = 0;
  let navigationCancelled = false;
  let hold: AbortController | undefined;

  function cancelHold(): void {
    hold?.abort();
    hold = undefined;
  }

  function invalidateRestore(): void {
    navigationToken += 1;
    cancelHold();
    options.getPane().releaseEndedNavigation();
  }

  // The restore/snapshot IDENTITY for this timeline surface. The base
  // pane's scrollStateKey IS its thread id; a scoped facade
  // (agentScopeView) answers a per-scope key so its snapshots and
  // restore bookkeeping never collide with the main timeline's for the
  // same thread. Every identity compare in this module uses the key —
  // pane.threadId appears only where a REAL thread id is required
  // (loadUntilItem, trace payloads' pane fields).
  function snapshotThreadId(): string | null {
    return options.getPane().scrollStateKey || null;
  }

  function saveScrollSnapshot(): void {
    const threadId = snapshotThreadId();
    if (!threadId) return;
    saveScrollSnapshotForThread(threadId);
  }

  function saveScrollSnapshotForThread(threadId: string): void {
    // The `restoredThreadId !== threadId` guard already covers the
    // "ignore scroll events fired before restoration" case — once
    // restoration runs (which happens as soon as the timeline has
    // items, including the cache-hit fast path), saves are allowed.
    // No separate loading check is needed.
    const listRef = options.getListRef();
    if (!listRef || restoredThreadId !== threadId) return;
    // A scroll event inside the restore window is not the reader's
    // position: it is the switch's own motion. The anchor path sets
    // `restoredThreadId` before its awaits, so the guard above no longer
    // covers it, and saving here would overwrite the incoming thread's
    // snapshot with wherever the transaction happens to be mid-flight.
    if (options.stick.owner === 'restoring') return;
    if (options.stick.owner === 'following' && !options.getPane().hasMoreNewer) {
      setThreadScrollSnapshot(threadId, { kind: 'bottom' });
      return;
    }
    const offset = listRef.getScrollOffset();
    // Negative when the anchor row's top has scrolled above the viewport
    // top by `-offsetTop` pixels. Restoration recreates exactly this
    // relationship via scrollToIndex({ align:'start', offset: -offsetTop }).
    const anchor = captureTimelineAnchor(options.getRevealedNodes(), listRef, offset, {
      clampIndex: true,
    });
    if (!anchor) return;
    setThreadScrollSnapshot(threadId, { kind: 'anchor', ...anchor });
  }

  // The pane already contains the incoming items. The outgoing snapshot
  // was captured during scrolling, while its row indices were still valid.
  function handleSwitchEdgePre(nextThreadId: string | null, nextSwitchGeneration: number): void {
    const previous = edge;
    const next: RestoreEdge =
      nextThreadId === null
        ? { kind: 'placeholder', generation: nextSwitchGeneration }
        : { kind: 'thread', key: nextThreadId, generation: nextSwitchGeneration };
    edge = next;
    if (isSameRestoreEdge(previous, next)) return;

    if (isUiRenderTraceEnabled()) {
      const scrollEl = options.getScrollEl();
      const pane = options.getPane();
      recordUiTrace('timeline.restore.effectPre', {
        oldThreadId: previous.kind === 'thread' ? previous.key : null,
        newThreadId: nextThreadId,
        // `-1` for the pre-first-edge state, matching the sentinel the
        // nullable form used to carry, so trace consumers keep reading
        // one shape.
        oldSwitchGeneration: previous.kind === 'unseen' ? -1 : previous.generation,
        newSwitchGeneration: nextSwitchGeneration,
        sameThreadReswitch:
          previous.kind === 'thread' && next.kind === 'thread' && previous.key === next.key,
        edgeTransition: `${previous.kind}->${next.kind}`,
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
        scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
        clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
        paneItems: pane.items.length,
        paneLoading: pane.loading,
      });
    }

    if (previous.kind === 'thread') {
      restoredThreadId = null;
      invalidateRestore();
    }
    options.resetAutoLoadGates();

    if (next.kind === 'placeholder') {
      // No restore effect runs for an empty pane.
      options.stick.followReplacement();
      options.stick.resetContentGeometry();
      return;
    }

    // A verified draft has no history to restore. Leaving New Thread can
    // also open an existing conversation, including one with a saved anchor.
    if (untrack(() => options.windowVerified() && options.getPane().thread?.isDraft)) {
      options.stick.skipWarmup();
      options.stick.followReplacement();
      return;
    }

    // First mount, switch or reload. Close the warm-up gate before the
    // virtualizer can deliver the new thread's initial estimates.
    options.stick.beginRestore();
  }

  function maybeRestoreAfterFlush(): void {
    const pane = options.getPane();
    const threadId = pane.scrollStateKey;
    const itemsLength = pane.items.length;
    const loading = pane.loading;
    if (!threadId) return;
    if (restoredThreadId === threadId) return;
    if (!options.windowVerified()) return;
    // Restore as soon as we have items to anchor against — that's the
    // cache-hit fast path. For the cache-miss case where the thread
    // turned out to be genuinely empty, fall through when loading
    // flips false so the bottom-snapshot branch can still call
    // followReplacement for streaming arrival.
    if (itemsLength === 0 && loading) return;
    const groupedNodes = options.getGroupedNodes();
    const hasTimelineRows = groupedNodes.length > 0;
    const listRef = options.getListRef();
    if (hasTimelineRows && !listRef) return;
    restoredThreadId = threadId;
    if (options.stick.owner !== 'restoring') {
      // A gesture or explicit jump during verification already took over.
      saveScrollSnapshot();
      return;
    }
    const snap = getThreadScrollSnapshot(threadId);
    if (isUiRenderTraceEnabled()) {
      const scrollEl = options.getScrollEl();
      recordUiTrace('timeline.restore.effect', {
        threadId,
        snapKind: snap?.kind ?? null,
        snapItemId: snap?.kind === 'anchor' ? snap.itemId : null,
        snapOffsetTop: snap?.kind === 'anchor' ? snap.offsetTop : null,
        itemsLength,
        loading,
        groupedNodesLength: groupedNodes.length,
        hasListRef: listRef !== undefined,
        hasScrollEl: scrollEl !== undefined,
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
        scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
        clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      });
    }
    if (!snap || snap.kind === 'bottom') {
      restoreToBottom();
      return;
    }
    void restoreAnchor(threadId, snap);
  }

  // The controller owns subsequent row and viewport deliveries. Only
  // revealed rows have a scroll range at the time of this restore.
  function restoreToBottom(): void {
    const revealedNodes = options.getRevealedNodes();
    const lastIndex = revealedNodes.length - 1;
    const scrollEl = options.getScrollEl();
    if (isUiRenderTraceEnabled()) {
      recordUiTrace('timeline.restore.bottom.entry', {
        threadId: restoredThreadId,
        lastIndex,
        groupedNodesLength: revealedNodes.length,
        hasListRef: options.getListRef() !== undefined,
        hasScrollEl: scrollEl !== undefined,
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
        scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
        clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
      });
    }
    if (lastIndex < 0) {
      options.stick.finishRestore('empty');
      const threadId = snapshotThreadId();
      if (threadId && options.stick.owner === 'following') {
        setThreadScrollSnapshot(threadId, { kind: 'bottom' });
      }
      return;
    }
    options.stick.finishRestore('bottom');
    saveScrollSnapshot();
    if (isUiRenderTraceEnabled()) {
      recordUiTrace('timeline.restore.bottom.exit', {
        threadId: restoredThreadId,
        branch: 'bottom',
        scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
        scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
      });
    }
  }

  async function restoreAnchor(
    threadId: string,
    snap: Extract<ScrollSnapshot, { kind: 'anchor' }>,
  ): Promise<void> {
    const { token, live, claim } = startNavigation('restore');
    if (isUiRenderTraceEnabled()) {
      recordUiTrace('timeline.restore.anchor.entry', {
        threadId,
        token,
        itemId: snap.itemId,
        offsetTop: snap.offsetTop,
      });
    }
    try {
      await tick();
      const pane = options.getPane();
      if (!live()) {
        if (isUiRenderTraceEnabled()) {
          recordUiTrace('timeline.restore.anchor.bail', {
            threadId,
            token,
            currentRestoreToken: navigationToken,
            currentPaneThreadId: pane.threadId,
            stage: 'after-tick',
          });
        }
        return;
      }
      const groupedNodes = options.getGroupedNodes();
      if (groupedNodes.length > 0 && !options.getListRef()) {
        if (isUiRenderTraceEnabled()) {
          recordUiTrace('timeline.restore.anchor.bail', {
            threadId,
            token,
            stage: 'no-listref',
            groupedNodesLength: groupedNodes.length,
          });
        }
        return;
      }

      const loaded = await pane.loadUntilItem(snap.itemId, live);
      if (isUiRenderTraceEnabled()) {
        recordUiTrace('timeline.restore.anchor.loaded', {
          threadId,
          token,
          loaded,
          itemId: snap.itemId,
        });
      }
      if (!live()) return;
      if (loaded === 'superseded') return;
      if (loaded !== 'loaded') {
        // The snapshot's row is gone (or its load failed and said so):
        // the bottom is the only position left to restore to.
        restoreToBottom();
        return;
      }
      await tick();
      const listRef = options.getListRef();
      if (!live() || !listRef) return;
      const idx = options.resolveTimelineNode(snap.itemId, options.getRevealedNodes())?.index ?? -1;
      const scrollEl = options.getScrollEl();
      if (isUiRenderTraceEnabled()) {
        recordUiTrace('timeline.restore.anchor.scrollToIndex', {
          threadId,
          token,
          idx,
          offsetTop: snap.offsetTop,
          scrollTop: scrollEl ? Math.round(scrollEl.scrollTop) : null,
          scrollHeight: scrollEl ? Math.round(scrollEl.scrollHeight) : null,
          clientHeight: scrollEl ? Math.round(scrollEl.clientHeight) : null,
        });
      }
      if (idx < 0) {
        restoreToBottom();
        return;
      }
      if (!claim()) return;
      options.stick.readAt({ list: listRef, index: idx, align: 'start', offset: -snap.offsetTop });
      saveScrollSnapshot();
    } finally {
      // A switch now in progress owns its own restore.
      if (token === navigationToken) options.stick.cancelRestore();
    }
  }

  // ============================================================
  // Scroll-to-item (search hits, nav rail)
  // ============================================================

  /**
   * Returns whether the jump issued its scroll. The nav rail's landing
   * flash keys on that answer, so a jump that did not issue cannot flash
   * and cannot cancel a newer jump's flash.
   *
   * Every call ends in one outcome, traced as `timeline.jump`:
   * - `issued` / `withheld`: the write went out, to the row or, for a row
   *   the reveal gate still withholds, to the last revealed row.
   * - `missing`: the row is gone from the thread (warning toast).
   * - `failed`: the window load failed and has already reported it.
   * - `superseded`: a newer navigation or a switch owns the viewport.
   * - `cancelled`: the reader moved the scroller while the row loaded.
   * - `unresolved`: the row loaded and nothing renders it (warning toast
   *   and a diagnostic: a defect, never an expected state).
   */
  async function scrollToItem(id: string): Promise<boolean> {
    if (!id) return false;
    const { live, claim, interruption } = startNavigation('explicit');
    const pane = options.getPane();

    // A window cut or a reload of pending pages can supersede the lookup
    // while this navigation still owns the viewport; only those retry.
    let loaded: LoadUntilItemResult = 'superseded';
    for (let attempt = 0; attempt < JUMP_LOOKUP_ATTEMPTS && loaded === 'superseded'; attempt++) {
      loaded = await pane.loadUntilItem(id, live);
      const interrupted = interruption();
      if (interrupted) return finishJump(id, interrupted);
    }
    if (loaded === 'missing') {
      addToast('warning', 'Message is no longer in this thread');
      return finishJump(id, 'missing');
    }
    if (loaded === 'failed') return finishJump(id, 'failed');
    if (loaded === 'superseded') return finishJump(id, 'unresolved', 'lookup-superseded');

    await tick();
    let interrupted = interruption();
    if (interrupted) return finishJump(id, interrupted);
    let target = locateJumpTarget(id);
    if (!target) {
      // A shipped command bell hidden by a completed lifecycle row inside an
      // unshipped run prefix cannot resolve from `pane.items` alone.
      // Load the covering row's run on demand and land on that cover.
      const bell = pane.getItemById(id);
      const taskId = bell && isHideableCommandBell(bell) ? extractClaudeTaskID(bell) : null;
      const coverId = taskId ? pane.activityRuns.coveredTaskItemId(taskId) : null;
      if (coverId && coverId !== id) {
        let coverLoaded: LoadUntilItemResult = 'superseded';
        for (let attempt = 0; attempt < JUMP_LOOKUP_ATTEMPTS && coverLoaded === 'superseded'; attempt++) {
          coverLoaded = await pane.loadUntilItem(coverId, live);
          interrupted = interruption();
          if (interrupted) return finishJump(id, interrupted);
        }
        if (coverLoaded === 'loaded') {
          await tick();
          interrupted = interruption();
          if (interrupted) return finishJump(id, interrupted);
          target = locateJumpTarget(coverId);
        }
      }
    }
    const node = target && !target.withheld ? options.getRevealedNodes()[target.index] : undefined;
    if (target && node?.kind === 'activity_run') {
      // The row is the RUN, and the target may be collapsed into its chip or
      // outside its mount window, so the run is pointed at the item before
      // the outer scroll, which then measures the height that produced. Its
      // own row consumes the focus request once mounted, which is what makes
      // the order here safe: the run need not be on screen yet.
      if (!revealActivityRunItem(pane.activityRuns, node, target.itemId)) {
        // The projected run does not hold the row the resolver found in it.
        // The outer jump still lands on the run.
        console.warn('Timeline jump could not reveal an activity run member');
        reportFrontendDiagnostic('Timeline jump could not reveal an activity run member', 'stage=run-reveal');
      }
      await tick();
      interrupted = interruption();
      if (interrupted) return finishJump(id, interrupted);
      // Expanding a chip re-measures every row after it, so the index is
      // re-resolved rather than reused.
      target = locateJumpTarget(target.itemId);
    }
    const listRef = options.getListRef();
    if (!target || !listRef) return finishJump(id, 'unresolved', target ? 'no-list' : 'no-node');
    if (!claim()) return finishJump(id, 'superseded');
    options.stick.readAt({ list: listRef, index: target.index, align: 'center' });
    return finishJump(id, target.withheld ? 'withheld' : 'issued', '', target);
  }

  /**
   * The revealed node to land on. A row the reveal gate still withholds
   * lands on the last revealed node, the frontier it reveals below.
   */
  function locateJumpTarget(id: string): (ResolvedTimelineNode & { withheld: boolean }) | null {
    const revealed = options.getRevealedNodes();
    const shown = options.resolveTimelineNode(id, revealed);
    if (shown) return { ...shown, withheld: false };
    if (revealed.length === 0 || !options.resolveTimelineNode(id, options.getGroupedNodes())) return null;
    return { index: revealed.length - 1, itemId: id, withheld: true };
  }

  function finishJump(
    id: string,
    outcome: JumpOutcome,
    stage = '',
    target?: ResolvedTimelineNode,
  ): boolean {
    if (outcome === 'unresolved') {
      addToast('warning', 'Could not show that message');
      console.warn(`Timeline jump could not resolve a loaded row (stage=${stage})`);
      reportFrontendDiagnostic('Timeline jump could not resolve a loaded row', `stage=${stage}`);
    }
    if (isUiRenderTraceEnabled()) {
      const pane = options.getPane();
      recordUiTrace('timeline.jump', {
        paneId: pane.paneId,
        threadId: pane.threadId,
        itemId: id,
        outcome,
        stage: stage || null,
        index: target?.index ?? null,
        landedItemId: target?.itemId ?? null,
      });
    }
    return outcome === 'issued' || outcome === 'withheld';
  }

  // Every end of a navigation frees the window's paging claims it held.
  // An explicit jump supersedes restoration even if it finds no destination.
  // Only landing a jump can supersede a concurrent layout hold.
  function startNavigation(source: 'explicit' | 'restore') {
    const pane = options.getPane();
    const { scrollStateKey, switchGeneration } = pane;
    const token = ++navigationToken;
    navigationCancelled = false;
    if (source === 'explicit') options.stick.cancelRestore();
    pane.releaseEndedNavigation();

    function interruption(): 'superseded' | 'cancelled' | null {
      const current = options.getPane();
      if (token !== navigationToken || current.scrollStateKey !== scrollStateKey
        || current.switchGeneration !== switchGeneration) return 'superseded';
      if (navigationCancelled || (source === 'restore' && options.stick.owner !== 'restoring')) return 'cancelled';
      return null;
    }

    const live = () => interruption() === null;
    function claim(): boolean {
      if (!live()) return false;
      cancelHold();
      return true;
    }
    return { token, live, claim, interruption };
  }

  function captureWithdrawal(): () => boolean {
    const token = navigationToken;
    return () => {
      if (token !== navigationToken) return false;
      navigationToken++;
      options.getPane().releaseEndedNavigation();
      return true;
    };
  }

  function beginHold(): AbortSignal {
    hold?.abort();
    hold = new AbortController();
    return hold.signal;
  }

  function noteReaderGesture(): void {
    navigationCancelled = true;
    cancelHold();
    options.getPane().releaseEndedNavigation();
  }

  function saveSnapshotOnDestroy(): void {
    if (!restoredThreadId) return;
    saveScrollSnapshotForThread(restoredThreadId);
    // Unmount is a final edge: the pane is closing or being replaced, and
    // nothing after this will capture. Final, for the same reason the
    // switch-away edge is: the rate bound and size gate exist to thin a
    // per-frame cadence, and there is no cadence left here to thin.
    options.persistSizePriorsExact();
  }

  return {
    get restoredThreadId() {
      return restoredThreadId;
    },
    beginNavigation: () => startNavigation('explicit').claim,
    captureWithdrawal,
    beginHold,
    noteReaderGesture,
    invalidateRestore,
    saveScrollSnapshot,
    handleSwitchEdgePre,
    maybeRestoreAfterFlush,
    scrollToItem,
    saveSnapshotOnDestroy,
  };
}
