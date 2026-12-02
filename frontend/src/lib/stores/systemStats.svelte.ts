// Latest host system stats (CPU%, memory used/total, WSL flag) pushed
// from the Go backend every ~2s on the `system:stats` channel.
//
// Consumed by the sidebar's SystemStatsFooter. Null until the first
// event arrives, which the footer shows as a waiting row.

import { untrack } from 'svelte';
import type { SystemStatsEvent } from '../types/events';
import { formatGiB } from '../utils/format';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { onBackendDetached } from '../transport/backends';
import { onBackendStatusChange } from './transportStatus.svelte';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';

const stats = createKeyedSignalRegistry<SystemStatsEvent | null>(null);

function sameDisplayStats(a: SystemStatsEvent | null, b: SystemStatsEvent): boolean {
  if (!a) return false;
  return (
    a.isWsl === b.isWsl
    && Math.round(a.cpuPercent) === Math.round(b.cpuPercent)
    && formatGiB(a.memUsedBytes) === formatGiB(b.memUsedBytes)
    && formatGiB(a.memTotalBytes) === formatGiB(b.memTotalBytes)
  );
}

export function setSystemStats(s: SystemStatsEvent, backend: BackendKey = HOME_BACKEND): void {
  const prev = untrack(() => stats.get(backend));
  if (sameDisplayStats(prev, s)) return;
  stats.set(backend, s);
}

export function getSystemStats(backend: BackendKey = HOME_BACKEND): SystemStatsEvent | null {
  return stats.get(backend);
}

// Test-only reset. Production code never clears the store — the
// sampler emits on a fixed cadence for the app's lifetime.
export function resetForTest(): void {
  stats.reset();
}

onBackendDetached(({ backendId }) => stats.drop(backendId));
onBackendStatusChange((backend, status) => {
  if (status.status !== 'connected') stats.drop(backend);
});
