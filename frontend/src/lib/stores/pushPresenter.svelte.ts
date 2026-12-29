// The phone's OTHER notification path: the one that does not go through
// Google (docs/specs/remote-access.md §9, "Push").
//
// A shell whose socket is still up while the OS has the app in the
// background is told about a moment twice — once on the wire, once by
// Google — and the wire arrives first and says MORE: it carries the
// thread's own title, which the pushed payload may not, because that one
// transits a third party. So when the socket is there, this is what
// presents.
//
// **Shell only.** A browser and a desktop have their own presenters
// (the OS notification on the host, the app's own badges everywhere
// else), and this subscription is never installed for them.
//
// **Background only.** In the foreground the app's own badges are the
// presentation, exactly as on the desktop, and a tray notification over
// an app the person is looking at is the double notification the whole
// design avoids.
//
// **Retractions are never gated on the lease.** What a retraction
// withdraws was posted while the app was in the background, and the app
// coming forward does not take it off the tray — the same rule
// `notifyOS` and `TrayNotifier` hold, for the same reason.

import { isNativeShell } from '../native/platform';
import { notificationRefusal } from '../notifications/gate';
import { notificationTag } from '../notifications/tag';
import { pushPlugin, type PushNotificationPlugin } from '../native/plugins';
import { backendKeyForOrigin } from '../transport/backends';
import { clientLease } from '../transport/lease';
import { getSettings } from './settings.svelte';
import { wailsEventOn } from './wailsEvents';
import { createStore } from '../utils/store.svelte';

/** The `notify.Send` shape, as the wire spells it. */
interface NotificationSend {
  id?: unknown;
  kind?: unknown;
  title?: unknown;
  body?: unknown;
  retract?: unknown;
  hiddenThread?: unknown;
  target?: unknown;
}

const store = createStore();
const plugin = store.value<PushNotificationPlugin | null>(() => null);
// Ends the `notification:send` subscription, which the store's lifetime holds.
const cancel = store.value<(() => void) | null>(() => null);

/**
 * Start presenting backend notifications on this phone's tray.
 *
 * Answers a teardown. Called from `native/boot.ts`; never awaited, and on
 * nothing's critical path.
 */
export async function startPushPresenter(): Promise<() => void> {
  if (!isNativeShell() || cancel.current !== null) return stopPushPresenter;
  plugin.current = await pushPlugin();
  if (plugin.current === null) return stopPushPresenter;

  cancel.current = store.lifetime.add(wailsEventOn('notification:send', (send, origin, _seq, replayed) => {
    void present(send, origin.backendId, replayed);
  }));
  return stopPushPresenter;
}

/** Drop the subscription. */
export function stopPushPresenter(): void {
  cancel.current?.();
  cancel.current = null;
  plugin.current = null;
}


async function present(send: NotificationSend, backendId: string, replayed: boolean): Promise<void> {
  const bridge = plugin.current;
  if (bridge === null) return;
  const id = typeof send.id === 'string' ? send.id : '';
  if (id === '') return;
  // `origin.backendId` is the backend's identity (`backends.ts`), the same
  // string the backend stamps on the pushed message, which is what makes the
  // wire tag and the pushed one agree.
  const tag = notificationTag(id, backendId);

  try {
    if (send.retract === true) {
      await bridge.retract({ id: tag });
      return;
    }
    if (replayed || clientLease() !== 'background') return;
    // `notification:send` is an ungated canonical fact feed; enforce this
    // phone's own master switch, kind toggles, and hidden-thread policy.
    const settings = getSettings(backendKeyForOrigin(backendId));
    const refusal = notificationRefusal(
      settings,
      {
        kind: text(send.kind),
        hiddenThread: send.hiddenThread === true,
        target: { kind: text((send.target as { kind?: unknown } | null)?.kind) },
      },
      { focused: false, threadVisible: false },
    );
    if (refusal !== null) return;
    await bridge.present({
      id: tag,
      kind: text(send.kind),
      title: text(send.title),
      body: text(send.body),
      // The route travels as its own document, the same shape the pushed
      // payload carries, so the native side has one thing to forward and
      // one thing to put on the launch intent.
      target: send.target === undefined ? '' : JSON.stringify(send.target),
    });
  } catch (err) {
    console.warn('push: this notification could not be presented', err);
  }
}

function text(value: unknown): string {
  return typeof value === 'string' ? value : '';
}
