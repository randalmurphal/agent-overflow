// Live-socket tray retractions on the native phone shell.
//
// Background alerts arrive exclusively through E2EE push (`PushMessagingService`
// + `TrayNotifier`), so there is ONE background alert producer per phone — no
// socket-vs-push race, no double sound, and no bypass of phone push hold rules.
//
// Retractions still ride the live socket whenever the app is open or connected,
// clearing stale tray entries immediately even in the foreground.

import { isNativeShell } from '../native/platform';
import { notificationTag } from '../notifications/tag';
import { pushPlugin, type PushNotificationPlugin } from '../native/plugins';
import { wailsEventOn } from './wailsEvents';
import { createStore } from '../utils/store.svelte';

interface NotificationSend {
  id?: unknown;
  retract?: unknown;
  rev?: unknown;
}

const store = createStore();
const plugin = store.value<PushNotificationPlugin | null>(() => null);
const cancel = store.value<(() => void) | null>(() => null);

/**
 * Subscribe to live-socket notification retractions on the phone shell so
 * handled alerts clear from the tray immediately.
 */
export async function startPushPresenter(): Promise<() => void> {
  if (!isNativeShell() || cancel.current !== null) return stopPushPresenter;
  plugin.current = await pushPlugin();
  if (plugin.current === null) return stopPushPresenter;

  cancel.current = store.lifetime.add(
    wailsEventOn('notification:send', (send, origin) => {
      void handleRetract(send, origin.backendId);
    }),
  );
  return stopPushPresenter;
}

/** Drop the subscription. */
export function stopPushPresenter(): void {
  cancel.current?.();
  cancel.current = null;
  plugin.current = null;
}

async function handleRetract(send: NotificationSend, backendId: string): Promise<void> {
  const bridge = plugin.current;
  if (bridge === null || send.retract !== true) return;
  const id = typeof send.id === 'string' ? send.id : '';
  if (id === '') return;
  const tag = notificationTag(id, backendId);
  const rev =
    typeof send.rev === 'number' && Number.isFinite(send.rev) && send.rev > 0
      ? Math.trunc(send.rev)
      : undefined;
  try {
    await bridge.retract(rev !== undefined ? { id: tag, rev } : { id: tag });
  } catch (err) {
    console.warn('push: this notification could not be retracted', err);
  }
}
