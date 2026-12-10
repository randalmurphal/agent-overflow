// Live git status, keyed by workspace.
//
// Git status is a fact about a CHECKOUT, so the workspace path is the entity
// and every consumer derives from one entry: the chat header's diff/PR
// badges, the commit/push control and its dialogs, the branch picker's
// dirty bit, and the review pane's PR reference. Two panes on one
// worktree (project-root threads default to it; "implement this plan in a
// new thread" inherits the source worktree) therefore cannot disagree about
// whether there is anything to commit — which they could, for minutes, when
// each pane held a private copy filtered by its own subscription id.
//
// The backend pumps one `git:status` stream per canonical cwd and addresses
// its events by that cwd. This module maps canonical cwd back to the local
// key(s) that asked for it, so the wire stays entity-keyed and the store
// stays keyed on what the frontend actually knows: the workspace path a
// pane is pointed at — a persisted thread's or a draft placeholder's alike.

import type { GitStatus, GitWorkspaceState, WorkspaceRef } from '../types/git';
import type { Thread } from '../types/models';
import {
  GetGitStatus,
  GitStatusSubscribe,
  GitStatusUnsubscribe,
  UpdateThreadBranch,
  type GitStatusSubscriptionResult,
} from './bindings';
import { createEntityStore, type EntityAttachment } from './entityStore.svelte';
import { isTransportClassError } from './transportStatus.svelte';
import { hasScope } from '../transport/scopes';
import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
import { wailsEventOn } from './wailsEvents';
import { errString } from '../utils/errors';
import {
  composeWorkspaceKey,
  workspaceKeyBackend,
  workspaceKeyForRef,
  workspaceKeyForThread,
  workspaceKeyPath,
  workspaceRefForThread,
} from '../utils/workspaceKey';
import { backendKeyForOrigin, withBackendTarget } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { threadRowFrameMark } from './threadRowFrames';
import { createStore } from '../utils/store.svelte';

/** What a source needs from whoever is holding the key. */
export interface GitStatusCtx {
  /**
   * The checkout this key names, as the subscribe RPC takes it. May be
   * declared as a getter, and is READ AT SOURCE TIME: one attacher holds one
   * workspace key across every thread (and placeholder) it shows, so a
   * re-source (reconnect, retry) has to run against what the pane points at
   * now, not what it happened to point at when it attached.
   *
   * Null is a pane that stopped naming a checkout under a re-source; the
   * source fails loudly rather than subscribing to nothing.
   */
  readonly workspace: WorkspaceRef | null;
}

// `${backendId} ${canonical cwd}` → the local keys subscribed through it,
// each stamped with the source RUN that installed it. One-to-many because
// two spellings of one directory (a symlinked path and its resolution)
// canonicalize to the same cwd on the backend while staying distinct thread
// rows here.
//
// Keyed by BACKEND as well as cwd, and for the reason
// `utils/workspaceKey.ts` states: canonicalization happens on the backend,
// so two machines holding the same checkout report the same cwd. Routing a
// `git:status` frame by cwd alone would paint one machine's status onto the
// other's header — silently, and only ever on a client attached to both.
//
// The owner stamp is what makes the map safe under re-sourcing. A run
// removes its alias when it is aborted (invalidate, reconnect, retry,
// release); the stamp keeps that removal from deleting an alias a later run
// installed, which would leave the key holding a subscription whose
// `git:status` pushes route nowhere — a header frozen at whatever it last
// saw, healed only by a full re-attach.
type AliasOwner = symbol;

// The entries live in `entities` below; a reset of this store drops them
// (onReset) and clears what routes and orders them.
const store = createStore();

const localKeysByCwd = store.collection(new Map<string, Map<string, AliasOwner>>());

function addAlias(cwdKey: string, key: string, owner: AliasOwner): void {
  let keys = localKeysByCwd.get(cwdKey);
  if (!keys) {
    keys = new Map<string, AliasOwner>();
    localKeysByCwd.set(cwdKey, keys);
  }
  keys.set(key, owner);
}

function removeAlias(cwdKey: string, key: string, owner: AliasOwner): void {
  const keys = localKeysByCwd.get(cwdKey);
  if (keys?.get(key) !== owner) return;
  keys.delete(key);
  if (keys.size === 0) localKeysByCwd.delete(cwdKey);
}

// Unsequenced compatibility only: the latest status applied to each held
// key, as an object no other apply ever has. `withCheckoutAnswer` reads it
// to tell whether a status landed while an unsequenced answer was in flight.
const lastApplyByKey = store.collection(new Map<string, object>());

// A `git:status` frame can overtake the subscribe reply whose alias would
// route it. While a subscribe is in flight on a backend, its sequenced frames
// are kept here, newest per `${backendId} ${cwd}`, for the reply to apply.
// They are dropped when that backend's last in-flight subscribe settles or is
// aborted; a disconnect aborts every run on the backend, so a kept frame
// never meets a restarted process.
const keptFramesByBackend = store.collection(new Map<BackendKey, Map<string, GitStatus>>());
const subscribesInFlight = store.collection(new Map<BackendKey, number>());

function seqOf(status: GitStatus | null | undefined): number {
  const seq = status?.seq;
  return typeof seq === 'number' && seq > 0 ? seq : 0;
}

/**
 * The only way a status reaches the store, ordered by the seq of the value
 * the key holds. The entity store drops that value on every transport edge
 * of the key's backend, so a restarted backend's count starts against
 * nothing; a re-source on the same connection keeps it.
 *
 * A sequenced status below the held seq writes nothing. One equal to it is
 * the held status (the same publication), so it applies with `keepValue`:
 * the held value stays and wakes no reader, while the observation still
 * clears an error and the retry curve, as after a retry whose reply nothing
 * changed since. `onApply` then sees the incoming status with the held one
 * as `prev`; they share a branch, so nothing is persisted. An unsequenced
 * status applies.
 */
function applyStatus(key: string, status: GitStatus): void {
  const seq = seqOf(status);
  if (seq === 0) {
    entities.apply(key, status);
    return;
  }
  const heldSeq = seqOf(entities.snapshot(key));
  if (seq < heldSeq) return;
  entities.apply(key, status, { keepValue: seq === heldSeq });
}

function keepFrame(backend: BackendKey, cwdKey: string, status: GitStatus): void {
  const kept = keptFramesByBackend.get(backend);
  if (kept && seqOf(status) > seqOf(kept.get(cwdKey))) kept.set(cwdKey, status);
}

/** Counts a subscribe in flight on `backend`; the returned settle runs once. */
function trackSubscribe(backend: BackendKey, signal: AbortSignal): () => void {
  subscribesInFlight.set(backend, (subscribesInFlight.get(backend) ?? 0) + 1);
  if (!keptFramesByBackend.has(backend)) keptFramesByBackend.set(backend, new Map<string, GitStatus>());
  let settled = false;
  const settle = (): void => {
    if (settled) return;
    settled = true;
    signal.removeEventListener('abort', settle);
    const remaining = (subscribesInFlight.get(backend) ?? 0) - 1;
    if (remaining > 0) {
      subscribesInFlight.set(backend, remaining);
      return;
    }
    subscribesInFlight.delete(backend);
    keptFramesByBackend.delete(backend);
  };
  signal.addEventListener('abort', settle);
  return settle;
}

const entities = createEntityStore<GitStatus, GitStatusCtx>({
  name: 'gitStatus',
  backendForKey: workspaceKeyBackend,
  source: async ({ key, getCtx, signal }) => {
    const owner: AliasOwner = Symbol(key);
    const backend = workspaceKeyBackend(key);
    const workspace = getCtx().workspace;
    if (workspace === null) {
      throw new Error(`git status: no workspace to subscribe for ${key}`);
    }
    const settle = trackSubscribe(backend, signal);
    try {
      // Pinned to the KEY's backend rather than routed from the ref: the key
      // is the entity, and the subscription id the answer carries belongs to
      // whichever connection minted it, so the two must be one machine.
      const result = (await withBackendTarget(backend, () =>
        GitStatusSubscribe(workspace),
      )) as GitStatusSubscriptionResult;
      const cwdKey = composeWorkspaceKey(backend, result.cwd);
      // Only a run that is still the live one may claim the alias or apply.
      // The alias is local routing, so it goes when the run is aborted, a
      // test reset included; the cleanup releases the subscription.
      if (!signal.aborted) {
        addAlias(cwdKey, key, owner);
        signal.addEventListener('abort', () => removeAlias(cwdKey, key, owner), { once: true });
        applyStatus(key, result.status as GitStatus);
        const kept = keptFramesByBackend.get(backend)?.get(cwdKey);
        if (kept) applyStatus(key, kept);
      }
      return async () => {
        try {
          // A subscription id is meaningful only on the connection that
          // minted it, and nothing in the id says which that was — hence the
          // pin rather than a route.
          await withBackendTarget(backend, () => GitStatusUnsubscribe(result.id));
        } catch (err) {
          // A dead wire needs no unsubscribe: the backend releases every
          // subscription a connection held when it drops. Anything else is a
          // real failure to release and must be seen.
          if (!isTransportClassError(err)) throw err;
        }
      };
    } finally {
      settle();
    }
  },
  onApply: (key, value, prev) => {
    lastApplyByKey.set(key, {});
    if (!value.isRepo || applyingSeed.current) return;
    const branch = value.branch ?? '';
    // First observation for a key always writes: the thread rows' cached
    // branch may predate anything this session saw. That costs one UPDATE
    // per attach and nothing else — the backend matches only rows whose
    // branch actually differs, so the usual "already correct" case reads
    // nothing back and returns no rows for this side to sync.
    // A branch whose last write was lost to a timeout is written again on
    // the next status, though the branch did not move.
    if (prev !== null && (prev.branch ?? '') === branch && unsavedBranch.get(key) !== branch) return;
    // The write needs threads:operate, which a git:operate session may lack;
    // without it the write could only be refused, once per branch change.
    if (!hasScope('threads:operate', workspaceKeyBackend(key))) return;
    queueBranchPersist(key, branch);
  },
  onDrop: (key) => {
    lastApplyByKey.delete(key);
    forgetUnsavedBranch(key);
  },
});
store.onReset(() => entities.resetForTest());

// ONE listener for the whole app. Events are addressed by canonical cwd;
// every local key aliased to it observes the same status. Installed lazily on
// first attach or from App.svelte onMount so importing the app graph on the
// pairing screen never triggers a premature backend connect.
const gitStatusEventOff = store.value<(() => void) | null>(() => null);

function ensureGitStatusEventListener(): void {
  if (gitStatusEventOff.current !== null) return;
  gitStatusEventOff.current = store.lifetime.add(wailsEventOn('git:status', (payload, origin) => {
    if (!payload?.cwd) return;
    // The frame names a directory; the connection it arrived on names the
    // machine. Neither is enough alone.
    const backend = backendKeyForOrigin(origin.backendId);
    const cwdKey = composeWorkspaceKey(backend, payload.cwd);
    keepFrame(backend, cwdKey, payload.status);
    const keys = localKeysByCwd.get(cwdKey);
    if (!keys) return;
    for (const key of keys.keys()) applyStatus(key, payload.status);
  }));
}

export function installGitStatusEventListener(): () => void {
  ensureGitStatusEventListener();
  return () => {
    gitStatusEventOff.current?.();
    gitStatusEventOff.current = null;
  };
}

// ---------------------------------------------------------------------------
// Pane bridge
// ---------------------------------------------------------------------------

// Reconciliation has to reach the panes, and this module must not import
// them: `panes → thread → gitStatusStore` already exists, so importing panes
// from here closes a cycle whose init order decides whether an event handler
// registers. The pane module's wiring arms the bridge at boot
// (stores/wireAppStores.ts), so there is no registration order to get right.
export interface GitStatusPaneBridge {
  /** Push a thread row an RPC started at `mark` returned into the registry
   *  and every pane on it (panes.svelte#syncThreadReply). */
  syncThreadReply(reply: Thread, mark: number): Thread;
  /** Surface a failure on the panes still looking at that workspace. Takes
   *  the WORKSPACE KEY (`utils/workspaceKey.ts`), not a bare path. */
  reportWorkspaceError(workspaceKey: string, message: string, err?: unknown): void;
}

const paneBridge = store.registryCell<GitStatusPaneBridge | null>(() => null);

/** Arms the pane bridge; the release disarms it while it is still this one. */
export function setGitStatusPaneBridge(bridge: GitStatusPaneBridge): () => void {
  paneBridge.current = bridge;
  return () => {
    if (paneBridge.current === bridge) paneBridge.current = null;
  };
}

function bridge(): GitStatusPaneBridge | null {
  if (paneBridge.current === null) {
    console.error('gitStatus: no pane bridge installed: wireAppStores arms it through the pane module\'s wiring');
  }
  return paneBridge.current;
}

// ---------------------------------------------------------------------------
// Observed-branch reconciliation
// ---------------------------------------------------------------------------

// Queued per workspace and collapsed to the latest value: a burst of branch
// flips must not become a burst of writes, and an older observation must
// never land after a newer one. Queued rather than awaited inline so
// persistence never blocks status application.
//
// The write itself is keyed on the workspace (UpdateThreadBranch), which is
// what makes it safe to issue without a thread lock: a thread that has since
// switched worktrees is no longer in this workspace and simply is not
// matched. Nothing is written optimistically, so there is no stale local
// value to repair afterwards — the returned rows are the truth.
const queuedBranchByWorkspace = store.collection(new Map<string, string>());
// The running drain's token. The reset between tests clears it (nothing
// resets this store in the app), which stops that drain at its next step, so
// it neither writes nor reports into the next test.
const branchPersistToken = store.value<object | null>(() => null);
// Branches whose write a timeout lost while the connection stayed up, by
// workspace. The connection's status does not drop for a timeout, so
// nothing else would write them again: the next status for the workspace
// does, and so does one retry after BRANCH_PERSIST_RETRY_MS.
const unsavedBranch = store.collection(new Map<string, string>());
// The pending retry of each workspace's unsaved branch.
const unsavedRetry = store.collection(new Map<string, () => void>());

/** How long after a timed-out branch write its one retry runs. */
export const BRANCH_PERSIST_RETRY_MS = 30_000;

function retryUnsavedBranch(workspaceKey: string, branch: string): void {
  unsavedRetry.get(workspaceKey)?.();
  unsavedRetry.set(workspaceKey, store.lifetime.timeout(() => {
    unsavedRetry.delete(workspaceKey);
    if (unsavedBranch.get(workspaceKey) === branch) queueBranchPersist(workspaceKey, branch);
  }, BRANCH_PERSIST_RETRY_MS));
}

// A saved branch for the workspace, whichever one, ends what is owed for an
// older one: its retry must not write the older branch over the newer.
function forgetUnsavedBranch(workspaceKey: string): void {
  unsavedBranch.delete(workspaceKey);
  unsavedRetry.get(workspaceKey)?.();
  unsavedRetry.delete(workspaceKey);
}

function queueBranchPersist(workspaceKey: string, branch: string): void {
  queuedBranchByWorkspace.set(workspaceKey, branch);
  if (branchPersistToken.current !== null) return;
  const token = {};
  branchPersistToken.current = token;
  void drainBranchPersistQueue(token);
}

async function drainBranchPersistQueue(token: object): Promise<void> {
  const current = (): boolean => branchPersistToken.current === token;
  try {
    while (queuedBranchByWorkspace.size > 0) {
      const next = queuedBranchByWorkspace.entries().next();
      if (next.done) return;
      const [workspaceKey, branch] = next.value;
      queuedBranchByWorkspace.delete(workspaceKey);
      try {
        // No rows back is the common answer, not an edge case: the backend
        // writes only rows whose branch actually moved, so a first
        // observation that agrees with the cache costs zero syncs and zero
        // reactive churn here.
        // Path-keyed, so the backend is pinned from the key. Un-pinned this
        // would write one machine's observed branch onto the rows of every
        // thread the OTHER machine holds in the identically-named
        // directory.
        const mark = threadRowFrameMark();
        const rows = (await withBackendTarget(workspaceKeyBackend(workspaceKey), () =>
          UpdateThreadBranch(workspaceKeyPath(workspaceKey), branch),
        )) as Thread[] | null;
        if (!current()) return;
        forgetUnsavedBranch(workspaceKey);
        if (rows && rows.length > 0) {
          const paneBridge = bridge();
          for (const row of rows) paneBridge?.syncThreadReply(row, mark);
        }
      } catch (err) {
        if (!current()) return;
        // A dead or stalled connection is the transport banner's to show.
        // Nobody asked for this write, and it is made again: a transport
        // edge drops the key's status, so the first status after the
        // reconnect is a first observation and queues the branch anew.
        if (isTransportClassError(err) || isPassiveConnectionFailure(err)) {
          // A timeout on a connection that stays up drops nothing, so the
          // write is kept to be made again, with one retry of its own.
          const firstLoss = unsavedBranch.get(workspaceKey) !== branch;
          unsavedBranch.set(workspaceKey, branch);
          if (firstLoss) retryUnsavedBranch(workspaceKey, branch);
          continue;
        }
        console.error('Failed to persist observed git branch:', err);
        reportBranchPersistFailure(workspaceKey, err);
      }
    }
  } finally {
    if (current()) branchPersistToken.current = null;
  }
}

// Surfaced on the panes still looking at that workspace. A pane that has
// moved on is not shown an error about a checkout it left.
function reportBranchPersistFailure(workspaceKey: string, err: unknown): void {
  bridge()?.reportWorkspaceError(workspaceKey, `Failed to update thread branch: ${errString(err)}`, err);
}

// ---------------------------------------------------------------------------
// Public surface
// ---------------------------------------------------------------------------

// The answer for a session that was not granted `git:operate`: no value,
// no error, nothing to release. Every RPC this store owns carries that
// scope (internal/transport/methods_gen.go), so sourcing would be one
// refusal per workspace per mount — and the store would then hold the
// refusal as a persistent `statusError`, which the workspace strip
// renders. A predicted absence is not a failure to report; the strip's
// no-status state is the honest rendering of "this session does not see
// git".
const NO_GIT_STATUS: EntityAttachment<GitStatus> = {
  get current() {
    return null;
  },
  get error() {
    return null;
  },
  release() {},
};

/** Refcounted attach for a workspace. Release when the consumer unmounts. */
export function attachGitStatus(key: string, ctx: GitStatusCtx): EntityAttachment<GitStatus> {
  if (!hasScope('git:operate', workspaceKeyBackend(key))) return NO_GIT_STATUS;
  assertAttachableWhileSeeding(key);
  ensureGitStatusEventListener();
  return entities.attach(key, ctx);
}

/** Read a workspace's status without attaching. Reactive. */
export function peekGitStatus(key: string | null): GitStatus | null {
  return key === null ? null : entities.peek(key);
}

/** Read a workspace's error without attaching. Reactive; null when healthy. */
export function peekGitStatusError(key: string | null): string | null {
  return key === null ? null : entities.peekError(key);
}

/**
 * One-shot refresh after a git action, so the UI catches up without waiting
 * on the ~250ms fs-watcher debounce. Routed through the store's apply
 * chokepoint, so branch reconciliation happens here too; the backend also
 * pushes the same refresh to every other client on this workspace.
 *
 * `currentKey` is re-read after the await and must still name `key`: the
 * caller can be re-pointed at another checkout mid-flight, and applying the
 * answer anyway would both paint the wrong status and persist the wrong
 * branch onto every thread still in the old workspace. The CALLER supplies
 * it, because the caller is what holds the pane this refresh is about;
 * resolving it through the pane registry made the verdict depend on UI mount
 * state and dragged this module into the pane graph.
 */
export async function refreshGitStatus(
  key: string,
  workspace: WorkspaceRef,
  currentKey: () => string | null,
): Promise<void> {
  if (!hasScope('git:operate', workspaceKeyBackend(key))) return;
  try {
    const result = (await GetGitStatus(workspace)) as GitStatus;
    if (currentKey() !== key) return;
    applyStatus(key, result);
  } catch (err) {
    if (currentKey() !== key) return;
    entities.applyError(key, err);
  }
}

/**
 * Runs a checkout mutation (GitCheckout, GitCreateBranchFrom) in `ws` and
 * applies the status it answers with to the status held for `ws`: the
 * workspace's real status right after the change, so every pane on the
 * workspace shows the new checkout and its upstream, counts and default flag
 * at once. Returns the answer.
 *
 * The backend pushes the checkout's status as well, with the open-PR lookup
 * the answer leaves pending, and the answer can be the older of the two, so
 * its seq decides. An unsequenced answer stands down when any status landed
 * during the call, since that push follows it. An answer without a status
 * (an older backend) changes nothing, and neither does one for a workspace
 * no one holds.
 */
export async function withCheckoutAnswer<T extends GitWorkspaceState | null>(
  ws: WorkspaceRef,
  mutate: () => Promise<T>,
): Promise<T> {
  const key = workspaceKeyForRef(ws);
  const before = key === null ? undefined : lastApplyByKey.get(key);
  const state = await mutate();
  const status = state?.status;
  if (!status || key === null) return state;
  // Unsequenced: `before` is undefined for a workspace that held no status
  // when the call began; one acquired since has a status newer than the answer.
  if (seqOf(status) > 0 || (before !== undefined && lastApplyByKey.get(key) === before)) {
    applyStatus(key, status);
  }
  return state;
}

/**
 * Per-consumer read view over the shared store, resolving its key on every
 * read so a thread switch or worktree move re-points it with no bookkeeping.
 * Holds no subscription — attaching is the mounting consumer's job.
 */
export interface GitStatusView {
  /** Latest observed status for the current workspace, or null. */
  readonly status: GitStatus | null;
  /** Failure message for the current workspace, or null when healthy. */
  readonly statusError: string | null;
  /** One-shot refresh used after git actions. */
  refreshNow(): Promise<void>;
}

export function createGitStatusView(getThread: () => Thread | null): GitStatusView {
  const key = (): string | null => workspaceKeyForThread(getThread());
  return {
    get status() {
      return peekGitStatus(key());
    },
    get statusError() {
      return peekGitStatusError(key());
    },
    async refreshNow() {
      const workspacePath = key();
      const workspace = workspaceRefForThread(getThread());
      if (workspacePath === null || workspace === null) return;
      await refreshGitStatus(workspacePath, workspace, key);
    },
  };
}

/** Tests: the workspaces currently held. */
export function gitStatusKeys(): string[] {
  return entities.keys();
}

/**
 * Transport-gap recovery: re-source every held workspace.
 *
 * `git:status` is edge-triggered — one frame per change to a checkout — so a
 * dropped frame leaves every consumer of that workspace stale until the user
 * happens to touch the repo again. The gap signal carries no cwd, so recovery
 * is blanket; that is the correct coarse answer rather than a shortcut,
 * because live keys are bounded by what is mounted (a handful of workspaces)
 * and re-sourcing KEEPS each key's last status, so no badge blinks on the way
 * to the fresh one.
 */
export function resyncGitStatusAfterGap(backend: BackendKey = HOME_BACKEND): void {
  for (const key of entities.keys()) if (workspaceKeyBackend(key) === backend) entities.invalidate(key);
}

// ---------------------------------------------------------------------------
// Test seams
// ---------------------------------------------------------------------------

// Component tests whose subject READS git status but never attaches (the
// attacher is ChatHeaderActions) need to put a workspace into an observed
// state with no backend behind it. Seeding suspends the store first: such a
// test has no GitStatusSubscribe to answer, and the failing source would
// paint an error over the seed. The reference is held so the entry exists at
// all; the reset after the test drops it and lifts the suspension.
const testHolds = store.collection(new Map<string, EntityAttachment<GitStatus>>());
const seedingForTest = store.value(() => false);
// Set while a test seeds a status: a seed is not a backend observation, so
// it starts no branch write.
const applyingSeed = store.value(() => false);

/**
 * A seed may be written with a bare PATH, which reads as "the workspace at
 * this path on the only backend this test has". Every seeding test holds
 * one connection — a component test has no registry to attach a second to —
 * and spelling the home prefix at each call site would be ceremony that
 * says nothing. Anything already carrying a backend is left alone, so a
 * test that DOES stage two backends still seeds them apart.
 */
function seedKey(key: string): string {
  return key.includes(' ') ? key : composeWorkspaceKey(HOME_BACKEND, key);
}

function ensureTestHold(key: string): void {
  if (!seedingForTest.current) {
    entities.suspend();
    seedingForTest.current = true;
  }
  if (!testHolds.has(key)) {
    // The store is suspended while seeding, so this reference never sources
    // and the ref is never read.
    testHolds.set(key, entities.attach(key, { workspace: null }));
  }
}

/**
 * The seam's suspension is store-wide, so a genuine attach in the same test
 * file would register a reference that silently never sources — a component
 * rendering a blank badge forever, with nothing to point at. Refuse it
 * instead, naming the seam: either seed that workspace too, or the test
 * wants a real subscribe mock and no seeding at all.
 */
function assertAttachableWhileSeeding(key: string): void {
  if (!seedingForTest.current || testHolds.has(key)) return;
  throw new Error(
    `gitStatus: __seedGitStatusForTest has suspended the store, so attaching ${key} `
      + 'would never source. Seed that workspace too, or drop the seam and mock GitStatusSubscribe.',
  );
}

export function __seedGitStatusForTest(key: string, status: GitStatus): void {
  const held = seedKey(key);
  ensureTestHold(held);
  applyingSeed.current = true;
  try {
    applyStatus(held, { ...status });
  } finally {
    applyingSeed.current = false;
  }
}

export function __seedGitStatusErrorForTest(key: string, message: string): void {
  const held = seedKey(key);
  ensureTestHold(held);
  entities.applyError(held, new Error(message));
}
