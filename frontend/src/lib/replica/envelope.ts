import { retainedItemChars, snapshotItem } from '../utils/itemMemory';
// Persisted shape of one thread's cached timeline window
// (docs/architecture/thread-replica-sync.md §6) plus the validation that
// decides whether a stored record may be painted.
//
// Two rules this file exists to enforce:
//
//  - **Never migrate, always drop.** Any version, schema or generation
//    mismatch discards the record. The replica is a paint accelerator
//    over a backend that remains the only queryable truth, so a stale
//    or unreadable record costs one window fetch — the same price a
//    miss costs — while a migration would be permanent code carrying a
//    permanent risk of resurrecting rows the backend cut.
//  - **Store plain data only.** Pane items reach here through a Svelte
//    `$state` proxy, and the structured-clone algorithm throws
//    `DataCloneError` on a Proxy. `normalizeBody` rebuilds every value
//    as a plain object, so a caller cannot hand IndexedDB something it
//    will reject at write time.
import type { Item } from '../types/models';
import type {
  ActivityRunGroup,
  ActivityRunGroupKey,
  ActivityRunStub,
} from '../../../bindings/agent-overflow/internal/store/models';
import type { TimelineCursorLike } from '../stores/threadItems';
import type { SettledTurn } from '../stores/threadTurnProjection';

/**
 * Envelope format version. Bumped when the envelope framing changes
 * (`cipher`, where the body lives). Independent of SCHEMA_VERSION,
 * which describes the body's own field set.
 */
export const REPLICA_ENVELOPE_VERSION = 1;

/**
 * Body schema version, stamped into the database's `meta` record.
 * Bump whenever `ReplicaBody`'s field set or the meaning of a field
 * changes — including a change to the wire `Item` DTO, since items ride
 * the envelope verbatim. An added optional field whose absence reads as
 * false needs no bump: a record written without it means what it did.
 * A mismatch drops the whole database, and the bump raises
 * `REPLICA_DB_VERSION` (idb.ts), which shuts out a page still running the
 * previous build.
 */
// Schema 4 gave the body `runs`: a window is only paintable with the
// stubs that describe the activity-run members it does not hold. Schema 5
// gave each stub its edge coordinates, which is how a jump tells a member
// the pane does not hold from a row that is merely older than the run.
// Schema 6 carries completion launch context independently of loaded rows.
// Schema 7 holds no subagent child rows and no child aggregates: a
// collapsed card reads its launch row's backend decoration.
// Schema 8: the abandoned-blocks record joins the run it follows, so a
// stored stub that ends a run at the record describes runs that no longer
// exist, and a window holding only one side of the old split would never
// be corrected.
// Schema 9 names the activity-run rule the body's stubs were read under
// (`activityRunRule`).
// Schema 10 removes `activityRunRule` now that every backend groups agent
// messages and notifications as activity-run members on sight.
// Schema 11 carries cross-run command bell coverage and detached-launch
// failure facts on activity-run stubs so reloads preserve collapsed headers
// and hidden-bell navigation without re-fetching.
export const REPLICA_SCHEMA_VERSION = 11;

/**
 * Per-envelope caps, deliberately the same numbers `threadItemCache`
 * applies to its in-memory snapshots: an envelope holds the same window
 * the L1 snapshot holds, so a window worth caching in memory is exactly
 * the window worth persisting.
 */
export const MAX_ENVELOPE_ITEMS = 1000;
export const MAX_ENVELOPE_CHARS = 2 * 1024 * 1024;

/** Replica-wide bounds, swept LRU-by-`savedAt` on every write. */
export const MAX_REPLICA_THREADS = 50;
export const MAX_REPLICA_CHARS = 32 * 1024 * 1024;

/**
 * The persisted window. Field names follow the spec's envelope rather
 * than `ThreadItemSnapshot`'s pane-internal names: this is a stored
 * format with its own version, and it must not silently follow a
 * refactor of the in-memory type.
 *
 * Payload bodies are never stored (core principle 4). `payloadMeta` /
 * `payloadPreviewSpans` ride the item rows exactly as they do on the
 * wire.
 */
export interface ReplicaBody {
  epoch: number;
  rev: number;
  savedAt: number;
  items: Item[];
  oldestCursor: TimelineCursorLike | null;
  newestCursor: TimelineCursorLike | null;
  hasMoreOlder: boolean;
  hasMoreNewer: boolean;
  /**
   * The page's activity-run stubs, one per run the window touches
   * (docs/architecture/timeline-window-pages.md §2). Stored because a
   * painted window without them would claim every run it holds is
   * complete: its headers would under-count, and the held window it
   * describes to `SyncThreadWindow` would omit every unshipped member and
   * be refused. Always present from schema 4 on — an empty array is a
   * window with no runs, which is a different fact from "not stored".
   */
  runs: ActivityRunStub[];
  /** Paint-only; `ListRecentTurns` re-fetches it on every open. */
  latestSettledTurn: SettledTurn | null;
}

export interface ReplicaEnvelope {
  v: number;
  /**
   * Encryption scheme naming the body's encoding. Always `'none'` while
   * the replica is desktop-only (same OS-user boundary as the SQLite
   * store). Remote-device encryption (remote-access §12) turns `body`
   * into an opaque blob and names its scheme here.
   */
  cipher: 'none';
  body: ReplicaBody;
}

export interface ReplicaMeta {
  generation: string;
  schemaVersion: number;
}

function isFiniteNumber(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value);
}

function plainCursor(cursor: TimelineCursorLike | null | undefined): TimelineCursorLike | null {
  if (!cursor || !isFiniteNumber(cursor.turnIndex) || !isFiniteNumber(cursor.itemIndex)) {
    return null;
  }
  const plain: TimelineCursorLike = {
    turnIndex: cursor.turnIndex,
    itemIndex: cursor.itemIndex,
  };
  if (typeof cursor.itemId === 'string') plain.itemId = cursor.itemId;
  return plain;
}

function plainGroupKey(key: ActivityRunGroupKey | null | undefined): ActivityRunGroupKey | null {
  if (!key || typeof key !== 'object') return null;
  return { kind: key.kind, toolName: key.toolName, mcp: key.mcp };
}

function plainStringArray(values: readonly string[] | null | undefined): string[] | undefined {
  if (!Array.isArray(values) || values.length === 0) return undefined;
  return [...values];
}

function plainStringRecord(record: Readonly<Record<string, string | undefined>> | null | undefined): Record<string, string> | undefined {
  if (!record || typeof record !== 'object' || Array.isArray(record)) return undefined;
  const entries = Object.entries(record);
  if (entries.length === 0) return undefined;
  const out: Record<string, string> = {};
  for (const [k, v] of entries) {
    if (typeof v === 'string' && v) out[k] = v;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function plainRuns(runs: readonly ActivityRunStub[] | null | undefined): ActivityRunStub[] {
  if (!Array.isArray(runs)) return [];
  return runs.map((run) => {
    const covered = plainStringRecord(run.unshippedCoveredTasks);
    const bells = plainStringArray(run.unshippedHideableBellTaskIds);
    const detached = plainStringArray(run.unshippedDetachedLaunchIds);
    const failedCompletions = plainStringArray(run.unshippedFailedCompletionOf);
    return {
      firstItemId: run.firstItemId,
      lastItemId: run.lastItemId,
      firstTurnIndex: run.firstTurnIndex,
      firstItemIndex: run.firstItemIndex,
      lastTurnIndex: run.lastTurnIndex,
      lastItemIndex: run.lastItemIndex,
      memberCount: run.memberCount,
      loadedFirstItemId: run.loadedFirstItemId,
      loadedLastItemId: run.loadedLastItemId,
      unshippedBefore: run.unshippedBefore,
      unshippedAfter: run.unshippedAfter,
      unshippedDigest: run.unshippedDigest,
      unshippedGroups: (run.unshippedGroups ?? []).map((group: ActivityRunGroup) => ({
        kind: group.kind,
        toolName: group.toolName,
        mcp: group.mcp,
        rows: group.rows,
      })),
      unshippedPairedLaunchIds: [...(run.unshippedPairedLaunchIds ?? [])],
      shippedSupersededLaunchIds: [...(run.shippedSupersededLaunchIds ?? [])],
      unshippedFailed: run.unshippedFailed === true,
      runningBefore: plainGroupKey(run.runningBefore),
      runningAfter: plainGroupKey(run.runningAfter),
      // Absent unless true, as the server writes it; readers test `=== true`.
      unshippedPosts: run.unshippedPosts,
      ...(covered ? { unshippedCoveredTasks: covered } : {}),
      ...(bells ? { unshippedHideableBellTaskIds: bells } : {}),
      ...(detached ? { unshippedDetachedLaunchIds: detached } : {}),
      ...(failedCompletions ? { unshippedFailedCompletionOf: failedCompletions } : {}),
    };
  });
}

function plainSettledTurn(turn: SettledTurn | null | undefined): SettledTurn | null {
  if (!turn) return null;
  return {
    ...turn,
    tokenUsage: turn.tokenUsage ? { ...turn.tokenUsage } : null,
  };
}

/**
 * Rebuild `input` as structured-clone-safe plain data. Every reactive
 * proxy, class instance and shared reference the pane may hold is
 * flattened here, so `put` cannot be handed a value IndexedDB refuses.
 */
export function normalizeBody(input: ReplicaBody): ReplicaBody {
  return {
    epoch: input.epoch,
    rev: input.rev,
    savedAt: input.savedAt,
    items: input.items.map(snapshotItem),
    oldestCursor: plainCursor(input.oldestCursor),
    newestCursor: plainCursor(input.newestCursor),
    hasMoreOlder: input.hasMoreOlder === true,
    hasMoreNewer: input.hasMoreNewer === true,
    runs: plainRuns(input.runs),
    latestSettledTurn: plainSettledTurn(input.latestSettledTurn),
  };
}

/**
 * Chars an envelope contributes to the replica-wide budget. Term for
 * term the accounting `threadItemCache.estimateSnapshotChars` uses
 * (summary + meta + payloadMeta + payloadPreviewSpans per row, plus the
 * run stubs' strings), so the in-memory and durable tiers, which share
 * the per-window caps above, are measured on one scale.
 * Changing either estimator without the other silently desynchronises
 * what the two tiers will accept.
 */
export function estimateBodyChars(body: ReplicaBody): number {
  let chars = 0;
  for (const item of body.items) {
    chars += retainedItemChars(item);
  }
  for (const run of body.runs) {
    chars += run.unshippedDigest.length;
    for (const group of run.unshippedGroups) chars += group.toolName.length + group.mcp.length;
    for (const id of run.unshippedPairedLaunchIds) chars += id.length;
    for (const id of run.shippedSupersededLaunchIds) chars += id.length;
    for (const [k, v] of Object.entries(run.unshippedCoveredTasks ?? {})) chars += k.length + (v?.length ?? 0);
    for (const id of run.unshippedHideableBellTaskIds ?? []) chars += id.length;
    for (const id of run.unshippedDetachedLaunchIds ?? []) chars += id.length;
    for (const id of run.unshippedFailedCompletionOf ?? []) chars += id.length;
  }
  return chars;
}

/** Return the body's estimated char size if it fits the per-envelope caps, else null. */
export function measureBodyWithinCaps(body: ReplicaBody): number | null {
  if (body.items.length > MAX_ENVELOPE_ITEMS) return null;
  const chars = estimateBodyChars(body);
  return chars <= MAX_ENVELOPE_CHARS ? chars : null;
}

/** Does this window fit the per-envelope caps? */
export function bodyFitsCaps(body: ReplicaBody): boolean {
  return measureBodyWithinCaps(body) !== null;
}

export function wrapEnvelope(body: ReplicaBody): ReplicaEnvelope {
  return { v: REPLICA_ENVELOPE_VERSION, cipher: 'none', body };
}

/**
 * Read a stored record back. Returns null for anything this build
 * cannot paint verbatim — wrong envelope version, unknown cipher, or a
 * body whose required fields are missing or mistyped. Callers treat
 * null as a miss; the record is dropped, never repaired.
 */
export function readEnvelope(raw: unknown): ReplicaBody | null {
  if (!raw || typeof raw !== 'object') return null;
  const envelope = raw as Partial<ReplicaEnvelope>;
  if (envelope.v !== REPLICA_ENVELOPE_VERSION) return null;
  if (envelope.cipher !== 'none') return null;
  const body = envelope.body as Partial<ReplicaBody> | undefined;
  if (!body || typeof body !== 'object') return null;
  if (!isFiniteNumber(body.epoch) || !isFiniteNumber(body.rev)) return null;
  if (!isFiniteNumber(body.savedAt)) return null;
  if (!Array.isArray(body.items)) return null;
  for (const item of body.items) {
    if (!item || typeof item !== 'object') return null;
    if (typeof (item as Item).id !== 'string') return null;
    if (!isFiniteNumber((item as Item).turnIndex) || !isFiniteNumber((item as Item).itemIndex)) {
      return null;
    }
    if (!Number.isInteger((item as Item).rev)) return null;
  }
  // A body without `runs` was written by a build that could not describe
  // its runs, and is dropped rather than painted as if every run were
  // whole; one whose stubs lack their edge coordinates would let a jump
  // ask the wrong run for a row.
  if (!Array.isArray(body.runs)) return null;
  for (const run of body.runs) {
    if (!run || typeof run !== 'object') return null;
    if (typeof (run as ActivityRunStub).firstItemId !== 'string') return null;
    if (!isFiniteNumber((run as ActivityRunStub).firstTurnIndex)) return null;
    if (!isFiniteNumber((run as ActivityRunStub).firstItemIndex)) return null;
    if (!isFiniteNumber((run as ActivityRunStub).lastTurnIndex)) return null;
    if (!isFiniteNumber((run as ActivityRunStub).lastItemIndex)) return null;
    if (typeof (run as ActivityRunStub).unshippedDigest !== 'string') return null;
    if (!isFiniteNumber((run as ActivityRunStub).memberCount)) return null;
    if (!Array.isArray((run as ActivityRunStub).unshippedPairedLaunchIds)) return null;
    if (!Array.isArray((run as ActivityRunStub).shippedSupersededLaunchIds)) return null;
    const covered = (run as ActivityRunStub).unshippedCoveredTasks;
    if (covered !== undefined) {
      if (!covered || typeof covered !== 'object' || Array.isArray(covered)) return null;
      for (const [k, v] of Object.entries(covered)) {
        if (!k || typeof v !== 'string' || !v) return null;
      }
    }
    for (const optList of [
      (run as ActivityRunStub).unshippedHideableBellTaskIds,
      (run as ActivityRunStub).unshippedDetachedLaunchIds,
      (run as ActivityRunStub).unshippedFailedCompletionOf,
    ]) {
      if (optList !== undefined && (!Array.isArray(optList) || optList.some((v) => typeof v !== 'string' || !v))) {
        return null;
      }
    }
  }
  return {
    epoch: body.epoch,
    rev: body.rev,
    savedAt: body.savedAt,
    items: body.items as Item[],
    oldestCursor: plainCursor(body.oldestCursor),
    newestCursor: plainCursor(body.newestCursor),
    hasMoreOlder: body.hasMoreOlder === true,
    hasMoreNewer: body.hasMoreNewer === true,
    runs: plainRuns(body.runs as ActivityRunStub[]),
    latestSettledTurn: (body.latestSettledTurn as SettledTurn | null) ?? null,
  };
}

/** Is a stored meta record usable by this build against `generation`? */
export function metaMatches(raw: unknown, generation: string): boolean {
  if (!raw || typeof raw !== 'object') return false;
  const meta = raw as Partial<ReplicaMeta>;
  return meta.schemaVersion === REPLICA_SCHEMA_VERSION && meta.generation === generation;
}
