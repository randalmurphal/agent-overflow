import type { HarnessApp } from '../src/harness-app.js';

/**
 * Merges `patch` into the backend screen's persisted `client:preferences` JSON
 * blob so fresh pages opened against `harness` hydrate those UI preferences
 * through `GetClientPreferences`.
 */
export async function setClientPreferences(
  harness: HarnessApp,
  patch: Record<string, unknown>,
): Promise<void> {
  const existingRaw = await harness.rpc<string>('GetClientPreferences');
  const existing = existingRaw ? (JSON.parse(existingRaw) as Record<string, unknown>) : {};
  await harness.rpc('SetClientPreferences', JSON.stringify({ ...existing, ...patch }));
}

export async function getClientPreferences(
  harness: HarnessApp,
): Promise<Record<string, unknown>> {
  const raw = await harness.rpc<string>('GetClientPreferences');
  return raw ? (JSON.parse(raw) as Record<string, unknown>) : {};
}
