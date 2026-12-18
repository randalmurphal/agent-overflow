// Projects chronologically ordered items into timeline leaves and agent cards.
// Ordinary rows stay leaves. Awaited launches own a card at their launch;
// detached launches remain immutable spawn leaves. Each detached execution's
// completion owns a separate card, position, status and expansion key.
// Later messages and executions never update an earlier completed card.
// See docs/specs/agent-visibility.md#immutable-agent-history.
//
// Each card opens a separately paged digest. A wait can contain result
// cards. An activity run can contain waits and cards.

import { compareTimelinePositions, type TimelinePosition } from './timelinePosition';
import type { Item } from '../types/models';
import { userMessageIdentity } from './userMessageIdentity';
import { parseJsonObject } from './parseJsonObject';
import {
  isPotentialSubagentLaunch,
  launchRunsDetached,
  subagentDescendantCountFromMeta,
  NO_LOADED_SUBAGENT_CHILDREN,
  subagentLaunchInfo,
} from './subagentLaunch';
import { reportFrontendDiagnostic } from './frontendErrorCapture';
import { isCommandAgentResult } from './commandAgentResult';

const PREVIEW_MAX_CHARS = 160;
// The head of a summary the preview reads.
const PREVIEW_SCAN_CHARS = 512;

// Bounds the whitespace-collapse pass to what a capped preview can show.
function previewScanWindow(summary: string): string {
  return summary.length > PREVIEW_SCAN_CHARS
    ? summary.slice(0, PREVIEW_SCAN_CHARS)
    : summary;
}

type WaitChild = TimelineLeaf | SubagentGroupNode;
export type ActivityRunChild = WaitChild | WaitGroupNode | ReadGroupNode;
export type TimelineNode = ActivityRunChild | ActivityRunNode;

export interface TimelineLeaf {
  kind: 'leaf';
  item: Item;
}

// Reuse structural rows while their stored items are unchanged. Live
// text and progress resolve by id at the mounted row.
const leafByItem = new WeakMap<Item, TimelineLeaf>();
const cardByAnchor = new WeakMap<Item, SubagentGroupNode>();
const waitByCarrier = new WeakMap<Item, WaitGroupNode>();

function leafNode(item: Item): TimelineLeaf {
  let node = leafByItem.get(item);
  if (!node) {
    node = { kind: 'leaf', item };
    leafByItem.set(item, node);
  }
  return node;
}

export interface SubagentGroupNode {
  kind: 'group';
  /** The launch supplies identity, even when it belongs to another scope. */
  parent: Item;
  /** Awaited cards occupy their launch. Each detached execution owns
   * its completion's position and expansion key, including inside waits.
   */
  anchor: Item;
  groupKey: string;
  /** The result supplies status when it is separate from the launch. */
  completion?: Item;
  /** Child count stamped on the anchor when the row was built. */
  descendantCount: number;
  /**
   * The backend-decorated summary from the anchor's meta at build time,
   * or ''. The backend alone ranks a card's children; a mounted card
   * re-reads the live anchor's decoration and falls back to this only
   * when the anchor carries none.
   */
  latestChildSummary: string;
}

export interface WaitGroupNode {
  kind: 'wait_group';
  /** The wait/poll row that anchors the group. */
  parent: Item;
  /** Stable structural key for virtualization. */
  groupKey: string;
  /**
   * The standalone `wait_agent` tool_completion (id like `complete:<carrierId>`,
   * `completionOf === parent.id`) once it has loaded. Rendered AS the group
   * header by `WaitGroup.svelte` in place of the carrier, so a finished wait
   * reads "Finished waiting" + the waited agent list instead of the carrier
   * tool_call's permanent "Waiting for N agents". Undefined while the wait is
   * still running, when the carrier is a terminal wait carrier (those have no
   * split completion item), or before the completion itself has loaded (it can
   * arrive after the carrier, or sit outside the loaded window).
   */
  completion?: Item;
  /**
   * Codex subagent target completion rows observed by this wait. A
   * completion whose launch is a detached spawn renders as that spawn's
   * CARD (`SubagentGroupNode.anchor === completion`); any other observed
   * completion is a leaf. Terminal command completions intentionally
   * render as sibling rows.
   */
  children: WaitChild[];
}

/** Adjacent Read calls in one transcript share a row of file links. */
export interface ReadGroupNode {
  kind: 'read_group';
  /** Stable structural key derived from the first member id. */
  groupKey: string;
  /** Carried directly because this node has no synthetic anchor item. */
  threadId: string;
  /** Grouped Read tool_call items in timeline order. Always >= 1. */
  members: Item[];
}

/**
 * A maximal run of consecutive rail-kind rows (tool calls, completions,
 * thinking, and the subagent / wait / read group containers) wrapped into
 * one row so long stretches of activity can be bounded, scrolled in place,
 * or collapsed to a count chip. Produced by `groupActivityRuns`
 * (`activityRunGrouping.ts`) as the LAST projection pass, after the
 * streaming reveal gate.
 *
 * Not a stored entity: runs are recomputed every projection pass from
 * whatever items are loaded. See `runId` for how identity survives that.
 */
export interface ActivityRunNode {
  kind: 'activity_run';
  /**
   * Registry-assigned identity, stable across the window edges. Deriving
   * a key from the first member id instead would remount the row (and
   * recreate its scroll controller) whenever lazy older-paging extended
   * the run backward or a live-window prune trimmed its head — the second
   * of which happens mid-stream on exactly the long runs this node exists
   * to bound.
   */
  runId: string;
  /** Carried directly because this node has no anchor item of its own. */
  threadId: string;
  /** The wrapped rows, in timeline order. Always >= 1. */
  children: ActivityRunChild[];
  /**
   * Resolved at projection time from the per-pane registry (per-run override,
   * live-open hold under `activityRunLiveDefault === 'expanded'`, else
   * collapsed). Carried on the node so the row signature can price a chip
   * differently from a clip — folding it into the entry-level `expansionSig`
   * instead would drop every row's prior in the thread each time one run was
   * toggled.
   */
  collapsed: boolean;
  /**
   * This run holds the timeline's tail, so new activity lands in it.
   *
   * On the node rather than re-derived per consumer because two of them are
   * not components: the row signature has to price a collapsed LIVE run as a
   * chip over an open clip (it renders both, so a chip-shaped prior would
   * under-estimate it by the height of the clip), and the size estimate has
   * to agree. It flips at most twice in a run's life — once when it takes the
   * tail and once when a later node displaces it — so it costs nothing that
   * the per-delta fields deliberately kept off this node would have cost.
   */
  live: boolean;
  /**
   * This run is the newest node the reader can SEE — the last node in the
   * revealed array. Wider than `live`, which additionally requires that
   * nothing foreign waits behind the reveal gate: closing prose that has
   * arrived on the wire ends `live` while the reader is still watching this
   * run stream. Collapse resolution keys on this
   * (`ActivityRunIdentity.collapsedFor`), and so does the row's scroll
   * controller lifetime, and the auto-collapse gate's skip — tearing the
   * controller down at `live`'s edge cancelled a mid-stream glide and
   * snapped the remainder in one frame (2026-08-19). Under monotonic reveal
   * it flips at most twice per run, same as `live`; truncation
   * (edit-and-resend revert) and late rail membership can hand the tail
   * back, which the controller's snapshot/pin restore covers.
   */
  atTail: boolean;
  /**
   * The mounted row window: `mountedRows` children starting at
   * `mountedFrom`. Defaults to the run's tail and relocates when a jump
   * resolves into the run (`utils/activityRunWindow.ts`).
   *
   * Resolved onto the node rather than read from the registry at render time
   * so it reaches the row signature: moving or growing the window changes a
   * sub-cap run's height, and a signature blind to it would replay the
   * pre-change measured height.
   */
  mountedFrom: number;
  mountedRows: number;
  /**
   * Registry-assigned membership stamp — see `ActivityRunResolution`.
   * The header pairs it with the pane's per-run content revision and the
   * registry's wholesale-replace generation to key its summary, so no
   * change any of the three covers needs a walk over `summaryItemIds`.
   */
  membershipEpoch: number;
  /**
   * Positional identity items for the run, group members included, in
   * timeline order. A detached card names its completion anchor here, never
   * the launch leaf that already belongs to an earlier run.
   */
  memberItemIds: readonly string[];
  /**
   * Current rows the header summarizes. Counts, failure, and the running
   * label come from the current items behind these ids rather than a snapshot
   * baked into the node. Separate from identity membership
   * because an immutable detached launch depends on its later completion,
   * which is also the positional anchor of another run.
   */
  summaryItemIds: readonly string[];
  /**
   * Every PHYSICAL member of the run, whether or not the pane holds it
   * (docs/architecture/timeline-window-pages.md §6). A history page ships
   * a window of a run's members plus a stub counting the rest, so
   * `children` is a slice of the run and this is its true length. Equal to
   * the loaded membership for a run the pane holds whole.
   */
  memberCount: number;
  /**
   * Members outside the loaded span on each side: the server's counts plus,
   * on the older side, the members a window cut shed. The boundaries add
   * their own unmounted loaded rows — "N earlier" is
   * `unshippedBefore + (mountedFrom)` and "N later" is
   * `(children.length - mountedFrom - mountedRows) + unshippedAfter`.
   */
  unshippedBefore: number;
  unshippedAfter: number;
  /**
   * The edges of the span the pane holds as rows. Mounting past either one
   * is what a boundary has to FETCH rather than reveal
   * (`ThreadActivityRuns.fetchMembers`); inside them it is a window move.
   * Both empty only for a run with no loaded member, which cannot be
   * projected — they are the first and last member of `children` for a run
   * the pane holds whole.
   */
  loadedFirstItemId: string;
  loadedLastItemId: string;
}

/**
 * Normalize raw summary text into the collapsed-header preview shape:
 * whitespace collapsed, capped at PREVIEW_MAX_CHARS with an ellipsis.
 */
export function normalizePreviewText(summary: string): string {
  if (summary.length === 0) return '';
  const normalized = previewScanWindow(summary).replace(/\s+/g, ' ').trim();
  if (normalized.length <= PREVIEW_MAX_CHARS) return normalized;
  return `${normalized.slice(0, PREVIEW_MAX_CHARS).trimEnd()}...`;
}

/**
 * Read the backend's subagent aggregates off a launch anchor's meta.
 * No window holds a launch row together with its children, so the
 * backend owns a card's count and preview: the store decorates each
 * launch anchor with its transitive descendant count and its latest
 * child summary (internal/store/subagent_items.go). A live anchor carries
 * it once triage re-pushes the row after its children are written
 * (internal/triage/wire_items.go); until then it has none.
 *
 * `present` says whether the record carries the decoration at all (the
 * store always writes the count key when it decorates, and drops the
 * summary key when the summary is empty), so a card can tell "decorated
 * with no preview" from "a write without the decoration".
 *
 * `count` is the anchor's ROUND: for a resumed agent the store bounds
 * the transcript root's aggregate to the rows before the first resume
 * prompt and each carrier's to its own round, because each renders as
 * its own card. `transcriptCount` is the whole transcript across every
 * round, stamped on the root only when it has rounds, and is what the
 * agent pane (which scopes to the root and shows every round) expects
 * to have loaded; it falls back to `count` when absent.
 *
 * The decoration sits on the record that settled the launch
 * (docs/specs/agent-visibility.md §Immutable agent history): a detached
 * launch's completion sibling (the store decorates it at read time for
 * Claude, `decorateSubagentAnchors`; Codex snapshots it at the write,
 * `SnapshotSubagentExecutionMeta`), or the launch row itself for an
 * awaited launch that settled in place. Once `completion` exists the
 * launch row is not consulted.
 */
export function decoratedSubagentAggregates(launch: Item, completion?: Item | null): {
  present: boolean;
  count: number;
  transcriptCount: number;
  summary: string;
} {
  const meta = parseJsonObject((completion ?? launch).meta);
  const rawCount = meta?.subagentDescendantCount;
  const present = typeof rawCount === 'number' && Number.isFinite(rawCount);
  const count = subagentDescendantCountFromMeta(meta);
  const rawTranscript = meta?.subagentTranscriptDescendantCount;
  const transcriptCount = Math.max(
    count,
    typeof rawTranscript === 'number' && Number.isFinite(rawTranscript) && rawTranscript > 0
      ? Math.floor(rawTranscript)
      : 0,
  );
  const rawSummary = meta?.subagentLatestChildSummary;
  const summary = typeof rawSummary === 'string' ? normalizePreviewText(rawSummary) : '';
  return { present, count, transcriptCount, summary };
}

function itemWaitCarrierID(item: Item): string {
  const meta = parseJsonObject(item.meta);
  const carrierID = meta?.wait_carrier_id ?? meta?.waitCarrierID;
  return typeof carrierID === 'string' ? carrierID.trim() : '';
}

function isTerminalWaitCarrier(item: Item): boolean {
  if (item.kind !== 'terminal_interaction') return false;
  const meta = parseJsonObject(item.meta);
  return meta?.has_stdin !== true;
}

function nestedMetaString(meta: Record<string, unknown> | null, parentKey: string, key: string): string {
  const parent = meta?.[parentKey];
  if (!parent || typeof parent !== 'object' || Array.isArray(parent)) return '';
  const value = (parent as Record<string, unknown>)[key];
  return typeof value === 'string' ? value.trim() : '';
}

function isCodexWaitAgentCarrier(item: Item): boolean {
  if (item.kind !== 'tool_call' || item.toolName !== 'wait_agent') return false;
  const meta = parseJsonObject(item.meta);
  return nestedMetaString(meta, 'input', 'tool') === 'wait_agent';
}

function isWaitCarrier(item: Item): boolean {
  return isTerminalWaitCarrier(item)
    || isCodexWaitAgentCarrier(item);
}

/** The item whose position represents `node` (leaf, anchor, or first member). */
export function timelineNodeRepresentativeItem(node: TimelineNode): Item {
  if (node.kind === 'leaf') return node.item;
  // A card's position is its anchor's: the launch for an awaited card, the
  // completion sibling for a detached launch's card (see
  // `SubagentGroupNode.anchor`).
  if (node.kind === 'group') return node.anchor;
  if (node.kind === 'wait_group') return node.parent;
  if (node.kind === 'read_group') return node.members[0];
  // A run's position is its first member's position — that is what orders
  // it against prose rows and what the reveal gate compares against.
  if (node.kind === 'activity_run') return timelineNodeRepresentativeItem(node.children[0]);
  const _exhaustive: never = node;
  return _exhaustive;
}

/**
 * Every item id rendered somewhere inside `nodes` — the reach of the
 * auto-collapse gate's engagement peek (`hasUserExpansionWithin`), which
 * must see an expansion on ANY row a reader can touch, however deeply the
 * grouping nested it. This includes a group's folded completion: that
 * row renders AS the group header, and its payload expands like any other.
 */
export function* renderedItemIdsWithin(
  nodes: readonly TimelineNode[],
): Generator<string> {
  for (const node of nodes) {
    switch (node.kind) {
      case 'leaf':
        yield node.item.id;
        break;
      case 'read_group':
        for (const member of node.members) yield member.id;
        break;
      case 'group':
      case 'wait_group':
        yield node.parent.id;
        // Both group kinds can fold a completion in AS the header; its
        // payload expands like any other row, so the engagement peek has
        // to be able to see an expansion on it.
        if (node.completion) yield node.completion.id;
        if (node.kind === 'wait_group') yield* renderedItemIdsWithin(node.children);
        break;
      case 'activity_run':
        yield* renderedItemIdsWithin(node.children);
        break;
    }
  }
}

function agentCard(parent: Item, anchor: Item, completion?: Item): SubagentGroupNode {
  const prior = cardByAnchor.get(anchor);
  if (prior && prior.parent === parent && prior.completion === completion) return prior;
  const decorated = decoratedSubagentAggregates(anchor);
  const card: SubagentGroupNode = {
    kind: 'group',
    parent,
    anchor,
    groupKey: anchor.id,
    completion,
    descendantCount: decorated.count,
    latestChildSummary: decorated.summary,
  };
  cardByAnchor.set(anchor, card);
  return card;
}

/**
 * The derived `subagentGroupExpanded` registry keys an anchor item can own
 * next to its bare id (a card uses its anchor id):
 * `wait:` minted for wait groups below, `reads:` by `groupConsecutiveReads`
 * (`readGrouping.ts`). Minting, clearing (`disposeItems`), and the
 * engagement peek (`hasUserExpansionWithin`) all build the keys here, so a
 * new derived key cannot join one side and silently miss the others.
 */
export function waitGroupKey(anchorItemId: string): string {
  return `wait:${anchorItemId}`;
}

export function readGroupKey(anchorItemId: string): string {
  return `reads:${anchorItemId}`;
}

/** Every `subagentGroupExpanded` key `itemId` can own. */
export function subagentGroupKeysFor(itemId: string): [string, string, string] {
  return [itemId, waitGroupKey(itemId), readGroupKey(itemId)];
}

/**
 * Stable key for a timeline node, used by virtualization (VList getKey)
 * and by anything else that needs to identify a node across renders. The
 * key is unique within a thread; including the threadId guards against
 * stale-thread collisions when a snapshot is restored after a switch.
 *
 * Memoized per node object: every input is immutable for the node's
 * lifetime (a leaf's `item`, a group's `anchor`, a run's `runId` are
 * all fixed at mint — the mutable run stamps are not key inputs), and
 * leaf/read_group nodes are reference-stable across projection passes,
 * so the virtualizer's getKey and the run's `{#each}` keys stop minting
 * strings per render. `enforceUniqueTimelineNodeKeys` re-mints through
 * this same map when it finds a collision, which is why the repair holds
 * across renders instead of re-deciding every pass.
 *
 * Each group keys on its own anchor, so separate execution completions have
 * independent rendering and expansion identities.
 */
const nodeKeyByNode = new WeakMap<TimelineNode, string>();

export function timelineNodeKey(node: TimelineNode): string {
  const cached = nodeKeyByNode.get(node);
  if (cached !== undefined) return cached;
  let key: string;
  if (node.kind === 'leaf') key = userMessageIdentity(node.item) ?? `l:${node.item.threadId}:${node.item.id}`;
  else if (node.kind === 'group') key = `g:${node.parent.threadId}:${node.anchor.id}`;
  else if (node.kind === 'wait_group') key = `wg:${node.parent.threadId}:${node.groupKey}`;
  else if (node.kind === 'read_group') key = `rg:${node.threadId}:${node.groupKey}`;
  else if (node.kind === 'activity_run') key = `ar:${node.threadId}:${node.runId}`;
  else {
    const _exhaustive: never = node;
    return _exhaustive;
  }
  nodeKeyByNode.set(node, key);
  return key;
}

// ---------------------------------------------------------------------
// Key-uniqueness tripwire
// ---------------------------------------------------------------------

/**
 * A key is unique among siblings. Reuse the maps for the outer list,
 * a run and a wait. Keep the holder to distinguish two objects sharing
 * a key from one object used twice in a list.
 */
const KEY_SCOPE_POOL: Map<string, TimelineNode>[] = [];
let duplicateKeyRepairs = 0;
let duplicateKeySharedNodes = 0;
let duplicateKeySample = '';

/**
 * Last line of defence before Svelte sees the projection: no keyed list it
 * is handed may contain two rows with the same key.
 *
 * Svelte's keyed `{#each}` THROWS on a duplicate (`each_key_duplicate`),
 * and a throw inside an update batch aborts the whole batch — the pane
 * stops rendering and the app looks frozen (production incident
 * 2026-08-29: a Codex launch with three durable completion deliveries
 * produced three cards under one key). The projection's own invariants are
 * what keep keys unique; this exists because a violation of one of them
 * must degrade into a repaired key and a diagnostic, never into a freeze.
 * It therefore never throws — `TimelineVirtualizer.keysFor`'s throw stays
 * as the top-level backstop for the root list, where a wrong key is a
 * scroll-geometry corruption rather than a dead pane.
 *
 * Per-list scopes, deliberately not one global set: leaf nodes are cached
 * per Item and are legitimately reference-shared between two lists (a run
 * and the group it wraps), and only collisions WITHIN one keyed block are
 * a defect.
 */
export function enforceUniqueTimelineNodeKeys(nodes: readonly TimelineNode[]): void {
  duplicateKeyRepairs = 0;
  duplicateKeySharedNodes = 0;
  duplicateKeySample = '';
  walkKeyScope(nodes, 0);
  if (duplicateKeyRepairs === 0 && duplicateKeySharedNodes === 0) return;
  // Constant message, variables in `detail` — a key in the message would
  // mint a fresh dedupe signature per defect and walk past the
  // per-signature cap. Console too: a remote session cannot persist (the
  // reporter is host-scoped), and there the console line is the only
  // evidence.
  const detail =
    `${duplicateKeyRepairs} re-keyed, ${duplicateKeySharedNodes} shared-node, sample ${duplicateKeySample}`;
  console.warn(`[subagentGrouping] duplicate timeline node keys in one list (${detail})`);
  reportFrontendDiagnostic(
    'subagentGrouping: duplicate timeline node key within one rendered list — keys re-minted so ' +
      'the keyed each-block cannot throw and abort the update batch',
    detail,
  );
}

function walkKeyScope(nodes: readonly TimelineNode[], depth: number): void {
  if (nodes.length === 0) return;
  let scope = KEY_SCOPE_POOL[depth];
  if (scope === undefined) {
    scope = new Map<string, TimelineNode>();
    KEY_SCOPE_POOL[depth] = scope;
  }
  scope.clear();
  for (const node of nodes) {
    let key = timelineNodeKey(node);
    const holder = scope.get(key);
    if (holder !== undefined) key = repairDuplicateKey(node, holder, key, scope);
    scope.set(key, node);
    if (node.kind === 'wait_group' || node.kind === 'activity_run') {
      walkKeyScope(node.children, depth + 1);
    }
  }
  // The scope is pooled, so drop the node references rather than pinning a
  // window's worth of Items until the next pass reuses this depth.
  scope.clear();
}

/**
 * Re-mint `node`'s key with an occurrence suffix so the later of two
 * colliding rows is distinguishable. Written through `nodeKeyByNode`, the
 * memo `timelineNodeKey` reads, so the repaired key is what every later
 * render of THIS node object sees — a suffix recomputed per pass would
 * remount the row on every projection.
 */
function repairDuplicateKey(
  node: TimelineNode,
  holder: TimelineNode,
  key: string,
  scope: Map<string, TimelineNode>,
): string {
  if (holder === node) {
    // The SAME node object twice in one list — the projection handed the
    // same row to the renderer twice. A per-object memo cannot separate
    // two occurrences of one object, and the honest repair (rendering it
    // once) is a change to the list, which this pass must not make: the
    // arrays it walks are the cached children of cached card nodes. Report
    // and leave it; only a structural fix upstream can close this one.
    duplicateKeySharedNodes += 1;
    if (!duplicateKeySample) duplicateKeySample = key;
    return key;
  }
  let occurrence = 2;
  let candidate = `${key}#${occurrence}`;
  while (scope.has(candidate)) {
    occurrence += 1;
    candidate = `${key}#${occurrence}`;
  }
  nodeKeyByNode.set(node, candidate);
  duplicateKeyRepairs += 1;
  if (!duplicateKeySample) duplicateKeySample = candidate;
  return candidate;
}

/**
 * Item id of the leaf or structural node's root — the row the node
 * RENDERS at its position. For a subagent card that is its anchor: a
 * detached launch's own id belongs to its spawn leaf, so a scroll anchor
 * or jump naming that id lands on the spawn row, never on the card
 * sitting at the completion point turns later.
 */
export function timelineNodeItemId(node: TimelineNode): string {
  if (node.kind === 'leaf') return node.item.id;
  if (node.kind === 'group') return node.anchor.id;
  if (node.kind === 'wait_group') return node.parent.id;
  if (node.kind === 'read_group') return node.members[0].id;
  if (node.kind === 'activity_run') return timelineNodeItemId(node.children[0]);
  const _exhaustive: never = node;
  return _exhaustive;
}

/**
 * Adds the id of every item a node represents, including the members of
 * a collapsed run or group and their descendants. Window cuts use it to
 * keep an on-screen row whole: a run is one row however many items it
 * wraps, so a cut that kept only its first member would split it.
 */
export function collectTimelineNodeItemIds(node: TimelineNode, out: Set<string>): void {
  if (node.kind === 'leaf') {
    out.add(node.item.id);
    return;
  }
  if (node.kind === 'read_group') {
    for (const member of node.members) out.add(member.id);
    return;
  }
  if (node.kind === 'activity_run') {
    for (const child of node.children) collectTimelineNodeItemIds(child, out);
    return;
  }
  out.add(node.kind === 'group' ? node.anchor.id : node.parent.id);
  if (node.kind === 'wait_group') {
    for (const child of node.children) collectTimelineNodeItemIds(child, out);
  }
}

/**
 * Returns the prefix of `nodes` whose representative (turnIndex, itemIndex)
 * is at or before `boundary`. `nodes` is already in (turnIndex, itemIndex)
 * order, so the withheld set is always a trailing run. A `null` boundary
 * returns the same array reference (no gate) so downstream `$derived`s don't
 * re-run. Pure — never mutates the input.
 */
export function sliceRevealedNodes(
  nodes: ActivityRunChild[],
  boundary: TimelinePosition | null,
): ActivityRunChild[] {
  if (!boundary) return nodes;
  for (let i = 0; i < nodes.length; i++) {
    if (compareTimelinePositions(timelineNodeRepresentativeItem(nodes[i]), boundary) > 0) return nodes.slice(0, i);
  }
  return nodes;
}

/**
 * Visual-cadence bucket for the timeline. The tool↔text boundary (the
 * `mt-4` driven by `isToolTextBoundary` below) is the only inter-row
 * spacer: tool rows pack tight, and prose runs tight against adjacent
 * prose and thinking (assistant messages no longer carry a bottom
 * margin). The single deliberate gap is the transition between a tool
 * block and prose. Everything else (notifications, compaction, errors,
 * thinking) is treated as transparent for boundary purposes so it
 * neither triggers nor breaks a tool↔text transition.
 */
export type NodeRole = 'tool' | 'text' | 'other';

export function nodeRole(node: TimelineNode): NodeRole {
  if (
    node.kind === 'group'
    || node.kind === 'wait_group'
    || node.kind === 'read_group'
    // A run is the activity block, so it takes the block's role wholesale.
    // This deliberately gaps junctions that a leading or trailing `thinking`
    // row used to swallow (thinking is 'other', which short-circuits the
    // comparison): whether a block opens with thinking or with a Bash call
    // is arbitrary to a reader who sees "prose, activity, prose" either way.
    || node.kind === 'activity_run'
  ) return 'tool';
  const k = node.item.kind;
  if (k === 'tool_call' || k === 'tool_completion' || k === 'terminal_interaction') return 'tool';
  if (k === 'assistant_text' || k === 'user_text' || isCommandAgentResult(node.item)) return 'text';
  return 'other';
}

/**
 * True iff `nodes[index]` sits at a tool↔text boundary — the predecessor
 * and current node are both `tool` or `text` and disagree. Drives the
 * conditional `mt-4` on the per-row wrapper so prose visibly clears the
 * adjacent tool block in either direction; tool↔tool stays tight.
 */
export function isToolTextBoundary(nodes: readonly TimelineNode[], index: number): boolean {
  if (index <= 0) return false;
  const prev = nodeRole(nodes[index - 1]);
  const curr = nodeRole(nodes[index]);
  if (prev === 'other' || curr === 'other') return false;
  return prev !== curr;
}

/**
 * The default turn key: the provider turn the row was written in. The
 * agent pane's scoped facade substitutes one key for its whole window
 * (`ThreadPane.timelineTurns`), because a subagent's rows straddle the
 * main thread's turns while belonging to ONE run.
 */
export function itemTurnIndexKey(item: Item): number {
  return item.turnIndex;
}

/**
 * Recursive containment check: does `node` (or any descendant of a group
 * node) carry an item with this id?
 */
export function nodeContainsItem(node: TimelineNode, itemId: string): boolean {
  if (node.kind === 'leaf') return node.item.id === itemId;
  // A detached launch has its own leaf. Its card claims the stop only.
  if (node.kind === 'group') return node.anchor.id === itemId;
  if (node.kind === 'wait_group') {
    // A wait group's folded `completion` is rendered AS its header and
    // exists nowhere else in the node array, so a search hit on that
    // completion's own id (Go indexes its summary) must resolve to this
    // row or fail to scroll.
    return node.parent.id === itemId
      || node.completion?.id === itemId
      || node.children.some((child) => nodeContainsItem(child, itemId));
  }
  if (node.kind === 'read_group') return node.members.some((m) => m.id === itemId);
  // Load-bearing for jump-to-item: a search hit, review jump, target flash,
  // or restore anchor inside a run must resolve to the run's row so the run
  // can reveal the item, not fail to scroll.
  if (node.kind === 'activity_run') {
    return node.children.some((child) => nodeContainsItem(child, itemId));
  }
  const _exhaustive: never = node;
  return _exhaustive;
}

/**
 * Find the index in a flat node list of the root that carries (or
 * contains) `itemId`. Returns -1 when no node matches. The caller is
 * responsible for paging back via pane.loadUntilItem if the item lives
 * outside the loaded window.
 */
export function findTimelineNodeIndex(nodes: readonly TimelineNode[], itemId: string): number {
  return nodes.findIndex((node) => nodeContainsItem(node, itemId));
}

/** A result can be outside the reveal window while its launch is visible. */
export function visibleTimelineItemIdForItem(items: readonly Item[], itemId: string): string {
  const launchId = items.find(item => item.id === itemId)?.completionOf;
  if (!launchId) return itemId;
  const launch = items.find(item => item.id === launchId);
  return launch && subagentLaunchInfo(launch, NO_LOADED_SUBAGENT_CHILDREN) ? launchId : itemId;
}

// The activity run cache compares its rows by identity. A wait can gain
// a header or a result independently of its carrier.
function waitNode(next: WaitGroupNode): WaitGroupNode {
  const prior = waitByCarrier.get(next.parent);
  if (prior && prior.completion === next.completion
    && prior.children.length === next.children.length
    && prior.children.every((child, i) => child === next.children[i])) return prior;
  waitByCarrier.set(next.parent, next);
  return next;
}

/**
 * Project one transcript. Its window already owns scope admission. A
 * completion can carry a launch from another page or scope for lookup,
 * but only rows in this window have positions here.
 */
export function groupItemsBySubagent(items: readonly Item[]): ActivityRunChild[] {
  let groups = false;
  let sorted = true;
  for (let i = 0; i < items.length; i++) {
    const item = items[i];
    if (!groups && (item.kind === 'terminal_interaction' || item.toolName === 'wait_agent'
      || isPotentialSubagentLaunch(item)
      || (item.completionLaunch && isPotentialSubagentLaunch(item.completionLaunch)))) groups = true;
    if (i && sorted && compareTimelinePositions(items[i - 1], item) > 0) sorted = false;
  }
  const ordered = sorted ? items : [...items].sort(compareTimelinePositions);
  if (!groups) return ordered.map(leafNode);

  const launches = new Map<string, Item>();
  const waits = new Map<string, WaitGroupNode>();
  // The loaded launch wins. Otherwise use the last result's context
  // across pages that may have read the same launch at different times.
  for (let i = ordered.length - 1; i >= 0; i--) {
    const item = ordered[i];
    if (isWaitCarrier(item)) {
      waits.set(item.id, { kind: 'wait_group', parent: item, groupKey: waitGroupKey(item.id), children: [] });
    } else if (isPotentialSubagentLaunch(item)) {
      launches.set(item.id, item);
    }
    const launch = item.completionLaunch;
    if (item.kind === 'tool_completion' && launch && launch.id === item.completionOf
      && launch.threadId === item.threadId && !launches.has(launch.id) && isPotentialSubagentLaunch(launch)) {
      launches.set(launch.id, launch);
    }
  }

  const awaited = new Map<string, Item | undefined>();
  const detached = new Map<string, Item>();
  for (const launch of launches.values()) {
    const info = subagentLaunchInfo(launch, NO_LOADED_SUBAGENT_CHILDREN);
    if (!info) continue;
    if (launchRunsDetached(info, parseJsonObject(launch.meta))) detached.set(launch.id, launch);
    else awaited.set(launch.id, undefined);
  }

  // Only a Codex wait_agent result supplies a shared payload. Terminal
  // waits link by carrier id. A command's own completion stays a sibling.
  const waitByPayload = new Map<string, WaitGroupNode>();
  const folded = new Set<Item>();
  for (const item of ordered) {
    if (item.kind !== 'tool_completion' || !item.completionOf) continue;
    if (item.toolName === 'wait_agent') {
      const wait = waits.get(item.completionOf);
      if (wait && wait.parent.kind === 'tool_call') {
        wait.completion = item;
        folded.add(item);
        if (item.payloadId) waitByPayload.set(item.payloadId, wait);
      }
      continue;
    }
    const explicit = itemWaitCarrierID(item);
    const wait = explicit ? waits.get(explicit) : item.payloadId ? waitByPayload.get(item.payloadId) : undefined;
    if (wait && !(wait.parent.kind === 'terminal_interaction' && item.toolName === 'command_execution')) {
      const launch = detached.get(item.completionOf);
      wait.children.push(launch ? agentCard(launch, item, item) : leafNode(item));
      folded.add(item);
    } else if (awaited.has(item.completionOf)) {
      awaited.set(item.completionOf, item);
    }
  }

  const rows: ActivityRunChild[] = [];
  for (const item of ordered) {
    if (folded.has(item)) continue;
    const wait = waits.get(item.id);
    if (wait) rows.push(waitNode(wait));
    else if (awaited.has(item.id)) rows.push(agentCard(item, item, awaited.get(item.id)));
    else {
      const launch = item.kind === 'tool_completion' && item.toolName !== 'wait_agent' && item.completionOf
        ? detached.get(item.completionOf) : undefined;
      rows.push(launch ? agentCard(launch, item, item) : leafNode(item));
    }
  }
  return rows;
}
