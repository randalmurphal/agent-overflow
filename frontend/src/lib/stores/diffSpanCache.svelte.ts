// Reactive span cache for the diff surfaces (inline chat diff cards +
// review pane). Replaces the per-line Shiki worker stack: highlighting
// is file-level and backend-owned (HighlightPatch RPCs parse whole
// virtual documents with tree-sitter), so the cache keys one entry per
// file content and the result lines index 1:1 with the file's
// PatchLine sequence.
//
// Keying is content-addressed (path + fnv1a of the joined patch text),
// never per-line: per-line keys are unsound with stateful highlighting
// (the same text highlights differently inside vs outside a
// docstring). Scoped (parse-primed) requests key SEPARATELY per
// (thread, scope) — primed spans depend on file content above each
// hunk, so two threads or scopes with identical patch bytes must not
// share a primed result. Theme is NOT in any key — spans are
// theme-independent class ids, so a theme toggle costs zero
// re-requests.
//
// Reactivity: a mounted block reads its file once, subscribed to that
// file's own key (`getSpansForFile` for a chat diff block,
// `getSpansForReviewFile` for a review block), and resolves each row
// against the array it got (`resolvePatchLineSpan`,
// `resolveReviewLineSpan`), so a sibling file landing wakes no block.
// An eviction or reset moves that key too, so a mounted consumer whose
// entry was evicted (LRU pressure, same-thread reload) re-requests
// instead of staying plain; a consumer still missing its entry also
// follows every landing (`diffSpanCacheGeneration()`), so a failure
// retries.

import { SvelteMap } from 'svelte/reactivity';
import {
  HighlightEditPatchWithContext,
  HighlightPatch,
  HighlightPatchWithContext,
} from './bindings';
import { addToast } from './toast.svelte';
import { withHighlightBackend, withHighlightService } from './highlightService';
import { projectBackend, threadBackend } from '../transport/entityIndex';
import { requireEntityBackend } from '../transport/backends';
import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
import { appendFNV1a32, FNV_OFFSET_BASIS_32, formatContentKey } from '../utils/fnv1a';
import { workspaceKeyForRef } from '../utils/workspaceKey';
import type { WorkspaceRef } from '../types/git';
import type { PatchFile, PatchLine } from '../utils/patchFiles';
import type { ReviewFile } from '../utils/patchParser';
import { PatchTextLost } from '../utils/patchChunks';
import { patchTextVersion } from '../utils/patchMemory.svelte';
import { createStore } from '../utils/store.svelte';
import {
  ensureHighlightSchemaVersion,
  ensureSyntaxClassNames,
  type EncodedLine,
} from './syntaxSpans';

/** Review-pane scope fields forwarded to HighlightPatchWithContext so
 * the backend can prime parsing with the file content above each hunk.
 * Same shape as the diff-context expansion request. */
export interface PatchScopeContext {
  scope: string;
  commitSHA: string;
  headSHA: string;
  /** The checkout the CHECKOUT scopes (workspace/branch/commit/pr)
   * resolve priming content from — the subject of
   * `HighlightPatchWithContext`. A zero ref (a pr-anchor review with no
   * local clone) has no content to prime from, so those requests take
   * the unprimed path. */
  workspace: WorkspaceRef;
  /** Edits scope only: the thread whose persisted snapshots the backend
   * resolves priming content from — the subject of
   * `HighlightEditPatchWithContext`, and the edit selection within it
   * (payload id for a single edit, turn index for a whole-turn view;
   * -1 = no turn). */
  threadId?: string;
  editPayloadId?: string;
  editTurnIndex?: number;
}

interface SpanEntry {
  spans: EncodedLine[];
  bytes: number;
  /** Generation at last insert/touch. Entries touched in the current
   * generation window are "hot" — a mounted consumer re-requests them
   * on every bump, so evicting one would trigger an immediate refetch
   * whose insert evicts the next hot entry: a permanent RPC loop when
   * the mounted working set exceeds the byte budget. Hot entries are
   * skipped by eviction; the cache may exceed its budget by the
   * working set, which is bounded by the visible views. */
  gen: number;
  /** Spans were computed with real file content above each hunk
   * (backend `primed` flag). Upgrades are monotonic: a primed seed or
   * result replaces an unprimed entry for the same content, never the
   * reverse. */
  primed: boolean;
  /** Set (Date.now()) when the backend flagged the result incomplete —
   * transient degradation (parse timeout, patch budget) that a retry
   * can beat. The entry still displays, but a request that touches it
   * after INCOMPLETE_RETRY_MS re-fetches instead of just touching. */
  incompleteAt?: number;
}

/** Minimum spacing between retries of an incomplete entry. Incomplete
 * inputs are usually pathological (each retry costs the backend its
 * full parse budget), so retries ride the natural request-effect
 * re-runs at a damped cadence rather than firing on every bump. */
export const INCOMPLETE_RETRY_MS = 30_000;

/** The backend's highlight input cap (`internal/highlight` MaxRequestBytes).
 * A longer patch comes back all plain whatever is sent, so it is never
 * sent: its lines render plain without a request. A body's `textSize` is
 * the UTF-8 bytes the backend counts; a patch's UTF-16 length is a lower
 * bound on them. */
export const HIGHLIGHT_MAX_PATCH_CHARS = 4 * 1024 * 1024;

/** Byte budget for cached span runs. Spans are compact (plain lines
 * carry no runs at all), so this comfortably covers many large diffs;
 * the backend keeps its own content-addressed cache, so an LRU drop
 * only costs a round trip. */
export const DIFF_SPAN_CACHE_MAX_BYTES = 8 * 1024 * 1024;

// LRU by Map insertion order: touch() re-inserts on file-level access.
const store = createStore();
const entries = store.collection(new Map<string, SpanEntry>());
const totalBytes = store.value(() => 0);

// key → threadIds that requested it. Ownership for thread eviction: a
// key shared by two threads (identical content) survives until the
// last owner is evicted. LRU eviction drops the ownership record with
// the entry (a later request re-registers); in-flight requests whose
// last owner departs are invalidated through their inFlight token.
const keyThreads = store.collection(new Map<string, Set<string>>());

// key → identity token for the request in flight. A thread eviction
// deletes the key's token to invalidate the pending flight: its result
// (primed by pre-eviction workspace state) must not insert, and a
// remaining mounted consumer's re-run starts a fresh request instead
// of deduping against the doomed one.
const inFlight = store.collection(new Map<string, object>());

// lines-array identity → base cache key (avoids re-joining/hashing the
// patch text on every effect re-run; parsed line arrays are immutable
// and shared via parsePatchFilesCached).
const fileKeys = new WeakMap<PatchLine[], string>();

// lines-array identity → per-line index. Scoped PER ARRAY because gap
// expansion builds a new array that reuses the original PatchLine
// objects — a single line → index map would let the expanded array's
// registration hijack the base array's render lookups.
const lineIndexes = new WeakMap<PatchLine[], Map<PatchLine, number>>();

// Once-per-extension guard for the degraded-highlight toast.
const warnedExtensions = store.collection(new Set<string>());

// threadId → eviction count. seedPayloadPatchSpans captures the count
// before its class-table await and aborts if it moved: a thread
// evicted mid-await must not have entries re-registered after its
// cleanup already ran. An epoch only matters to ingests for that SAME
// thread, so evictions record one only for threads with a pending
// ingest, and a thread's last ingest deletes its entry on the way out
// — both maps are bounded by the number of concurrently pending
// ingests, not by threads ever visited.
const threadEvictEpochs = store.collection(new Map<string, number>());
// threadId → count of ingests currently awaiting the class table.
const pendingIngestThreads = store.collection(new Map<string, number>());
// Replaced by a store reset: a pre-reset ingest continuation must neither
// repopulate the reset cache (its captured epoch would trivially match the
// cleared map) nor consume a post-reset ingest's pending count. A fresh
// object per reset, so no restored value can equal a captured one.
const ingestGeneration = store.value(() => ({}));

function evictEpoch(threadId: string): number {
  return threadEvictEpochs.get(threadId) ?? 0;
}

// Bumped when spans land or entries are evicted. Request effects that only need
// to re-request after evictions/resets read `evictionGeneration` via
// `diffSpanCacheEvictionGeneration()`, avoiding O(B * N) wakeups when unrelated
// files land; per-line/block renderers subscribe to their file's base key via
// `baseGenerations`.
const generation = store.state(() => 0);
const evictionGeneration = store.state(() => 0);
const nextBaseVersion = store.value(() => 0);
const baseGenerations = store.collection(new SvelteMap<string, number>());
const baseEntryCounts = store.collection(new Map<string, number>());
// Refcounted base-key pins held by mounted span consumers (review line
// blocks, expanded chat diff blocks). Because they subscribe only to
// `evictionGeneration` rather than every sibling completion `generation`,
// `entry.gen >= generation` alone cannot protect over-budget mounted files
// from evicting each other in a refetch loop; mountedBaseCounts keeps every
// mounted file pinned against LRU eviction while it remains rendered.
const mountedBaseCounts = store.collection(new Map<string, number>());

/** Pin a mounted ReviewFile's base key against LRU eviction until unmount. */
export function retainReviewFileSpanPin(file: ReviewFile): () => void {
  const key = file.body.contentKey();
  if (key === null) return () => {};
  return retainBasePin(`${file.path} ${key}`);
}

/** Pin an expanded chat diff block's base key against LRU eviction until it
 * collapses or unmounts. */
export function retainFileSpanPin(file: PatchFile): () => void {
  if (file.lines.length === 0) return () => {};
  return retainBasePin(ensureFileKey(file));
}

function retainBasePin(base: string): () => void {
  mountedBaseCounts.set(base, (mountedBaseCounts.get(base) ?? 0) + 1);
  let released = false;
  return () => {
    if (released) return;
    released = true;
    const next = (mountedBaseCounts.get(base) ?? 1) - 1;
    if (next <= 0) mountedBaseCounts.delete(base);
    else mountedBaseCounts.set(base, next);
  };
}

function baseKeyOf(key: string): string {
  const nul = key.indexOf('\0');
  return nul === -1 ? key : key.slice(0, nul);
}

function recordBaseInsert(key: string, hadPrior: boolean): void {
  const base = baseKeyOf(key);
  if (!hadPrior) {
    baseEntryCounts.set(base, (baseEntryCounts.get(base) ?? 0) + 1);
  }
  baseGenerations.set(base, ++nextBaseVersion.current);
}

function recordBaseDelete(key: string): void {
  const base = baseKeyOf(key);
  const nextCount = (baseEntryCounts.get(base) ?? 1) - 1;
  if (nextCount <= 0) {
    baseEntryCounts.delete(base);
    baseGenerations.delete(base);
  } else {
    baseEntryCounts.set(base, nextCount);
    baseGenerations.set(base, ++nextBaseVersion.current);
  }
}

/** Reactive read for the request effects: an eviction bumps this, so
 * a mounted consumer re-runs and re-requests its file's spans. */
export function diffSpanCacheGeneration(): number {
  return generation.current;
}

/** Reactive read bumped only when entries are evicted or the cache resets, so
 * mounted diff blocks don't wake O(B * N) times as sibling files finish
 * highlighting. */
export function diffSpanCacheEvictionGeneration(): number {
  return evictionGeneration.current;
}

function patchTextOf(file: PatchFile): string {
  let text = '';
  for (let i = 0; i < file.lines.length; i += 1) {
    if (i > 0) text += '\n';
    const line = file.lines[i];
    // Conflict-view marker and fold rows are frontend furniture, not
    // file content — sent raw, the backend would parse them as context
    // lines and an unlucky marker label (a stray backtick, quote, …)
    // could poison the virtual documents. A `\`-prefixed line is
    // wire-typed as a non-content marker (like `\ No newline`): it
    // keeps patch-line alignment and contributes nothing to any doc.
    text += line.type === 'marker' || line.fold !== undefined ? '\\ marker' : line.content;
  }
  return text;
}

function ensureFileKey(file: PatchFile): string {
  let key = fileKeys.get(file.lines);
  if (key !== undefined) return key;
  let hash = FNV_OFFSET_BASIS_32;
  let length = 0;
  const index = new Map<PatchLine, number>();
  for (let i = 0; i < file.lines.length; i += 1) {
    if (i > 0) {
      hash = appendFNV1a32(hash, '\n');
      length += 1;
    }
    const line = file.lines[i];
    index.set(line, i);
    const text = line.type === 'marker' || line.fold !== undefined ? '\\ marker' : line.content;
    hash = appendFNV1a32(hash, text);
    length += text.length;
  }
  key = `${file.path} ${formatContentKey(hash, length)}`;
  fileKeys.set(file.lines, key);
  lineIndexes.set(file.lines, index);
  return key;
}

/**
 * The subject the primed result belongs to, and therefore the only sound
 * thing to key a primed entry by: it MUST be the same subject the RPC
 * resolved content from, or two subjects sharing patch bytes serve each
 * other's spans. Checkout scopes prime out of a WORKSPACE
 * (`HighlightPatchWithContext`), so they key on that directory's entity
 * key — the same derivation the git-status store and the workspace lock
 * use, never a hand-built string. Edits primes out of a THREAD's
 * persisted snapshots (`HighlightEditPatchWithContext`), so it keys on
 * the thread.
 *
 * Empty means the context names no subject at all — a pr-anchor review
 * with no local clone, an edits context with no row. There is nothing to
 * prime from, so the caller takes the unprimed path rather than spending
 * a request to be told so.
 */
function scopeSubjectKey(context: PatchScopeContext): string {
  if (context.scope === 'edits') return context.threadId ?? '';
  return workspaceKeyForRef(context.workspace) ?? '';
}

function scopedKey(base: string, subject: string, context: PatchScopeContext): string {
  // The edit selection is identity too: two selections can serve the
  // same (path, patch) from different snapshots, whose gap lines can
  // prime grammar state differently.
  return `${base}\0${subject}\0${context.scope}\0${context.commitSHA}\0${context.headSHA}\0${context.editPayloadId ?? ''}\0${context.editTurnIndex ?? -1}`;
}

function touch(key: string): void {
  const entry = entries.get(key);
  if (!entry) return;
  entry.gen = generation.current;
  entries.delete(key);
  entries.set(key, entry);
}

function entryBytes(spans: EncodedLine[]): number {
  let bytes = 64;
  for (const line of spans) {
    bytes += 40 + (line.r?.length ?? 0) * 8;
  }
  return bytes;
}

function insert(key: string, spans: EncodedLine[], incomplete: boolean, primed: boolean): void {
  const prior = entries.get(key);
  if (prior) totalBytes.current -= prior.bytes;
  const bytes = entryBytes(spans);
  entries.delete(key);
  entries.set(key, {
    spans,
    bytes,
    gen: generation.current,
    primed,
    ...(incomplete ? { incompleteAt: Date.now() } : {}),
  });
  totalBytes.current += bytes;
  recordBaseInsert(key, prior !== undefined);
  let evictedAny = false;
  if (totalBytes.current > DIFF_SPAN_CACHE_MAX_BYTES) {
    for (const [candidate, entry] of entries) {
      if (totalBytes.current <= DIFF_SPAN_CACHE_MAX_BYTES) break;
      // Skip the fresh insert, hot entries (touched since the last bump —
      // see SpanEntry.gen), and mounted review files held by active blocks:
      // evicting any of them would trigger an immediate re-request and loop.
      if (
        candidate === key
        || entry.gen >= generation.current
        || (mountedBaseCounts.get(baseKeyOf(candidate)) ?? 0) > 0
      ) continue;
      entries.delete(candidate);
      keyThreads.delete(candidate);
      totalBytes.current -= entry.bytes;
      recordBaseDelete(candidate);
      evictedAny = true;
    }
  }
  generation.current += 1;
  if (evictedAny) evictionGeneration.current += 1;
}

function registerThread(key: string, owner: string): void {
  // An empty owner would be a shared "nobody" bucket that
  // `evictDiffSpansForThread` refuses to look at, so every entry filed
  // under it would outlive its consumer. Callers hold a real identity: a
  // thread row id, or a draft placeholder's synthetic row id — which is
  // evicted on switch/close like any other, and handed to the real row on
  // materialization by `adoptDiffSpanOwner`. Passing '' is a bug at the
  // call site, not a case to absorb.
  if (owner === '') {
    throw new Error('diff span cache: an entry needs a real owner id, not an empty string');
  }
  let owners = keyThreads.get(key);
  if (!owners) {
    owners = new Set();
    keyThreads.set(key, owners);
  }
  owners.add(owner);
}

function extensionLabel(path: string): string {
  const base = path.slice(path.lastIndexOf('/') + 1);
  const dot = base.lastIndexOf('.');
  return dot > 0 ? base.slice(dot) : base;
}

function reportSpanFailure(path: string, err: unknown): void {
  if (isPassiveConnectionFailure(err)) return;
  // Failures degrade to plain text — already what the renderer does
  // when a file's spans are null. Logged for diagnostics, plus a
  // one-shot toast per extension so the user sees a signal rather
  // than silently-uncolored diff lines.
  console.warn(`Diff highlight failed for ${path}:`, err);
  const ext = extensionLabel(path);
  if (warnedExtensions.has(ext)) return;
  warnedExtensions.add(ext);
  addToast('warning', `Syntax highlighting unavailable for ${ext} files`);
}

/**
 * Request spans for one file's diff. Fire-and-forget from render
 * effects (`void requestFileSpans(...)`); when the result lands, the
 * file's key bump wakes the blocks that read it (`getSpansForFile`,
 * `getSpansForReviewFile`).
 *
 * Review-pane callers pass `context` to get parse-priming file content
 * above each hunk, routed by scope: the checkout scopes prime out of
 * the context's workspace (`HighlightPatchWithContext`), the edits scope
 * out of its thread's persisted snapshots
 * (`HighlightEditPatchWithContext`). Both RPCs carry `files:read`; on
 * rejection — the expected path for `--connect` remote clients — the
 * request degrades to the wire-safe HighlightPatch, still recorded under the
 * scoped key so the primed path is not retried within this client's
 * lifetime. Chat cards pass no context.
 *
 * `owner` is the cache-OWNERSHIP identity, not an RPC subject: the row
 * id whose eviction frees these entries, which for a review pane on a
 * draft placeholder is that placeholder's synthetic row id.
 *
 * Empty-success results (unknown language, over-cap input → all-plain
 * spans) ARE cached: the backend's answer is authoritative and a
 * re-request would return the same thing. Rejections are NEVER cached;
 * they retry when an effect dependency changes or another result's
 * generation bump re-runs the request effects.
 */
export async function requestFileSpans(
  file: PatchFile,
  owner: string,
  context?: PatchScopeContext | null,
): Promise<void> {
  if (file.lines.length === 0) return;
  await requestSpans(ensureFileKey(file), file.path, () => patchTextOf(file), owner, context);
}

/**
 * requestFileSpans for a review file: keyed by its body's content key,
 * and never sent when its patch is over the backend's input cap. Result
 * lines index 1:1 with the body's lines. Evicted text is read again
 * first; text that can no longer be read requests nothing, since its
 * owner reads the diff again.
 */
export async function requestReviewFileSpans(
  file: ReviewFile,
  owner: string,
  context?: PatchScopeContext | null,
): Promise<void> {
  const body = file.body;
  if (body.lineCount === 0 || body.textSize > HIGHLIGHT_MAX_PATCH_CHARS) return;
  // The key reads the text once; the patch is read only for a request.
  let key = body.contentKey();
  if (key === null) {
    try {
      key = await body.whenResident(() => body.contentKey());
    } catch (err) {
      if (err instanceof PatchTextLost) return;
      throw err;
    }
    if (key === null) return;
  }
  await requestSpans(`${file.path} ${key}`, file.path, () => body.whenResident(() => body.patchText()), owner, context);
}

async function requestSpans(
  base: string,
  path: string,
  patchOf: () => string | Promise<string>,
  owner: string,
  context?: PatchScopeContext | null,
): Promise<void> {
  // A context naming no subject (a pr-anchor review with no local clone)
  // has nothing to prime from: take the unprimed path directly rather
  // than spending one refused RPC per file to learn the same thing.
  const subject = context ? scopeSubjectKey(context) : '';
  const primed = subject === '' ? null : context;
  const key = primed ? scopedKey(base, subject, primed) : base;
  registerThread(key, owner);

  if (primed) {
    // A complete PRIMED base entry (a persist-time seed) is the best
    // possible answer for this content — a scoped RPC could at most
    // match it, and for a drifted edits-scope file it would come back
    // WORSE (unprimed) yet win the scoped-first read precedence. Skip
    // the request; the read side falls through to the base entry.
    const baseEntry = entries.get(base);
    if (baseEntry && baseEntry.primed && baseEntry.incompleteAt === undefined) {
      registerThread(base, owner);
      touch(base);
      return;
    }
  }

  const cached = entries.get(key);
  if (cached) {
    touch(key);
    // A complete entry is final for this content. An incomplete one
    // (transient backend degradation) keeps displaying but re-fetches
    // at a damped cadence; a complete retry replaces it below.
    const retry =
      cached.incompleteAt !== undefined && Date.now() - cached.incompleteAt >= INCOMPLETE_RETRY_MS;
    if (!retry) return;
  }
  if (inFlight.has(key)) return;
  const flight = {};
  inFlight.set(key, flight);

  try {
    const pending = patchOf();
    const patch = typeof pending === 'string' ? pending : await pending;
    if (inFlight.get(key) !== flight) return;
    if (patch.length > HIGHLIGHT_MAX_PATCH_CHARS) {
      // Over the backend's cap: its answer is all plain, final for this
      // content, so record that instead of re-sending it on every retry.
      insert(key, [], false, false);
      return;
    }
    let result: { lines: EncodedLine[] | null; incomplete: boolean; primed?: boolean } | null =
      null;
    if (primed) {
      const req = {
        scope: primed.scope,
        commitSHA: primed.commitSHA,
        headSHA: primed.headSHA,
        path,
        patch,
        editPayloadId: primed.editPayloadId ?? '',
        editTurnIndex: primed.editTurnIndex ?? -1,
      };
      try {
        // Same split as the gap-expansion RPCs: the edits scope's subject
        // is the thread's own history, every other scope's is the
        // checkout. `subject` is exactly the id each one resolves through.
        const backend = requireEntityBackend(primed.scope === 'edits'
          ? threadBackend(subject) : projectBackend(primed.workspace.projectId));
        result = await withHighlightBackend(backend, () => primed.scope === 'edits'
          ? HighlightEditPatchWithContext(subject, req)
          : HighlightPatchWithContext(primed.workspace, req));
      } catch {
        result = null;
      }
    }
    if (!result) {
      result = await withHighlightService(() => HighlightPatch({ path, patch }));
    }
    // Never render spans against an empty class-name table: the id →
    // class map loads once per page and this await is free afterwards.
    await ensureSyntaxClassNames();
    // A thread eviction mid-flight invalidates the token: the result
    // was computed against pre-eviction state (a same-thread reload
    // changes the workspace the priming read), and any surviving
    // consumer has already started a fresh request to replace this one.
    if (inFlight.get(key) !== flight) return;
    const existing = entries.get(key);
    if (result.incomplete && existing && existing.incompleteAt === undefined) {
      // A complete entry for this content-addressed key is final — a
      // late incomplete flight (a seed landed complete spans while
      // this request was out) must not downgrade it.
      touch(key);
    } else if (existing && existing.primed && !result.primed && existing.incompleteAt === undefined) {
      // Monotonic: a primed entry (seed landed while this request was
      // out) never downgrades to an unprimed RPC result.
      touch(key);
    } else {
      insert(key, result.lines ?? [], result.incomplete, result.primed === true);
    }
  } catch (err) {
    if (inFlight.get(key) !== flight) return;
    // Text that can no longer be read is its owner's to read again.
    if (!(err instanceof PatchTextLost)) reportSpanFailure(path, err);
    const entry = entries.get(key);
    if (!entry) {
      // No entry landed: drop the ownership record too, or a
      // long-lived thread accumulates one orphaned owner set per
      // failed content key outside the byte-bounded LRU. A retry
      // re-registers.
      keyThreads.delete(key);
    } else if (entry.incompleteAt !== undefined) {
      // A failed refresh of an incomplete entry consumes its damping
      // window — leaving the old stamp would make every subsequent
      // generation bump retry immediately while the backend errors.
      entry.incompleteAt = Date.now();
    }
  } finally {
    if (inFlight.get(key) === flight) inFlight.delete(key);
  }
}

/** Wire shape of one file's backend-precomputed diff spans (Go:
 * PatchSpanSeed) — attached to diff-kind payload responses and pushed
 * on the `highlight:diff_seed` channel. `path` +
 * `contentKey` are exactly this cache's base key, computed by the
 * backend with frontend parser/hash parity; a mismatched key is simply
 * never looked up (the RPC path proceeds as usual). Seeds are complete
 * results only — the producer skips transient parse degradation. */
export interface PatchSpanSeedWire {
  path?: string;
  contentKey?: string;
  lines?: EncodedLine[] | null;
  /** Spans were parse-primed with the just-edited file (see
   * SpanEntry.primed) — such a seed upgrades an unprimed entry. */
  primed?: boolean;
}

/**
 * Ingests backend-precomputed spans for a diff's files. The class-name
 * table is awaited first so a consumer repainting off the generation
 * bump can resolve class ids immediately. Complete entries already in
 * the cache win over a seed (nothing to gain from churning identical
 * spans); incomplete ones are replaced like any retry result.
 *
 * `expectedVersion` is the persisted-blob path (stores/persistedSpans.ts
 * with cold tables): the schema version is fetched alongside the class
 * table INSIDE the pending-ingest registration, so a thread eviction
 * during either fetch is observed by the epoch check and the seeds are
 * dropped. A fetched version that doesn't match the blob's stamp also
 * drops the seeds (stale grammar — the RPC path recomputes). Live
 * seeds (event push, payload loads) omit it: their spans come from the
 * connected backend, which IS the version authority.
 *
 * Best-effort by contract: this function never rejects. Seeds are
 * optional cache warmers riding functional paths (payload loads, event
 * ingest) that must not fail because warming did.
 */
export async function seedPayloadPatchSpans(
  threadId: string,
  files: readonly (PatchSpanSeedWire | null | undefined)[] | null | undefined,
  expectedVersion?: string,
): Promise<void> {
  if (!files || files.length === 0) return;
  const gen = ingestGeneration.current;
  pendingIngestThreads.set(threadId, (pendingIngestThreads.get(threadId) ?? 0) + 1);
  try {
    const epoch = evictEpoch(threadId);
    try {
      if (expectedVersion !== undefined) {
        const [version] = await Promise.all([
          ensureHighlightSchemaVersion(),
          ensureSyntaxClassNames(),
        ]);
        if (version !== expectedVersion) return;
      } else {
        await ensureSyntaxClassNames();
      }
    } catch (err) {
      // The next RPC-path request retries the table; skipping the seeds
      // just leaves their files on that path.
      console.warn('diff span seeding skipped (class table unavailable):', err);
      return;
    }
    if (ingestGeneration.current !== gen) {
      // The cache was reset while the table loaded (test reset); the
      // cleared epoch map would trivially match the captured epoch, so
      // the generation is the abort signal here.
      return;
    }
    if (evictEpoch(threadId) !== epoch) {
      // The thread was evicted while the table loaded (first-load race);
      // registering it again would strand entries cleanup already swept.
      return;
    }
    seedPayloadPatchSpansSync(threadId, files);
  } finally {
    // A pre-reset continuation must not consume post-reset counts —
    // the reset already cleared both maps for its generation.
    if (ingestGeneration.current === gen) {
      const left = (pendingIngestThreads.get(threadId) ?? 1) - 1;
      if (left <= 0) {
        pendingIngestThreads.delete(threadId);
        threadEvictEpochs.delete(threadId);
      } else {
        pendingIngestThreads.set(threadId, left);
      }
    }
  }
}

/**
 * Synchronous variant of seedPayloadPatchSpans for callers that have
 * ALREADY confirmed the class-name table is loaded (the persisted-blob
 * ingest at row init — see stores/persistedSpans.ts). With no await
 * window there is nothing for the eviction-epoch machinery to guard,
 * and the synchronous insert is what lets a cold row's children hit
 * the cache on their very first render.
 */
export function seedPayloadPatchSpansSync(
  threadId: string,
  files: readonly (PatchSpanSeedWire | null | undefined)[],
): void {
  for (const file of files) {
    if (!file || typeof file.path !== 'string' || typeof file.contentKey !== 'string') continue;
    seedPatchFileSpans(threadId, file.path, file.contentKey, file.lines ?? [], file.primed === true);
  }
}

function seedPatchFileSpans(
  threadId: string,
  path: string,
  sourceContentKey: string,
  spans: EncodedLine[],
  primed: boolean,
): void {
  if (!path || !sourceContentKey) return;
  const key = `${path} ${sourceContentKey}`;
  if (threadId) registerThread(key, threadId);
  const existing = entries.get(key);
  // A complete entry survives an equal-or-worse seed; a PRIMED seed
  // replaces an unprimed entry (monotonic upgrade — the recolor is the
  // fidelity fix, zero layout shift).
  if (existing && existing.incompleteAt === undefined && (existing.primed || !primed)) {
    touch(key);
    return;
  }
  // insert() bumps the generation, so a consumer already mounted plain
  // (the seed push racing its render) repaints from the seeded entry.
  insert(key, spans, false, primed);
}

/** Lines per path a PaintedSpans keeps: far more than one screen of
 * rows, and a bound however far a reader scrolls through a large file. */
const PAINTED_LINES_PER_PATH = 4096;
/** Maximum distinct file paths a PaintedSpans retains concurrently (LRU) so
 * scrolling across hundreds of files in a large diff stays memory-bounded. */
const PAINTED_MAX_PATHS = 24;

/** Only add, del and context rows carry spans: meta and marker rows
 * (fold rows included) go to the backend as non-content lines, so no
 * painted color is theirs. The three prefixes keep those rows apart,
 * so content alone is the key. */
function carriesSpans(line: PatchLine): boolean {
  return line.type === 'add' || line.type === 'del' || line.type === 'context';
}

/**
 * The colors one review surface last painted, per file path. A line
 * keeps its colors while its file's exact result is in flight: after a
 * rebuild (context or fold expansion), a reload after a push (primed
 * keys carry the head), or a refresh that changed the file's diff,
 * resolveReviewLineSpan serves each line the spans its same text was last
 * painted with in that file, and the exact result replaces them when it
 * lands. The path fixes the language (backend LangFromPath).
 *
 * Records the lines that rendered, newest paint winning, up to
 * PAINTED_LINES_PER_PATH per path. Owned by the surface's state, which
 * retains only the paths it shows and clears it when the surface or pane
 * closes. Records share their spans with the cache entries they came
 * from.
 */
export class PaintedSpans {
  private readonly files = new Map<string, Map<string, EncodedLine>>();

  /** Records the spans `line` rendered with in `path`. */
  note(path: string, line: PatchLine, span: EncodedLine | null): void {
    if (!span?.r || span.r.length < 2 || !carriesSpans(line)) return;
    let byContent = this.files.get(path);
    if (!byContent) {
      if (this.files.size >= PAINTED_MAX_PATHS) {
        const oldestPath = this.files.keys().next().value;
        if (oldestPath !== undefined) this.files.delete(oldestPath);
      }
      byContent = new Map();
      this.files.set(path, byContent);
    } else {
      // Touch path to maintain LRU order across scrolled files.
      this.files.delete(path);
      this.files.set(path, byContent);
    }
    if (byContent.get(line.content) === span) return;
    byContent.delete(line.content);
    if (byContent.size >= PAINTED_LINES_PER_PATH) {
      const oldest = byContent.keys().next().value;
      if (oldest !== undefined) byContent.delete(oldest);
    }
    byContent.set(line.content, span);
  }

  /** The spans `line`'s text was last painted with in `path`. */
  lookup(path: string, line: PatchLine): EncodedLine | null {
    if (!carriesSpans(line)) return null;
    return this.files.get(path)?.get(line.content) ?? null;
  }

  /** Drops every path the surface no longer shows. */
  retain(paths: readonly string[]): void {
    if (this.files.size === 0) return;
    const shown = new Set(paths);
    for (const path of this.files.keys()) {
      if (!shown.has(path)) this.files.delete(path);
    }
  }

  clear(): void {
    this.files.clear();
  }
}

function entryForKey(base: string, context?: PatchScopeContext | null): SpanEntry | undefined {
  // The scoped lookup derives its subject from the context exactly as the
  // request did, so a read can never look under a key the writer would
  // not have used.
  const subject = context ? scopeSubjectKey(context) : '';
  let entry = subject === '' ? undefined : entries.get(scopedKey(base, subject, context!));
  entry ??= entries.get(base);
  return entry;
}

/**
 * Reactive per-line lookup. The diff renderers read a whole file instead
 * (`getSpansForFile` + `resolvePatchLineSpan`, `getSpansForReviewFile` +
 * `resolveReviewLineSpan`); this is the same answer for one line. Returns
 * the line's encoded spans, or null when the file's result hasn't
 * landed — the renderer falls back to plain tinted text. Scoped
 * callers (review pane) resolve their own primed entry first and fall
 * back to the shared unprimed entry while the primed request is in
 * flight.
 *
 * A surface that passes its `painted` colors (the review pane) records
 * the exact spans each line renders with, and until a file's exact
 * result lands its lines keep the colors their text was last painted
 * with (see PaintedSpans). Only lines whose text never rendered colored
 * render plain.
 */
export function getSpansForLine(
  file: PatchFile,
  line: PatchLine,
  context?: PatchScopeContext | null,
  painted?: PaintedSpans | null,
): EncodedLine | null {
  // Register the array's key and line index synchronously (memoized
  // per array identity): a rebuilt array whose content key already has
  // a landed entry — reload followed by the same expansion — must
  // paint its spans on the FIRST render. The request effect runs after
  // render and its cache hit does not bump the generation, so there is
  // no later repaint to fix a miss here.
  const base = ensureFileKey(file);
  trackBase(base);
  const direct = entryForKey(base, context);
  if (direct) {
    const index = lineIndexes.get(file.lines)?.get(line);
    const span = index === undefined ? null : (direct.spans[index] ?? null);
    painted?.note(file.path, line, span);
    return span;
  }
  return painted?.lookup(file.path, line) ?? null;
}

/** Subscribe the running reaction to `base`'s entry. */
function trackBase(base: string): void {
  void baseGenerations.get(base);
}

/**
 * Block-level reactive lookup for a chat diff file: the file's full
 * `EncodedLine[]` once per block, subscribed to its own base key only, so
 * sibling files landing never wake it. Null while pending.
 */
export function getSpansForFile(file: PatchFile): EncodedLine[] | null {
  if (file.lines.length === 0) return null;
  const base = ensureFileKey(file);
  trackBase(base);
  return entries.get(base)?.spans ?? null;
}

/** Whether `file` still needs its entry (missing, evicted or incomplete) and
 * so its request effect should subscribe to `diffSpanCacheGeneration()`.
 * Non-reactive. */
export function needsFileSpanRetry(file: PatchFile): boolean {
  if (file.lines.length === 0) return false;
  const entry = entries.get(ensureFileKey(file));
  return entry === undefined || entry.incompleteAt !== undefined;
}

/** Non-reactive per-line span resolution against a block's `fileSpans`. */
export function resolvePatchLineSpan(
  file: PatchFile,
  line: PatchLine,
  fileSpans: readonly EncodedLine[] | null,
): EncodedLine | null {
  if (fileSpans === null) return null;
  const index = lineIndexes.get(file.lines)?.get(line);
  return index === undefined ? null : (fileSpans[index] ?? null);
}

/**
 * Block-level reactive lookup returning the file's full `EncodedLine[]` array
 * once per mounted review block (rather than computing contentKey/scopedKey
 * and subscribing 32–64 times per block). Returns null while pending or
 * oversized.
 */
export function getSpansForReviewFile(
  file: ReviewFile,
  context?: PatchScopeContext | null,
): EncodedLine[] | null {
  const body = file.body;
  if (body.textSize > HIGHLIGHT_MAX_PATCH_CHARS) return null;
  const key = body.contentKey();
  if (key !== null) {
    const base = `${file.path} ${key}`;
    trackBase(base);
    return entryForKey(base, context)?.spans ?? null;
  }
  // Evicted body text has no content key until re-read; subscribe to both
  // patchTextVersion (fires when text becomes resident again, even if spans
  // were already cached) and cache generation so the block repaints.
  void patchTextVersion();
  void generation.current;
  return null;
}

/** Reports whether `file` still needs its target span entry (missing, evicted,
 * unprimed while a scoped context is active, or marked incomplete for damped
 * retry) and therefore should subscribe to `diffSpanCacheGeneration()`.
 * Oversized and empty files never issue a request and return false. Non-reactive. */
export function needsReviewFileSpanRetry(
  file: ReviewFile,
  context?: PatchScopeContext | null,
): boolean {
  const body = file.body;
  if (body.lineCount === 0 || body.textSize > HIGHLIGHT_MAX_PATCH_CHARS) return false;
  const key = body.contentKey();
  if (key === null) return true;
  const base = `${file.path} ${key}`;
  const subject = context ? scopeSubjectKey(context) : '';
  if (subject !== '') {
    const baseEntry = entries.get(base);
    if (baseEntry && baseEntry.primed && baseEntry.incompleteAt === undefined) {
      return false;
    }
    const scoped = entries.get(scopedKey(base, subject, context!));
    return scoped === undefined || scoped.incompleteAt !== undefined;
  }
  const entry = entries.get(base);
  return entry === undefined || entry.incompleteAt !== undefined;
}

/** Non-reactive per-line span resolution against a block's already-resolved
 * `fileSpans` array, recording/falling back to `painted`. */
export function resolveReviewLineSpan(
  path: string,
  lineIndex: number,
  line: PatchLine,
  fileSpans: readonly EncodedLine[] | null,
  painted?: PaintedSpans | null,
): EncodedLine | null {
  if (fileSpans !== null) {
    const span = fileSpans[lineIndex] ?? null;
    painted?.note(path, line, span);
    return span;
  }
  return painted?.lookup(path, line) ?? null;
}

/**
 * getSpansForLine for a review file's row: `lineIndex` is the row's
 * index in the file's lines (PatchDisplayRow.lineIndex). Review blocks
 * read `getSpansForReviewFile` once and resolve rows with
 * `resolveReviewLineSpan`.
 */
export function getSpansForReviewLine(
  file: ReviewFile,
  lineIndex: number,
  line: PatchLine,
  context?: PatchScopeContext | null,
  painted?: PaintedSpans | null,
): EncodedLine | null {
  return resolveReviewLineSpan(
    file.path,
    lineIndex,
    line,
    getSpansForReviewFile(file, context),
    painted,
  );
}

/**
 * Materialization hook: hands every entry a draft placeholder requested
 * to the real thread row it just became.
 *
 * A placeholder's synthetic row id is a real owner (see
 * `registerThread`), and switch/close already evict it because the
 * pane's snapshot reads `getThread()?.id`. Materialization is the one
 * transition that does NOT go through either: the row is swapped in
 * place, so without this the placeholder's ownership records would name
 * an id nothing ever evicts again and its entries would outlive the
 * thread, freed only under LRU pressure.
 *
 * It renames rather than evicts on purpose: primed entries are keyed by
 * the SUBJECT they were resolved through (the workspace), which
 * materialization does not change, so the remounted review companion
 * looks up the very same keys. Renaming keeps every one of them a hit —
 * zero refetch across the transition — while restoring the eviction
 * path.
 *
 * No generation bump: nothing about what any consumer can read changed.
 */
export function adoptDiffSpanOwner(from: string, to: string): void {
  // Both ids are real rows by construction (a placeholder id and the id
  // it materialized into). An empty one would either strand the
  // placeholder's entries or refile them under the "nobody" owner
  // `registerThread` exists to refuse.
  if (from === '' || to === '') {
    throw new Error('diff span cache: cannot adopt entries to or from an empty owner id');
  }
  if (from === to) return;
  for (const owners of keyThreads.values()) {
    if (owners.delete(from)) owners.add(to);
  }
  // Ownership only. The ingest epoch maps are deliberately left alone:
  // an in-flight seed's continuation decrements the id it captured and
  // deletes both entries on the way out, so moving the counts here would
  // strand a count under `to` that nothing ever decrements. Those maps
  // live only for the duration of a class-table load.
}

/**
 * Thread-switch / thread-delete hook: drops every cached span entry
 * whose only requester was the named thread. Entries shared with
 * another live thread survive until their last owner is evicted.
 *
 * Bumps the generation when anything was removed: a same-thread
 * reload (a forced switchThread re-enters the switch path with the
 * same id) evicts entries whose review companion stays mounted, and
 * the bump is what makes those consumers re-request.
 */
export function evictDiffSpansForThread(threadId: string): void {
  if (!threadId) return;
  // An epoch exists to invalidate ingests for THIS thread currently
  // awaiting the class table; with none pending there is nothing to
  // invalidate and recording would grow the map per evicted thread.
  if (pendingIngestThreads.has(threadId)) {
    threadEvictEpochs.set(threadId, evictEpoch(threadId) + 1);
  }
  let removed = false;
  for (const [key, owners] of keyThreads) {
    if (!owners.delete(threadId)) continue;
    if (owners.size > 0) continue;
    keyThreads.delete(key);
    const entry = entries.get(key);
    if (entry) {
      entries.delete(key);
      totalBytes.current -= entry.bytes;
      recordBaseDelete(key);
      removed = true;
    }
    if (inFlight.delete(key)) {
      // Invalidate the pending flight (its token no longer matches, so
      // its result is discarded on arrival) and bump: a mounted
      // consumer (same-thread reload) re-runs, and with the key free
      // it starts a FRESH request against post-reload state instead of
      // deduping into the stale one.
      removed = true;
    }
  }
  if (removed) {
    generation.current += 1;
    evictionGeneration.current += 1;
  }
}

/**
 * Evict only scoped/primed diff-span entries (ReviewPane entries, keyed with
 * `\0` scope suffix) owned by `ownerId`, leaving unscoped inline chat diff
 * entries for the same thread intact. Called when a ReviewPane closes so
 * megabytes of review diff spans are released immediately.
 */
export function evictPrimedDiffSpansForOwner(ownerId: string): void {
  if (!ownerId) return;
  let removed = false;
  for (const [key, owners] of keyThreads) {
    if (!key.includes('\0')) continue;
    if (!owners.delete(ownerId)) continue;
    if (owners.size > 0) continue;
    keyThreads.delete(key);
    const entry = entries.get(key);
    if (entry) {
      entries.delete(key);
      totalBytes.current -= entry.bytes;
      recordBaseDelete(key);
      removed = true;
    }
    if (inFlight.delete(key)) {
      removed = true;
    }
  }
  if (removed) {
    generation.current += 1;
    evictionGeneration.current += 1;
  }
}

/** Trim unpinned, non-hot diff span entries down to `maxBytes` during
 *  idle/background trim. Mounted review blocks and hot entries are never
 *  evicted so visible surfaces never refetch. */
export function trimColdDiffSpanCache(maxBytes = 1024 * 1024): void {
  const limit = Math.max(0, maxBytes);
  if (totalBytes.current <= limit) return;
  let evictedAny = false;
  for (const [candidate, entry] of entries) {
    if (totalBytes.current <= limit) break;
    if (
      entry.gen >= generation.current
      || (mountedBaseCounts.get(baseKeyOf(candidate)) ?? 0) > 0
    ) continue;
    entries.delete(candidate);
    keyThreads.delete(candidate);
    totalBytes.current -= entry.bytes;
    recordBaseDelete(candidate);
    evictedAny = true;
  }
  if (evictedAny) {
    generation.current += 1;
    evictionGeneration.current += 1;
  }
}

export function diffSpanCacheStats(): { entries: number; bytes: number } {
  return { entries: entries.size, bytes: totalBytes.current };
}

/** Test-only inspection. */
export function __diffSpanCacheStatsForTest(): {
  entries: number;
  bytes: number;
  ownerKeys: number;
  evictEpochs: number;
  pendingIngestThreads: number;
} {
  return {
    entries: entries.size,
    bytes: totalBytes.current,
    ownerKeys: keyThreads.size,
    evictEpochs: threadEvictEpochs.size,
    pendingIngestThreads: pendingIngestThreads.size,
  };
}
