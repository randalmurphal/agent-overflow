import { isNativeShell } from '../native/platform';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { backendById, requireEntityBackend, withBackendTarget } from '../transport/backends';
import { resolveThreadBackend } from '../transport/entityIndex';
import { hasScope } from '../transport/scopes';
import { MintBrowserPreviewURL, MintFilePreviewURL, MintPreviewURL } from './bindings';
import { openBrowserTab, presentBrowserPreview } from './browserActions';
import { canPresentNativeBrowser } from './browserCompanion.svelte';
import { canUseHostOpenExternalURL, handleExternalURL, safeExternalURL } from './externalLinks';

type Target =
  | { kind: 'file'; path: string; workspace: string }
  | { kind: 'server'; port: number; path: string }
  | { kind: 'offer'; id: string; current: () => boolean };

function mint(threadId: string, target: Target): Promise<string> {
  switch (target.kind) {
    case 'file': return MintFilePreviewURL(target.path, target.workspace);
    case 'server': return MintPreviewURL(threadId, target.port, target.path);
    case 'offer': return MintBrowserPreviewURL(threadId, target.id);
  }
}

export function previewOwner(threadId: string): BackendKey {
  return requireEntityBackend(resolveThreadBackend(threadId));
}

// A web browser must create the tab during the click, before the mint RPC
// spends the user activation. Never give the destination a handle to AO.
function reserveTab(): Window | null {
  if (isNativeShell() || canUseHostOpenExternalURL()) return null;
  const tab = window.open('about:blank', '_blank');
  if (!tab) throw new Error('Allow pop-ups for Agent Overflow to open this preview.');
  tab.opener = null;
  return tab;
}

// Only a live show request supplies automatic. It can become a no-op after
// focus changes, never an external launch. A click can always try again.
export async function openComputerPreview(
  key: BackendKey, threadId: string, target: Target, automatic?: () => boolean,
): Promise<void> {
  const owner = backendById(key);
  if (!owner || owner.status.status !== 'connected') throw new Error('Reconnect to this computer to open the preview.');
  if (!hasScope('preview:open', key)) throw new Error('This device cannot open previews on this computer.');
  if (threadId && previewOwner(threadId) !== key) throw new Error('The conversation moved. Open the preview again.');
  if (target.kind === 'file' && key === HOME_BACKEND && threadId && canPresentNativeBrowser(threadId)) {
    const address = target.path.startsWith('/') ? target.path : `${target.workspace}/${target.path}`;
    const failure = await openBrowserTab(threadId, { address });
    if (failure) throw new Error(failure.error, { cause: failure.cause });
    return;
  }
  const native = key !== HOME_BACKEND && !!threadId && canPresentNativeBrowser(threadId);
  if (automatic && (!native || !automatic())) return;
  const tab = native ? null : reserveTab();
  try {
    const raw = await withBackendTarget(key, () => mint(threadId, target));
    if (backendById(key) !== owner || (threadId && previewOwner(threadId) !== key) || !hasScope('preview:open', key)) {
      throw new Error('This computer connection changed. Open the preview again.');
    }
    if (target.kind === 'offer' && !target.current()) {
      tab?.close();
      return;
    }
    const address = safeExternalURL(raw);
    if (!address) throw new Error('This computer returned an invalid preview address.');
    if (automatic) {
      if (!automatic()) return;
      const url = new URL(address);
      if (url.protocol !== 'https:' || !url.searchParams.has('ao_preview') || url.username || url.password) {
        throw new Error('Open this website using the preview button.');
      }
    }
    if (native) {
      if (!canPresentNativeBrowser(threadId)) return;
      if (target.kind === 'offer') {
        await presentBrowserPreview(threadId, address, target.id, !automatic);
      } else {
        await openBrowserTab(threadId, { address });
      }
    } else if (tab) {
      tab.location.replace(address);
    } else {
      await handleExternalURL(address);
    }
  } catch (err) {
    tab?.close();
    throw err;
  }
}
