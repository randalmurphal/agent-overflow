// Wire protocol mismatch banner wording and remedy resolution.
// Statically bundled with the app shell (never lazy-imported) so a served tab
// holding unsaved drafts after a backend upgrade never hits a 404 chunk load.

import { isNativeShell } from '../native/platform';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import {
  biometricStepUpUsable,
  getBiometricStepUpSigner,
} from '../transport/biometricStepUpState';
import { storedBackendEndpoint } from '../transport/homeEndpoint';
import { isWebviewHosted } from '../transport/pageHost';
import { passkeysUsable } from '../transport/passkey';
import { hasScope } from '../transport/scopes';
import { apkOfferLabel } from './apkUpdate.svelte';
import { attachedBackendNameNow } from './attachedBackends.svelte';
import { bundleUpdate, type BundleUpdate } from './bundleNotice.svelte';
import { hasUnsavedComposerDrafts } from './composerDraftRegistry.svelte';
import { machineUpdate } from './serviceUpdate.svelte';
import { systemStatus } from './systems.svelte';
import {
  getProtocolMismatchFor,
  getTransportHelloFor,
  type ProtocolMismatch,
} from './transportStatus.svelte';
import { getUpdateState } from './updates.svelte';
import { pageSource, type PageSource } from './versionMismatch';

export type ProtocolMismatchAction =
  | { readonly kind: 'reload'; readonly label: string }
  | { readonly kind: 'update-peer'; readonly label: string }
  | { readonly kind: 'open-browser'; readonly label: string; readonly url: string }
  | { readonly kind: 'update-app'; readonly label: string }
  | { readonly kind: 'check-local-update'; readonly label: string };

export interface ProtocolMismatchBanner {
  readonly kind: 'reload' | 'peer-outdated' | 'self-outdated';
  readonly message: string;
  readonly unsavedDrafts: boolean;
  readonly action: ProtocolMismatchAction | null;
}

export interface ProtocolMismatchBannerInput {
  readonly mismatch: ProtocolMismatch;
  readonly backend: BackendKey;
  readonly computerName: string;
  readonly source: PageSource;
  readonly page: 'window' | 'page' | 'app';
  readonly hasUnsavedDrafts: boolean;
  readonly remoteUpdatable: boolean;
  readonly canStepUpHere: boolean;
  readonly browserUrl: string | null;
  readonly bundleUpdate: BundleUpdate;
  readonly apkOfferVersion: string;
  readonly localUpdaterSupported: boolean;
}

/** Pure remedy resolver for every PageSource and mismatch direction. */
export function resolveProtocolMismatchBanner(
  input: ProtocolMismatchBannerInput,
): ProtocolMismatchBanner {
  const { mismatch, backend, computerName, source, page } = input;
  const ver = mismatch.peerVersion ? ` (${mismatch.peerVersion})` : '';

  if (source === 'served' && backend === HOME_BACKEND) {
    const noun = page === 'window' ? 'this window' : 'this page';
    const lead = mismatch.compatibility === 'peer-outdated'
      ? `Agent Overflow is running an older version${ver}`
      : `Agent Overflow updated${ver}`;
    const message = input.hasUnsavedDrafts
      ? `${lead}. Reload ${noun} to continue — unsaved composer text will be lost unless copied first.`
      : `${lead}. Reload ${noun} to load the matching version.`;
    return {
      kind: 'reload',
      message,
      unsavedDrafts: input.hasUnsavedDrafts,
      action: { kind: 'reload', label: 'Reload now' },
    };
  }

  if (mismatch.compatibility === 'self-outdated') {
    if (source === 'device') {
      if (input.bundleUpdate.kind === 'ready') {
        return {
          kind: 'self-outdated',
          message: `${computerName} runs a newer version of Agent Overflow${ver}. Close and reopen the app to load ${input.bundleUpdate.version}.`,
          unsavedDrafts: false,
          action: null,
        };
      }
      if (input.bundleUpdate.kind === 'downloading') {
        return {
          kind: 'self-outdated',
          message: `${computerName} runs a newer version of Agent Overflow${ver}. Downloading update ${input.bundleUpdate.version}…`,
          unsavedDrafts: false,
          action: null,
        };
      }
      if (input.apkOfferVersion) {
        return {
          kind: 'self-outdated',
          message: `${computerName} runs a newer version of Agent Overflow${ver}. Update the app to ${input.apkOfferVersion} in Settings → Updates.`,
          unsavedDrafts: false,
          action: { kind: 'update-app', label: 'Update app' },
        };
      }
      return {
        kind: 'self-outdated',
        message: `${computerName} runs a newer version of Agent Overflow${ver}. Install a newer version of the Agent Overflow app on this device.`,
        unsavedDrafts: false,
        action: null,
      };
    }
    return {
      kind: 'self-outdated',
      message: `${computerName} runs a newer version of Agent Overflow${ver}. Update Agent Overflow on this computer.`,
      unsavedDrafts: false,
      action: input.localUpdaterSupported
        ? { kind: 'check-local-update', label: 'Open Updates' }
        : null,
    };
  }

  // peer-outdated (other than served + HOME_BACKEND, handled above).
  if (input.remoteUpdatable && input.canStepUpHere) {
    return {
      kind: 'peer-outdated',
      message: `${computerName} runs an older incompatible version of Agent Overflow${ver}. Update ${computerName} to reconnect.`,
      unsavedDrafts: false,
      action: { kind: 'update-peer', label: `Update ${computerName}` },
    };
  }
  if (input.remoteUpdatable && input.browserUrl) {
    return {
      kind: 'peer-outdated',
      message: `${computerName} runs an older incompatible version of Agent Overflow${ver}. Open ${computerName} in your browser to approve its update.`,
      unsavedDrafts: false,
      action: { kind: 'open-browser', label: 'Open in browser', url: input.browserUrl },
    };
  }
  return {
    kind: 'peer-outdated',
    message: `${computerName} runs an older incompatible version of Agent Overflow${ver}. Update Agent Overflow on ${computerName}.`,
    unsavedDrafts: false,
    action: null,
  };
}

function pageNoun(): 'window' | 'page' | 'app' {
  if (isNativeShell()) return 'app';
  if (isWebviewHosted()) return 'window';
  return 'page';
}

function canStepUpFor(backend: BackendKey): boolean {
  if (backend === HOME_BACKEND && hasScope('host', HOME_BACKEND)) return true;
  if (passkeysUsable(backend)) return true;
  return biometricStepUpUsable(backend) && getBiometricStepUpSigner() !== null;
}

function pickBrowserHttpsUrl(
  routes: ReadonlyArray<{ endpoint: string; certFingerprint?: string }> | undefined,
): string | null {
  if (!routes || routes.length === 0) return null;
  // Prefer routes without a pinned self-signed cert fingerprint so opening in
  // an external browser avoids a certificate warning when a trusted HTTPS route
  // (e.g. Tailscale Serve) is also advertised.
  const trusted = routes.find((r) => r.endpoint.startsWith('https://') && !r.certFingerprint);
  if (trusted) return trusted.endpoint;
  const pinned = routes.find((r) => r.endpoint.startsWith('https://'));
  return pinned ? pinned.endpoint : null;
}

function browserUrlFor(backend: BackendKey): string | null {
  const fromSystem = pickBrowserHttpsUrl(systemStatus(backend)?.routes);
  if (fromSystem) return fromSystem;
  const fromHello = pickBrowserHttpsUrl(getTransportHelloFor(backend)?.routes);
  if (fromHello) return fromHello;
  const stored = storedBackendEndpoint(backend);
  if (stored.startsWith('https://')) return stored;
  return null;
}

/** Reactive protocol-mismatch banner descriptor for `backend`, or null when compatible. */
export function getProtocolMismatchBannerFor(
  backend: BackendKey = HOME_BACKEND,
): ProtocolMismatchBanner | null {
  const mismatch = getProtocolMismatchFor(backend);
  if (mismatch === null) return null;
  const status = machineUpdate(backend).status;
  const remoteUpdatable = status !== null && (status.supervised || status.remoteUpdatable === true);
  return resolveProtocolMismatchBanner({
    mismatch,
    backend,
    computerName: attachedBackendNameNow(backend) || 'This computer',
    source: pageSource(),
    page: pageNoun(),
    hasUnsavedDrafts: hasUnsavedComposerDrafts(),
    remoteUpdatable,
    canStepUpHere: canStepUpFor(backend),
    browserUrl: browserUrlFor(backend),
    bundleUpdate: bundleUpdate(),
    apkOfferVersion: apkOfferLabel(),
    localUpdaterSupported: getUpdateState().supported,
  });
}
