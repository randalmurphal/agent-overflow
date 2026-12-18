import type { Item } from '../types/models';
import { payloadVersionForItem } from '../utils/payloadVersion';
import {
  createPayloadExpansion,
  type LiveRevealStream,
  type PayloadExpansionHandle,
  type PayloadExpansionOptions,
} from './payloadExpansion.svelte';
import type { AttachmentPreviewCache } from './attachmentPreview.svelte';
import { createThreadMessageUiState } from './threadMessageUiState.svelte';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import { compositeKey } from '../utils/compositeKey';
import { payloadRetentionKey } from '../utils/rowUiRetention';
import { subagentGroupKeysFor } from '../utils/subagentGrouping';
import { getSettings } from './settings.svelte';

/** What an inline diff card renders when no reader override applies. */
function defaultDiffCardExpanded(): boolean {
  return !getSettings().collapseDiffPreviews;
}

/**
 * A stored diff-card override, seen against the CURRENT default — the one
 * chokepoint every read of the override map goes through.
 *
 * An override means "the reader pinned this card away from the default", so
 * a value that agrees with the default is not one, whatever put it there.
 * That single comparison is the whole invalidation strategy: `collapseDiffPreviews`
 * flipping retires every override recorded under the old default during the
 * next render, with no `$effect`, no sweep and no generation counter — and
 * flipping back brings the reader's pin straight back, because the entry was
 * never destroyed. Keeping it a value test rather than a map-wide stamp is
 * what makes it caller-proof: a redundant entry can never be mistaken for a
 * deviation, and a real one can never be retired with the batch.
 */
function liveDiffOverride(stored: boolean | undefined): boolean | undefined {
  return stored === defaultDiffCardExpanded() ? undefined : stored;
}

interface ThreadRowUiStateOptions {
  getItemById(itemId: string): Item | undefined;
  /** The committed window determines whether a dropped record's message or payload still has a reader. */
  loadedItems(): Iterable<Item>;
}

export interface ThreadRowUiState {
  expansionStateFor(
    item: Item,
    options?: RowExpansionStateOptions,
  ): PayloadExpansionHandle;
  retainExpansionStateFor(
    item: Item,
    options?: RowExpansionStateOptions,
  ): PayloadExpansionLease;
  expansionStateForPayload(
    payloadId: string,
    threadId: string,
    options?: PayloadExpansionStateOptions,
  ): PayloadExpansionHandle;
  retainExpansionStateForPayload(
    payloadId: string,
    threadId: string,
    options?: PayloadExpansionStateOptions,
  ): PayloadExpansionLease;
  appendLivePayloadDeltaForItem(
    itemId: string,
    stateKey: string,
    stream: LiveRevealStream,
    delta: string,
    end: number,
    payloadVersion?: unknown,
  ): void;
  isSubagentGroupExpanded(groupKey: string): boolean;
  toggleSubagentGroupExpanded(groupKey: string): boolean;
  /** Whether the reader expanded this user message's clamped text, or the
   *  named part of the message (a shell output block's attachment id). */
  isUserMessageExpanded(itemId: string, part?: string): boolean;
  /** Record the state the reader put the message's text in. Every user
   *  message defaults to collapsed and no setting moves that default, so
   *  the registry stores the deviation only — an expanded id — and
   *  collapsing forgets it rather than storing `false`. */
  setUserMessageExpanded(itemId: string, expanded: boolean, part?: string): void;
  /** The card's deviation from the current `collapseDiffPreviews` default,
   *  or undefined when it follows it. See `liveDiffOverride`. */
  diffCardExpandedOverride(itemId: string, filePath: string): boolean | undefined;
  /** Record the state the reader put the card in. Matching the current
   *  `collapseDiffPreviews` default clears instead of storing, so the card
   *  keeps following future flips of that setting — the registry decides
   *  that, never the caller. */
  setDiffCardExpanded(itemId: string, filePath: string, expanded: boolean): void;
  /**
   * A stable string of the thread's non-default row-UI expansion state —
   * the validity stamp for replaying a measured-size priors snapshot across
   * a thread switch (see utils/virtual/priors.ts). Empty when every
   * row is at its default expansion, which is the state `clear()` resets to
   * on switch-in, so a snapshot captured with anything expanded (taller
   * rows) cannot match a freshly-mounted timeline and is correctly refused.
   */
  expansionSignature(): string;
  /**
   * Whether the reader has EXPLICITLY expanded anything belonging to these
   * items: a diff card overridden to expanded, a subagent / wait / read
   * group, a clamped user message opened with "Show more", or a payload
   * body whose default is collapsed. The same "user
   * deviations from default" contract as `expansionSignature` — an expansion
   * a setting handed them stamps nothing this can mistake for a reader: a
   * `collapseDiffPreviews` default-open diff leaves no override (and an
   * override that setting has since caught up with reads as none — see
   * `liveDiffOverride`), a
   * `loadOnMount` entry (auto-loaded diff bodies, plan cards) is skipped
   * wholesale via `autoExpands`, and a diff card overridden back to
   * COLLAPSED is an answer, not engagement. Non-creating: pure reads, no
   * registry entries minted. The activity-run auto-collapse gate is the
   * caller — a run the reader opened something inside must not close under
   * them.
   */
  hasUserExpansionWithin(itemIds: Iterable<string>): boolean;
  /**
   * The payload text of an item's body the reader expanded, under the state
   * key its row kind uses: undefined when no such body is expanded, null
   * while it loads. Non-creating. Thread find reads it to count what an
   * expanded body shows (threadFindText.ts).
   */
  expandedItemData(itemId: string, stateKey: string): string | null | undefined;
  attachmentCacheFor(itemId: string): AttachmentPreviewCache;
  disposeItems(items: Iterable<Item>): void;
  pruneRowUiState(retention: RowUiStateRetention): void;
  clear(): void;
  debugStats(): {
    expansionStates: number;
    itemExpansionStates: number;
    payloadExpansionStates: number;
    subagentGroups: number;
    expandedUserMessages: number;
    diffCardOverrideItems: number;
    attachmentItems: number;
  };
}

export interface PayloadExpansionLease {
  handle: PayloadExpansionHandle;
  release(): void;
}

// Concrete re-iterable collections on purpose — this retention is
// consumed by more than one pruner (rowUiState's own prune plus the
// settled-thinking-tail prune in thread.svelte.ts), and a one-shot
// iterator here would silently starve the second consumer.
export interface RowUiStateRetention {
  itemIds: ReadonlySet<string>;
  /**
   * `payloadRetentionKey` strings (`utils/rowUiRetention.ts`) — the same
   * shape the expansion registry keys payload owners by, so the pruner
   * tests membership directly instead of re-joining `{threadId,
   * payloadId}` pairs on every pass.
   */
  payloads: ReadonlySet<string>;
  groupKeys: ReadonlySet<string>;
}

/**
 * Registry entries outlive the row component that creates them and retain
 * these options for the entry's whole lifetime. Function-valued options
 * (`payloadVersion`, `cacheEnabled`) must be module-scope helpers that
 * derive everything from the `item` argument — a closure capturing a
 * component's props or scope pins that component instance (and its
 * detached DOM) until the item leaves retention.
 */
export interface RowExpansionStateOptions
  extends Pick<
    PayloadExpansionOptions,
    'loadMode' | 'loadOnMount' | 'previewBytes' | 'chunkBytes' | 'requestTimeoutMs'
  > {
  /**
   * Disambiguates independent payload consumers for the same item. Most rows
   * have one payload body and can use the default; rows with multiple payload
   * interpretations should give each one a stable key.
   */
  stateKey?: string;
  /**
   * Version used for cache invalidation and remount-safe auto-loads. The
   * default comes from `payloadVersionForItem`, which prefers explicit
   * payload signatures before falling back to ids/meta/updatedAt. Callers
   * with richer row-local signatures can still provide one so UI-only item
   * changes do not invalidate loaded payload content.
   */
  payloadVersion?: (item: Item | undefined) => unknown;
  cacheEnabled?: boolean | ((item: Item | undefined) => boolean);
}

export interface PayloadExpansionStateOptions
  extends Pick<
    PayloadExpansionOptions,
    'loadMode' | 'loadOnMount' | 'previewBytes' | 'chunkBytes' | 'requestTimeoutMs' | 'cacheEnabled'
  > {
  stateKey?: string;
  payloadVersion?: string | number;
}

function rowCacheEnabled(
  cacheEnabled: RowExpansionStateOptions['cacheEnabled'],
  item: Item | undefined,
): boolean {
  if (cacheEnabled === undefined) return true;
  return typeof cacheEnabled === 'function' ? cacheEnabled(item) : cacheEnabled;
}

// A version changes the bytes in an expanded body, never its identity.
// Use the same identity while the registry parks an entry outside its map.
export function expansionKey(
  kind: 'item' | 'payload',
  threadId: string,
  id: string,
  options: RowExpansionStateOptions | PayloadExpansionStateOptions,
): string {
  return compositeKey(
    kind, threadId, id,
    options.loadMode ?? 'preview',
    options.loadOnMount ? 'auto' : 'manual',
    options.stateKey ?? 'default',
    options.previewBytes ?? 'preview-default',
    options.chunkBytes ?? 'chunk-default',
    options.requestTimeoutMs ?? 'timeout-default',
    cacheEnabledRegistryKey(options.cacheEnabled),
  );
}

function cacheEnabledRegistryKey(cacheEnabled: RowExpansionStateOptions['cacheEnabled']): string {
  if (cacheEnabled === undefined) return 'cache-default';
  if (typeof cacheEnabled === 'function') return 'cache-dynamic';
  return cacheEnabled ? 'cache-on' : 'cache-off';
}

interface ExpansionRegistryEntry {
  readonly handle: PayloadExpansionHandle;
  readonly dispose: () => void;
  readonly owner: ExpansionRegistryOwner;
  readonly key: string;
  leases: number;
  /**
   * The row asked for `loadOnMount`, so `handle.expanded` flips true with no
   * reader involved (auto-loaded diffs, plan cards). `hasUserExpansionWithin`
   * skips these wholesale: on an auto entry the expanded bit is the setting's
   * doing, so it can never witness a reader deviation.
   */
  readonly autoExpands: boolean;
}

type ExpansionRegistryOwner =
  | {
      kind: 'item';
      itemId: string;
      stateKey: string;
    }
  | {
      kind: 'payload';
      payloadId: string;
      /** Compute once for the index and the retention scan. */
      payloadKey: string;
    };

/**
 * Per-row UI registries live outside row components so windowing remounts
 * do not drop loaded payload chunks, attachment thumbnails, or group
 * expansion state while the user scrolls around a thread.
 */
export function createThreadRowUiState(options: ThreadRowUiStateOptions): ThreadRowUiState {
  // The cache owns entries available for remount. The indexes also include
  // pruned entries still displayed by a mounted row. A replacement may have
  // the same cache key, so indexes and leases refer to the entry itself.
  const expansionStates = new Map<string, ExpansionRegistryEntry>();
  const itemExpansions = new Map<string, Map<string, Set<ExpansionRegistryEntry>>>();
  const payloadExpansions = new Map<string, Set<ExpansionRegistryEntry>>();
  // Keyed per-group and per-card signals keep toggling one group or diff card
  // from waking every other group/diff card in the thread, while plain maps
  // back iteration, pruning, signatures, and stats without reactive fan-out.
  const subagentGroupExpandedKeys = new Set<string>();
  const subagentGroupExpandedSignals = createKeyedSignalRegistry<boolean>(false);
  const messageUi = createThreadMessageUiState(options);
  // Per-card expand/collapse overrides for inline diff file blocks,
  // keyed itemId → filePath. An absent entry means "follow the
  // collapseDiffPreviews setting default"; a stored boolean is a reader
  // toggle, and only ever the negation of the default in force when it
  // was written (setDiffCardExpanded clears instead of storing a value
  // that matches). Every read goes through `liveDiffOverride`, so an
  // entry the setting has since caught up with reads as absent without
  // being erased.
  const diffCardOverridesByItem = new Map<string, Map<string, boolean>>();
  const diffCardOverrideSignals = createKeyedSignalRegistry<boolean | undefined>(undefined);
  const diffCardItemOverrideCount = createKeyedSignalRegistry<number>(0);

  function expansionStateFor(
    item: Item,
    rowOptions: RowExpansionStateOptions = {},
  ): PayloadExpansionHandle {
    return getOrCreateItemExpansion(item, rowOptions).handle;
  }

  function retainExpansionStateFor(
    item: Item,
    rowOptions: RowExpansionStateOptions = {},
  ): PayloadExpansionLease {
    const entry = getOrCreateItemExpansion(item, rowOptions);
    return retainExpansionEntry(entry);
  }

  function getOrCreateItemExpansion(
    item: Item,
    rowOptions: RowExpansionStateOptions,
  ): ExpansionRegistryEntry {
    const loadMode = rowOptions.loadMode ?? 'preview';
    const stateKey = rowOptions.stateKey ?? 'default';
    const key = expansionKey('item', item.threadId, item.id, rowOptions);
    const cached = expansionStates.get(key);
    if (cached) return cached;

    const itemId = item.id;
    const itemThreadId = item.threadId;
    const getCurrentItem = (): Item | undefined => {
      const currentItem = options.getItemById(itemId);
      return currentItem?.threadId === itemThreadId ? currentItem : undefined;
    };
    const currentPayloadVersion = rowOptions.payloadVersion ?? payloadVersionForItem;
    const currentCacheEnabled = (): boolean => rowCacheEnabled(rowOptions.cacheEnabled, getCurrentItem());
    return createRegistryExpansion(
      key,
      {
        kind: 'item',
        itemId,
        stateKey,
      },
      rowOptions.loadOnMount === true,
      () => createPayloadExpansion(
        () => getCurrentItem()?.payloadId,
        () => getCurrentItem()?.threadId,
        {
          payloadVersion: () => currentPayloadVersion(getCurrentItem()),
          loadMode,
          loadOnMount: rowOptions.loadOnMount,
          previewBytes: rowOptions.previewBytes,
          chunkBytes: rowOptions.chunkBytes,
          requestTimeoutMs: rowOptions.requestTimeoutMs,
          cacheEnabled: currentCacheEnabled,
        },
      ),
    );
  }

  function expansionStateForPayload(
    payloadId: string,
    threadId: string,
    payloadOptions?: PayloadExpansionStateOptions,
  ): PayloadExpansionHandle {
    return getOrCreatePayloadExpansion(payloadId, threadId, payloadOptions).handle;
  }

  function retainExpansionStateForPayload(
    payloadId: string,
    threadId: string,
    payloadOptions?: PayloadExpansionStateOptions,
  ): PayloadExpansionLease {
    const entry = getOrCreatePayloadExpansion(payloadId, threadId, payloadOptions);
    return retainExpansionEntry(entry);
  }

  function getOrCreatePayloadExpansion(
    payloadId: string,
    threadId: string,
    payloadOptions: PayloadExpansionStateOptions = {},
  ): ExpansionRegistryEntry {
    const loadMode = payloadOptions.loadMode ?? 'preview';
    const key = expansionKey('payload', threadId, payloadId, payloadOptions);
    const cached = expansionStates.get(key);
    if (cached) {
      cached.handle.setPayloadVersion(payloadOptions.payloadVersion);
      return cached;
    }

    return createRegistryExpansion(
      key,
      {
        kind: 'payload',
        payloadId,
        payloadKey: payloadRetentionKey(threadId, payloadId),
      },
      payloadOptions.loadOnMount === true,
      () => createPayloadExpansion(
        () => payloadId,
        () => threadId,
        {
          payloadVersion: payloadOptions.payloadVersion,
          loadMode,
          loadOnMount: payloadOptions.loadOnMount,
          previewBytes: payloadOptions.previewBytes,
          chunkBytes: payloadOptions.chunkBytes,
          requestTimeoutMs: payloadOptions.requestTimeoutMs,
          cacheEnabled: payloadOptions.cacheEnabled,
        },
      ),
    );
  }

  function createRegistryExpansion(
    key: string,
    owner: ExpansionRegistryOwner,
    autoExpands: boolean,
    create: () => PayloadExpansionHandle,
  ): ExpansionRegistryEntry {
    let handle: PayloadExpansionHandle | undefined;
    // Entries are created lazily from whichever row component first asks,
    // but live until the item leaves retention. The svelte patch's
    // "ownerless-roots" hunk (frontend/patches/README.md) keeps this
    // root from inheriting the creating row's component context — without
    // it, every entry pins that row instance's props, scopes, and
    // detached DOM for the entry's whole lifetime.
    const dispose = $effect.root(() => {
      handle = create();
    });
    if (!handle) {
      dispose();
      throw new Error('Failed to create payload expansion state');
    }
    const entry = { key, handle, dispose, owner, leases: 0, autoExpands };
    expansionStates.set(key, entry);
    indexExpansion(entry);
    return entry;
  }

  function retainExpansionEntry(entry: ExpansionRegistryEntry): PayloadExpansionLease {
    entry.leases += 1;
    let released = false;
    return {
      handle: entry.handle,
      release() {
        if (released) return;
        released = true;
        entry.leases -= 1;
        if (entry.leases === 0 && expansionStates.get(entry.key) !== entry) {
          disposeExpansion(entry);
        }
      },
    };
  }

  function appendLivePayloadDeltaForItem(
    itemId: string,
    stateKey: string,
    stream: LiveRevealStream,
    delta: string,
    end: number,
    payloadVersion?: unknown,
  ): void {
    const entries = itemExpansions.get(itemId)?.get(stateKey);
    if (!entries) return;
    for (const entry of entries) entry.handle.appendLiveDelta(stream, delta, end, payloadVersion);
  }

  function pruneExpansion(entry: ExpansionRegistryEntry): void {
    if (expansionStates.get(entry.key) !== entry) return;
    expansionStates.delete(entry.key);
    if (entry.leases === 0) disposeExpansion(entry);
  }

  function indexExpansion(entry: ExpansionRegistryEntry): void {
    const { owner } = entry;
    if (owner.kind === 'item') {
      let states = itemExpansions.get(owner.itemId);
      if (!states) {
        states = new Map();
        itemExpansions.set(owner.itemId, states);
      }
      let entries = states.get(owner.stateKey);
      if (!entries) {
        entries = new Set();
        states.set(owner.stateKey, entries);
      }
      entries.add(entry);
      return;
    }
    let entries = payloadExpansions.get(owner.payloadKey);
    if (!entries) {
      entries = new Set();
      payloadExpansions.set(owner.payloadKey, entries);
    }
    entries.add(entry);
  }

  function disposeExpansion(entry: ExpansionRegistryEntry): void {
    const { owner } = entry;
    if (owner.kind === 'item') {
      const states = itemExpansions.get(owner.itemId);
      const entries = states?.get(owner.stateKey);
      if (entries?.delete(entry) && entries.size === 0) states?.delete(owner.stateKey);
      if (states?.size === 0) itemExpansions.delete(owner.itemId);
    } else {
      const entries = payloadExpansions.get(owner.payloadKey);
      if (entries?.delete(entry) && entries.size === 0) payloadExpansions.delete(owner.payloadKey);
    }
    entry.handle.reset();
    entry.dispose();
  }

  function disposeItemExpansionStates(itemId: string): void {
    const states = itemExpansions.get(itemId);
    if (!states) return;
    for (const entries of states.values()) {
      for (const entry of entries) pruneExpansion(entry);
    }
  }

  function disposePayloadExpansionStates(threadId: string, payloadId: string): void {
    const entries = payloadExpansions.get(payloadRetentionKey(threadId, payloadId));
    if (!entries) return;
    for (const entry of entries) pruneExpansion(entry);
  }

  function disposeItems(items: Iterable<Item>): void {
    const dropped = Array.isArray(items) ? items : [...items];
    messageUi.disposeItems(dropped);
    // One snapshot of the surviving rows' payload keys serves the whole
    // batch. Built lazily: the common case is a one-row drop, often with
    // no payload at all, and that must not walk the window. Nothing
    // mutates the loaded set while this loop runs — callers replace the
    // items array first, then hand the dropped rows here.
    let loadedPayloadKeys: Set<string> | null = null;
    function payloadStillLoaded(threadId: string, payloadId: string): boolean {
      if (loadedPayloadKeys === null) {
        loadedPayloadKeys = new Set<string>();
        for (const loaded of options.loadedItems()) {
          if (!loaded.payloadId) continue;
          loadedPayloadKeys.add(
            payloadRetentionKey(loaded.threadId, loaded.payloadId),
          );
        }
      }
      return loadedPayloadKeys.has(payloadRetentionKey(threadId, payloadId));
    }
    for (const item of dropped) {
      const itemId = item.id;
      disposeItemExpansionStates(itemId);
      if (item.payloadId && !payloadStillLoaded(item.threadId, item.payloadId)) {
        disposePayloadExpansionStates(item.threadId, item.payloadId);
      }
      for (const groupKey of subagentGroupKeysFor(itemId)) {
        if (!subagentGroupExpandedKeys.delete(groupKey)) continue;
        subagentGroupExpandedSignals.drop(groupKey);
      }
      const files = diffCardOverridesByItem.get(itemId);
      if (files) {
        for (const filePath of files.keys()) {
          diffCardOverrideSignals.drop(compositeKey(itemId, filePath));
        }
        diffCardOverridesByItem.delete(itemId);
        diffCardItemOverrideCount.drop(itemId);
      }
    }
  }

  function pruneRowUiState(retention: RowUiStateRetention): void {
    const retainedItemIds = retention.itemIds;
    // Registry-key strings straight from the collector — same helper on
    // both sides, so membership is a direct lookup with no re-join.
    const retainedPayloads = retention.payloads;
    const retainedGroupKeys = retention.groupKeys;

    for (const entry of expansionStates.values()) {
      if (entry.owner.kind === 'item') {
        if (!retainedItemIds.has(entry.owner.itemId)) pruneExpansion(entry);
        continue;
      }

      if (!retainedPayloads.has(entry.owner.payloadKey)) pruneExpansion(entry);
    }

    messageUi.prune(retainedItemIds);

    for (const groupKey of Array.from(subagentGroupExpandedKeys)) {
      if (retainedGroupKeys.has(groupKey)) continue;
      subagentGroupExpandedKeys.delete(groupKey);
      subagentGroupExpandedSignals.drop(groupKey);
    }

    for (const [itemId, files] of Array.from(diffCardOverridesByItem)) {
      if (retainedItemIds.has(itemId)) continue;
      for (const filePath of files.keys()) {
        diffCardOverrideSignals.drop(compositeKey(itemId, filePath));
      }
      diffCardOverridesByItem.delete(itemId);
      diffCardItemOverrideCount.drop(itemId);
    }
  }

  function isSubagentGroupExpanded(groupKey: string): boolean {
    return subagentGroupExpandedSignals.get(groupKey);
  }

  function toggleSubagentGroupExpanded(groupKey: string): boolean {
    const willExpand = !subagentGroupExpandedKeys.has(groupKey);
    if (willExpand) {
      subagentGroupExpandedKeys.add(groupKey);
    } else {
      subagentGroupExpandedKeys.delete(groupKey);
    }
    subagentGroupExpandedSignals.set(groupKey, willExpand);
    return willExpand;
  }

  function diffCardExpandedOverride(itemId: string, filePath: string): boolean | undefined {
    return liveDiffOverride(diffCardOverrideSignals.get(compositeKey(itemId, filePath)));
  }

  function setDiffCardExpanded(itemId: string, filePath: string, expanded: boolean): void {
    const sigKey = compositeKey(itemId, filePath);
    let inner = diffCardOverridesByItem.get(itemId);
    if (expanded === defaultDiffCardExpanded()) {
      if (inner) {
        inner.delete(filePath);
        if (inner.size === 0) diffCardOverridesByItem.delete(itemId);
      }
      diffCardOverrideSignals.set(sigKey, undefined);
      diffCardItemOverrideCount.set(itemId, inner?.size ?? 0);
    } else {
      if (!inner) {
        inner = new Map();
        diffCardOverridesByItem.set(itemId, inner);
      }
      inner.set(filePath, expanded);
      diffCardOverrideSignals.set(sigKey, expanded);
      diffCardItemOverrideCount.set(itemId, inner.size);
    }
  }

  function clear(): void {
    for (const entry of expansionStates.values()) pruneExpansion(entry);
    itemExpansions.clear();
    payloadExpansions.clear();
    subagentGroupExpandedKeys.clear();
    subagentGroupExpandedSignals.reset();
    diffCardOverridesByItem.clear();
    diffCardOverrideSignals.reset();
    diffCardItemOverrideCount.reset();
    messageUi.clear();
  }

  // See the interface doc. Serializes only USER deviations from default —
  // the collapseDiffPreviews setting and a payload's default-collapsed height
  // are identical at capture and restore, so defaults never change row
  // heights across a switch and are not stamped. Read imperatively (capture
  // on settle, restore on mount), never inside a reactive scope.
  function expansionSignature(): string {
    const parts: string[] = [];
    if (subagentGroupExpandedKeys.size > 0) {
      parts.push('g:' + [...subagentGroupExpandedKeys].sort().join(','));
    }
    const messageSignature = messageUi.expansionSignature();
    if (messageSignature) parts.push(messageSignature);
    const diffs: string[] = [];
    for (const [itemId, files] of diffCardOverridesByItem) {
      for (const [filePath, stored] of files) {
        const expanded = liveDiffOverride(stored);
        if (expanded === undefined) continue;
        diffs.push(`${itemId}/${filePath}=${expanded ? 1 : 0}`);
      }
    }
    if (diffs.length > 0) parts.push('d:' + diffs.sort().join(','));
    const expandedPayloads: string[] = [];
    for (const entry of expansionStates.values()) {
      if (!entry.handle.expanded) continue;
      const owner = entry.owner;
      expandedPayloads.push(
        owner.kind === 'item' ? `i:${owner.itemId}:${owner.stateKey}` : `y:${owner.payloadId}`,
      );
    }
    if (expandedPayloads.length > 0) {
      parts.push('p:' + expandedPayloads.sort().join(','));
    }
    return parts.join('|');
  }

  // Query just the named items. A mounted row can still be expanded after pruning.
  function hasUserExpansionWithin(itemIds: Iterable<string>): boolean {
    for (const itemId of itemIds) {
      for (const groupKey of subagentGroupKeysFor(itemId)) {
        if (subagentGroupExpandedSignals.get(groupKey)) return true;
      }
      // An agent message inside a run: the reader opened its body.
      if (messageUi.isExpanded(itemId)) return true;
      if (diffCardItemOverrideCount.get(itemId) > 0) {
        const files = diffCardOverridesByItem.get(itemId);
        if (files) {
          for (const filePath of files.keys()) {
            if (liveDiffOverride(diffCardOverrideSignals.get(compositeKey(itemId, filePath))) === true) {
              return true;
            }
          }
        }
      }
      const states = itemExpansions.get(itemId);
      if (states) {
        for (const entries of states.values()) {
          for (const entry of entries) if (userExpandedEntry(entry)) return true;
        }
      }
      // Payload-keyed expansions reach the same body through the payload id
      // rather than the item, so the item's payload is checked too — resolved
      // here rather than passed in, because which id a row keyed its state by
      // is this registry's implementation detail, not the caller's.
      const item = options.getItemById(itemId);
      if (!item?.payloadId) continue;
      const entries = payloadExpansions.get(payloadRetentionKey(item.threadId, item.payloadId));
      if (!entries) continue;
      for (const entry of entries) if (userExpandedEntry(entry)) return true;
    }
    return false;
  }

  function expandedItemData(itemId: string, stateKey: string): string | null | undefined {
    const entries = itemExpansions.get(itemId)?.get(stateKey);
    if (!entries) return undefined;
    for (const entry of entries) {
      if (entry.handle.expanded) return entry.handle.displayData;
    }
    return undefined;
  }

  // An `autoExpands` entry's expanded bit is `loadOnMount`'s doing (see the
  // field's declaration), so only a manual-mode entry can witness a reader.
  function userExpandedEntry(entry: ExpansionRegistryEntry): boolean {
    return !entry.autoExpands && entry.handle.expanded;
  }

  return {
    expansionStateFor,
    retainExpansionStateFor,
    expansionStateForPayload,
    retainExpansionStateForPayload,
    appendLivePayloadDeltaForItem,
    isSubagentGroupExpanded,
    toggleSubagentGroupExpanded,
    isUserMessageExpanded: messageUi.isExpanded,
    setUserMessageExpanded: messageUi.setExpanded,
    diffCardExpandedOverride,
    setDiffCardExpanded,
    expansionSignature,
    hasUserExpansionWithin,
    expandedItemData,
    attachmentCacheFor: messageUi.attachmentCacheFor,
    disposeItems,
    pruneRowUiState,
    clear,
    debugStats() {
      let payloadExpansionStates = 0;
      for (const entry of expansionStates.values()) {
        if (entry.owner.kind === 'payload') payloadExpansionStates += 1;
      }
      let itemExpansionStates = 0;
      for (const entry of expansionStates.values()) {
        if (entry.owner.kind === 'item') itemExpansionStates += 1;
      }
      return {
        expansionStates: expansionStates.size,
        itemExpansionStates,
        payloadExpansionStates,
        subagentGroups: subagentGroupExpandedKeys.size,
        ...messageUi.stats(),
        diffCardOverrideItems: diffCardOverridesByItem.size,
      };
    },
  };
}
