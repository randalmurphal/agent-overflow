// The replica's public surface: an IndexedDB copy of recently viewed
// thread windows that paints before `SyncThreadWindow` answers and is
// replaced by the page it returns
// (docs/architecture/thread-replica-sync.md §6).
//
// Three invariants live here rather than in the callers:
//
//  - **Identity gates everything.** The database is keyed by
//    `backendId`; a `replicaGeneration` change clears it wholesale. Both
//    arrive on the bootstrap manifest and are re-validated on every
//    reconnect, so a restored backend cannot serve rows minted against
//    a divergent future. Reads carry the identity token they were issued
//    under and resolve null when it has moved on.
//  - **Failures are loud, then final.** Every IndexedDB error is logged
//    and reported through the frontend error path; after
//    MAX_CONSECUTIVE_FAILURES the replica disables itself for the
//    session and every operation becomes a no-op. Degraded behaviour is
//    exactly today's cold open, so failing closed costs paint latency
//    and nothing else.
//  - **Nothing is migrated.** Envelope version, schema version and
//    generation mismatches drop records (or the whole database). See
//    envelope.ts.
//  - **One session per ATTACHED BACKEND.** The database was already named
//    per backend; phase 7 gives each one its own open connection, its own
//    accounting mirror and its own token, because two backends' histories
//    are two histories. The TOKEN is the session handle: it is minted
//    globally-monotonic and every read carries it, so a caller holding a
//    token needs to know nothing about which backend it belongs to and a
//    superseded token resolves to no session at all. `replicaToken()`
//    still defaults to the page's own backend, which is why every existing
//    call site kept its shape.
//
//    The FAILURE latch stays global on purpose: a wedged IndexedDB engine
//    is a fact about the origin, not about one backend, and disabling per
//    backend would retry the same broken engine once per attached machine.
//  - **The database outranks this page.** One origin can have more than
//    one page, so `session.index` is a mirror and never the authority:
//    commits re-read and merge the stored accounting record inside their
//    own transaction and hand the union back. The mirror exists so the
//    hot removal path can answer "do we hold this thread?" without a
//    transaction, and it is marked dirty (re-read lazily) whenever a
//    commit rejects without saying whether it landed.
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { noteThread, threadBackend } from '../transport/entityIndex';
import { attachedBackends } from '../transport/backends';
import { rememberedIdentity, forgetRememberedIdentity } from '../transport/rememberedIdentity';
import { currentCatalogStamp, invalidateCatalogStamp, observeCatalogStamp } from './catalogStamp';
import {
  catalogKey, makeCatalogRecord, readCatalogRecord, readThreadsSyncFromCatalogRecord,
  type CatalogKind, type CatalogRowCache, type CatalogRows, type ThreadsCatalogSyncMeta,
} from './catalog';
import type { Thread } from '../types/models';
import {
  UNKNOWN_BACKEND_IDENTITY,
  onBackendIdentity,
  type BackendIdentity,
} from '../transport/backendIdentity';
import {
  REPLICA_SCHEMA_VERSION,
  measureBodyWithinCaps,
  metaMatches,
  normalizeBody,
  readEnvelope,
  wrapEnvelope,
  type ReplicaBody,
  type ReplicaMeta,
} from './envelope';
import { planRemoval, planWrite } from './eviction';
import {
  META_IDENTITY_KEY,
  META_INDEX_KEY,
  META_STORE,
  THREADS_STORE,
  clearStores,
  commitEnvelope,
  commitRemoval,
  deleteDatabase,
  deleteEnvelopes,
  indexedDbAvailable,
  listDatabaseNames,
  openReplicaDb,
  readRecord,
  readRecords,
  readThreadKeys,
  writeRecord,
  writeRecords,
  type ReplicaIndexEntry,
} from './idb';
import { replicaDatabaseName, unclaimedReplicaDatabases } from './purge';
import { onPurgeClientState, type PurgeScope } from '../transport/clientPurge';

/**
 * Consecutive failed operations before the replica gives up for the
 * session. One transient error (a quota blip, a backgrounded tab losing
 * its storage handle) should not cost the durable cache; a backend that
 * keeps failing is one the cold-open path must stop waiting on.
 */
const MAX_CONSECUTIVE_FAILURES = 3;

interface ReplicaSession {
  /** Which backend this session holds the database of. */
  readonly backend: BackendKey;
  /** Monotonic token; every identity change invalidates in-flight work.
   *  Unique across backends, so it names a session on its own. */
  token: number;
  identity: BackendIdentity;
  offline: boolean;
  blocked: boolean;
  db: IDBDatabase | null;
  /**
   * This page's view of the stored accounting record. A mirror, not the
   * truth: commits plan against the stored record inside their own
   * transaction (idb.ts `commitEnvelope`) and hand the merged rows back
   * to refresh this. It exists so the removal path can answer "does this
   * page hold an envelope for that thread?" without a transaction.
   */
  index: ReplicaIndexEntry[];
  /**
   * The mirror may no longer describe the stored record: a commit
   * rejected without telling us whether its transaction landed (a
   * watchdog can fire on a transaction that commits a moment later).
   * Re-read before the next reader of the mirror rather than guessing —
   * a mirror that has silently lost a row would let the removal path
   * short-circuit and strand that envelope until the next boot.
   */
  indexDirty: boolean;
  ready: Promise<void> | null;
}

// Tokens are minted from one counter across every backend, so a token
// identifies a session without naming one. `sessionByToken` is what turns
// a caller's token back into its session — and a token that has been
// superseded simply is not in it, which is the same "superseded" check the
// single-session code made by comparing numbers.
let nextToken = 0;
const sessions = new Map<BackendKey, ReplicaSession>();
const sessionByToken = new Map<number, ReplicaSession>();
let disabled = false;
let consecutiveFailures = 0;

function mintToken(): number {
  nextToken += 1;
  return nextToken;
}

/** This backend's session, created empty on first ask. */
function sessionFor(backend: BackendKey): ReplicaSession {
  let held = sessions.get(backend);
  if (held === undefined) {
    held = {
      backend,
      token: mintToken(),
      identity: UNKNOWN_BACKEND_IDENTITY,
      offline: false,
      blocked: false,
      db: null,
      index: [],
      indexDirty: false,
      ready: null,
    };
    sessions.set(backend, held);
    sessionByToken.set(held.token, held);
  }
  return held;
}

/** The session a caller's token names, or null once it is superseded. */
function sessionOf(token: number): ReplicaSession | null {
  return sessionByToken.get(token) ?? null;
}

/** Move a session's token on, invalidating every in-flight caller. */
function retoken(held: ReplicaSession): void {
  sessionByToken.delete(held.token);
  held.token = mintToken();
  sessionByToken.set(held.token, held);
}

function isIndexEntry(value: unknown): value is ReplicaIndexEntry {
  if (!value || typeof value !== 'object') return false;
  const entry = value as Partial<ReplicaIndexEntry>;
  return (
    typeof entry.threadId === 'string' &&
    Number.isFinite(entry.savedAt) &&
    Number.isFinite(entry.chars)
  );
}

/**
 * Validate a stored accounting record. The one place the record's shape
 * is trusted — every read of it (boot, mirror re-sync, in-transaction
 * merge) goes through here, so a record left by a different build or a
 * corrupt write degrades to "fewer accounted rows", never to a throw
 * inside a transaction handler.
 */
function readIndexEntries(raw: unknown): ReplicaIndexEntry[] {
  if (!raw || typeof raw !== 'object') return [];
  const entries = (raw as { entries?: unknown }).entries;
  if (!Array.isArray(entries)) return [];
  return entries.filter(isIndexEntry);
}

function noteFailure(operation: string, err: unknown): void {
  consecutiveFailures += 1;
  const detail = err instanceof Error ? `${err.name}: ${err.message}` : String(err);
  console.error(`replica: ${operation} failed — ${detail}`);
  reportFrontendDiagnostic(`replica: ${operation} failed`, detail);
  if (consecutiveFailures >= MAX_CONSECUTIVE_FAILURES && !disabled) {
    disabled = true;
    console.error(
      `replica: disabled for this session after ${consecutiveFailures} consecutive failures`,
    );
    reportFrontendDiagnostic(
      'replica: disabled for this session',
      `${consecutiveFailures} consecutive IndexedDB failures`,
    );
    // A wedged engine is an ORIGIN fact, so every backend's session closes
    // with it — retrying the same broken IndexedDB once per attached
    // machine would only multiply the diagnostics.
    for (const held of sessions.values()) closeSession(held);
  }
}

function noteSuccess(): void {
  consecutiveFailures = 0;
}

function closeSession(held: ReplicaSession): void {
  const db = held.db;
  held.db = null;
  held.index = [];
  held.indexDirty = false;
  held.ready = null;
  if (db) {
    try {
      db.close();
    } catch (err) {
      console.error('replica: closing database failed', err);
    }
  }
}

/**
 * Close the connection AND move the token on, leaving the replica bound
 * to no backend. Both halves matter before deleting a database this page
 * has open: the connection is what would block the deletion, and the
 * token is what stops an in-flight commit re-creating what was deleted.
 * The next identity event re-opens; nothing else does.
 */
function detachSession(held: ReplicaSession): void {
  closeSession(held);
  retoken(held);
  held.identity = UNKNOWN_BACKEND_IDENTITY;
  held.blocked = true;
}

/**
 * Backend ids whose replica database must survive a sweep: the backends
 * this client is attached to. The multi-backend attach list
 * (docs/specs/remote-access.md §10) is exactly what this set is now built
 * from — one entry per bound session.
 *
 * An unidentified backend contributes nothing, so the set can come back
 * empty. Callers must read that as "no live backend can be named", never
 * as "nothing is live" — the same rule backendIdentity.ts states for the
 * empty identity itself.
 */
function attachedBackendIds(): Set<string> {
  const ids = new Set<string>();
  for (const entry of attachedBackends()) {
    if (!sessions.get(entry.id)?.blocked && entry.backendId) ids.add(entry.backendId);
  }
  for (const held of sessions.values()) {
    if (held.identity.backendId !== '') ids.add(held.identity.backendId);
  }
  return ids;
}

/** Names of every database this client currently has open. */
function openDatabaseNames(): string[] {
  const names: string[] = [];
  for (const held of sessions.values()) {
    const backendId = held.identity.backendId;
    if (backendId !== '') names.push(replicaDatabaseName(backendId));
  }
  return names;
}

/**
 * Point the replica at a backend. Opens (or re-opens) the per-backend
 * database, drops it wholesale when the stored generation or schema
 * version does not match, and rebuilds the in-memory accounting index.
 * An empty `backendId` or `generation` disables the replica.
 *
 * Returns once the session is usable — awaited by the operations below,
 * never by callers.
 */
export function initReplica(
  identity: BackendIdentity,
  backend: BackendKey = HOME_BACKEND,
  offline = false,
): Promise<void> {
  const session = sessionFor(backend);
  closeSession(session);
  retoken(session);
  session.identity = identity;
  session.offline = offline;
  session.blocked = false;
  const token = session.token;
  if (disabled || !identity.backendId || !identity.generation || !indexedDbAvailable()) {
    return Promise.resolve();
  }
  const ready = (async () => {
    const db = await openReplicaDb(replicaDatabaseName(identity.backendId));
    if (session.token !== token) {
      db.close();
      return;
    }
    const meta = await readRecord<ReplicaMeta>(db, META_STORE, META_IDENTITY_KEY);
    if (session.token !== token) {
      db.close();
      return;
    }
    if (!metaMatches(meta, identity.generation)) {
      // An offline hint can only read an existing matching cache. It must
      // never erase or stamp a database on behalf of an unavailable host.
      if (offline) { db.close(); return; }
      // Generation re-mint or a schema bump. Never migrated: the rows
      // describe a history this build cannot vouch for.
      await clearStores(db);
      await writeRecord(db, META_STORE, META_IDENTITY_KEY, {
        generation: identity.generation,
        schemaVersion: REPLICA_SCHEMA_VERSION,
      } satisfies ReplicaMeta);
      if (session.token !== token) {
        db.close();
        return;
      }
      session.db = db;
      session.index = [];
      return;
    }
    const stored = await readRecord<unknown>(db, META_STORE, META_INDEX_KEY);
    const keys = await readThreadKeys(db);
    if (session.token !== token) {
      db.close();
      return;
    }
    const known = new Set(keys);
    const index = readIndexEntries(stored).filter((entry) => known.has(entry.threadId));
    // Envelopes with no accounting row are unbounded storage: they can
    // never be swept because nothing knows their size. Drop them — as
    // ONE transaction, because this sits in front of the first replica
    // read of the session.
    const accounted = new Set(index.map((entry) => entry.threadId));
    const orphans = keys.filter((key) => !accounted.has(key));
    if (orphans.length > 0) {
      await deleteEnvelopes(db, orphans);
      if (session.token !== token) {
        db.close();
        return;
      }
    }
    session.db = db;
    session.index = index;
    session.indexDirty = false;
  })().then(
    () => {
      noteSuccess();
      if (!offline) scheduleUnclaimedSweep(token);
    },
    (err: unknown) => {
      if (session.token === token) closeSession(session);
      noteFailure('open', err);
    },
  );
  session.ready = ready;
  return ready;
}

/** What a purge did. Every field is a distinct outcome, not a detail. */
export interface ReplicaPurgeResult {
  /** Databases dropped. */
  deleted: readonly string[];
  /** Databases that were targeted and did not go (blocked, or wedged). */
  failed: readonly string[];
  /**
   * False when this engine cannot list the origin's databases, so only
   * the database this page had open could be considered (idb.ts
   * `listDatabaseNames`).
   */
  enumerated: boolean;
  /** True when an identity change cut the purge short. */
  cancelled: boolean;
}

/** One deletion failure: loud, but not evidence the read path is wedged. */
function notePurgeFailure(name: string, err: unknown): void {
  const detail = err instanceof Error ? `${err.name}: ${err.message}` : String(err);
  console.error(`replica: deleting ${name} failed — ${detail}`);
  reportFrontendDiagnostic(`replica: deleting ${name} failed`, detail);
}

/**
 * Delete `targets`, re-checking `token` before each one so an identity
 * change arriving mid-purge cancels the rest instead of deleting the
 * database that identity just opened. The session is already detached
 * from anything in this list — its caller does that before it decides
 * what the list is — so no target here can be an open database.
 */
async function deleteDatabases(
  targets: readonly string[],
  token: number,
): Promise<{ deleted: string[]; failed: string[]; cancelled: boolean }> {
  const deleted: string[] = [];
  const failed: string[] = [];
  for (const name of targets) {
    if (sessionOf(token) === null) return { deleted, failed, cancelled: true };
    try {
      await deleteDatabase(name);
      deleted.push(name);
    } catch (err) {
      failed.push(name);
      notePurgeFailure(name, err);
    }
  }
  return { deleted, failed, cancelled: false };
}

/**
 * Delete every replica database on this origin that `liveBackendIds` does
 * not claim.
 *
 * **This is the purge primitive sign-out and device revocation call**
 * (docs/specs/remote-access.md §9: the replica is "purged on sign-out and
 * device revocation"). Pass the backends that REMAIN attached — an empty
 * set for a full sign-out, which drops the current backend's database
 * too. Boot passes the attached set, which is what stops a backend id
 * that moved from leaving a database nothing will ever open again: it
 * sits outside every per-database cap, so nothing else can ever reclaim
 * it.
 *
 * Runs even when the replica has disabled itself after repeated failures.
 * The latch protects the READ path from a wedged engine; a purge that
 * skipped a disabled session would leave exactly the data a sign-out was
 * asked to remove.
 *
 * A purge that took the open database leaves the replica bound to no
 * backend, which is what a sign-out wants. Identity events only fire on
 * CHANGE, so a caller that stays attached to the same backend afterwards
 * (revoking one of several, purging then continuing) re-arms with
 * `initReplica`; nothing else will.
 *
 * Where `indexedDB.databases()` is missing (Firefox before 126) the
 * origin cannot be enumerated: only the database this page has open can
 * be named, so that one is still purged when the live set does not claim
 * it, and older orphans wait for an engine that can list them. The result
 * says which case ran.
 */
export async function purgeReplicaDatabases(
  liveBackendIds: ReadonlySet<string>,
  token: number = replicaToken(),
): Promise<ReplicaPurgeResult> {
  if (!indexedDbAvailable()) {
    return { deleted: [], failed: [], enumerated: false, cancelled: false };
  }
  // The open database is the one target nameable without enumerating, and
  // it is decided FIRST, before any await: an open still in flight would
  // otherwise re-create it a moment after a listing failed to see it, and
  // the purge would report success over a database that came back.
  // Detaching here also means nothing below can be looking at a database
  // it is about to delete.
  const openNames = openDatabaseNames();
  const targets = openNames.length === 0
    ? []
    : unclaimedReplicaDatabases(openNames, liveBackendIds);
  let live = token;
  if (targets.length > 0) {
    const requester = sessionOf(live);
    if (requester === null) {
      return { deleted: [], failed: [], enumerated: false, cancelled: true };
    }
    // Detach EVERY session whose database is about to go — an open
    // connection blocks the deletion, and a live token would let an
    // in-flight commit re-create what was deleted.
    for (const held of sessions.values()) {
      const backendId = held.identity.backendId;
      if (backendId === '' || !targets.includes(replicaDatabaseName(backendId))) continue;
      detachSession(held);
    }
    live = requester.token;
  }
  const names = await listDatabaseNames();
  if (names !== null) {
    for (const name of unclaimedReplicaDatabases(names, liveBackendIds)) {
      if (!targets.includes(name)) targets.push(name);
    }
  }
  return { ...(await deleteDatabases(targets, live)), enumerated: names !== null };
}

/**
 * The in-flight sweep, so one cannot overlap the next. Not a latch: an
 * identity change after a sweep finished schedules another, because the
 * backend that just went is exactly the one with a database to reap.
 */
let sweepInFlight: Promise<void> | null = null;

/**
 * Reap replica databases no attached backend claims, after the session
 * is usable. Scheduled rather than awaited: this is storage hygiene over
 * the whole origin, and the cold-open read that `initReplica` gates must
 * not wait behind it.
 */
function scheduleUnclaimedSweep(token: number): void {
  if (sweepInFlight) return;
  if (sessionOf(token) === null) return;
  const live = attachedBackendIds();
  // Nothing nameable is live. Sweeping on an empty set would read
  // "delete everything", which is a sign-out's instruction, not an
  // unidentified backend's.
  if (live.size === 0) return;
  sweepInFlight = purgeReplicaDatabases(live, token)
    .then(
      () => undefined,
      (err: unknown) => {
        noteFailure('purge', err);
      },
    )
    .finally(() => {
      sweepInFlight = null;
    });
}

/**
 * Resolve the live database for `token`, waiting out an in-flight open.
 * Null whenever the replica is disabled, unopened, or the caller's token
 * has been superseded by an identity change.
 */
async function activeDb(token: number): Promise<IDBDatabase | null> {
  if (disabled) return null;
  const session = sessionOf(token);
  if (session === null) return null;
  const ready = session.ready;
  if (ready) await ready;
  if (disabled || sessionOf(token) === null) return null;
  return session.db;
}

/**
 * The accounting mirror, re-read from the database first if a commit
 * left it in doubt. Null when the caller's token has been superseded
 * mid-read. Costs nothing on the common path — the mirror is only dirty
 * after a rejected commit.
 */
async function syncedIndex(
  db: IDBDatabase,
  token: number,
): Promise<readonly ReplicaIndexEntry[] | null> {
  const session = sessionOf(token);
  if (session === null) return null;
  if (!session.indexDirty) return session.index;
  const stored = await readRecord<unknown>(db, META_STORE, META_INDEX_KEY);
  if (sessionOf(token) === null) return null;
  session.index = readIndexEntries(stored);
  session.indexDirty = false;
  return session.index;
}

/** Adopt the rows a commit merged, replacing this page's mirror. */
function adoptMergedIndex(merged: ReplicaIndexEntry[], token: number): void {
  const session = sessionOf(token);
  if (session === null) return;
  session.index = merged;
  session.indexDirty = false;
}

/**
 * The token a caller must hand back to have its result honoured.
 *
 * Defaults to the page's own backend, which is what every existing call
 * site means. A surface reading another backend's replica passes that
 * backend's registry id; the token it gets back carries the session, so
 * nothing below this line takes a backend argument.
 */
export function replicaToken(backend: BackendKey = HOME_BACKEND): number {
  const session = sessionFor(backend);
  if (!session.blocked && !session.identity.backendId) {
    const cached = rememberedIdentity(backend);
    if (cached) void initReplica(cached, backend, true);
  }
  return session.token;
}

/**
 * Read one thread's persisted window. Null on a miss, on any validation
 * failure, and whenever the replica is unavailable — a caller cannot
 * distinguish those, and must not: all three mean "paint nothing, fetch".
 */
export async function getReplicaWindow(
  threadId: string,
  token: number = replicaToken(threadBackend(threadId) ?? HOME_BACKEND),
): Promise<ReplicaBody | null> {
  try {
    const db = await activeDb(token);
    if (!db) return null;
    const raw = await readRecord<unknown>(db, THREADS_STORE, threadId);
    if (sessionOf(token) === null) return null;
    if (raw === undefined) return null;
    const body = readEnvelope(raw);
    noteSuccess();
    // A HIT is evidence of ownership: the record was written under this
    // backend's identity into a database named for it, so the thread lives
    // there. That is the cold-open leg of the entity index — the pane opens
    // before any list has answered, and without this the first RPC about a
    // thread painted from the replica would route home.
    noteThread(threadId, sessionOf(token)?.backend ?? HOME_BACKEND);
    if (!body) {
      // Stored by an older build. Drop rather than repair.
      void removeReplicaWindow(threadId, token);
      return null;
    }
    return body;
  } catch (err) {
    noteFailure('read', err);
    return null;
  }
}

/**
 * Persist one thread's window under an attested stamp. Oversized
 * windows are skipped (and any previous envelope for the thread dropped,
 * so the stored copy never outlives the window it described).
 */
export async function putReplicaWindow(
  threadId: string,
  body: ReplicaBody,
  token: number = replicaToken(threadBackend(threadId) ?? HOME_BACKEND),
): Promise<void> {
  if (sessionOf(token)?.offline) return;
  try {
    const db = await activeDb(token);
    if (!db) return;
    const normalized = normalizeBody(body);
    const chars = measureBodyWithinCaps(normalized);
    if (chars === null) {
      await removeReplicaWindow(threadId, token);
      return;
    }
    const entry: ReplicaIndexEntry = {
      threadId,
      savedAt: normalized.savedAt,
      chars,
    };
    const merged = await commitEnvelope(db, threadId, wrapEnvelope(normalized), (stored) =>
      planWrite(readIndexEntries(stored), entry),
    );
    adoptMergedIndex(merged, token);
    noteSuccess();
  } catch (err) {
    const session = sessionOf(token);
    if (session !== null) session.indexDirty = true;
    noteFailure('write', err);
  }
}

/** Drop one thread's window — deletion, revert, `gone`, schema drift. */
export async function removeReplicaWindow(
  threadId: string,
  token: number = replicaToken(threadBackend(threadId) ?? HOME_BACKEND),
): Promise<void> {
  try {
    const db = await activeDb(token);
    if (!db) return;
    const index = await syncedIndex(db, token);
    if (!index) return;
    // Nothing accounted for this thread means nothing to delete, and a
    // transaction that rewrites an unchanged record is not free: the
    // inactive-thread drop in eventsItemStream fires for every unmounted
    // streaming thread at flush rate, and a background or workflow
    // thread the replica has never held is the COMMON case. Repeat calls
    // for the same absent thread stay O(index) with no IndexedDB work.
    if (!index.some((entry) => entry.threadId === threadId)) return;
    const merged = await commitRemoval(db, threadId, (stored) =>
      planRemoval(readIndexEntries(stored), threadId),
    );
    adoptMergedIndex(merged, token);
    noteSuccess();
  } catch (err) {
    const session = sessionOf(token);
    if (session !== null) session.indexDirty = true;
    noteFailure('remove', err);
  }
}

/** A failed stamp read disables caching, never a live computer read. */
export function replicaCatalogStamp(backend: BackendKey, kind: CatalogKind): string | null {
  if (disabled) return null;
  try { return currentCatalogStamp(backend, kind); }
  catch (error) { noteFailure('read catalog stamp', error); return null; }
}

/**
 * A read of `backend`'s `kind` that began under `stamp` committed its rows:
 * this window writes that catalog under `stamp` from now on, unless an
 * invalidation replaced it since, which leaves the stamp this window holds.
 */
export function adoptReplicaCatalogStamp(backend: BackendKey, kind: CatalogKind, stamp: string | null): void {
  if (!stamp) return;
  try { if (currentCatalogStamp(backend, kind) === stamp) observeCatalogStamp(backend, kind, stamp); }
  catch (error) { noteFailure('read catalog stamp', error); }
}

/** Synchronous fence before an asynchronous metadata rewrite. */
export function invalidateReplicaCatalog(backend: BackendKey, kind: CatalogKind): void {
  try { invalidateCatalogStamp(backend, kind); }
  catch (error) { noteFailure('invalidate catalog', error); disabled = true; }
}

const CATALOG_KINDS: readonly CatalogKind[] = ['projects', 'threads', 'groups'];

/**
 * What the replica keeps of one computer's catalogs: each catalog's rows, or
 * null where its record is absent or unreadable, and whether the set is a
 * kept tree. Three records of the right generation under the current stamps,
 * read in one transaction, are a kept tree. Every write is all three in one
 * transaction (putReplicaTree), so a tree is three catalogs one window held
 * together; a set with a record missing, fenced by a newer stamp or invalid
 * is partial. Three records an older build wrote are a tree like any other.
 */
export interface KeptTree {
  readonly rows: { readonly [K in CatalogKind]: CatalogRows[K][] | null };
  readonly tree: boolean;
}

/**
 * Read `backend`'s three catalog records in one transaction. Each readable
 * record's stamp becomes the one this window holds. Null when no record can
 * be read. Sidebar caches use exactly the same connection and cancellation
 * token as history.
 */
export async function getReplicaTree(backend: BackendKey): Promise<KeptTree | null> {
  const token = replicaToken(backend);
  const stamps = CATALOG_KINDS.map((kind) => replicaCatalogStamp(backend, kind));
  if (stamps.some((stamp) => stamp === null)) return null;
  try {
    const db = await activeDb(token);
    if (!db) return null;
    const raw = await readRecords(db, META_STORE, CATALOG_KINDS.map(catalogKey));
    const session = sessionOf(token);
    if (!session) return null;
    const read = CATALOG_KINDS.map((kind, index) => {
      const stamp = stamps[index]!;
      if (currentCatalogStamp(backend, kind) !== stamp) return null;
      return readCatalogRecord(raw[index], session.identity.generation, kind, stamp);
    });
    noteSuccess();
    if (read.every((rows) => rows === null)) return null;
    CATALOG_KINDS.forEach((kind, index) => { if (read[index] !== null) observeCatalogStamp(backend, kind, stamps[index]!); });
    const [projects, threads, groups] = read as [
      CatalogRows['projects'][] | null, CatalogRows['threads'][] | null, CatalogRows['groups'][] | null,
    ];
    return { rows: { projects, threads, groups }, tree: read.every((rows) => rows !== null) };
  } catch (error) { noteFailure('read catalog tree', error); return null; }
}

/**
 * How a catalog tree write ended:
 *   - `written`: the three records landed;
 *   - `failed`: IndexedDB failed it, and nothing landed;
 *   - `stale-stamp`: a stamp it carries is not the current one, because this
 *     window never held one or an invalidation replaced it; nothing landed;
 *   - `gone`: no live session for the token, or one that may not write.
 */
export type CatalogWriteOutcome = 'written' | 'failed' | 'stale-stamp' | 'gone';

/** One catalog of a tree as it is written, under the stamp its rows were read with. */
export interface TreeCatalog<K extends CatalogKind> {
  readonly rows: readonly CatalogRows[K][];
  readonly stamp: string | null;
  readonly cache?: CatalogRowCache;
  readonly syncMeta?: ThreadsCatalogSyncMeta | null;
}

/** Write `backend`'s three catalog records in one transaction. */
export async function putReplicaTree(
  backend: BackendKey, catalogs: { readonly [K in CatalogKind]: TreeCatalog<K> }, token: number,
): Promise<CatalogWriteOutcome> {
  try {
    const db = await activeDb(token);
    const session = sessionOf(token);
    if (!db || !session || session.offline) return 'gone';
    const entries: [string, unknown][] = [];
    for (const kind of CATALOG_KINDS) {
      const { rows, stamp, cache, syncMeta } = catalogs[kind] as TreeCatalog<typeof kind>;
      if (!stamp || currentCatalogStamp(backend, kind) !== stamp) return 'stale-stamp';
      entries.push([catalogKey(kind), makeCatalogRecord(session.identity.generation, kind, rows, stamp, cache, syncMeta)]);
    }
    await writeRecords(db, META_STORE, entries);
    noteSuccess();
    return 'written';
  } catch (error) {
    noteFailure('write catalog tree', error);
    return 'failed';
  }
}

/**
 * Report synchronously whether `backend` has a known identity or remembered
 * identity with IndexedDB available so callers can avoid awaiting IDB when no
 * durable threads-sync cache can exist yet.
 */
export function hasReplicaThreadsSyncCandidate(backend: BackendKey): boolean {
  if (disabled || !indexedDbAvailable()) return false;
  const held = sessions.get(backend);
  if (held?.blocked) return false;
  return Boolean(held?.identity.backendId || rememberedIdentity(backend)?.backendId);
}

/**
 * Read the last committed server thread catalog snapshot and its digest from
 * the single `catalog:threads` record for `backend`. Used as the conditional
 * validator for `SyncThreadsCatalog` without duplicating rows in IDB.
 */
export async function getReplicaThreadsSync(
  backend: BackendKey,
): Promise<{ generation: string; rowDigests: Record<string, string>; rows: Thread[] } | null> {
  const token = replicaToken(backend);
  try {
    const db = await activeDb(token);
    if (!db) return null;
    const raw = await readRecord(db, META_STORE, catalogKey('threads'));
    const session = sessionOf(token);
    if (!session) return null;
    const parsed = readThreadsSyncFromCatalogRecord(raw, session.identity.generation);
    noteSuccess();
    return parsed ? { ...parsed, generation: session.identity.generation } : null;
  } catch (error) {
    noteFailure('read threads sync cache', error);
    return null;
  }
}

/**
 * Bind the replica to the transport's backend identity. Runs at module
 * init: every identity a manifest reports (first connect and every
 * reconnect refetch) re-points the database, and a generation change
 * clears it before any read can serve a row from the previous one.
 */
onBackendIdentity((identity, backend, change) => {
  // A presentation event cannot invalidate in-flight history writes or turn
  // an offline cache into a live attestation. Bootstrap retains its own path.
  if (change === 'name') return;
  void initReplica(identity, backend);
});

/**
 * The replica's half of a sign-out, a detach and a refused credential
 * (`transport/clientPurge.ts` owns the three moments).
 *
 * Sign-out passes `null` and takes every database on the origin, which is
 * the empty live set `purgeReplicaDatabases` already documents. A single
 * backend is expressed the same way: keep every OTHER attached backend's
 * database and let the sweep drop the one that is going. Naming the
 * survivors rather than the target is what keeps one code path for both,
 * and it is the safer direction too, since the sweep's own guard against
 * an unidentified backend still applies.
 */
function purgeForScope(scope: PurgeScope): Promise<unknown> {
  if (scope === null) return purgeReplicaDatabases(new Set());
  const survivors = new Set<string>();
  for (const entry of attachedBackends()) {
    if (entry.id !== scope && !sessions.get(entry.id)?.blocked && entry.backendId) survivors.add(entry.backendId);
  }
  for (const [backend, held] of sessions) {
    if (backend === scope) continue;
    if (held.identity.backendId !== '') survivors.add(held.identity.backendId);
  }
  const goingId = sessions.get(scope)?.identity.backendId || rememberedIdentity(scope)?.backendId || '';
  sessionFor(scope).blocked = true;
  // Nothing nameable is going, and an empty survivor set would then read
  // as "drop everything". That is sign-out's instruction, not this one.
  if (goingId === '' || survivors.has(goingId)) return Promise.resolve(null);
  return purgeReplicaDatabases(survivors);
}

// `void` on the promise, not because nothing awaits it (`purgeClientState`
// contains a rejection either way) but because the step's contract is
// `void | Promise<void>` and this one answers a value nobody reads.
onPurgeClientState(async (scope) => {
  const purge = purgeForScope(scope);
  if (scope === null) {
    for (const entry of attachedBackends()) forgetRememberedIdentity(entry.id);
  } else forgetRememberedIdentity(scope);
  await purge;
});

/** Test-only: forget every session and re-enable after a failure latch. */
export function __resetReplicaForTest(): void {
  for (const held of sessions.values()) {
    closeSession(held);
    retoken(held);
    held.identity = UNKNOWN_BACKEND_IDENTITY;
    held.blocked = false;
    held.offline = false;
  }
  for (const [backend, held] of sessions) {
    if (backend === HOME_BACKEND) continue;
    sessions.delete(backend);
    sessionByToken.delete(held.token);
  }
  disabled = false;
  consecutiveFailures = 0;
}

/** Test-only: the in-flight unclaimed-database sweep, when one is running. */
export function __replicaSweepForTest(): Promise<void> | null {
  return sweepInFlight;
}

/** Test-only: is a database open and the session un-latched? */
export function __replicaEnabledForTest(backend: BackendKey = HOME_BACKEND): boolean {
  return !disabled && sessionFor(backend).db !== null;
}

/** Test-only: current accounting rows. */
export function __replicaIndexForTest(
  backend: BackendKey = HOME_BACKEND,
): readonly ReplicaIndexEntry[] {
  return sessionFor(backend).index;
}
