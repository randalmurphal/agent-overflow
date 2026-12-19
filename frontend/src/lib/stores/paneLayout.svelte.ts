import { isToolKind, type ToolPaneKind } from '../types/toolPane';
import { untrack } from 'svelte';
import {
  OVERFLOW_EPSILON_PX,
  minAnchorPaneWidths,
  normalizePaneWidthPx,
  resolvePaneBoundaryDrag,
  type PaneBoundaryDrag,
} from '../utils/paneWidths';
import { createStore } from '../utils/store.svelte';
import { getPaneHostWidth } from './layoutMetrics.svelte';
import { compactShownPaneId, getCompactScreen, isCompactLayout } from './layoutMode.svelte';
import { getMinPaneWidth, onMinPaneWidthChange } from './paneDensity.svelte';
import type { AgentPaneScopeSnapshot } from '../types/settings';

// 'thread' panes host a ChatView for a ThreadPane (the registry in
// panes.svelte.ts). Companion panes are paired to a source thread pane via
// `sourcePaneId`. Most host a surface of their own rather than a thread.
// 'side-chat' and 'agent-thread' are the exceptions: each hosts an ordinary
// ChatView, over the side chat's scratch thread or over the thread an Agents
// row went to, and is a companion because it belongs to the source pane's
// thread. Being thread panes, they can have companions of their own.
// take-control, browser, side-chat and agent-thread are
// live/ephemeral; plan, review, and agent companions are persisted by layout
// persistence and restored through companionPanes.svelte.ts.
//
// Tool panes ('pulls', 'workflows', 'issues') are a third class: an app-wide surface
// with no thread and no source pane. A tool item leads its own layout block
// like a thread pane does (resnap, move and reorder treat it as a lead), is
// not in the ThreadPane registry, and exists at most once per kind under the
// id `tool-<kind>` (toolPanes.svelte.ts).
//
// A ticket pane ('ticket') is a tracker ticket in a pane of its own: it
// leads its block as a tool pane does and has no ThreadPane either, but
// there is one per ticket, under a generated id; which ticket it shows is
// ticketPanes.svelte.ts's.
export type CompanionPaneKind = 'take-control' | 'browser' | 'plan' | 'review' | 'agent' | 'side-chat' | 'agent-thread';
export type PaneLayoutKind = 'thread' | CompanionPaneKind | ToolPaneKind | 'ticket';

/** A block lead with no ThreadPane behind it: a tool pane or a ticket
 * pane. */
export function isSurfaceKind(kind: unknown): kind is ToolPaneKind | 'ticket' {
  return isToolKind(kind) || kind === 'ticket';
}

/** The one layout id a tool kind's pane has. */
export function toolPaneIdFor(kind: ToolPaneKind): string {
  return `tool-${kind}`;
}

export function isCompanionKind(kind: PaneLayoutKind): kind is CompanionPaneKind {
  return kind === 'take-control' ||
    kind === 'browser' ||
    kind === 'plan' ||
    kind === 'review' ||
    kind === 'agent' ||
    kind === 'side-chat' ||
    kind === 'agent-thread';
}

/** A side chat or agent thread companion: a companion that hosts a ChatView. */
export function isThreadHostingPaneKind(kind: PaneLayoutKind): kind is 'side-chat' | 'agent-thread' {
  return kind === 'side-chat' || kind === 'agent-thread';
}

export interface PaneLayoutItem {
  id: string;
  paneId: string;
  kind: PaneLayoutKind;
  // Base width in px. PaneHost renders it as the flex basis: panes
  // stretch proportionally when the window is wider than the sum of
  // widths and horizontal-scroll when it is narrower. Resize semantics
  // live in utils/paneWidths.ts.
  widthPx: number;
  // Set only on companion items: the paneId of the pane this surface is
  // paired to, a thread pane or a side chat. Drives adjacency (companions sit immediately right
  // of their source) and cascade close (source closes → companions close).
  sourcePaneId?: string;
  // Set only on 'agent' companion items, and only by layout RESTORE: the
  // scope the pane was persisted at. It is a carrier, not the truth — the
  // live scope lives in agentPane.svelte.ts, and buildSnapshot reads this
  // only for a pane whose live state has not been created yet (restore ran,
  // the body has not mounted, a width drag already asked for a save). Live
  // state always wins.
  agentScope?: AgentPaneScopeSnapshot;
}

interface PaneLayoutPersistenceHandlers {
  immediate: () => void;
  debounced: () => void;
  flush: () => Promise<void>;
}

interface PaneLayoutMutationOptions {
  persist?: boolean;
}

function defaultMainPaneLayoutItem(): PaneLayoutItem {
  return {
    id: 'main',
    paneId: 'main',
    kind: 'thread',
    widthPx: getMinPaneWidth(),
  };
}

const store = createStore();
const layoutItems = store.raw<PaneLayoutItem[]>(() => []);
// Replaced on every layout mutation; a restore compares the token it began
// with by identity, so one begun before a reset never matches after it.
const mutationRevision = store.value<object>(() => ({}));
export function paneLayoutMutationRevision(): object { return mutationRevision.current; }
// Records layout intent independently of writing a snapshot, so a startup
// restore that is still loading cannot replace a pane the user opened.
export function notePaneLayoutMutation(): void { mutationRevision.current = {}; }

// Installed at startup by installPaneLayoutPersistence.
const persistenceHandlers = store.value<PaneLayoutPersistenceHandlers | null>(() => null);

// Filled by the wiring of other modules (paneFind, ticketPanes,
// terminalWarmPool, workflowsOverlay).
const removalListeners = store.registry(new Set<(paneIds: readonly string[]) => void>());

/**
 * Observe panes leaving the layout. Per-pane state that outlives a body
 * remount (find) is dropped here, whatever body the pane last showed.
 */
export function onPaneLayoutItemsRemoved(listener: (paneIds: readonly string[]) => void): () => void {
  removalListeners.add(listener);
  return () => { removalListeners.delete(listener); };
}

// The promoted pane: one layout item laid over the strip as if it were the
// only pane, until demoted. Per client and never persisted. Compact shows
// one pane already, so it ignores the promotion, refuses a new one, and
// PaneHost clears it on entering compact. PaneHost owns the animation
// toward this intent (panePromotion.svelte.ts).
const promotedPaneId = store.state<string | null>(() => null);

/** Reactive: the promoted pane, null when none or under compact. */
export function getPromotedPaneId(): string | null {
  return isCompactLayout() ? null : promotedPaneId.current;
}

/**
 * Promote a layout pane, replacing any other promotion. Refused (false)
 * under compact or for an id not in the layout.
 */
export function promotePane(paneId: string): boolean {
  if (isCompactLayout()) return false;
  if (!layoutItems.current.some((item) => item.paneId === paneId)) return false;
  promotedPaneId.current = paneId;
  return true;
}

export function demotePane(): void {
  promotedPaneId.current = null;
}

/**
 * Reactive: whether the person can see the mounted pane `paneId` now.
 * The one answer for work that should run only while its pane is seen.
 * - Desktop: true for every mounted pane (the strip shows them side by
 *   side; scrolled partly out of view still counts), except while another
 *   pane is promoted over the strip: then only the promoted pane.
 * - Compact: true only on the thread screen, and only for the one pane the
 *   strip shows (its section holds the strip's centre). During a reveal's
 *   glide that changes once the glide passes halfway, not at the reveal.
 * False for a pane id that is not mounted on compact. Re-evaluates when
 * the mode, the compact screen, the shown pane or the promotion changes;
 * read it inside an effect or `$derived` to follow it.
 */
export function isPaneOnScreen(paneId: string): boolean {
  if (isCompactLayout()) return getCompactScreen() === 'thread' && compactShownPaneId() === paneId;
  return promotedPaneId.current === null || promotedPaneId.current === paneId;
}

function replaceLayoutItems(next: PaneLayoutItem[]): void {
  const previous = layoutItems.current;
  layoutItems.current = next;
  if (promotedPaneId.current !== null && !next.some((item) => item.paneId === promotedPaneId.current)) {
    promotedPaneId.current = null;
  }
  if (removalListeners.size === 0) return;
  const kept = new Set(next.map((item) => item.paneId));
  const removed = previous.filter((item) => !kept.has(item.paneId)).map((item) => item.paneId);
  if (removed.length === 0) return;
  for (const listener of removalListeners) listener(removed);
}

export function setPaneLayoutPersistenceHandlers(handlers: PaneLayoutPersistenceHandlers | null): void {
  persistenceHandlers.current = handlers;
}

function requestLayoutPersistence(debounced = false): void {
  notePaneLayoutMutation();
  if (debounced) persistenceHandlers.current?.debounced();
  else persistCurrentPaneLayout();
}

/** Save focus or pane membership without recording another layout mutation. */
export function persistCurrentPaneLayout(): void {
  persistenceHandlers.current?.immediate();
}

/**
 * Ask for a layout save from a store that owns state the SNAPSHOT reads but
 * the layout items do not hold — currently the agent companion's scope
 * (`agentPane.svelte.ts`). Without it a scope change would sit unsaved until
 * some unrelated layout mutation happened to write, and a reload would
 * restore the pane to a scope the reader had already left.
 */
export function requestPaneLayoutPersistence(): void {
  requestLayoutPersistence();
}

export function flushPaneLayoutPersistence(): Promise<void> {
  return persistenceHandlers.current?.flush() ?? Promise.resolve();
}

function shouldPersist(options?: PaneLayoutMutationOptions): boolean {
  return options?.persist !== false;
}

function cloneLayoutItem(item: PaneLayoutItem): PaneLayoutItem {
  const cloned: PaneLayoutItem = {
    id: item.id,
    paneId: item.paneId,
    kind: item.kind,
    widthPx: normalizePaneWidthPx(item.widthPx),
  };
  if (item.sourcePaneId !== undefined) cloned.sourcePaneId = item.sourcePaneId;
  // Deep-copied: every clone hands out a layout item callers may hold, and a
  // shared breadcrumb array would let one item's trail mutate another's.
  if (item.agentScope !== undefined) {
    cloned.agentScope = {
      scopeItemId: item.agentScope.scopeItemId,
      breadcrumb: item.agentScope.breadcrumb.map((entry) => ({ ...entry })),
    };
  }
  return cloned;
}

export function getPaneLayoutItems(): PaneLayoutItem[] {
  return layoutItems.current;
}

// Membership + pairing identity of the layout, independent of widths.
// Divider drags reassign `layoutItems` every frame with only widthPx
// changed; a $derived whose recomputed value is unchanged stops
// propagation, so routing pairing lookups through this string key keeps
// width churn from re-running reactive consumers (e.g. ChatView's
// read-mark gates via getFocusedThreadPaneId).
const paneMembershipKey = $derived(
  layoutItems.current.map((item) => `${item.paneId}<${item.sourcePaneId ?? ''}`).join('\n'),
);

const sourcePaneIdByPaneId = $derived.by(() => {
  void paneMembershipKey;
  return untrack(() => {
    const bySource = new Map<string, string | null>();
    for (const item of layoutItems.current) bySource.set(item.paneId, item.sourcePaneId ?? null);
    return bySource;
  });
});

// A pane id's kind never changes for its lifetime, so membership alone keys
// this lookup too.
const kindByPaneId = $derived.by(() => {
  void paneMembershipKey;
  return untrack(() => new Map(layoutItems.current.map((item) => [item.paneId, item.kind])));
});

/**
 * Kind of a mounted layout pane, null for an unmounted id. Reactive reads
 * track layout membership only, never pane widths.
 */
export function paneLayoutKindOf(paneId: string): PaneLayoutKind | null {
  return kindByPaneId.get(paneId) ?? null;
}

/**
 * `sourcePaneId` of a mounted layout pane: the paired source thread pane
 * for companions, null for thread panes and unmounted ids. Reactive reads
 * track layout membership/pairing only — never pane widths.
 */
export function sourcePaneIdOf(paneId: string): string | null {
  return sourcePaneIdByPaneId.get(paneId) ?? null;
}

export function addPaneLayoutItem(
  item: PaneLayoutItem,
  insertIndex?: number,
  options?: PaneLayoutMutationOptions,
): void {
  if (layoutItems.current.some((existing) => existing.paneId === item.paneId)) return;
  const nextItem = cloneLayoutItem(item);
  const index = insertIndex === undefined
    ? layoutItems.current.length
    : Math.max(0, Math.min(layoutItems.current.length, insertIndex));
  // Resnap so an insert aimed INSIDE a source+companions block (e.g. "new
  // pane right of the focused pane" while that pane has a review open)
  // lands after the block instead of splitting it.
  layoutItems.current = resnapCompanionItems([
    ...layoutItems.current.slice(0, index),
    nextItem,
    ...layoutItems.current.slice(index),
  ]);
  if (shouldPersist(options)) requestLayoutPersistence();
}

export function removePaneLayoutItem(paneId: string, options?: PaneLayoutMutationOptions): void {
  const next = layoutItems.current.filter((item) => item.paneId !== paneId);
  if (next.length === layoutItems.current.length) return;
  replaceLayoutItems(next);
  if (shouldPersist(options)) requestLayoutPersistence();
}

// A source pane and its companions move as ONE unit: a single-slot move
// that only swapped the pane with its own companion would be undone by the
// resnap (a visible no-op), and a thread could never step past a
// neighbor's companion run. Blocks are [lead + its companions]; moving by
// one means moving past the whole adjacent block.
export function movePaneLayoutItem(paneId: string, direction: -1 | 1): void {
  const blocks = groupPaneBlocks(layoutItems.current);
  const blockIndex = blocks.findIndex((block) => block.some((item) => item.paneId === paneId));
  if (blockIndex < 0) return;
  const nextIndex = blockIndex + direction;
  if (nextIndex < 0 || nextIndex >= blocks.length) return;
  const next = blocks.slice();
  const [block] = next.splice(blockIndex, 1);
  next.splice(nextIndex, 0, block);
  layoutItems.current = resnapCompanionItems(next.flat());
  requestLayoutPersistence();
}

export function movePaneLayoutItemToIndex(paneId: string, insertIndex: number): void {
  const index = layoutItems.current.findIndex((item) => item.paneId === paneId);
  if (index < 0) return;
  const next = layoutItems.current.slice();
  const [item] = next.splice(index, 1);
  const clamped = Math.max(0, Math.min(next.length, insertIndex));
  next.splice(clamped, 0, item);
  layoutItems.current = resnapCompanionItems(next);
  requestLayoutPersistence();
}

// A layout block is a thread pane plus everything that hangs from it: its
// companions, and the companions of a companion that hosts a thread of its
// own (a side chat's agent or review pane). `blockLeadId` walks a companion's
// source chain up to that thread pane. The walk is bounded by the item count,
// so a malformed chain ends as its own block rather than looping.
function blockLeadId(
  item: PaneLayoutItem,
  byPaneId: ReadonlyMap<string, PaneLayoutItem>,
): string {
  let current = item;
  for (let hops = 0; hops < byPaneId.size; hops += 1) {
    if (!isCompanionKind(current.kind) || !current.sourcePaneId) return current.paneId;
    const source = byPaneId.get(current.sourcePaneId);
    if (!source) return current.paneId;
    current = source;
  }
  return current.paneId;
}

function layoutItemsById(items: readonly PaneLayoutItem[]): Map<string, PaneLayoutItem> {
  return new Map(items.map((item) => [item.paneId, item]));
}

/**
 * Item-index range of the [source + companions] block containing `index`
 * in a snapped layout. A plain thread pane is a block of one. Drop
 * targeting uses this so the only insert slots offered around a block are
 * its edges.
 */
export function paneBlockRangeAt(
  items: readonly PaneLayoutItem[],
  index: number,
): { start: number; end: number } {
  const item = items[index];
  if (!item) return { start: index, end: index };
  const byPaneId = layoutItemsById(items);
  const leadId = blockLeadId(item, byPaneId);
  const leadIndex = items.findIndex((candidate) => candidate.paneId === leadId);
  const start = leadIndex >= 0 && leadIndex <= index ? leadIndex : index;
  let end = start;
  for (let i = start + 1; i < items.length; i += 1) {
    const candidate = items[i];
    if (!isCompanionKind(candidate.kind) || blockLeadId(candidate, byPaneId) !== items[start].paneId) break;
    end = i;
  }
  return { start, end };
}

// Groups a (snapped) layout into [lead + its companions] blocks for
// unit-wise movement. A companion whose source is absent forms its own
// block — defensive only, resnap drops those before they persist.
function groupPaneBlocks(items: PaneLayoutItem[]): PaneLayoutItem[][] {
  const blocks: PaneLayoutItem[][] = [];
  const blockByPaneId = new Map<string, PaneLayoutItem[]>();
  for (const item of items) {
    if (isCompanionKind(item.kind) && item.sourcePaneId) {
      const block = blockByPaneId.get(item.sourcePaneId);
      if (block) {
        block.push(item);
        blockByPaneId.set(item.paneId, block);
        continue;
      }
    }
    const block = [item];
    blocks.push(block);
    blockByPaneId.set(item.paneId, block);
  }
  return blocks;
}

// resnapCompanionItems re-pins every companion pane immediately to the right
// of the pane it is paired to (sourcePaneId), preserving the relative order
// of thread panes and the relative order of companions for the same source.
// A companion's own companions follow it before its next sibling, so a side
// chat's agent pane sits between the side chat and whatever else its thread
// has open. This is the structural guarantee behind the user-facing rule "it
// doesn't leave a dangling mf on the side": no reorder can separate companions
// from their source. A companion item whose source is gone is dropped (the
// cascade-close path is the authoritative remover; this is only a defensive
// sweep so a transient orphan can't render).
function resnapCompanionItems(items: PaneLayoutItem[]): PaneLayoutItem[] {
  const companionsBySource = new Map<string, PaneLayoutItem[]>();
  const threadItems: PaneLayoutItem[] = [];
  for (const item of items) {
    if (isCompanionKind(item.kind) && item.sourcePaneId) {
      const companions = companionsBySource.get(item.sourcePaneId) ?? [];
      companions.push(item);
      companionsBySource.set(item.sourcePaneId, companions);
    } else {
      threadItems.push(item);
    }
  }
  const result: PaneLayoutItem[] = [];
  const placed = new Set<string>();
  const appendCompanionsOf = (sourcePaneId: string): void => {
    for (const companion of companionsBySource.get(sourcePaneId) ?? []) {
      if (placed.has(companion.paneId)) continue;
      placed.add(companion.paneId);
      result.push(companion);
      appendCompanionsOf(companion.paneId);
    }
  };
  for (const item of threadItems) {
    result.push(item);
    appendCompanionsOf(item.paneId);
  }
  return result;
}

export interface PaneBoundaryDragArgs
  extends Omit<PaneBoundaryDrag, 'widths' | 'leftIndex' | 'hasRightPane'> {
  /** Pane immediately left of the grabbed boundary. */
  leftPaneId: string;
  /** Adjacent right pane, or null for the end handle at the strip's right edge. */
  rightPaneId: string | null;
  /** Measured pane widths at drag start, by paneId. */
  startWidths: ReadonlyMap<string, number>;
}

// Live-applied on every drag frame. Resolution is pure in deltaPx over
// the drag-start snapshot, so repeated calls retrace instead of
// accumulating. Semantics live in utils/paneWidths.ts.
export function applyPaneBoundaryDrag(args: PaneBoundaryDragArgs): void {
  const leftIndex = layoutItems.current.findIndex((item) => item.paneId === args.leftPaneId);
  if (leftIndex < 0) return;
  if (args.rightPaneId !== null) {
    if (layoutItems.current[leftIndex + 1]?.paneId !== args.rightPaneId) return;
  } else if (leftIndex !== layoutItems.current.length - 1) {
    return;
  }
  const widths = layoutItems.current.map(
    (item) => args.startWidths.get(item.paneId) ?? normalizePaneWidthPx(item.widthPx),
  );
  const resolved = resolvePaneBoundaryDrag({
    widths,
    leftIndex,
    hasRightPane: args.rightPaneId !== null,
    deltaPx: args.deltaPx,
    minPaneWidth: args.minPaneWidth,
    overflowPx: args.overflowPx,
    zeroSum: args.zeroSum,
  });
  if (!resolved) return;
  const next = resolved.map(normalizePaneWidthPx);
  if (layoutItems.current.every((item, index) => item.widthPx === next[index])) return;
  layoutItems.current = layoutItems.current.map((item, index) =>
    item.widthPx === next[index] ? item : { ...item, widthPx: next[index] },
  );
  requestLayoutPersistence(true);
}

/** Double-click reset: every pane back to the density minimum (equal fit). */
export function equalizePaneWidths(minPaneWidth: number): void {
  const width = normalizePaneWidthPx(minPaneWidth);
  if (layoutItems.current.every((item) => item.widthPx === width)) return;
  layoutItems.current = layoutItems.current.map((item) => ({ ...item, widthPx: width }));
  requestLayoutPersistence();
}

// Called at drag end. The fit gate lives HERE, on store data, because
// the caller's DOM may not have flushed the final drag frame yet — a
// stale scrollWidth read could rescale an overflowing layout (see
// minAnchorPaneWidths for why overflow widths must be left alone).
export function minAnchorPaneLayoutWidths(minPaneWidth: number): void {
  if (layoutItems.current.length === 0) return;
  // Unmeasured host: cannot know whether the strip overflows, so leave
  // the widths alone.
  const hostWidth = getPaneHostWidth();
  if (!Number.isFinite(hostWidth)) return;
  // Dividers are zero-width overlays (see PaneDivider), so the panes'
  // widths alone decide whether the strip fits the host.
  const total = layoutItems.current.reduce(
    (sum, item) => sum + normalizePaneWidthPx(item.widthPx),
    0,
  );
  if (total > hostWidth + OVERFLOW_EPSILON_PX) return;
  const anchored = minAnchorPaneWidths(
    layoutItems.current.map((item) => item.widthPx),
    minPaneWidth,
  );
  if (!anchored) return;
  layoutItems.current = layoutItems.current.map((item, index) => ({
    ...item,
    widthPx: normalizePaneWidthPx(anchored[index]),
  }));
  requestLayoutPersistence();
}

/**
 * Re-anchor existing panes when the user lowers the minimum pane width and at
 * least one pane was anchored at/below the previous minimum.
 *
 * When the strip fits the host (or host is unmeasured), scale all panes
 * proportionally so the smallest sits at `nextMin`. When the strip overflows,
 * lower only panes at/below `prevMin` so deliberately widened panes keep their
 * built scroll widths.
 */
function reanchorPaneWidthsForLowerMin(prevMin: number, nextMin: number): void {
  if (nextMin >= prevMin || layoutItems.current.length === 0) return;
  const widths = layoutItems.current.map((item) => item.widthPx);
  if (Math.min(...widths) > prevMin) return;
  const hostWidth = getPaneHostWidth();
  const total = widths.reduce((sum, width) => sum + normalizePaneWidthPx(width), 0);
  let nextWidths: number[] | null;
  if (!Number.isFinite(hostWidth) || total <= hostWidth + OVERFLOW_EPSILON_PX) {
    nextWidths = minAnchorPaneWidths(widths, nextMin);
  } else {
    const lowered = widths.map((width) => (width <= prevMin ? nextMin : width));
    nextWidths = lowered.every((width, index) => width === widths[index]) ? null : lowered;
  }
  if (!nextWidths) return;
  layoutItems.current = layoutItems.current.map((item, index) => ({
    ...item,
    widthPx: normalizePaneWidthPx(nextWidths[index]),
  }));
  requestLayoutPersistence();
}

const wiring = store.wiring((life) => {
  life.add(onMinPaneWidthChange(reanchorPaneWidthsForLowerMin));
});

export function wirePaneLayout(): () => void {
  return wiring();
}

export function averagePaneWidthPx(): number {
  if (layoutItems.current.length === 0) return getMinPaneWidth();
  const total = layoutItems.current.reduce(
    (sum, item) => sum + normalizePaneWidthPx(item.widthPx),
    0,
  );
  return total / layoutItems.current.length;
}

/** Tests: the main thread pane alone in the layout, nothing promoted. */
export function setMainPaneLayoutForTest(): void {
  promotedPaneId.current = null;
  replaceLayoutItems([defaultMainPaneLayoutItem()]);
}

// Verbatim setter, deliberately NOT resnapped: persistence restore
// rebuilds source-then-companions order itself, and PaneHost's broken
// companion fallback needs orphan states to be representable.
export function setPaneLayoutItems(items: PaneLayoutItem[]): void {
  replaceLayoutItems(items.map(cloneLayoutItem));
}

export function setPaneLayoutItemsForTest(items: PaneLayoutItem[]): void {
  setPaneLayoutItems(items);
}
