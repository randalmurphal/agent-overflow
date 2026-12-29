import { compareTimelinePositions } from '../utils/timelinePosition';
import { untrack } from 'svelte';
import type { Item, Thread } from '../types/models';
import type { TimelineSelection, TimelineScopeContext } from '../../../bindings/agent-overflow/internal/store/models';
import { createThreadItemWindow } from './threadItemWindow.svelte';
import { createThreadRowUiState } from './threadRowUiState.svelte';
import { createThreadStreamingReveal } from './threadStreamingReveal.svelte';
import { createThreadTimelineWindow } from './threadTimelineWindow.svelte';
import { createThreadActivityRuns } from './threadActivityRuns.svelte';
import { createThreadItemStreamApply } from './threadItemStreamApply';
import { createThreadPaneScroll } from './threadPaneScroll.svelte';
import { activityRunOpenLive, activityRunWindowRows } from './activityRunPrefs.svelte';
import { timelinePageShape, nowForLiveContent } from './threadPaneShared';
import { attachTimelineWindow, type WindowObservation } from './timelineWindowResource.svelte';
import { registerTimelineSurface, type TimelineMutation } from './timelineSurfaces';
import { refreshWatchedThreads } from './watchedThreads';
import { readTimelineWindow } from './readTimelineWindow';
import { awaitBackendReplay } from './transportRecovery';
import { threadBackend } from '../transport/entityIndex';
import { threadHasScope } from '../transport/entityScopes';
import { requireEntityBackend } from '../transport/backends';
import { onThreadHistoryInvalidated } from './threadIdentityInvalidation';
import { getThreadScrollSnapshot } from '../utils/threadScrollSnapshots';
import { includesDigestItem, withinDigestExecution } from './timelineDigest';
import { isWindowedTimelineRow } from '../utils/timelineSelection';
import { appendPositionedDelta, applyItemPatchFields, isItemStatusRegression, snapshotRowSupersedesLive } from './threadItems';
import { createRefreshScheduler } from '../utils/refreshScheduler';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { parseJsonObject } from '../utils/parseJsonObject';
import { errString } from '../utils/errors';
import { addErrorToast } from './toast.svelte';

function trackRead() {
  return {
    touched: new Set<string>(), unheldItems: new Map<string, Item>(), unheldMutations: new Set<string>(),
    missedStreamUpdate: false,
  };
}

/** A surface owns its reading window, run expansion, payload leases and reveal state. */
export function createScopedTimeline(thread: Thread, selection: TimelineSelection, key: string) {
  if (!selection.scopeRootId) throw new Error('A scoped timeline requires its transcript root');
  let scope = $state.raw<TimelineScopeContext | null>(null);
  let loading = $state(true);
  let gone = $state(false);
  let generation = $state(0);
  let lastLiveContentAt: number | undefined;
  function stampLiveContent(): void {
    lastLiveContentAt = nowForLiveContent();
  }
  let contextVersion = 0;
  let disposed = false;
  let attachment = $state.raw<ReturnType<typeof attachTimelineWindow> | null>(null);
  // Reacquiring the resource aborts its previous read. Only the current
  // snapshot can use live changes to reconcile its rows.
  let reading: ReturnType<typeof trackRead> | undefined;
  // Held text survives a reconnect. Check the gap after whichever
  // snapshot lands, even if the read that saw it was cancelled.
  let streamGapDuringRead = false;
  const includes = (item: Item) => isWindowedTimelineRow(item, selection)
    && (!selection.digestItemId || includesDigestItem(item, scope?.digest));
  const noteItemMutation = (id: string) => { reading?.touched.add(id); };
  const mutations = {
    noteItemMutation,
    noteItemMutations(items: readonly Item[]) { for (const item of items) noteItemMutation(item.id); },
    noteItemWindowReplacement(before: readonly Item[], after: readonly Item[]) {
      for (const item of before) noteItemMutation(item.id);
      for (const item of after) noteItemMutation(item.id);
    },
  };
  const itemWindow = createThreadItemWindow({
    selection: () => selection, streamingReveal: () => reveal, rowUiState: () => rows,
    activityRuns: () => runs, switchLoad: () => mutations,
  });
  const { getItems, getItemById, itemIndexById, writeItemAt, appendDirectAssistantLiteral,
    replaceTimelineItems, installTimelineItems, commitUpsertResult } = itemWindow;
  const rows = createThreadRowUiState({ getItemById, loadedItems: getItems });
  const scroll = createThreadPaneScroll({
    getLoading: () => loading, getSwitchGeneration: () => generation,
    getItemCount: () => getItems().length, stampLiveContent,
  });
  const reveal = createThreadStreamingReveal({
    getItems, getItemById, getItemIndex: id => itemIndexById.get(id), setItemAt: writeItemAt,
    appendDirectAssistantLiteral, stampLiveContent,
    markLiveAppend: scroll.markLiveAppend,
    appendLivePayloadDeltaForItem: rows.appendLivePayloadDeltaForItem,
    onStreamGap: () => {
      if (reading) streamGapDuringRead = true;
      else contextRefresh.request();
    },
    commitPromotedRow: (row) => { stream.upsertItemsBatch([row]); },
  });
  const window = createThreadTimelineWindow({
    getItems, replaceTimelineItems, installTimelineItems, getThread: () => thread, windowedRowCount: itemWindow.windowedRowCount,
    getSwitchGeneration: () => generation, getScrollController: () => scroll.controller,
    activityRuns: () => runs, selection: () => selection,
    onMissedLiveTail: () => contextRefresh.request({ immediate: true }),
  });
  const runs = createThreadActivityRuns({
    openLive: activityRunOpenLive, windowRows: activityRunWindowRows,
    windowVerified: () => !loading, scrollController: () => scroll.controller, items: getItems,
    windowBounds: () => ({ oldest: window.oldestLoadedCursor, newest: window.newestLoadedCursor }),
    threadId: () => disposed ? null : thread.id, selection: () => selection,
    pageShape: () => timelinePageShape(selection), mountRunMembers: window.mountActivityRunMembers,
    reloadWindow: () => refresh(),
    reportFetchFailure: (message, error, silent) => {
      reportFrontendDiagnostic('scoped timeline member load failed', errString(error));
      if (!silent) addErrorToast(message, error);
    },
  });
  const stream = createThreadItemStreamApply({
    getItems, getItemById, itemIndexById, getThread: () => thread, writeItemAt, commitUpsertResult,
    markLiveAppend: scroll.markLiveAppend,
    // A scoped surface holds child rows only; sends belong to the thread's pane.
    timelineWindow: window, noteSearchableEvent: itemWindow.noteSearchableEvent, streamingReveal: reveal, activityRuns: runs, get selection() { return selection; },
  });
  const contextRefresh = createRefreshScheduler({
    name: 'agent scope context', delayMs: 100, maxWaitMs: 500,
    run: () => refresh().catch(error => reportFrontendDiagnostic('scoped timeline refresh failed', errString(error))),
  });
  // Every surface of the thread sees every event, so a removal this window
  // does not hold must not walk the window.
  function remove(ids: ReadonlySet<string>) {
    if (ids.size === 0) return;
    window.invalidatePendingReads();
    let held = false;
    for (const id of ids) {
      noteItemMutation(id);
      reading?.unheldItems.delete(id);
      if (itemIndexById.has(id)) held = true;
    }
    if (held) replaceTimelineItems(getItems().filter(item => !ids.has(item.id)), { disposeDropped: true });
  }
  function applyMutation(mutation: TimelineMutation) {
    if (gone || disposed) return;
    if (mutation.kind === 'upsert') {
      const accepted: Item[] = [];
      const moved = new Set<string>();
      // The batch's context rows fold here and publish as one scope write.
      const context = scope && { root: scope.root, lifecycle: scope.lifecycle, completion: scope.completion };
      for (const item of mutation.items) {
        const contextItem = context && (item.id === context.root.id ? context.root
          : item.id === context.lifecycle.id ? context.lifecycle
          : item.id === context.completion?.id ? context.completion : undefined);
        if (context && contextItem && !isItemStatusRegression(contextItem as Item, item)) {
          contextVersion++;
          if (item.id === context.root.id) context.root = item;
          if (item.id === context.lifecycle.id) context.lifecycle = item;
          if (item.id === context.completion?.id) context.completion = item;
        }
        if (selection.digestItemId && isWindowedTimelineRow(item, selection)
          && (item.kind === 'user_text' || item.kind === 'assistant_text') && !getItemById(item.id)
          && (!scope || withinDigestExecution(item, scope.digest))) contextRefresh.request();
        if (includes(item)) accepted.push(item);
        else {
          if (reading) {
            noteItemMutation(item.id);
            // A moved row still needs its id in the read ledger so an older
            // snapshot cannot restore it. Only direct scope rows can later
            // enter this window when its digest context changes.
            if (!scope || isWindowedTimelineRow(item, selection)) {
              reading.unheldItems.set(item.id, item);
            } else {
              reading.unheldItems.delete(item.id);
            }
          }
          if (getItemById(item.id)) moved.add(item.id);
        }
        // Before context resolves, a live row may belong to its canonical root.
        if (!scope || item.id === selection.scopeRootId || item.id === scope.lifecycle.id
          || item.completionOf === scope?.lifecycle.id
          || parseJsonObject(item.meta)?.transcript_root_id === selection.scopeRootId) contextRefresh.request();
      }
      if (scope && context && (context.root !== scope.root || context.lifecycle !== scope.lifecycle
        || context.completion !== scope.completion)) scope = { ...scope, ...context };
      remove(moved);
      if (stream.applyProviderItemUpserts(accepted)?.changedItems.length) stampLiveContent();
      if (reading && accepted.some(item => !getItemById(item.id))) reading.missedStreamUpdate = true;
      return;
    }
    if (mutation.kind === 'remove') {
      itemWindow.noteSearchableEvent();
      remove(new Set([mutation.itemId]));
      if (mutation.itemId === selection.scopeRootId) { gone = true; generation++; }
      else contextRefresh.request();
      return;
    }
    if (mutation.kind === 'revert') {
      itemWindow.noteSearchableEvent();
      const cut = mutation.event;
      const kept = new Set(cut.keptAnchorTurnItemIds ?? []);
      const survives = (item: Item) => item.turnIndex < cut.turnIndex
        || (item.turnIndex === cut.turnIndex && kept.has(item.id));
      remove(new Set(getItems().filter(item => !survives(item)).map(item => item.id)));
      window.applyConversationCut(false, { turnIndex: cut.turnIndex, keptAnchorTurnItemIds: kept });
      if (scope?.root && !survives(scope.root as Item)) { gone = true; generation++; }
      else contextRefresh.request();
      return;
    }
    const event = mutation.event;
    let scopeDeltaGapped = false;
    const update = (item: Item, isScopeItem = false): Item => {
      if (item.id !== event.itemId) return item;
      if (mutation.kind === 'meta') return { ...item, meta: mutation.event.meta };
      if (mutation.kind === 'delta') {
        const next = appendPositionedDelta(item, mutation.event);
        if (!next && isScopeItem) scopeDeltaGapped = true;
        return next ?? item;
      }
      if (mutation.event.patch.status && isItemStatusRegression(item, { status: mutation.event.patch.status, updatedAt: mutation.event.patch.updatedAt })) return item;
      return applyItemPatchFields(item, mutation.event.patch);
    };
    if (scope && [scope.root.id, scope.lifecycle.id, scope.completion?.id].includes(event.itemId)) {
      scope = { ...scope, root: update(scope.root as Item, true), lifecycle: update(scope.lifecycle as Item, true),
        completion: scope.completion ? update(scope.completion as Item, true) : undefined };
    }
    if (reading && !getItemById(event.itemId)) {
      reading.unheldMutations.add(event.itemId);
      const item = reading.unheldItems.get(event.itemId);
      if (item) reading.unheldItems.set(event.itemId, update(item));
    }
    if (mutation.kind === 'delta') stream.applyItemDelta(mutation.event);
    else if (mutation.kind === 'meta') stream.applyItemMeta(mutation.event);
    else stream.applyItemPatch(mutation.event);
    if (event.itemId === scope?.root.id || event.itemId === scope?.lifecycle.id || event.itemId === scope?.completion?.id) {
      contextVersion++;
      if (mutation.kind !== 'delta' || scopeDeltaGapped || reading) contextRefresh.request();
    }
  }
  function apply(observation: WindowObservation) {
    if (observation.kind !== 'snapshot') { applyMutation(observation); return; }
    if (observation.gone) {
      gone = true;
      generation++;
      runs.clear();
      installTimelineItems([], { disposeDropped: true });
      window.resetAfterLoadError();
      return;
    }
    gone = false;
    const context = observation.scope ?? observation.page?.scope;
    if (context && (!scope || observation.contextVersion === contextVersion)) {
      scope = context;
      selection = { ...selection, scopeRootId: context.root.id };
      syncWatchedScopes();
    }
    const page = observation.page;
    if (!page) return;
    const current = new Map(getItems().map(item => [item.id, item]));
    const next = new Map((page.items as Item[]).map(item => [item.id, item]));
    const newLiveRows: Item[] = [];
    const dirtyRuns = new Set<string>();
    const markTouchedRun = (candidate: Item | undefined) => {
      if (!candidate || !isWindowedTimelineRow(candidate, selection)) return;
      for (const run of page.runs ?? []) {
        const afterStart = candidate.turnIndex > run.firstTurnIndex
          || (candidate.turnIndex === run.firstTurnIndex && candidate.itemIndex >= run.firstItemIndex);
        const beforeEnd = candidate.turnIndex < run.lastTurnIndex
          || (candidate.turnIndex === run.lastTurnIndex && candidate.itemIndex <= run.lastItemIndex);
        if (afterStart && beforeEnd) dirtyRuns.add(run.firstItemId);
      }
    };
    for (const id of observation.touched) {
      // A concurrent write can change a run stub after the snapshot. Only
      // recheck runs containing that row; writes to other agents or prose
      // must not turn one read into a members request for every run here.
      markTouchedRun(next.get(id));
      markTouchedRun(observation.unheldItems.get(id) ?? current.get(id));
      const item = current.get(id) ?? observation.unheldItems.get(id);
      if (item && !current.has(id) && !next.has(id) && includes(item)) {
        // The live row arrived after the snapshot but before its canonical
        // scope or digest was known. Admit it through the window's normal
        // floor, ceiling and run rules once the snapshot is installed.
        newLiveRows.push(item);
        continue;
      }
      const read = next.get(id);
      if (read && item && snapshotRowSupersedesLive(read, item, reveal.staleRowIds())) continue;
      if (item && includes(item)) next.set(id, item);
      else next.delete(id);
    }
    const { items, refusals } = runs.admitCarriedRows(
      [...next.values()].sort(compareTimelinePositions), page.items as Item[],
      page.runs);
    for (const { item } of refusals) next.delete(item.id);
    installTimelineItems(items, {
      disposeDropped: true, afterCommit: () => {
        window.applyWindowMetadataFromPaged({ ...page, scope: undefined });
        runs.noteRefusals(refusals);
        const changed = [...observation.touched].flatMap(id => next.get(id) ?? []);
        window.refreshCursorsAfterUpserts(changed, page.items as Item[]);
      },
    });
    for (const runId of dirtyRuns) runs.markRunDirty(runId);
    if (newLiveRows.length) stream.applyProviderItemUpserts(newLiveRows);
  }
  async function read(signal: AbortSignal): Promise<WindowObservation | null> {
    const snapshot = trackRead();
    reading = snapshot;
    const surfaceGeneration = generation;
    const windowUnchanged = window.observeWindow();
    const contextAtRead = contextVersion;
    loading = true;
    const ownership = threadBackend(thread.id);
    const backend = requireEntityBackend(ownership);
    if (!threadHasScope('threads:read', thread.id)) throw new Error('Thread history access is unavailable');
    const current = () => !disposed && !signal.aborted && generation === surfaceGeneration
      && threadBackend(thread.id) === ownership && windowUnchanged();
    const superseded = () => {
      if (!signal.aborted && !disposed && !gone && generation === surfaceGeneration) contextRefresh.request();
      return null;
    };
    await awaitBackendReplay(backend);
    if (!current()) return superseded();
    const heldItems = getItems();
    const liveVisible = scroll.controller?.visibleTimelineItemIds?.() ?? null;
    const liveAnchor = liveVisible && liveVisible.size > 0
      ? heldItems.find((item) => liveVisible.has(item.id))?.id ?? ''
      : '';
    // A mounted, populated follower overrides a stale saved anchor; empty
    // initial restoration and unmounted reads still restore from the saved one.
    const mountedPopulatedFollower = Boolean(scroll.controller && heldItems.length > 0 && liveVisible === null);
    const saved = liveAnchor || mountedPopulatedFollower ? null : getThreadScrollSnapshot(key);
    const anchor = liveAnchor || (saved?.kind === 'anchor' ? saved.itemId : '');
    const response = await readTimelineWindow(thread.id, selection, heldItems, window, runs, anchor, current);
    if (!current()) return superseded();
    const commitVisible = scroll.controller?.visibleTimelineItemIds?.() ?? null;
    const commitScrolledUp = Boolean(commitVisible && commitVisible.size > 0);
    if (anchor === '' && commitScrolledUp) return superseded();
    if (liveAnchor !== '' && scroll.controller && !window.hasMoreNewer && !commitScrolledUp && response.page?.hasMoreNewer) {
      return superseded();
    }
    if (response.page?.items.some(item => snapshot.unheldMutations.has(item.id))) snapshot.missedStreamUpdate = true;
    return { kind: 'snapshot', page: response.page, scope: response.scope, gone: response.status === 'gone',
      touched: snapshot.touched, unheldItems: snapshot.unheldItems, contextVersion: contextAtRead };
  }
  async function refresh() { await attachment?.refresh(); }
  // The scopes this surface reads rows from: its own transcript, and the
  // scopes its launch, lifecycle and completion rows live in. For a
  // top-level agent those are the root scope, which the thread watch
  // already delivers; for a nested agent they are the outer agent's
  // transcript, which nothing else names. The backend sends a child row
  // only to a connection naming its scope (./timelineSurfaces.ts).
  let watchedScopeKey = '';
  function watchedScopeRoots(): string[] {
    const roots = new Set<string>();
    if (selection.scopeRootId) roots.add(selection.scopeRootId);
    for (const row of [scope?.root, scope?.lifecycle, scope?.completion]) {
      if (row?.parentId) roots.add(row.parentId);
    }
    return [...roots].sort();
  }
  // Restate the watch when resolution moved the scopes. A row written under
  // a newly named scope before the backend applied the watch never reached
  // this client, so the move also re-reads: the watch frame precedes that
  // read on the socket, and the read's snapshot holds the row.
  function syncWatchedScopes() {
    if (!releaseSurface || disposed) return;
    const roots = watchedScopeRoots();
    const key = roots.join('\u0000');
    if (key === watchedScopeKey) return;
    const previous = new Set(watchedScopeKey ? watchedScopeKey.split('\u0000') : []);
    watchedScopeKey = key;
    refreshWatchedThreads();
    if (roots.some(root => !previous.has(root)) && !gone) contextRefresh.request();
  }
  let releaseSurface: (() => void) | undefined;
  let releaseIdentity: (() => void) | undefined;
  function start() {
    if (attachment || disposed) return;
    // Registered BEFORE the window attaches: registration states this
    // surface's scopes on the socket, so the first read already goes out
    // behind a watch that admits the rows it is about to render.
    watchedScopeKey = watchedScopeRoots().join('\u0000');
    releaseSurface = registerTimelineSurface({ threadId: thread.id, backend: () => threadBackend(thread.id),
      // Untracked: the composition runs inside whatever reaction changed
      // some other source, which must not come to depend on this scope.
      scopeRootIds: () => untrack(watchedScopeRoots), apply: mutation => attachment?.apply(mutation), refresh,
      snapToReceived: reveal.snapAllToReceived });
    attachment = attachTimelineWindow(key, {
      backend: () => threadBackend(thread.id), read, apply,
      endRead: status => {
        const snapshot = reading;
        reading = undefined;
        if (!snapshot || status === 'cancelled' || disposed) return;
        if (status === 'settled' || gone) loading = false;
        const gapOpen = streamGapDuringRead && reveal.hasStreamGaps();
        streamGapDuringRead = false;
        if (!gone && (snapshot.missedStreamUpdate || gapOpen)) contextRefresh.request();
      },
    });
    releaseIdentity = onThreadHistoryInvalidated(owns => {
      if (!owns(thread.id)) return;
      generation++;
      reveal.disposeAll(); runs.clear(); installTimelineItems([], { disposeDropped: true });
      window.resetForFreshThread(); scope = null;
      syncWatchedScopes();
      void refresh().catch(error => reportFrontendDiagnostic('scoped timeline ownership refresh failed', errString(error)));
    });
  }
  return {
    start, refresh, itemWindow, rows, reveal, window, runs, scroll,
    get scope() { return scope; }, get loading() { return loading; }, get gone() { return gone; },
    get error() { return attachment?.error ?? null; },
    get generation() { return generation; }, get lastLiveContentAt() { return lastLiveContentAt; },
    dispose() {
      if (disposed) return;
      disposed = true; generation++; contextRefresh.dispose();
      releaseIdentity?.(); releaseSurface?.(); attachment?.release(); attachment = null;
      reveal.disposeAll(); runs.clear(); rows.clear(); installTimelineItems([], { disposeDropped: true });
    },
  };
}
