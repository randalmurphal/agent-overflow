import { DisconnectedError, type TransportStatus } from '../transport/wsClient';
import { COMPUTER_READ_DEADLINE_MS } from '../pageTiming';
import { beginCatalogRead, type CatalogRead } from './computerCatalogReads';
// A failed list read is not an empty computer. Read each computer's share
// independently and retain only that computer's cached rows on failure.
import { attachedBackends, withBackendTarget, type BackendEntry } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { adoptReplicaCatalogStamp, replicaCatalogStamp } from '../replica/session';
import type { CatalogKind, CatalogRows } from '../replica/catalog';
import { getBackendIdentity, type BackendIdentity } from '../transport/backendIdentity';
import { readBeforeDeadline, ReadDeadlineError } from '../utils/readBeforeDeadline';
import {
  beginCatalogAttempt, catalogProvenance, settleCatalogRead, type CatalogProvenance, type HeldProvenance,
} from './catalogLoad.svelte';

export interface ComputerCatalog<T> {
  /** Where the rows the store holds of `backend` came from (./catalogLoad.svelte.ts). */
  provenance(backend: BackendKey): CatalogProvenance;
  begin(backend: BackendKey): CatalogRead<T>;
  /**
   * One computer's answer committed: a tree written with it uses the stamp
   * its read began with, unless an invalidation replaced that stamp since.
   * The answer itself is never written alone (./computerCatalogWriter.ts).
   */
  answered(backend: BackendKey): void;
  /**
   * One computer's current read failed with `error`; `kept` is the
   * provenance of the replica rows that stand in for the answer, or null,
   * and `changed` whether its journal replayed changes over them. An answer,
   * on time or late, is settled by the read's commit (settleCatalogAnswers).
   */
  settle(backend: BackendKey, error: unknown, kept: HeldProvenance | null, changed: boolean): void;
}

/** A computer's kept rows of one catalog, standing in for a failed read, and where they came from. */
export interface KeptRows<T> {
  readonly rows: T[];
  readonly provenance: HeldProvenance;
}

// The startup read budget lives in pageTiming.ts, which the end-to-end
// suite reads too.
export { COMPUTER_READ_DEADLINE_MS };

/** How one catalog is read from each computer and committed. */
export interface CatalogPart<T> {
  read: () => PromiseLike<T[] | null>;
  note: (row: T, backend: BackendKey) => void;
  commit: (result: ComputerRows<T>) => void;
  /** The catalog whose replica, load state and journal this read keeps. */
  catalog?: ComputerCatalog<T>;
  /** Whether a row of `backend`'s answer belongs in the committed rows. */
  admit?: (row: T, backend: BackendKey) => boolean;
}

export interface ComputerRowsOptions<T> {
  catalog?: ComputerCatalog<T>;
  admit?: (row: T, backend: BackendKey) => boolean;
  /** Read this computer alone; every other computer's rows are retained. */
  only?: BackendKey;
  /** Bound on each computer's answer, or null to wait for the RPC itself. */
  deadlineMs?: number | null;
}

export interface CatalogReadGuard<T> {
  filter(rows: T[]): T[];
  release(): void;
}

export function computerCatalog<K extends CatalogKind>(
  kind: K,
  captureGuard?: (backend: BackendKey) => CatalogReadGuard<CatalogRows[K]>,
): ComputerCatalog<CatalogRows[K]> {
  const stamps = new Map<BackendKey, string | null>();
  return {
    provenance: (backend) => catalogProvenance(backend, kind),
    begin(backend) {
      // The stamp fences only the replica write: a structural invalidation
      // since the read began keeps this answer out of IndexedDB. The answer
      // itself still commits, with the invalidating mutation replayed.
      stamps.set(backend, replicaCatalogStamp(backend, kind));
      const guard = captureGuard?.(backend);
      const endAttempt = beginCatalogAttempt(kind, backend);
      // The read is one attempt of its catalog, whatever started it: the
      // attempt begins first and ends when the read is released, ended or
      // superseded (./computerCatalogReads.ts). Releasing the guard here covers
      // both normal `end()` and superseding reads with no leak.
      const read = beginCatalogRead<CatalogRows[K]>(backend, kind, () => {
        guard?.release();
        endAttempt();
      });
      if (!guard) return read;
      return {
        current: read.current,
        changes: read.changes,
        replay: (rows) => guard.filter(read.replay(rows)),
        end: read.end,
      };
    },
    answered: (backend) => adoptReplicaCatalogStamp(backend, kind, stamps.get(backend) ?? null),
    settle: (backend, error, kept, changed) => settleCatalogRead(kind, backend, { answered: false, error, kept, changed }),
  };
}

// A read with no catalog behind it records nothing and is never superseded.
const UNTRACKED_READ: CatalogRead<never> = { current: () => true, replay: (rows) => rows, changes: () => 0, end: () => {} };

export interface ComputerRows<T> {
  rows: T[];
  answered: ReadonlySet<BackendKey>;
  /**
   * The computers whose rows `rows` replaces: those that answered and those
   * whose replica rows stand in. Every other attached computer keeps the
   * rows the store holds.
   */
  replaced: ReadonlySet<BackendKey>;
  attached: ReadonlySet<BackendKey>;
}

/** One computer's read of one catalog, begun. */
export interface ComputerShare<T> {
  readonly target: BackendEntry;
  readonly pending: CatalogRead<T>;
  /**
   * Whether this read may still commit: the newest read of that computer's
   * catalog, the computer still attached, its history unchanged.
   */
  current(): boolean;
}

/** One computer's share once it answered, failed or passed the deadline. */
export interface ShareResult<T> {
  share: ComputerShare<T>;
  rows: T[];
  answered: boolean;
  error: unknown;
  identity: BackendIdentity;
  /** Past the deadline: its late answer or late failure ends the journal. */
  late: boolean;
  /** Whether rows stand in for a failed read: the store's, or the replica's in `rows`. */
  cached: boolean;
  /**
   * The provenance of the replica rows in `rows`, or null when none were
   * read. Replica rows replace the computer's rows in the store, with the
   * read's journal replayed over them as over an answer.
   */
  kept: HeldProvenance | null;
}

/** Where a share past its deadline delivers its late answer or late failure. */
export interface LateShare<T> {
  onLate(result: ShareResult<T>): void;
}

/** What committing one catalog's results did. */
export interface CommitOutcome {
  /** Results that were still current. */
  current: number;
  /** Whether rows (answered or cached) were committed. */
  committed: boolean;
  error: unknown;
}

function sameIdentity(a: BackendIdentity, b: BackendIdentity): boolean {
  return a.backendId === b.backendId && a.generation === b.generation;
}

/**
 * Begin `target`'s read of `part`'s catalog: supersede the read before it
 * and start recording local mutations. Synchronous, so a caller can begin
 * several catalogs of one computer as one step.
 */
export function beginShare<T>(part: CatalogPart<T>, target: BackendEntry): ComputerShare<T> {
  const identity = getBackendIdentity(target.id);
  const pending: CatalogRead<T> = part.catalog?.begin(target.id) ?? UNTRACKED_READ;
  return {
    target,
    pending,
    current: () => pending.current() && attachedBackends().includes(target)
      && (!identity.backendId || sameIdentity(identity, getBackendIdentity(target.id))),
  };
}

/**
 * Whether a list read can go to a computer in this status: its socket is
 * open, or its first dial is still in flight (the read rides that dial,
 * under its deadline). Any other status is offline to a read; once the
 * first attempt has failed the reconnect ladder owns retries, and the
 * computer's first hello refreshes every list (computerHydration).
 */
export function catalogReadServable(status: TransportStatus): boolean {
  return status === 'connected' || status === 'disconnected';
}

/**
 * Read one computer's rows. Resolves on time with the answer, the failure,
 * or a late result once `deadlineMs` passed; the late answer or late
 * failure then goes to `late`. A failure with no rows of a known source in
 * the store takes the rows `kept` resolves, if any.
 */
export async function readShare<T>(
  part: CatalogPart<T>, share: ComputerShare<T>, deadlineMs: number | null, late: LateShare<T>,
  kept: () => Promise<KeptRows<T> | null> = async () => null,
): Promise<ShareResult<T>> {
  const { target } = share;
  const startIdentity = getBackendIdentity(target.id);
  const lateResult = (fields: Pick<ShareResult<T>, 'rows' | 'answered' | 'error'>): ShareResult<T> => (
    { share, ...fields, identity: getBackendIdentity(target.id), late: false, cached: false, kept: null });
  let error: unknown;
  try {
    // Every saved computer gets its first dial, independently and under
    // the same deadline, and a phone need not have a legacy HOME slot at
    // all. Issuing the read to a computer that is otherwise not servable
    // would fire one dial per list per refresh at a computer that is off.
    if (!catalogReadServable(target.status.status)) throw new DisconnectedError('Computer is offline.', { backend: target.id, reason: 'offline' });
    const request = withBackendTarget(target.id, part.read);
    const rows = (deadlineMs === null ? await request : await readBeforeDeadline(
      request, deadlineMs,
      (answer) => late.onLate(lateResult({ rows: answer ?? [], answered: true, error: undefined })),
      (failure) => late.onLate(lateResult({ rows: [], answered: false, error: failure })),
    )) ?? [];
    const identity = getBackendIdentity(target.id);
    if (startIdentity.backendId && !sameIdentity(startIdentity, identity)) throw new Error('Computer history changed during the read.');
    return { share, rows, answered: true, error: undefined, identity, late: false, cached: false, kept: null };
  } catch (reason) {
    error = reason;
  }
  // A read past its deadline keeps recording: its late answer or late
  // failure ends it, not this call.
  const isLate = error instanceof ReadDeadlineError;
  const identity = getBackendIdentity(target.id);
  // Rows of a known source in the store stand in as they are; with none,
  // the replica's kept rows do.
  const held = part.catalog !== undefined && part.catalog.provenance(target.id).kind !== 'none';
  const standIn = part.catalog && !held ? await kept() : null;
  return {
    share, rows: standIn?.rows ?? [], answered: false, error, identity, late: isLate,
    cached: held || standIn !== null, kept: standIn?.provenance ?? null,
  };
}

/**
 * Commit one catalog's results in one synchronous block: replay each
 * answer's journal, settle each failure, write the replicas, note every
 * row's owner before admission, call `commit` once with the rows of every
 * computer that answered or kept rows, then end the journals. A result past
 * its deadline settles as one but keeps recording.
 */
export function commitShares<T>(part: CatalogPart<T>, results: readonly ShareResult<T>[]): CommitOutcome {
  // One final membership check covers both RPC and IndexedDB awaits.
  // Superseded, detached and re-identified computers' results have no
  // authority: a newer read, the detach or the identity change's own
  // reads (a hello, or a generation change's re-read) follow them.
  const live = new Set<BackendEntry>(attachedBackends());
  const current = results.filter((result) => result.share.current()
    && sameIdentity(result.identity, getBackendIdentity(result.share.target.id)));
  // Every current computer replays now, once every computer in the block
  // has settled, so a mutation made while a slower computer was still out is
  // not lost; a superseded read was released and commits nothing. Replica
  // rows standing in replay the same way. A computer with neither keeps its
  // local rows, which already hold its mutations.
  for (const result of current) {
    if (result.answered || result.kept !== null) result.rows = result.share.pending.replay(result.rows);
  }
  try {
    return commitCurrent(part, current, live);
  } finally {
    // Released after the block settled its outcome: each release ends the
    // read's attempt, whose retry then sees what the block asked for.
    for (const result of results) if (!result.late) result.share.pending.end();
  }
}

function commitCurrent<T>(part: CatalogPart<T>, current: readonly ShareResult<T>[], live: ReadonlySet<BackendEntry>): CommitOutcome {
  const { note, commit, catalog, admit } = part;
  const answered = new Set<BackendKey>();
  const replaced = new Set<BackendKey>();
  const rows: T[] = [];
  let error: unknown;
  let hasCache = false;
  for (const result of current) {
    const backend = result.share.target.id;
    // A failure settles here. An answer settles in `commit` with its rows
    // (settleCatalogAnswers), so no render sees a catalog marked loaded
    // before its rows land.
    if (!result.answered) {
      catalog?.settle(backend, result.error, result.kept, result.kept !== null && result.share.pending.changes() > 0);
    }
    error ??= result.error;
    hasCache ||= result.cached;
    if (result.answered) {
      answered.add(backend);
      catalog?.answered(backend);
    }
    if (result.answered || result.kept !== null) replaced.add(backend);
    for (const row of result.rows) note(row, backend);
  }
  // All origins must be indexed before admission: arrival/attachment order
  // cannot decide ownership when an offline catalog predates a move.
  for (const result of current) {
    const backend = result.share.target.id;
    for (const row of result.rows) if (!admit || admit(row, backend)) rows.push(row);
  }
  const committed = current.length > 0 && (answered.size > 0 || hasCache);
  if (committed) commit({ rows, answered, replaced, attached: new Set([...live].map((entry) => entry.id)) });
  return { current: current.length, committed, error };
}

/**
 * Read every attached computer's rows and hand them to `commit`, in the same
 * synchronous block that replays the local mutations made while the read was
 * out, so no later change can land between the replay and the commit. A
 * computer that misses the deadline commits alone when it answers. Resolves
 * true once this read committed, false when a newer read superseded it, and
 * rejects when no computer answered and none has rows to keep.
 */
export async function readComputerRows<T>(
  read: () => PromiseLike<T[] | null>,
  note: (row: T, backend: BackendKey) => void,
  commit: (result: ComputerRows<T>) => void,
  options: ComputerRowsOptions<T> = {},
): Promise<boolean> {
  const part: CatalogPart<T> = { read, note, commit, catalog: options.catalog, admit: options.admit };
  const deadlineMs = options.deadlineMs === undefined ? COMPUTER_READ_DEADLINE_MS : options.deadlineMs;
  const targets = attachedBackends().filter((entry) => options.only === undefined || entry.id === options.only);
  const shares = targets.map((target) => beginShare(part, target));
  const late: LateShare<T> = { onLate: (result) => { commitShares(part, [result]); } };
  const results = await Promise.all(shares.map((share) => readShare(part, share, deadlineMs, late)));
  const outcome = commitShares(part, results);
  // Superseded reads have no authority and no failure to report. In
  // particular, boot and a connection's first hello can overlap. Keep
  // cancellation distinct from both an authoritative empty list and an
  // actual failed dial, so callers cannot mark an unknown catalog loaded.
  if (outcome.current === 0) return false;
  // An asleep saved computer is ordinary state. Its connection banner
  // owns the explanation; cached catalogs remain usable.
  // No answer and no cache is unknown, never an authoritative empty list:
  // treating it as empty would erase saved panes on a cold offline startup.
  if (!outcome.committed) throw outcome.error ?? new Error('No computer could be reached.');
  return true;
}

export function retainUnavailableComputerRows<T>(
  previous: readonly T[], result: ComputerRows<T>, owner: (row: T) => BackendKey | undefined,
): T[] {
  const retained = previous.filter((row) => {
    const backend = owner(row) ?? HOME_BACKEND;
    return result.attached.has(backend) && !result.replaced.has(backend);
  });
  return retained.length ? [...result.rows, ...retained] : result.rows;
}
