import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { backendById, onBackendDetached, withBackendTarget } from '../transport/backends';
import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
import { isScopeRefusal } from '../transport/scopeRefusal';
import { hasScope } from '../transport/scopes';
import { compositeKey } from '../utils/compositeKey';
import { asProviderID, getProviderDefinition, type ProviderID } from '../providers/catalog';
import type { ProviderStatusEvent } from '../types/events';
import { GetProviderStatuses } from './bindings';
import { isMethodUnavailableError } from './transportStatus.svelte';

export type { ProviderStatusEvent } from '../types/events';

export interface ProviderStatusSnapshotItem {
  provider: string;
  status: string;
  message?: string;
  version?: string;
  actionUrl?: string;
}

/**
 * Per-provider snapshot of the most recent status event. We keep the
 * entry even when the status is "ready" so consumers can observe the
 * clear-banner signal; the component treats ready as "render nothing".
 *
 * Reassigned wholesale on every update rather than mutated in place.
 * Svelte 5's $state proxy tracks assignment to the binding, not Map
 * mutations; writing `statuses = new Map(statuses).set(...)` is the
 * established pattern elsewhere in the codebase (threadStatuses.svelte.ts)
 * and is what makes $derived consumers re-run.
 */
let statuses: Map<string, ProviderStatusEvent> = $state(new Map());
// Monotonic per-backend version bumped on every status write or detach so an
// in-flight `loadProviderStatuses` cannot overwrite a newer live event or
// resurrect entries for a detached backend.
const statusVersions = new Map<BackendKey, number>();

function bumpStatusVersion(backend: BackendKey): void {
  statusVersions.set(backend, (statusVersions.get(backend) ?? 0) + 1);
}

/**
 * Read the latest status for a given provider, or null if no event
 * has been received yet. Components call this in a $derived.by and
 * re-evaluate whenever the pane's provider flips.
 */
export function getProviderStatus(
  provider: ProviderStatusEvent['provider'],
  backend: BackendKey = HOME_BACKEND,
): ProviderStatusEvent | null {
  return statuses.get(compositeKey(backend, provider)) ?? null;
}

/**
 * recordProviderStatus updates the app-wide per-provider status map.
 * Accepts either the legacy binary-detect shape (`status` populated) or
 * the chat-rewrite kind-bearing shape (`kind` populated, `status`
 * derived at the event boundary). Events lacking both a provider AND
 * at least one of `status`/`kind` are dropped as malformed.
 *
 * Called from the consolidated `provider:status` listener in
 * `eventsProvider.ts applyProviderStatus`; kept as the sole mutator on
 * the map so the store has one entry point.
 */
export function recordProviderStatus(evt: ProviderStatusEvent | null | undefined, backend: BackendKey = HOME_BACKEND): void {
  if (!evt || typeof evt.provider !== 'string') return;
  const hasStatus = typeof evt.status === 'string' && evt.status.length > 0;
  const hasKind = typeof evt.kind === 'string' && evt.kind.length > 0;
  if (!hasStatus && !hasKind) return;
  bumpStatusVersion(backend);
  statuses = new Map(statuses).set(compositeKey(backend, evt.provider), evt);
}

/**
 * Fold a `GetProviderStatuses()` snapshot into the per-provider status map so
 * pickers and banners observe both `not_found` and recovered `ready` binaries
 * without waiting for a failed session start. A `ready` binary check does not
 * overwrite an active `unauthenticated` banner because binary detection checks
 * installation/version rather than auth.
 */
export function applyProviderStatusesSnapshot(
  list: readonly ProviderStatusSnapshotItem[] | null | undefined,
  backend: BackendKey = HOME_BACKEND,
): void {
  if (!Array.isArray(list) || list.length === 0) return;
  let next: Map<string, ProviderStatusEvent> | null = null;
  for (const item of list) {
    const provider = asProviderID(item?.provider);
    if (!provider || typeof item.status !== 'string' || item.status.length === 0) continue;
    const key = compositeKey(backend, provider);
    const existing = (next ?? statuses).get(key);
    if (item.status === 'ready' && existing?.status === 'unauthenticated') continue;
    const actionUrl = item.actionUrl || (existing?.status === item.status ? existing?.actionUrl : undefined);
    const evt: ProviderStatusEvent = {
      provider,
      status: item.status as ProviderStatusEvent['status'],
      message: item.message || undefined,
      version: item.version || undefined,
      actionUrl,
      actionable: item.status === 'not_found' || item.status === 'version_too_old',
    };
    next ??= new Map(statuses);
    next.set(key, evt);
  }
  if (next) {
    bumpStatusVersion(backend);
    statuses = next;
  }
}

/**
 * Passive snapshot read of installed provider binaries on `backend`.
 * Silent on scope refusal, older backends, or dropped connections.
 */
export async function loadProviderStatuses(backend: BackendKey = HOME_BACKEND): Promise<void> {
  if (!hasScope('access:admin', backend)) return;
  const target = backendById(backend);
  if (!target) return;
  const version = statusVersions.get(backend) ?? 0;
  try {
    const list = (await withBackendTarget(backend, () => GetProviderStatuses())) as ProviderStatusSnapshotItem[] | null;
    if (backendById(backend) !== target || (statusVersions.get(backend) ?? 0) !== version) return;
    applyProviderStatusesSnapshot(list, backend);
  } catch (err) {
    if (isScopeRefusal(err) || isMethodUnavailableError(err) || isPassiveConnectionFailure(err)) return;
    console.warn('Failed to refresh provider statuses:', err);
  }
}

/**
 * Whether `provider`'s CLI binary is installed (or not yet known to be absent)
 * on `backend`. Dependent providers (e.g. `claude-tui`) inherit their parent
 * binary's installation status.
 */
export function providerBinaryInstalled(
  provider: ProviderID,
  backend: BackendKey = HOME_BACKEND,
): boolean {
  const binaryProvider = getProviderDefinition(provider).dependsOnProvider ?? provider;
  return getProviderStatus(binaryProvider, backend)?.status !== 'not_found';
}

/**
 * Wipes the in-memory map. Called from tests between cases so one test's
 * state doesn't leak into the next. Not exported for production code —
 * the map is app-lifetime in real use.
 */
export function resetForTest(): void {
  statusVersions.clear();
  if (statuses.size === 0) return;
  statuses = new Map();
}

onBackendDetached(({ backendId }) => {
  statusVersions.delete(backendId);
  const prefix = compositeKey(backendId, '');
  statuses = new Map([...statuses].filter(([key]) => !key.startsWith(prefix)));
});
