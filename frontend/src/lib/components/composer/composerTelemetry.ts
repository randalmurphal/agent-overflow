// Shared rate-limit / context-meter visibility & account resolution for the
// desktop bottom strip (ComposerTelemetry) and compact usage popover
// (UsageChip on ActivityRail). Keeping the predicate in one module ensures
// ActivityRail's host visibility (`railVisible`) and UsageChip/ComposerTelemetry
// never drift.

import type { ThreadPane } from '../../stores/thread.svelte';
import type { UsageStats } from '../../stores/usageQuery.svelte';
import { threadMachine } from '../../stores/attachedBackends.svelte';
import { getProviderAccount } from '../../stores/accountInfo.svelte';
import { getComposerRateLimitWindows } from '../../stores/rateLimitsInfo.svelte';
import { getSettings } from '../../stores/settings.svelte';
import { asProviderID, type ProviderID } from '../../types/providers';
import type { Settings } from '../../types/settings';
import type { BackendKey } from '../../transport/backendKey';
import { formatUsageCostOrNull } from '../../utils/usageDisplay';

export interface ComposerMeterTarget {
  backend: BackendKey;
  providerID: ProviderID | null;
  accountId?: string;
  accountEmail: string;
  accountPlan: string;
  limitWindows: number[];
  showContext: boolean;
}

export function filterVisibleRateLimitWindows(
  windows: readonly number[],
  settings: Pick<Settings, 'composerShowMeter5h' | 'composerShowMeter7d'>,
): number[] {
  return windows.filter((windowMins) => {
    if (windowMins === 300) return settings.composerShowMeter5h;
    if (windowMins === 10080) return settings.composerShowMeter7d;
    // Non-standard provider window durations stay visible while either limit toggle is on.
    return settings.composerShowMeter5h || settings.composerShowMeter7d;
  });
}

export function resolveComposerMeterTarget(
  pane: ThreadPane,
  settings: Pick<Settings, 'composerShowMeter5h' | 'composerShowMeter7d' | 'composerShowMeterContext'> = getSettings(),
): ComposerMeterTarget {
  const backend = threadMachine(pane.threadId ?? '', pane.thread?.projectId);
  const providerID = asProviderID(pane.thread?.provider);
  const selectedAccount = providerID ? getProviderAccount(providerID, backend) : null;
  const sessionAccount = pane.providerSessionAccount;
  const sessionUsesSelectedAccount =
    !!sessionAccount?.connected &&
    !!selectedAccount?.accountId &&
    sessionAccount.accountId === selectedAccount.accountId;

  const accountId = sessionAccount?.connected
    ? sessionAccount.accountId
    : selectedAccount?.accountId;
  const accountEmail = sessionAccount?.connected
    ? sessionUsesSelectedAccount
      ? selectedAccount?.email || sessionAccount.account.email || ''
      : (sessionAccount.account.email ?? '')
    : (selectedAccount?.email ?? '');
  const accountPlan = sessionAccount?.connected
    ? sessionUsesSelectedAccount
      ? selectedAccount?.subscriptionType || sessionAccount.account.subscriptionType || ''
      : (sessionAccount.account.subscriptionType ?? '')
    : (selectedAccount?.subscriptionType ?? '');

  const showLimitRings = pane.isLocked && !!pane.thread?.provider;
  const rawWindows = showLimitRings
    ? getComposerRateLimitWindows(providerID ?? undefined, accountId, backend)
    : [];
  const limitWindows = filterVisibleRateLimitWindows(rawWindows, settings);
  const showContext = settings.composerShowMeterContext && !!pane.contextWindow;

  return {
    backend,
    providerID,
    accountId,
    accountEmail,
    accountPlan,
    limitWindows,
    showContext,
  };
}

export function hasVisibleComposerMeters(target: Pick<ComposerMeterTarget, 'limitWindows' | 'showContext'>): boolean {
  return target.limitWindows.length > 0 || target.showContext;
}

/**
 * Whether compact mode should open the ActivityRail solely to display meters.
 * Account rate-limit windows always warrant the rail; a 0-token context meter
 * on an empty draft does not force the rail open by itself.
 */
export function hasCompactRailMeters(
  pane: ThreadPane,
  settings: Pick<Settings, 'composerShowMeter5h' | 'composerShowMeter7d' | 'composerShowMeterContext'> = getSettings(),
): boolean {
  const target = resolveComposerMeterTarget(pane, settings);
  if (target.limitWindows.length > 0) return true;
  return target.showContext && (pane.contextWindow?.usedTokens ?? 0) > 0;
}

/**
 * Single source of truth for whether UsageChip will render a trigger or error
 * status under the current settings, shared by UsageChip, ComposerTelemetry's
 * separator, and ActivityRail's host visibility predicate.
 */
export function usageChipVisible(
  stats: Pick<UsageStats, 'buckets' | 'error'>,
  settings: Pick<Settings, 'composerShowUsageTokens' | 'composerShowUsageCost'> = getSettings(),
): boolean {
  const showTokens = settings.composerShowUsageTokens;
  const showCost = settings.composerShowUsageCost;
  if (!showTokens && !showCost) return false;
  if (stats.error !== null) return true;
  const bucket = stats.buckets?.[0] ?? null;
  if (!bucket) return false;
  if (showTokens) return true;
  return formatUsageCostOrNull(bucket.costUsd, bucket.unpricedRows) !== null;
}
