import { untrack } from 'svelte';
import { compactShownPaneId, getCompactScreen, isCompactLayout, showCompactList, showCompactThread } from './layoutMode.svelte';
import { closeSidebarPeek } from './sidebarLayout.svelte';
import type { Thread } from '../types/models';
import { createThreadPane, type ThreadPane } from './thread.svelte';
import type { ThreadPaneIngest } from './threadPaneRoles';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import {
  addPaneLayoutItem,
  averagePaneWidthPx,
  demotePane,
  getPaneLayoutItems,
  getPromotedPaneId,
  isSurfaceKind,
  movePaneLayoutItem,
  notePaneLayoutMutation,
  promotePane,
  removePaneLayoutItem,
  sourcePaneIdOf,
  type PaneLayoutItem,
} from './paneLayout.svelte';
import { isToolKind, type ToolPaneKind } from '../types/toolPane';
import { getThreadById, onThreadDrop, replaceThread as replaceThreadInRegistry } from './threads.svelte';
import { carryUnsavedDraftOffDeletedThread } from './deletedDraftThread';
import { threadReplyRow } from './threadRowFrames';
import { setGitStatusPaneBridge } from './gitStatusStore.svelte';
import { workspaceKeyForThread } from '../utils/workspaceKey';
import {
  setActiveBackendPaneResolver,
  setFocusedThreadResolver,
  setPaneBackend,
} from './selectedBackend.svelte';
import { onBackendDetached } from '../transport/backends';
import { onThreadOwnershipChanged } from '../transport/entityIndex';
import { requestPaneReveal } from './uiChannels';
import {
  onWatchedThreadsComposed,
  refreshWatchedThreads,
  registerWatchedThreadSource,
  watchThreadsBeforeMount,
} from './watchedThreads';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { createStore } from '../utils/store.svelte';

// Active panes, keyed by pane ID. PaneHost mounts panes from layout order;
// command routing and sidebar actions resolve explicit pane targets through
// this registry. Kept as copy-on-write `$state.raw` maps (not `SvelteMap`)
// because `destroyPane` deletes the entry in the same flush that unmounts the
// pane's components, whose teardown cleanups rely on Svelte's `old_values`
// snapshot still resolving the departing `ThreadPane`.
const store = createStore();
const registry = store.raw<ReadonlyMap<string, ThreadPane>>(() => new Map());
const focused = store.state<string | null>(() => 'main');
export type PaneActivation = 'preview' | 'committed';
const activationById = store.raw<ReadonlyMap<string, PaneActivation>>(() => new Map());
const nextPaneNumber = store.value(() => 1);

// Per-thread open membership for sidebar rows and tree previews so switching
// a thread or opening a pane wakes only the threads whose open state flipped,
// rather than every ThreadRow in the sidebar.
const openThreads = createKeyedSignalRegistry<boolean>(false);
store.onReset(() => openThreads.reset());
const openThreadIdSet = store.collection(new Set<string>());

function syncOpenThreads(): void {
  untrack(() => {
    const current = new Set<string>();
    for (const pane of registry.current.values()) {
      if (pane.threadId) current.add(pane.threadId);
    }
    for (const id of openThreadIdSet) {
      if (!current.has(id)) {
        openThreadIdSet.delete(id);
        openThreads.set(id, false);
      }
    }
    for (const id of current) {
      if (!openThreadIdSet.has(id)) {
        openThreadIdSet.add(id);
        openThreads.set(id, true);
      }
    }
  });
}

/** Release the per-thread open/shown signal boxes when a thread is removed. */
function dropOpenThreadSignal(id: string): void {
  openThreadIdSet.delete(id);
  openThreads.drop(id);
  for (const pane of registry.current.values()) pane.dropShownThreadSignal(id);
}
// Installed at startup by installPaneLayoutPersistence.
const persistenceHandler = store.value<(() => void) | null>(() => null);
// The observer lists below are filled by other modules' wiring or on their
// own lifetimes, and each removes its own.
// Notified with a paneId after that pane (a ThreadPane) is destroyed.
// Companion stores register here to cascade-close panes paired to a closing
// source pane. Kept as a registration hook (not direct imports) so
// panes.svelte.ts never depends on companion stores — the dependency runs one
// way only (companion stores read the pane registry, never the reverse).
const paneDestroyedObservers = store.registryCell<readonly ((paneId: string) => void)[]>(() => []);
const paneThreadMountedObservers = store.registryCell<readonly ((paneId: string, threadId: string) => void)[]>(() => []);
// Notified when a thread open replaces a tool pane in place
// (`focusedOpenTargetPane`, `mountThreadForToolPane`). toolPanes.svelte.ts registers here, for the same
// one-way dependency reason as the destroyed observers above.
const toolPaneReplacedObservers = store.registryCell<readonly ((paneId: string, kind: ToolPaneKind) => void)[]>(() => []);

onThreadOwnershipChanged((id) => {
  for (const pane of registry.current.values()) if (pane.threadId === id) void pane.refreshOwnership();
});

export function setPanePersistenceHandler(handler: (() => void) | null): void {
  persistenceHandler.current = handler;
}

export function addPaneDestroyedObserver(observer: (paneId: string) => void): () => void {
  paneDestroyedObservers.current = [...paneDestroyedObservers.current, observer];
  return () => {
    paneDestroyedObservers.current = paneDestroyedObservers.current.filter((existing) => existing !== observer);
  };
}

export function addToolPaneReplacedObserver(
  observer: (paneId: string, kind: ToolPaneKind) => void,
): () => void {
  toolPaneReplacedObservers.current = [...toolPaneReplacedObservers.current, observer];
  return () => {
    toolPaneReplacedObservers.current = toolPaneReplacedObservers.current.filter((existing) => existing !== observer);
  };
}

export function addPaneThreadMountedObserver(
  observer: (paneId: string, threadId: string) => void,
): () => void {
  paneThreadMountedObservers.current = [...paneThreadMountedObservers.current, observer];
  return () => {
    paneThreadMountedObservers.current = paneThreadMountedObservers.current.filter(
      (existing) => existing !== observer,
    );
  };
}

function requestPanePersistence(): void {
  persistenceHandler.current?.();
}

/**
 * Ask PaneHost to horizontally scroll the pane into view. Reveal is
 * deliberately decoupled from focus: `focusPane` never scrolls, and only
 * explicit-intent sites (keyboard pane nav, sidebar/palette thread opens,
 * drag-drop, pane reorder, companion open, click on an unfocused pane)
 * call this. DOM `focusin` must never reach it — window re-activation and
 * focus-trap restores re-fire focus events, and revealing on those yanked
 * the strip away from wherever the user had scrolled.
 *
 * One reveal lives outside this channel: PaneHost itself snaps the focused
 * pane into view when the strip (re)appears (startup restore, global
 * settings surface closing) — it cannot route through here because
 * PaneHost mounts after the restore flow runs, so no listener exists yet.
 */
export function revealPane(paneId: string): void {
  if (typeof window === 'undefined' || !paneId) return;
  // Under the compact layout "show this pane" also means "leave the list",
  // and on desktop it closes a sidebar peek laid over the panes.
  showCompactThread();
  closeSidebarPeek();
  requestPaneReveal(paneId);
}

function hasLayoutPane(paneId: string): boolean {
  return getPaneLayoutItems().some((item) => item.paneId === paneId);
}

function addThreadPaneToLayout(paneId: string, insertIndex?: number): void {
  if (hasLayoutPane(paneId)) return;
  notePaneLayoutMutation();
  addPaneLayoutItem({
    id: paneId,
    paneId,
    kind: 'thread',
    widthPx: averagePaneWidthPx(),
  }, insertIndex, { persist: false });
}

/** Layout index for a new pane: right of the focused pane, else the end. */
export function resolveNewPaneInsertIndex(insertIndex?: number): number {
  if (insertIndex !== undefined) return insertIndex;
  const layoutItems = getPaneLayoutItems();
  const focusedIndex = focused.current
    ? layoutItems.findIndex((item) => item.paneId === focused.current)
    : -1;
  return focusedIndex >= 0 ? focusedIndex + 1 : layoutItems.length;
}

/**
 * Ensure the pane is mounted and revealed. If the pane is already
 * present, reuse its layout slot but still navigate to it. Used by the
 * draft-placeholder open flow (`openDraftThreadForProject`) so a
 * pane can host the composer before any real thread row exists.
 */
export function ensurePaneInLayout(paneId: string): void {
  addThreadPaneToLayout(paneId);
  focused.current = paneId;
  revealPane(paneId);
  requestPanePersistence();
}

function nextPaneId(): string {
  // `main` is free only when neither the registry nor the layout holds it: a
  // registry with no thread panes can still sit beside tool panes, and a
  // `main` minted twice would put two layout items under one id.
  if (registry.current.size === 0 && !hasLayoutPane('main')) return 'main';
  let id = `pane-${nextPaneNumber.current}`;
  while (registry.current.has(id) || hasLayoutPane(id)) {
    nextPaneNumber.current += 1;
    id = `pane-${nextPaneNumber.current}`;
  }
  nextPaneNumber.current += 1;
  return id;
}

function orderedPaneIds(): string[] {
  return getPaneLayoutItems()
    .map((item) => item.paneId)
    .filter((paneId) => registry.current.has(paneId));
}

// The panes focus can land on after a close: thread panes, tool panes and
// ticket panes, in layout order. Companions are skipped; their own close
// hands focus back to their source.
function focusablePaneIds(): string[] {
  return getPaneLayoutItems()
    .filter((item) => registry.current.has(item.paneId) || isSurfaceKind(item.kind))
    .map((item) => item.paneId);
}

// Every registry pane saves the layout when its thread identity changes, so
// no open, switch or draft materialization can leave a reload restoring a
// thread the pane no longer shows. Restoring the registry from the saved
// layout is not an edit to it: those identity changes save nothing, or a
// reload mid-restore would find a partial layout.
// One token per restore in flight; a reset forgets them, so a restore that
// settles after it removes nothing.
const restores = store.collection(new Set<object>());
// A reset models a reload: each pane lets its thread go without saving the
// layout, and the watched set drops the panes' threads.
store.onReset(() => {
  const restore = {};
  restores.add(restore);
  try {
    for (const pane of registry.current.values()) pane.clear();
  } finally {
    restores.delete(restore);
  }
  registry.current = new Map();
  refreshWatchedThreads();
});

function newThreadPane(paneId: string): ThreadPane {
  return createThreadPane({
    paneId,
    onThreadChanged: () => {
      syncOpenThreads();
      if (restores.size === 0) requestPanePersistence();
    },
  });
}

function registerPane(id: string, pane: ThreadPane, activation: PaneActivation = 'committed'): ThreadPane {
  const nextPanes = new Map(registry.current);
  nextPanes.set(id, pane);
  registry.current = nextPanes;
  const nextActivation = new Map(activationById.current);
  nextActivation.set(id, activation);
  activationById.current = nextActivation;
  syncOpenThreads();
  return pane;
}

export function ensureMainPane(): ThreadPane {
  let main = registry.current.get('main');
  if (!main) {
    main = newThreadPane('main');
    registerPane('main', main, 'committed');
  }
  return main;
}

export function getMainPane(): ThreadPane {
  const main = registry.current.get('main');
  if (!main) {
    throw new Error('Pane registry is missing the main pane.');
  }
  return main;
}

export function createPane(id: string): ThreadPane {
  const existing = registry.current.get(id);
  if (existing) return existing;
  const pane = newThreadPane(id);
  return registerPane(id, pane, 'committed');
}

export function getPane(id: string): ThreadPane | undefined {
  return registry.current.get(id);
}

export function registerPaneForTest(id: string, pane: ThreadPane): void {
  registerPane(id, pane, 'committed');
}

export function getFocusedPane(): ThreadPane {
  const pane = getFocusedPaneOrNull();
  if (!pane) {
    throw new Error(`Focused pane "${focused.current ?? 'none'}" is not registered.`);
  }
  return pane;
}

// Resolve a layout pane id to the thread pane that owns it: thread panes
// resolve to themselves, companion panes (plan/review/browser/agent/
// take-control) to their sourcePaneId. Resolution goes through the layout
// store's membership-keyed lookup — never the raw items array — so this
// store never depends on companion stores AND reactive callers (ChatView's
// per-frame read-mark gates) don't re-run on divider-drag width churn.
function resolveThreadPaneId(paneId: string | null): string | null {
  if (!paneId) return null;
  if (registry.current.has(paneId)) return paneId;
  return sourcePaneIdOf(paneId);
}

/**
 * The ThreadPane that thread-scoped actions (composer targeting, thread
 * opens, command context) should act on. When a companion pane is focused
 * this resolves to its source thread pane — the companion belongs to that
 * thread. Pane-scoped commands (close/move) must use the raw
 * `getFocusedPaneId()` instead so they act on the companion itself.
 */
export function getFocusedPaneOrNull(): ThreadPane | null {
  return getThreadPaneOf(focused.current);
}

/**
 * The ThreadPane that owns layout pane `paneId`: itself for a thread pane
 * or a thread-hosting companion, its source for a panel companion; null
 * for none. Reactive, as `getFocusedPaneOrNull`.
 */
export function getThreadPaneOf(paneId: string | null): ThreadPane | null {
  const threadPaneId = resolveThreadPaneId(paneId);
  return threadPaneId ? registry.current.get(threadPaneId) ?? null : null;
}

/** Why an open that awaited something is refused: its pane moved on. */
export const PANE_MOVED_ON = 'The pane moved on before the thread opened.';

/**
 * A check, made now, that `pane` is still registered and still shows the
 * thread it shows now. An open that awaits a read before it places the
 * thread asks it after, so the thread lands only where the click was made.
 */
export function paneUnchanged(pane: ThreadPane): () => boolean {
  const threadId = pane.thread?.id ?? null;
  return () => registry.current.get(pane.paneId) === pane && (pane.thread?.id ?? null) === threadId;
}

/** `getFocusedPaneOrNull()`'s pane id, without requiring the pane object. */
export function getFocusedThreadPaneId(): string | null {
  return resolveThreadPaneId(focused.current);
}

/**
 * Set logical focus. Accepts any mounted layout pane — thread panes and
 * companions alike. Never scrolls: callers that represent genuine
 * navigation intent pair this with `revealPane`.
 */
export function focusPane(id: string): void {
  if (focused.current === id) return;
  if (!registry.current.has(id) && !hasLayoutPane(id)) return;
  focused.current = id;
  requestPanePersistence();
}

export function getFocusedPaneId(): string | null {
  return focused.current;
}

/**
 * The pane a keyboard command acts on, null for none (reactive). Find, the
 * browser chords, the shell's reload route and `pane.close` all ask this,
 * so none acts on a pane the screen does not show:
 * - desktop: the focused pane, or the promoted pane while focus is on one
 *   the promotion covers;
 * - compact: the pane the thread screen shows, whichever pane holds focus
 *   (opening a companion leaves focus on its source), and none on the
 *   list screen.
 */
export function paneCommandTarget(): string | null {
  if (isCompactLayout()) return getCompactScreen() === 'thread' ? compactShownPaneId() : null;
  return getPromotedPaneId() ?? focused.current;
}

/**
 * Whether `paneId`, focused, would be the keyboard's target
 * (paneCommandTarget): no promoted pane covers it on the desktop, and the
 * compact thread screen shows it. Reactive.
 */
export function paneTakesCommandsWhenFocused(paneId: string): boolean {
  if (isCompactLayout()) return getCompactScreen() === 'thread' && compactShownPaneId() === paneId;
  return (getPromotedPaneId() ?? paneId) === paneId;
}

/**
 * The header button, title double-click and `pane.togglePromoted`: demote
 * the promoted pane, or focus and promote this one. Focus comes first
 * because focus moving to another pane demotes (PaneHost).
 */
export function togglePanePromotion(paneId: string): void {
  if (getPromotedPaneId() === paneId) {
    demotePane();
    return;
  }
  if (!hasLayoutPane(paneId)) return;
  focusPane(paneId);
  promotePane(paneId);
}

export function getAllPanes(): ReadonlyMap<string, ThreadPane> {
  return registry.current;
}

export function listPanes(): ThreadPane[] {
  return Array.from(registry.current.values());
}

export function iterPanes(): IterableIterator<ThreadPane> {
  return registry.current.values();
}

/**
 * Every registered pane, narrowed to the ingest surface. The event and
 * recovery modules acquire panes only here, so a new pane member they use
 * fails to compile until threadPaneRoles.ts lists it.
 */
export function ingestPanes(): Iterable<ThreadPaneIngest> {
  return registry.current.values();
}

export function panesShowingThread(threadId: string): ThreadPane[] {
  return listPanes().filter((pane) => pane.threadId === threadId);
}

export function isThreadVisible(threadId: string): boolean {
  return findPaneShowingThread(threadId) !== null;
}

/**
 * Per-thread reactive check for whether `threadId` is mounted in any pane.
 * Subscribes only to this thread's signal box so pane opens, closes, and
 * thread switches wake only the affected rows rather than every sidebar row.
 */
export function isThreadOpen(threadId: string): boolean {
  return openThreads.get(threadId);
}

/**
 * Ids of every thread mounted in some pane. Reactive over the registry and
 * each pane's threadId; callers that read it inside a $derived re-run only
 * when a pane opens, closes, or swaps thread.
 */
export function openThreadIds(): Set<string> {
  const ids = new Set<string>();
  for (const pane of registry.current.values()) {
    if (pane.threadId) ids.add(pane.threadId);
  }
  return ids;
}

/**
 * Every pane currently hosting a draft placeholder for `projectId`.
 *
 * A placeholder has no thread row, so nothing the backend broadcasts can
 * reach it — the fan-out has to happen here. Callers that act on project or
 * workspace state (new-thread defaults, a checkout, a worktree removal) use
 * this so every open "New Thread" composer on that project observes the
 * change, not just the one the user clicked in.
 */
export function forEachDraftPlaceholderPane(
  projectId: string,
  fn: (pane: ThreadPane) => void,
): void {
  if (!projectId) return;
  for (const pane of registry.current.values()) {
    if (!pane.hasDraftPlaceholder) continue;
    if (pane.thread?.projectId !== projectId) continue;
    fn(pane);
  }
}

export function destroyPane(id: string): void {
  const pane = registry.current.get(id);
  if (!pane) return;
  const order = focusablePaneIds();
  const removedIndex = order.indexOf(id);
  const nextFocusId = removedIndex > 0
    ? order[removedIndex - 1]
    : order.find((paneId) => paneId !== id) ?? null;
  // Cache the thread's item window before clear() empties it, so a later
  // reopen restores warm instead of cold-fetching (and paying the
  // estimate→measure spring). The timeline component is still mounted
  // here — unmount happens on the flush after the registry update below.
  pane.snapshotForClose();
  pane.clear();
  const nextPanes = new Map(registry.current);
  nextPanes.delete(id);
  registry.current = nextPanes;
  const nextActivation = new Map(activationById.current);
  nextActivation.delete(id);
  activationById.current = nextActivation;
  // The pane's staged machine goes with the pane. Left behind it is a map
  // entry that grows for the life of the session and, if a pane id is ever
  // reused, stages a machine nobody picked.
  setPaneBackend(id, null);
  removePaneLayoutItem(id, { persist: false });
  // Cascade: paired companion panes close with their source. Fired after the
  // source pane is fully torn down so observers see consistent registry/layout
  // state.
  for (const observer of paneDestroyedObservers.current) observer(id);
  // Focus fixup AFTER the cascade: focus may have pointed at this pane OR
  // at one of its just-closed companions — both leave a dangling id.
  if (focused.current && !registry.current.has(focused.current) && !hasLayoutPane(focused.current)) {
    focused.current = nextFocusId;
    if (nextFocusId) revealPane(nextFocusId);
  }
  // The thread screen with nothing on it is the list. Compact has no close
  // control of its own, so the last pane goes here only when something
  // else took it (a deleted thread, a detached machine), and leaving the
  // person on an empty screen with no back button is a dead end. A tool pane
  // left in the strip is still something on screen. Off compact this is a
  // no-op stamp.
  if (getPaneLayoutItems().length === 0) showCompactList();
  // After the companion cascade, so one recompute covers every pane the
  // close removed rather than one per observer.
  syncOpenThreads();
  refreshWatchedThreads();
  requestPanePersistence();
}

/**
 * Remove a tool or ticket pane's layout item and move focus to the adjacent
 * pane, the way `destroyPane` does for a thread pane. Returns false when
 * `paneId` is neither. The tool and ticket pane stores are the callers;
 * focus is this store's, so the removal lives here.
 */
export function removeSurfacePaneFromLayout(paneId: string): boolean {
  const item = getPaneLayoutItems().find((candidate) => candidate.paneId === paneId);
  if (!item || !isSurfaceKind(item.kind)) return false;
  const order = focusablePaneIds();
  const removedIndex = order.indexOf(paneId);
  const nextFocusId = removedIndex > 0
    ? order[removedIndex - 1]
    : order.find((candidate) => candidate !== paneId) ?? null;
  notePaneLayoutMutation();
  removePaneLayoutItem(paneId, { persist: false });
  if (focused.current === paneId) {
    focused.current = nextFocusId;
    if (nextFocusId) revealPane(nextFocusId);
  }
  if (getPaneLayoutItems().length === 0) showCompactList();
  requestPanePersistence();
  return true;
}

export function closePanesShowingThread(threadId: string): void {
  const toDestroy: string[] = [];
  for (const pane of registry.current.values()) {
    if (pane.threadId === threadId) toDestroy.push(pane.paneId);
  }
  for (const id of toDestroy) destroyPane(id);
}

/**
 * The thread is deleted. A pane holding unsaved composer text for it keeps
 * that text in a fresh thread (deletedDraftThread.ts); every other pane on
 * it closes.
 */
export function followDeletedThread(threadId: string): void {
  const toDestroy: string[] = [];
  for (const pane of registry.current.values()) {
    if (pane.threadId !== threadId) continue;
    if (!carryUnsavedDraftOffDeletedThread(pane, threadId)) toDestroy.push(pane.paneId);
  }
  for (const id of toDestroy) destroyPane(id);
}

export function closePanesShowingThreads(threadIds: Iterable<string>): void {
  const idSet = new Set(threadIds);
  if (idSet.size === 0) return;
  const toDestroy: string[] = [];
  for (const pane of registry.current.values()) {
    if (pane.threadId && idSet.has(pane.threadId)) toDestroy.push(pane.paneId);
  }
  for (const id of toDestroy) destroyPane(id);
}

/**
 * Close every pane holding a draft placeholder for one of `projectIds`. A
 * placeholder has no thread id, so `closePanesShowingThreads` cannot name
 * it; it is created in, and routed through, its project
 * (transport/threadOwner.ts). Callers are the events that end a project for
 * this client: its computer detaching, or the project being deleted. A
 * detached computer can no longer be asked to close the placeholders'
 * terminals, and no other computer owns them, so `computerDetached` drops
 * them without the call.
 */
export function closeDraftPlaceholderPanes(
  projectIds: Iterable<string>,
  opts: { computerDetached?: boolean } = {},
): void {
  const idSet = new Set(projectIds);
  if (idSet.size === 0) return;
  const toDestroy: ThreadPane[] = [];
  for (const pane of registry.current.values()) {
    const placeholder = pane.draftPlaceholder;
    if (placeholder && idSet.has(placeholder.projectId)) toDestroy.push(pane);
  }
  for (const pane of toDestroy) {
    if (opts.computerDetached) pane.dropDraftPlaceholderTerminals();
    destroyPane(pane.paneId);
  }
}

export function getPaneActivation(id: string): PaneActivation {
  return activationById.current.get(id) ?? 'committed';
}

export function commitPanePreview(id: string): void {
  if (!registry.current.has(id)) return;
  if (activationById.current.get(id) === 'committed') return;
  const nextActivation = new Map(activationById.current);
  nextActivation.set(id, 'committed');
  activationById.current = nextActivation;
}

export function resetPaneRegistry(nextFocusedPaneId: string | null = null): void {
  for (const pane of registry.current.values()) pane.clear();
  registry.current = new Map();
  activationById.current = new Map();
  focused.current = nextFocusedPaneId;
  nextPaneNumber.current = 1;
  syncOpenThreads();
  refreshWatchedThreads();
}

export async function hydrateRestoredPaneRegistry(
  entries: Array<{ paneId: string; thread: Thread }>,
  nextFocusedPaneId: string | null,
): Promise<void> {
  const restore = {};
  restores.add(restore);
  try {
    await restorePaneRegistry(entries, nextFocusedPaneId);
  } finally {
    restores.delete(restore);
  }
}

async function restorePaneRegistry(
  entries: Array<{ paneId: string; thread: Thread }>,
  nextFocusedPaneId: string | null,
): Promise<void> {
  for (const pane of registry.current.values()) pane.clear();
  const nextPanes = new Map<string, ThreadPane>();
  const nextActivation = new Map<string, PaneActivation>();
  const hydratedPanes: Array<{ pane: ThreadPane; thread: Thread }> = [];
  // The other door into the registry. `paneLayoutPersistence` drops repeated
  // thread ids before it gets here; if one still arrives, the restore would
  // silently rebuild the two-panes-one-thread state the invariant forbids.
  const restoredThreadIds = new Set<string>();
  const droppedPaneIds = new Set<string>();
  for (const entry of entries) {
    if (restoredThreadIds.has(entry.thread.id)) {
      const detail = `thread ${entry.thread.id} requested for pane ${entry.paneId} and an earlier pane`;
      console.error(`[panes] duplicate thread in restore; pane skipped (${detail})`);
      reportFrontendDiagnostic(
        'panes: restore supplied one thread for two panes — the paneLayoutPersistence dedup '
        + 'let a duplicate through (frontend/CLAUDE.md → State ownership)',
        detail,
      );
      droppedPaneIds.add(entry.paneId);
      continue;
    }
    restoredThreadIds.add(entry.thread.id);
    const pane = newThreadPane(entry.paneId);
    nextPanes.set(entry.paneId, pane);
    nextActivation.set(entry.paneId, 'committed');
    hydratedPanes.push({ pane, thread: entry.thread });
  }
  registry.current = nextPanes;
  activationById.current = nextActivation;
  focused.current = nextFocusedPaneId && registry.current.has(nextFocusedPaneId) ? nextFocusedPaneId : null;
  nextPaneNumber.current = 1;
  // The other door into a mount, and it opens every restored pane's loads
  // at once — so the whole restored set is watched before any of them fire,
  // for the reason replaceThreadInPane watches ahead of its own switch.
  watchThreadsBeforeMount(hydratedPanes.map(({ thread }) => thread.id));
  const results = await Promise.allSettled(
    hydratedPanes.map(({ pane, thread }) => pane.switchThread(thread)),
  );
  for (const [index, result] of results.entries()) {
    if (result.status === 'fulfilled') continue;
    const paneId = hydratedPanes[index]?.pane.paneId ?? 'unknown';
    droppedPaneIds.add(paneId);
    console.error(`Failed to restore pane "${paneId}":`, result.reason);
  }
  if (droppedPaneIds.size === 0) {
    syncOpenThreads();
    refreshWatchedThreads();
    return;
  }
  // Skipped duplicates were never registered, so only their layout slot needs
  // clearing; the map deletes below are no-ops for them.
  const remainingPanes = new Map(registry.current);
  const remainingActivation = new Map(activationById.current);
  for (const paneId of droppedPaneIds) {
    remainingPanes.get(paneId)?.clear();
    remainingPanes.delete(paneId);
    remainingActivation.delete(paneId);
    removePaneLayoutItem(paneId, { persist: false });
  }
  registry.current = remainingPanes;
  activationById.current = remainingActivation;
  // One recompute for the whole drop pass, after the registry has settled.
  syncOpenThreads();
  refreshWatchedThreads();
  // Based on what was REQUESTED, not on what survived the resolve above: a
  // focused pane that was deduplicated never entered `panes`, so
  // `focusedPaneId` is already null here and a truthiness check would skip
  // the fallback entirely — leaving the session with no focused pane at all,
  // and every keyboard pane command a no-op until the user clicks one.
  if (
    nextFocusedPaneId !== null
    && (focused.current === null || droppedPaneIds.has(focused.current))
  ) {
    focused.current = orderedPaneIds()[0] ?? null;
  }
}

export function findPaneShowingThread(threadId: string): ThreadPane | null {
  for (const pane of registry.current.values()) {
    if (pane.threadId !== threadId) continue;
    return pane;
  }
  return null;
}

/**
 * One thread is mounted in at most one pane. Enforced structurally by
 * `mountThreadInPane` being the only door into `replaceThreadInPane`; this is
 * the tripwire for a future path that mounts around it.
 *
 * Not dev-gated. It costs one scan of a registry holding a handful of panes,
 * on a user-initiated mount, and a breach produces two panes that disagree
 * about one thread — worth the evidence in the field, not just on a dev
 * machine. Constant message, ids in `detail`: an id in the message would mint
 * a diagnostic signature per thread and bypass the per-signature cap.
 */
function reportDuplicateMount(threadId: string, targetPaneId: string): void {
  for (const pane of registry.current.values()) {
    if (pane.paneId === targetPaneId || pane.threadId !== threadId) continue;
    const detail = `thread ${threadId} already in pane ${pane.paneId}, mounting into ${targetPaneId}`;
    console.error(`[panes] duplicate thread mount (${detail})`);
    reportFrontendDiagnostic(
      'panes: one thread mounted in two panes — an open bypassed mountThreadInPane '
      + '(frontend/CLAUDE.md → State ownership)',
      detail,
    );
    return;
  }
}

/**
 * Mount a thread into a pane unconditionally. PRIVATE: every open goes
 * through `mountThreadInPane`, which probes for an existing mount first.
 * Calling this directly is how a thread ends up in two panes.
 */
/**
 * The pane a thread open or a new draft lands in when `pane` is the target.
 * A side chat is a ThreadPane, so focus resolves to it, but it holds one
 * thread for its whole life: the fork it was cut for, mounted while the pane
 * is still empty. Once that is in place, anything else the user opens goes
 * to the source pane beside it, whose thread switch then hides the side
 * chat until that thread is shown again. Layout-level, so it needs nothing
 * from the companion store.
 */
export function threadHostPane(pane: ThreadPane): ThreadPane {
  if (!pane.threadId) return pane;
  const sourceId = sourcePaneIdOf(pane.paneId);
  const source = sourceId ? registry.current.get(sourceId) : undefined;
  return source ?? pane;
}

async function replaceThreadInPane(
  thread: Thread,
  targetPane: string | ThreadPane,
  activation: PaneActivation,
  mountOptions: MountThreadOptions = {},
): Promise<ThreadPane> {
  const requested = typeof targetPane === 'string'
    ? registry.current.get(targetPane)
    : targetPane;
  if (!requested) {
    throw new Error(`Target pane "${targetPane}" is not registered.`);
  }
  const target = mountOptions.inPlace ? requested : threadHostPane(requested);
  reportDuplicateMount(thread.id, target.paneId);
  if (!registry.current.has(target.paneId)) {
    registerPane(target.paneId, target, activation);
  } else {
    const nextActivation = new Map(activationById.current);
    nextActivation.set(target.paneId, activation);
    activationById.current = nextActivation;
  }
  addThreadPaneToLayout(target.paneId);
  if (!mountOptions.background) {
    focused.current = target.paneId;
    revealPane(target.paneId);
  }
  // Ahead of switchThread, which is what issues this thread's history and
  // window loads: the backend must already be admitting the thread's
  // entity-filtered frames by the time those answers stream back, or the
  // pane renders its first turn without the pushes that accompany it.
  watchThreadsBeforeMount([thread.id]);
  await target.switchThread(thread);
  // Authoritative recompute now the registry can see the mount, replacing
  // the speculative union above. A switchThread that THREW skips this and
  // leaves that one extra id in the sent set until the next composition
  // change — wire bytes on a cache-warmer channel, never a missing frame,
  // which is the direction this may fail in.
  refreshWatchedThreads();
  for (const observer of paneThreadMountedObservers.current) {
    try {
      observer(target.paneId, thread.id);
    } catch (err) {
      reportFrontendDiagnostic('panes: thread-mounted observer failed', String(err));
    }
  }
  return target;
}

/**
 * Focus + reveal the pane already showing `threadId`, or null when none is.
 * A `committed` request also promotes a preview pane — opening a previewed
 * thread deliberately is what commits it.
 *
 * Synchronous on purpose: this runs ahead of every mount, and
 * `openTerminalThread` needs the empty-pane → terminal transition to stay
 * inside one paint frame (an await here reintroduces the "pick a project"
 * flash it was written to avoid).
 */
function revealThreadIfOpen(threadId: string, activation: PaneActivation): ThreadPane | null {
  const pane = findPaneShowingThread(threadId);
  if (!pane) return null;
  if (activation === 'committed') commitPanePreview(pane.paneId);
  focused.current = pane.paneId;
  requestPanePersistence();
  revealPane(pane.paneId);
  return pane;
}

/**
 * A tool or ticket pane gives its layout slot to a new thread pane: its item
 * is removed, the thread pane takes its index and width, and focus moves to
 * it. Null when `surfacePaneId` names no such item in the layout.
 * Layout-level, so it needs nothing from the tool or ticket pane store; a
 * ticket pane's store drops its record as the item leaves the layout.
 */
function replaceSurfacePane(surfacePaneId: string | null): ThreadPane | null {
  const items = getPaneLayoutItems();
  const index = surfacePaneId ? items.findIndex((item) => item.paneId === surfacePaneId) : -1;
  const surface = items[index];
  if (!surface || !isSurfaceKind(surface.kind)) return null;
  const paneId = nextPaneId();
  const pane = createPane(paneId);
  notePaneLayoutMutation();
  removePaneLayoutItem(surface.paneId, { persist: false });
  addPaneLayoutItem({ id: paneId, paneId, kind: 'thread', widthPx: surface.widthPx }, index, { persist: false });
  focused.current = paneId;
  if (isToolKind(surface.kind)) {
    const kind = surface.kind;
    for (const observer of toolPaneReplacedObservers.current) observer(surface.paneId, kind);
  }
  return pane;
}

/**
 * The thread pane an open or a new draft lands in when the caller names no
 * pane: the focused thread pane (a focused companion resolves to its source),
 * else a new thread pane in place of a focused tool or ticket pane, else
 * main. Every path that opens "in the focused pane" resolves here, so a tool
 * or ticket pane is replaced the same way from the sidebar, a shortcut, a
 * deep link or a drop.
 */
export function focusedOpenTargetPane(): ThreadPane {
  return getFocusedPaneOrNull() ?? replaceSurfacePane(focused.current) ?? ensureMainPane();
}

function resolveOpenTargetPane(targetPane?: string | ThreadPane | null): string | ThreadPane {
  return targetPane || focusedOpenTargetPane();
}

export interface MountThreadOptions {
  /**
   * Leave focus and scroll where they are. For a pane reopened alongside the
   * thread the user did open, which is not itself something they asked to
   * look at.
   */
  background?: boolean;
  /**
   * Mount into the target pane even when it is a companion already holding
   * a thread, which otherwise sends the open to its source pane
   * (`threadHostPane`). The agent thread companion's swap to another row.
   */
  inPlace?: boolean;
}

/**
 * THE way a thread is put on screen. Reveals the pane already showing it when
 * there is one — otherwise mounts it in `targetPane` (default: the focused
 * pane, else main). Every open path funnels here, which is what makes
 * "one thread, one pane" a property of the registry rather than a habit of
 * its callers.
 *
 * `activation` is the mount's intent, not just the new pane's state: a
 * `committed` open also promotes an existing preview pane.
 */
export async function mountThreadInPane(
  thread: Thread,
  targetPane?: string | ThreadPane | null,
  activation: PaneActivation = 'committed',
  mountOptions: MountThreadOptions = {},
): Promise<ThreadPane> {
  if (thread.forkPreparing) throw new Error('This fork is still being prepared.');
  notePaneLayoutMutation();
  const existing = revealThreadIfOpen(thread.id, activation);
  if (existing) return existing;
  return replaceThreadInPane(thread, resolveOpenTargetPane(targetPane), activation, mountOptions);
}

/**
 * A tool's own thread open, answered after the tool awaited something: the
 * thread takes `toolPaneId`'s slot while that tool pane is in the layout,
 * else a new pane. Never another existing pane, whatever gained focus
 * meanwhile. Pass null when the surface that asked is gone. A thread already
 * open is revealed where it is.
 */
export async function mountThreadForToolPane(thread: Thread, toolPaneId: string | null): Promise<ThreadPane> {
  if (thread.forkPreparing) throw new Error('This fork is still being prepared.');
  // Probed before the tool pane gives up its slot: a thread already open
  // must not cost the tool its pane.
  const existing = revealThreadIfOpen(thread.id, 'committed');
  if (existing) return existing;
  const slot = replaceSurfacePane(toolPaneId);
  return slot ? mountThreadInPane(thread, slot) : openThreadInNewPane(thread);
}

/**
 * A thread open from a pane that stays on screen (the Pull requests page):
 * the thread opens in a new pane directly right of `paneId` while that pane
 * is in the layout, else right of the focused pane. Never in an existing
 * pane, so an answer that arrives after an await cannot land in one that
 * gained focus meanwhile. A thread already open is revealed where it is.
 */
export async function openThreadBesidePane(thread: Thread, paneId: string): Promise<ThreadPane> {
  const index = getPaneLayoutItems().findIndex((item) => item.paneId === paneId);
  return openThreadInNewPane(thread, index >= 0 ? index + 1 : undefined);
}

export async function openThreadInPane(
  thread: Thread,
  targetPane?: string | ThreadPane | null,
): Promise<ThreadPane> {
  return mountThreadInPane(thread, targetPane, 'committed');
}

export async function openThreadFromNavigation(
  thread: Thread,
  targetPane?: string | ThreadPane | null,
): Promise<ThreadPane> {
  return mountThreadInPane(thread, targetPane, 'preview');
}

/**
 * Move every pane showing an assistant's superseded thread to its current
 * thread: a handoff from this client or another, or the app's own after the
 * provider cleaned up the session (docs/specs/standing-agents.md, "Next
 * thread"). A pane closes instead when the current thread is already shown,
 * since a thread is in one pane at a time. Focus stays where it is.
 */
export function moveAssistantPanes(oldThreadId: string, current: Thread): void {
  for (const pane of panesShowingThread(oldThreadId)) {
    if (findPaneShowingThread(current.id)) {
      destroyPane(pane.paneId);
      continue;
    }
    void replaceThreadInPane(current, pane, getPaneActivation(pane.paneId), { background: true, inPlace: true }).catch((err: unknown) => {
      console.error('Failed to move a pane to the assistant\'s new thread:', err);
      pane.setGeneralError('This assistant moved to a new thread, which could not be opened here.', err);
    });
  }
}

export async function openThreadInNewPane(thread: Thread, insertIndex?: number): Promise<ThreadPane> {
  if (thread.forkPreparing) throw new Error('This fork is still being prepared.');
  // Probed before minting the pane: a thread that is already open must not
  // leave an orphan empty pane behind.
  const existing = revealThreadIfOpen(thread.id, 'committed');
  if (existing) return existing;
  const paneId = nextPaneId();
  const pane = createPane(paneId);
  addThreadPaneToLayout(paneId, resolveNewPaneInsertIndex(insertIndex));
  return mountThreadInPane(thread, pane, 'committed');
}

/**
 * Create a brand-new pane committed to the layout and return it without
 * loading a thread. Callers populate it next — typically by calling
 * `pane.startDraftPlaceholder(project, mode)` for the "+ New Thread in
 * new pane" keyboard shortcut.
 */
export function openEmptyPane(insertIndex?: number): ThreadPane {
  const paneId = nextPaneId();
  const pane = createPane(paneId);
  addThreadPaneToLayout(paneId, resolveNewPaneInsertIndex(insertIndex));
  focused.current = paneId;
  revealPane(paneId);
  requestPanePersistence();
  return pane;
}

export async function openThreadIdInNewPane(threadId: string, insertIndex?: number): Promise<ThreadPane | null> {
  // Probed before the registry lookup: an open thread is revealed even when
  // the sidebar registry no longer carries its row.
  const existing = revealThreadIfOpen(threadId, 'committed');
  if (existing) return existing;
  const thread = getThreadById(threadId);
  if (!thread) return null;
  return openThreadInNewPane(thread, insertIndex);
}

/**
 * Move logical focus one pane left/right in LAYOUT order — every mounted
 * pane is a stop, companions and take-control terminals included. Returns
 * the layout item now focused (callers branch on `kind` for follow-up like
 * composer/terminal DOM focus), or null at the strip's edge.
 */
export function focusAdjacentPane(direction: -1 | 1): PaneLayoutItem | null {
  const items = getPaneLayoutItems();
  const index = focused.current
    ? items.findIndex((item) => item.paneId === focused.current)
    : -1;
  if (index < 0) return null;
  const next = items[index + direction];
  if (!next) return null;
  focused.current = next.paneId;
  requestPanePersistence();
  revealPane(next.paneId);
  return next;
}

export function moveFocusedPane(direction: -1 | 1): void {
  if (!focused.current || !hasLayoutPane(focused.current)) return;
  // A focused companion moves its whole [source + companions] block —
  // movePaneLayoutItem resolves the block from any member pane.
  movePaneLayoutItem(focused.current, direction);
  revealPane(focused.current);
}

/**
 * Apply a Thread update across every UI surface that holds it: the
 * global threads registry (sidebar list) AND every pane currently
 * displaying it.
 *
 * Use anywhere a binding response or local mutation produces a fresh
 * Thread that should be visible everywhere — model change, agent-mode
 * toggle, plan-comments-sent, branch switch, env change, worktree
 * remove, etc.
 *
 * Replaces the dual-write `pane.replaceThread(t); replaceThread(t);`
 * pattern that was scattered across ~13 call sites. Forgetting one
 * half of the pair caused desync between sidebar list and chat header.
 *
 * Server-event handlers in `eventsThreadRows.ts` that need merge-aware
 * semantics (preserving local read markers / latest-completion
 * timestamps across server-pushed updates) keep using `syncThreadRow` —
 * that helper does `syncThread`'s fan-out plus the merge.
 *
 * `syncThread` deliberately does NOT bump project last-activity. The
 * backend's documented invariant (internal/store/threads.go) is that
 * in-place setters (model/branch/workspace/rename/...) do not write
 * threads.updated_at; real activity flows through
 * MarkThreadActivity at three sites (user_text persist, approval /
 * user-input request, turn complete). The frontend mirrors those
 * three sites via syncThreadActivity in eventsThreadRows.ts, which is the
 * legitimate sort-bump path. An unconditional touchProjectActivity
 * here would re-sort the project on every toolbar action.
 */
export function syncThread(thread: Thread): void {
  replaceThreadInRegistry(thread);
  for (const pane of registry.current.values()) {
    if (pane.threadId !== thread.id || !pane.thread) continue;
    pane.replaceThread(thread);
  }
}

/**
 * `syncThread` for a row an RPC returned, from a call started at `mark`
 * (threadRowFrameMark). A thread:updated frame that arrived after the call
 * started is kept over the reply (threadRowFrames.ts). Returns the row the
 * client now holds for the thread.
 */
export function syncThreadReply(reply: Thread, mark: number): Thread {
  const current = getThreadById(reply.id) ?? findPaneShowingThread(reply.id)?.thread;
  const row = threadReplyRow(reply, mark, current);
  if (!row) return current ?? reply;
  syncThread(row);
  return row;
}

// A backend that detached takes its panes with it. The alternative is a
// pane still showing that machine's thread while the entity index has
// forgotten it, at which point the composer re-enables (nothing is
// unreachable once the entry is gone) and the next send resolves to the
// page's own backend. Closing is what this app already does when a thread
// stops being openable, and it is the only answer that cannot re-route.
// A draft placeholder belongs to the computer that owns its project.
onBackendDetached(({ threadIds, projectIds }) => {
  closePanesShowingThreads(threadIds);
  closeDraftPlaceholderPanes(projectIds, { computerDetached: true });
});

const wiring = store.wiring((life) => {
  life.add(onThreadDrop('live', dropOpenThreadSignal));
  life.add(onWatchedThreadsComposed(() => syncOpenThreads()));
  // Every open pane's thread is watched, foreground and background alike:
  // the registry is the whole membership question and nothing about where a
  // pane sits on screen enters it (watchedThreads.ts). Registered by this
  // module's wiring rather than from a component, so the set is composed by
  // the registry that owns it and no mount order can leave it unregistered.
  life.add(registerWatchedThreadSource(function* paneThreadIds() {
    for (const pane of registry.current.values()) {
      if (pane.threadId) yield pane.threadId;
    }
  }));
  // The `selected` route's first question is which thread the person is
  // looking at (stores/selectedBackend.svelte). Armed by this module's wiring
  // because importing panes from that leaf would close the `panes → thread →
  // gitStatusStore → transport` ring.
  life.add(setFocusedThreadResolver(() => getFocusedPaneOrNull()?.thread ?? null));
  // The second half of the same question: which PANE's staged machine the
  // `selected` route should prefer when the focused pane holds a draft that
  // has no indexed thread yet. A resolver rather than a write on every focus
  // change, for the reason above and one more: the focused pane is assigned
  // in eight places, and a push from each is a rule somebody has to
  // remember. Pulling closes the class instead.
  life.add(setActiveBackendPaneResolver(() => getFocusedThreadPaneId()));
  // The git-status store reaches the panes through this bridge. The import
  // goes one way, panes → gitStatusStore, because the reverse closes a cycle
  // (gitStatusStore → panes → thread → gitStatusStore).
  life.add(setGitStatusPaneBridge({
    syncThreadReply,
    reportWorkspaceError(workspaceKey, message, err) {
      // Only the panes still in that workspace: same backend AND same path,
      // since the key carries both. A pane that has moved on is not shown an
      // error about a checkout it left, and a pane on another machine is not
      // shown one about a directory that merely shares a name.
      for (const pane of registry.current.values()) {
        if (workspaceKeyForThread(pane.thread ?? null) !== workspaceKey) continue;
        pane.setGeneralError(message, err);
      }
    },
  }));
});

/** Registers thread cleanup, watches, selected routing and git status, wired at boot by stores/wireAppStores.ts. */
export function wirePanes(): () => void {
  return wiring();
}
