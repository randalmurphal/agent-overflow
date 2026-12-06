// What this page's session is allowed to do — the client half of
// docs/specs/remote-access.md §5's capability model, and the TypeScript
// mirror of internal/transport/scopes.go's vocabulary.
//
// A surface asks `hasScope('threads:operate')` rather than "am I a remote
// session", so it states the capability it needs instead of a proxy for
// it. That is the whole point: the two questions answer the same today
// (the owner's screen holds everything, and a page that never paired
// holds nothing of its own), and they stop answering the same the moment
// a paired device arrives holding a named subset. A gate written against
// the proxy would then be wrong in both directions at once.
//
// THIS IS NEVER AUTHORIZATION. The backend re-checks every RPC against
// the session row (internal/transport/authorize.go), so the worst a
// wrong answer here can do is offer a control that is refused, or hide
// one that would have worked. Which is exactly why the answer is allowed
// to be conservative when the page cannot know: see the unpaired arm
// below.
//
// Sources, in precedence order:
//
//  1. A PAIRED session's granted scopes. `/auth/pair` and `/auth/token`
//     publish them (transport.TokenGrant.Scopes) and ./deviceSession.ts
//     stores them alongside the credential, so the answer is the grant
//     set the backend will actually enforce for this connection. It wins
//     over locality because a paired browser presents that session on
//     the upgrade even on loopback — the socket IS that session, so its
//     grants are what the gate compares.
//  2. The LOCAL page: the owner's own screen, which holds every
//     grantable scope (its session is the local page channel, and
//     internal/identity/local.go grants it identity.Scopes entire).
//     Stated as an explicit all-scopes answer rather than as an absent
//     check, so a surface reads the same way here as anywhere else.
//  3. Neither: a page reached over the network that has not paired. It
//     names no session of its OWN — it borrows the local page channel
//     and is bounded by the origin gate, whose partition no client can
//     enumerate — so the honest answer to "what was granted to me" is
//     nothing. Reads are unaffected: nothing asks permission before
//     reading, and this arm only ever hides controls whose RPC that page
//     cannot reach anyway.
//
// `host` is answered separately, and by PRESENCE. It is a method
// property rather than a grant — no session holds it, identity does not
// declare it, and internal/transport/authorize.go authorizes it from
// "is the caller on this machine" alone — so this module answers it the
// same way, from whether the page was served over loopback. A paired
// session on the owner's own machine therefore still opens files in an
// editor, which is what the backend would do.
//
// `session` is the other method property: the FLOOR the backend admits on
// session presence alone. Nothing here gates on it — a page that reached
// this module at all is talking to a backend that already answered the
// question — so it has no arm below and is only ever a name a refusal
// could carry.
//
// Reactivity mirrors ./runMode.ts: a `createSubscriber` notified at the
// two moments the answer can move, and never polled. Those moments are
// the bootstrap manifest resolving (every boot, and every reconnect
// refetch) and the pairing flow completing. Nothing clears the answer on
// a disconnect — the ladder is climbing back to the same backend, and a
// capability that flapped to "nothing" for the length of an outage would
// blank half the UI mid-reconnect. Same reasoning as the hello
// snapshot's survival in ./wsClient.ts.
//
// **One snapshot per ATTACHED BACKEND** (phase 7, spec §10). A grant is a
// property of the session a socket presents, and a device can hold full
// access on one machine and view-only on another, so "what may I do" has
// no app-wide answer once a second backend attaches. Every entry point
// takes an optional registry id defaulting to `HOME_BACKEND`, which is
// what keeps every existing call site — and the single-backend app —
// exactly as it was.
//
// `onHost` is the one field that is NOT per backend in the way the others
// are: it is a fact about where this PAGE runs, so it belongs to the home
// backend alone. Every remote backend's snapshot answers `onHost: false`
// and therefore refuses `host`, which is right rather than conservative —
// `internal/transport/authorize.go` authorizes that scope from "is the
// caller on this machine", and this page is not on that machine.

import { createSubscriber } from 'svelte/reactivity';
import { HOME_BACKEND, type BackendKey } from './backendKey';
import { pairedSessionScopes } from './deviceSession';
import { onPairedSessionChanged } from './pairedSessionEvents';
import { inTrackingContext } from './scopesTracking.svelte';

/**
 * Grantable capability names — the subset a session row can actually hold.
 * Mirrors `identity.Scopes` on the Go side (`session` and `host` are method
 * properties, never session grants).
 */
export type GrantableScope =
  | 'threads:read'
  | 'files:read'
  | 'threads:operate'
  | 'approvals:respond'
  | 'threads:autonomy'
  | 'terminal:operate'
  | 'preview:open'
  | 'git:operate'
  | 'attachments:write'
  | 'settings:read'
  | 'settings:write'
  | 'access:admin'
  | 'tracker:read'
  | 'tracker:operate';

/**
 * Wire capability vocabulary — grantable scopes plus the two method-property
 * names (`session` and `host`) that refusals may carry on the wire.
 */
export type WireScope = GrantableScope | 'session' | 'host';

/** Alias of `WireScope` preserved for existing callers. */
export type Scope = WireScope;

/**
 * The EXECUTE-tier capability names, mirroring
 * internal/transport/scopes.go's `scopeTiers` (every entry whose tier is
 * `TierExecute`). Restated here rather than derived, for the reason the
 * scope list itself is restated: this build has to be able to answer the
 * question without a round trip, and the two sides are pinned to each
 * other by test.
 *
 * `session` and `host` are absent on purpose — neither is a grant, so
 * neither can be in a session's set (see the module header).
 */
export const EXECUTE_SCOPES: readonly Scope[] = [
  'threads:operate',
  'approvals:respond',
  'threads:autonomy',
  'terminal:operate',
  'preview:open',
  'git:operate',
  'attachments:write',
  'settings:write',
  'access:admin',
  'tracker:operate',
] as const;

/** Every declared capability, in the spec table's order. */
export const SCOPES: readonly Scope[] = [
  'threads:read',
  'files:read',
  'threads:operate',
  'approvals:respond',
  'threads:autonomy',
  'terminal:operate',
  'preview:open',
  'git:operate',
  'attachments:write',
  'settings:read',
  'settings:write',
  'access:admin',
  'tracker:read',
  'tracker:operate',
  'session',
  'host',
] as const;

const SCOPE_SET: ReadonlySet<string> = new Set(SCOPES);
const EXECUTE_SCOPE_SET: ReadonlySet<Scope> = new Set(EXECUTE_SCOPES);

/**
 * Is this a capability name this build knows?
 *
 * A name it does not know is never treated as held: a bundle older than
 * the backend that granted it cannot reason about a capability it has no
 * gates for, and inventing one would light up a surface on a guess.
 */
export function isScope(value: unknown): value is Scope {
  return typeof value === 'string' && SCOPE_SET.has(value);
}

/** Whether `value` is a grantable session capability (excludes `host` and `session`). */
export function isGrantableScope(value: unknown): value is GrantableScope {
  return isScope(value) && value !== 'host' && value !== 'session';
}

/**
 * Discriminated snapshot of what a backend's session holds. Makes impossible
 * combinations (e.g. a paired session with `onHost: true` or `everyScope: true`,
 * or `host`/`session` inside a grant set) unrepresentable at compile time.
 */
export type ScopeSnapshot =
  | {
      source: 'local-page';
      everyScope: true;
      scopes: ReadonlySet<GrantableScope>;
      onHost: true;
    }
  | {
      source: 'paired-session';
      everyScope: false;
      scopes: ReadonlySet<GrantableScope>;
      onHost: false;
    }
  | {
      source: 'unpaired';
      everyScope: false;
      scopes: ReadonlySet<GrantableScope>;
      onHost: false;
    }
  | {
      source: 'unknown';
      everyScope: false;
      scopes: ReadonlySet<GrantableScope>;
      onHost: false;
    };

const NO_SCOPES: ReadonlySet<GrantableScope> = new Set<GrantableScope>();

// The pre-bootstrap answer. Nothing is known yet, and the page is not
// assumed to be the owner's screen: a control that appears a frame late
// is better than one that appears and then has to be taken away.
const UNRESOLVED: ScopeSnapshot = {
  source: 'unknown',
  everyScope: false,
  scopes: NO_SCOPES,
  onHost: false,
};

// One snapshot per backend. Home holds an entry from module load so a
// reader before the first manifest gets the answer it always did.
const carriedScopes = new Map<BackendKey, readonly string[]>();
const snapshots = new Map<BackendKey, ScopeSnapshot>([[HOME_BACKEND, UNRESOLVED]]);
// Locality as the manifest reported it, held apart from the snapshot
// because it is an input to two of its fields and survives a re-resolve
// that the pairing store triggers. A property of the PAGE, so there is one
// of it however many backends are attached.
let pageOnHost = false;
// Whether the bootstrap manifest has answered locality at least once. Until
// it has, the home snapshot is UNRESOLVED and every answer is a placeholder.
let pageGrantsSettled = false;
let settleWaiters: Array<() => void> = [];
let unresolvedReadReported = false;

let notifyScopesChanged: (() => void) | null = null;
const subscribeScopes = createSubscriber((update) => {
  notifyScopesChanged = update;
  return () => {
    if (notifyScopesChanged === update) notifyScopesChanged = null;
  };
});

function sameSnapshot(a: ScopeSnapshot, b: ScopeSnapshot): boolean {
  if (a.source !== b.source || a.everyScope !== b.everyScope || a.onHost !== b.onHost) return false;
  if (a.scopes.size !== b.scopes.size) return false;
  for (const scope of a.scopes) {
    if (!b.scopes.has(scope)) return false;
  }
  return true;
}

/**
 * Resolves once the bootstrap manifest has answered this page's locality;
 * immediately when it already has.
 *
 * The manifest is fetched by the WS client, which connects AFTER App mounts,
 * so any INSTALL-TIME decision keyed on `hasScope` (a detector armed in
 * `onMount`, a launch-time passive load) reads the placeholder and never
 * revisits it. Such a caller awaits this first. A reactive reader
 * (`$derived`, `$effect`, template) needs nothing: it re-runs when the
 * answer lands.
 */
export function pageGrantsResolved(): Promise<void> {
  if (pageGrantsSettled) return Promise.resolve();
  return new Promise((settle) => {
    settleWaiters.push(settle);
  });
}

/**
 * Whether `pageGrantsResolved()` has resolved. For one-shot work that must
 * not wait for the manifest itself: it skips its gated legs now and runs
 * them from `pageGrantsResolved()`.
 */
export function pageGrantsKnown(): boolean {
  return pageGrantsSettled;
}

/**
 * `pageGrantsKnown` for a reactive reader: a `$derived` re-runs when the
 * manifest answers. The same synchronous manifest step publishes the
 * attached-backend list (the native shell attaches its stored list right
 * after settling), so a reader that runs after it sees the current list.
 */
export function pageGrantsKnownTracked(): boolean {
  subscribeScopes();
  return pageGrantsSettled;
}

/**
 * The home answer read OUTSIDE a reactive context before the manifest has
 * spoken is a lie the caller will never see corrected: the merged idle
 * memory trim did exactly that at mount, answered "not on host", and
 * stayed a no-op for the life of every page (2026-09-03: zero renderer
 * trims in an hour on a build whose predecessor fired one every five
 * minutes, ~50MB of idle renderer growth). Tests get a throw so the suite
 * names the site; a running app reports once and keeps the placeholder.
 */
function readSnapshot(backendId: BackendKey, caller: string): ScopeSnapshot {
  subscribeScopes();
  if (backendId === HOME_BACKEND && !pageGrantsSettled && !inTrackingContext()) {
    const message =
      `scopes: ${caller} read before the bootstrap manifest resolved, outside a reactive `
      + 'context; the answer is a placeholder that nothing will revisit. Await '
      + 'pageGrantsResolved() first, or read from a $derived / $effect.';
    if (import.meta.env.MODE === 'test') throw new Error(message);
    if (!unresolvedReadReported) {
      unresolvedReadReported = true;
      console.error(message, new Error().stack);
    }
  }
  return snapshots.get(backendId) ?? UNRESOLVED;
}

// resolve rebuilds one backend's snapshot from the two sources and
// publishes it only when it moved. The equality check is what keeps a
// manifest refetch on every reconnect from invalidating every gated
// surface in the app for an answer that did not change.
//
// `onHost` is the home backend's alone (see the module header): a remote
// backend's session is by definition not on this machine, so its arm is
// the paired-session one or nothing.
//
// A PAIRED session is never on the host either, whatever the peer address
// says. The spec's tier table gives owner devices every scope except
// `host` (docs/specs/remote-access.md § Principal tiers), and a device that
// reaches its backend over a loopback forward — `adb reverse`, an SSH
// tunnel — is still a device: the editor it would open, the directory it
// would browse, live on a machine it is not sitting at. The server keeps
// judging presence from the peer (a loopback caller is trusted as the
// host), so this is the UI declining to offer what the device has no use
// for, not a second authorization rule.
function resolve(backend: BackendKey): void {
  const home = backend === HOME_BACKEND;
  const paired = pairedSessionScopes(backend) ?? carriedScopes.get(backend) ?? null;
  const onHost = home && pageOnHost;
  let next: ScopeSnapshot;
  if (paired !== null) {
    // Unknown names and method properties (`host`, `session`) are dropped
    // rather than carried so they can never enter a session's grant set.
    const known = new Set<GrantableScope>();
    for (const name of paired) {
      if (isGrantableScope(name)) known.add(name);
    }
    next = { source: 'paired-session', everyScope: false, scopes: known, onHost: false };
  } else if (home && !pageGrantsSettled) {
    next = UNRESOLVED;
  } else if (onHost) {
    next = { source: 'local-page', everyScope: true, scopes: NO_SCOPES, onHost: true };
  } else if (home) {
    next = { source: 'unpaired', everyScope: false, scopes: NO_SCOPES, onHost: false };
  } else {
    // An attached computer with no session of its own here and no grant
    // carried by its manifest yet: its answer has not arrived.
    next = UNRESOLVED;
  }
  const current = snapshots.get(backend) ?? UNRESOLVED;
  if (sameSnapshot(current, next)) return;
  snapshots.set(backend, next);
  notifyScopesChanged?.();
}

/**
 * Was this page's session granted `scope`?
 *
 * Reactive when read from a `$derived` or a template, so a surface
 * re-evaluates when the manifest lands and when pairing completes.
 *
 * `host` is answered from host presence rather than from the grant set,
 * because no session holds it — see the module header.
 */
// Local shell controls may omit HOME. Every grant check names its computer:
// a full-access first host must never authorize or hide another host's UI.
export function hasScope(scope: 'host', backendId?: BackendKey): boolean;
export function hasScope(scope: Scope, backendId: BackendKey): boolean;
export function hasScope(scope: Scope, backendId: BackendKey = HOME_BACKEND): boolean {
  const snapshot = readSnapshot(backendId, `hasScope(${scope})`);
  if (scope === 'host') return snapshot.onHost;
  return grantOf(snapshot, scope) === 'granted';
}

function grantOf(snapshot: ScopeSnapshot, scope: Scope): ScopeGrant {
  if (snapshot.everyScope || (isGrantableScope(scope) && snapshot.scopes.has(scope))) return 'granted';
  return snapshot.source === 'unknown' ? 'pending' : 'refused';
}

/**
 * `hasScope` with its third answer kept: `refused` only when a grant is
 * known and does not hold `scope`, `pending` while that computer's grant
 * has not arrived in this window. A gate reads `hasScope`, which answers
 * false for both. A surface that TELLS the person why a control is off
 * reads this, through `grantBlockedTitle` (./scopeRefusal.ts), so a
 * computer that has not answered is never described as having refused.
 */
export type ScopeGrant = 'granted' | 'refused' | 'pending';

/**
 * The grant on an entity's computer (./entityScopes.ts): a `ScopeGrant`,
 * or `unrouted` when routing cannot name the computer that owns the
 * entity (several computers and no owner known), which no connection to a
 * computer resolves.
 */
export type EntityScopeGrant = ScopeGrant | 'unrouted';

/**
 * Whether a control that calls a computer can act now: its grant, or
 * `offline` while that computer cannot be reached. The composer's actions
 * read this (components/composer/composerAccess.ts); `grantBlockedTitle`
 * says why a control is off for every answer but `granted`.
 */
export type ControlAccess = EntityScopeGrant | 'offline';

export function scopeGrant(scope: Exclude<Scope, 'host'>, backendId: BackendKey): ScopeGrant {
  return grantOf(readSnapshot(backendId, `scopeGrant(${scope})`), scope);
}

/**
 * The grant of an action that needs every one of `grants`, such as one
 * action applied to several selected threads: refused when any is known to
 * refuse, otherwise pending while any computer has not answered, otherwise
 * unrouted while any owner is not known.
 */
export function allOfGrants(grants: readonly EntityScopeGrant[]): EntityScopeGrant {
  for (const rank of ['refused', 'pending', 'unrouted'] as const) {
    if (grants.includes(rank)) return rank;
  }
  return 'granted';
}

/**
 * The grant of an action that any one of `grants` allows, such as a
 * control that acts on whichever computer the person then picks: granted
 * when any grants, otherwise pending while any computer has not answered,
 * otherwise unrouted while any owner is not known. No candidate at all is
 * a refusal.
 */
export function anyOfGrants(grants: readonly EntityScopeGrant[]): EntityScopeGrant {
  for (const rank of ['granted', 'pending', 'unrouted'] as const) {
    if (grants.includes(rank)) return rank;
  }
  return 'refused';
}

/**
 * The whole resolved answer, for diagnostics and for a caller that needs
 * to explain WHY rather than only whether. Reactive on the same
 * subscription `hasScope` uses.
 */
export function grantedScopes(backendId: BackendKey = HOME_BACKEND): ScopeSnapshot {
  return readSnapshot(backendId, 'grantedScopes');
}

/**
 * Is this page in VIEW-ONLY mode — a session that was granted a set, and
 * whose set contains no execute-tier capability?
 *
 * The one definition of the mode, so the ambient indicator and any
 * surface that needs the mode rather than a named capability read the
 * same answer. It is derived from the GRANT SET and never from a device
 * class: the pairing surface mints `view-only` for a phone and `full`
 * for a phone alike (docs/specs/remote-access.md §5), so "is it a
 * browser" answers a different question.
 *
 * A control still gates on the capability it needs — `hasScope('git:operate')`
 * — never on this. A view-only session is not the only reason a given
 * control is out of reach, and a mode-shaped gate would disable a
 * `git:operate` button for a session that holds it while lacking
 * something else.
 *
 * Three answers are deliberately FALSE:
 *  - the local page, which holds every scope;
 *  - a full-access paired device, which holds execute-tier names;
 *  - a page whose answer has not resolved yet, and an unpaired networked
 *    page — both hold an EMPTY set, which is "nothing was granted to me",
 *    not "I was granted a read-only slice". Answering true there would
 *    flash the indicator on every boot and would label the pairing prompt
 *    as a working read-only app.
 */
export function isViewOnly(backendId: BackendKey = HOME_BACKEND): boolean {
  const snapshot = readSnapshot(backendId, 'isViewOnly');
  if (snapshot.everyScope) return false;
  return isViewOnlyGrantSet(snapshot.scopes);
}

/**
 * Is an arbitrary grant set view-only — non-empty, and naming no
 * execute-tier capability?
 *
 * The same question `isViewOnly` asks about THIS page, asked about a set
 * that came from somewhere else: the settings pane labels each paired
 * device from the grants its session carries
 * (`AccessSession.Scopes`). One definition, because a device labelled
 * "View only" on one screen and "Full access" on another is worse than
 * either answer alone — which is also why the backend ships the grant
 * set rather than a verdict of its own.
 *
 * An EMPTY set is false, for the reason `isViewOnly` gives: "nothing was
 * granted to me" is not "I was granted a read-only slice". Unknown names
 * are ignored rather than treated as execute-tier — this build cannot
 * reason about a capability it has no gates for, and guessing would
 * label a full-access device read-only.
 */
export function isViewOnlyGrantSet(scopes: Iterable<string>): boolean {
  let named = false;
  for (const scope of scopes) {
    named = true;
    if (isScope(scope) && EXECUTE_SCOPE_SET.has(scope)) return false;
  }
  return named;
}

/**
 * Called by ./bootstrap.ts once it has validated a manifest, or native/boot.ts
 * with true: the phone shell is never a local host and may have no HOME at all.
 * `remote` is the manifest's own word for "this request did not come
 * from this machine"; its negation is host presence.
 *
 * Keeping the update at that boundary is what stops a non-boolean wire
 * value from deciding what the app offers, the same reason the harness
 * latch sits there.
 */
export function setPageGrantsFromBootstrap(remote: boolean): void {
  pageOnHost = remote !== true;
  const settling = !pageGrantsSettled;
  pageGrantsSettled = true;
  resolve(HOME_BACKEND);
  // The snapshot can resolve to what the placeholder already said.
  if (settling) notifyScopesChanged?.();
  const waiters = settleWaiters;
  settleWaiters = [];
  for (const settle of waiters) settle();
}

/**
 * Re-read the paired-session grant set.
 *
 * Two callers, both of them a moment a backend's answer comes into
 * existence rather than a poll. `wsClient.redialAfterPairing()`:
 * completing the pairing flow both stores a credential and re-dials under
 * it, and the grants that arrived with that credential are what this page
 * may now do. `backends.attachBackend()`: a newly attached backend has no
 * snapshot at all until one is resolved from the credential stored for
 * it, and a surface mounting on the unresolved answer would hide every
 * control that backend would in fact allow. Re-resolving anywhere else
 * would be polling, which the manifest refetch already makes unnecessary
 * — a session's grants are immutable for its lifetime, and a revocation
 * force-closes the socket rather than narrowing what it holds.
 */
/** Authenticated desktop proxy metadata; the carrier keeps the credential.
 * Only named grantable scopes cross. Never infer host access from the proxy.
 * Used for attached backends AND paired --connect windows on HOME_BACKEND. */
export function setCarriedSessionScopes(backend: BackendKey, value: unknown): void {
  carriedScopes.set(backend, Array.isArray(value)
    ? value.filter(isGrantableScope) : []);
  resolve(backend);
}

/** Remove carried proxy scopes when a refetch no longer advertises them. */
export function clearCarriedSessionScopes(backend: BackendKey): void {
  if (!carriedScopes.delete(backend)) return;
  resolve(backend);
}

export function forgetGrantedScopes(backend: BackendKey): void {
  if (backend === HOME_BACKEND) return;
  carriedScopes.delete(backend);
  snapshots.delete(backend);
  notifyScopesChanged?.();
}

export function refreshGrantedScopes(backendId: BackendKey = HOME_BACKEND): void {
  resolve(backendId);
}

// Keep snapshots synchronized whenever a paired session is saved, renewed, or
// cleared (in this tab or across sibling tabs) so no caller can leave stale
// grants behind after pairing or revocation.
onPairedSessionChanged((backend) => {
  if (backend === null) {
    for (const key of snapshots.keys()) resolve(key);
    return;
  }
  resolve(backend);
});

/**
 * Test-only reset back to the pre-bootstrap answer. Production code
 * never calls it.
 */
export function __resetScopesForTest(): void {
  pageOnHost = false;
  pageGrantsSettled = false;
  settleWaiters = [];
  unresolvedReadReported = false;
  carriedScopes.clear();
  snapshots.clear();
  snapshots.set(HOME_BACKEND, UNRESOLVED);
  notifyScopesChanged?.();
}
