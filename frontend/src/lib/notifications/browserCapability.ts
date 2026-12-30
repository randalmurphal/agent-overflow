// Pure capability probes for browser-side notification presentation, kept
// outside lib/stores/ so both screenPresence.ts and
// browserNotificationPresenter.svelte.ts can read them without a store cycle.
import { isNativeShell } from '../native/platform';
import { pageServedOverLoopback } from '../transport/bootstrap';

/**
 * Whether this page presents notifications itself.
 *
 * Exported so the settings page asks the same question rather than composing
 * its own: the permission callout and the local sound preview exist exactly
 * where the remote browser presenter does, and two spellings of "am I the
 * remote screen" would eventually disagree about one of the two.
 */
export function pagePresentsNotificationsLocally(): boolean {
  return !pageServedOverLoopback() && !isNativeShell();
}

/** Whether this engine can put a notification on screen at all. */
export function browserNotificationsAvailable(): boolean {
  return typeof Notification === 'function';
}

/**
 * The permission this page holds, or 'unavailable' where the API is absent.
 *
 * A capability that does not exist is a THIRD state rather than a denial: the
 * settings page offers an Allow button for 'default' and says "blocked" for
 * 'denied', and neither sentence is true of a page served over plain HTTP,
 * where the constructor is simply not there to ask.
 */
export function browserNotificationPermission(): NotificationPermission | 'unavailable' {
  return browserNotificationsAvailable() ? Notification.permission : 'unavailable';
}
