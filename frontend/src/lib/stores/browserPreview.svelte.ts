import { untrack } from 'svelte';
import type { PreviewOffer } from '../generated/eventContracts';
import { backendKeyForOrigin } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { backendHasBrowser } from './browserTools';
import { canPreviewFiles } from './filePreviews';
import { createStore } from '../utils/store.svelte';
import { userFacingError } from '../utils/userFacingError';
import { verifiedThreadMachine } from './attachedBackends.svelte';
import { canPresentNativeBrowser } from './browserCompanion.svelte';
import { GetBrowserPreview } from './bindings';
import { getFocusedThreadPaneId } from './panes.svelte';
import { openComputerPreview } from './previewOpen';
import { createSequenceGate, createSnapshotStream } from './snapshotStream';
import { addErrorToast } from './toast.svelte';
import { getTransportHelloFor } from './transportStatus.svelte';
import { wailsEventOn } from './wailsEvents';

const store = createStore();
const refreshers = store.collection(new Set<(key: BackendKey) => void>());

export function refreshBrowserPreviews(key: BackendKey): void {
  for (const refresh of refreshers) refresh(key);
}

export interface PreviewButton {
  readonly id: string;
  readonly host: string | null;
  open: () => void;
}

// One subscription per mounted chat header. Reconnecting, moving the thread,
// or losing preview access disposes the old stream and its pending mints.
export function watchBrowserPreview(threadId: string, paneId: string, display: (button: PreviewButton | null) => void): (() => void) | undefined {
  display(null);
  if (!threadId) return;
  const key = verifiedThreadMachine(threadId);
  if (key === null || (key === HOME_BACKEND && canPresentNativeBrowser(threadId)) || !canPreviewFiles(key) || !backendHasBrowser(key)) return;
  const hello = getTransportHelloFor(key);
  if (!hello) return;
  const launch = hello.launchId ?? '';
  const order = createSequenceGate();
  let current = '';
  let lastLive = '';
  let opening = '';

  function focused(): boolean {
    return document.hasFocus() && document.visibilityState === 'visible' && getFocusedThreadPaneId() === paneId;
  }

  async function open(id: string, automatic: boolean): Promise<void> {
    if (key === null || current !== id || opening === id) return;
    opening = id;
    try {
      await openComputerPreview(key, threadId, {
        kind: 'offer', id, current: () => current === id,
      }, automatic ? focused : undefined);
    } catch (err) {
      if (current === id) addErrorToast(userFacingError(err, 'Could not open the preview.'), err);
    } finally {
      if (opening === id) opening = '';
    }
  }

  function accept(offer: PreviewOffer, live: boolean): void {
    if (offer.threadId !== threadId) return;
    // A snapshot may already include the live request buffered during its
    // read. Let that frame open the same offer, never a superseded one.
    if (!order.admit(threadId, offer.seq, launch) && (!live || offer.id !== current)) return;
    current = offer.id;
    if (!current) {
      display(null);
      return;
    }
    const { id, kind, host } = offer;
    if (!(kind === 'file' || kind === 'server' || (kind === 'website' && host))) {
      display(null);
      return;
    }
    display({
      id,
      host: kind === 'website' ? host : null,
      open: () => void open(id, false),
    });
    if (!live || lastLive === current) return;
    lastLive = current;
    if ((offer.kind === 'file' || offer.kind === 'server') && focused()) void open(offer.id, true);
  }

  const stream = createSnapshotStream<PreviewOffer, PreviewOffer>({
    name: 'browser preview',
    read: GetBrowserPreview,
    applySnapshot: (_, offer) => accept(offer, false),
    applyFrame: (_, offer) => accept(offer, true),
  });
  const off = wailsEventOn('browser:preview', (offer, origin, _seq, replayed) => {
    if (offer.threadId !== threadId || backendKeyForOrigin(origin.backendId) !== key) return;
    if (replayed) return;
    stream.push(threadId, offer);
  });
  const refresh = (owner: BackendKey) => {
    if (owner === key) void stream.hydrate(threadId);
  };
  refreshers.add(refresh);
  untrack(() => refresh(key));
  return () => {
    current = '';
    off();
    refreshers.delete(refresh);
    stream.reset();
  };
}
