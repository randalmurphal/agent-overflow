// A settings page captures its computer in context. Switching a thread or
// opening another pane cannot redirect an edit; switching the selector remounts
// the page, including its forms and any in-flight operation's captured target.
import { getContext, setContext } from 'svelte';
import type { Settings } from '../../types/settings';
import * as settings from '../../stores/settings.svelte';
import { HOME_BACKEND, type BackendKey } from '../../transport/backendKey';
import { withBackendTarget } from '../../transport/backends';
import { STEP_UP_REFUSAL, stepUpProofUsable } from '../../transport/scopeRefusal';
import { hasScope, scopeGrant, type Scope } from '../../transport/scopes';

/**
 * The reason a host-tier control shows while it is inert. The step-up
 * sentence without the passkey or biometric remedy, because `hostTierWritable`
 * is true for a settings writer that an interactive proof would let through.
 */
export const HOST_TIER_REASON = STEP_UP_REFUSAL.title;

const COMPUTER = Symbol('settings-computer');
export function provideSettingsComputer(backend: BackendKey): void {
  setContext(COMPUTER, backend);
}

export function settingsComputer() {
  const backend = getContext<BackendKey | undefined>(COMPUTER) ?? HOME_BACKEND;
  return {
    backend,
    call: <T>(operation: () => T): T => withBackendTarget(backend, operation),
    /** Whether this page runs on the computer itself (`host` presence). */
    onHost: () => hasScope('host', backend),
    /** The grant here; a control it switches off says why with `grantBlockedTitle`. */
    scopeGrant: (scope: Exclude<Scope, 'host'>) => scopeGrant(scope, backend),
    /**
     * Whether a host-tier key (internal/settings/tier.go) can be written from
     * this page: at the computer, or with `settings:write` and either its
     * terminal or a passkey or biometric confirmation the transport runs on
     * refusal (transport/stepUp.ts; internal/app/app_authz.go
     * requireSettingsTier). Any other page disables the control with
     * `HOST_TIER_REASON`.
     * Reactive on the scope and step-up subscriptions when read from a
     * `$derived`.
     *
     * Another computer's controls stay live, and that computer answers.
     */
    hostTierWritable: () =>
      backend !== HOME_BACKEND || hasScope('host', backend)
      || (scopeGrant('settings:write', backend) === 'granted'
        && (scopeGrant('terminal:operate', backend) === 'granted' || stepUpProofUsable(backend))),
    /**
     * Whether this page can prove who is asking, for a change that lets
     * somebody new reach the computer (`//ao:stepup`).
     */
    stepUpWritable: () =>
      backend !== HOME_BACKEND || hasScope('host', backend) || stepUpProofUsable(backend),
    getSettings: () => settings.getSettings(backend),
    updateSetting: <K extends keyof Settings>(key: K, value: Settings[K]) =>
      settings.updateSetting(key, value, backend),
    updateSettingsPatch: (patch: Partial<Settings>) => settings.updateSettingsPatch(patch, backend),
    applySettingsSnapshot: (value: Partial<Settings>) => settings.applySettingsSnapshot(value, backend),
  };
}
