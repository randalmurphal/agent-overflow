import { captureError, type CapturedError } from './errorReports.svelte';
import { TOAST_MS } from '../pageTiming';
import { refusalReason } from '../utils/errorReport';
import { userFacingError } from '../utils/userFacingError';
import type { ToastType } from '../types/toast';
import { createStore } from '../utils/store.svelte';

export interface ToastAction {
  label: string;
  run: () => void;
  /** The toast stays up after the action runs (a copy); otherwise it closes. */
  keep?: boolean;
}

interface Toast {
  id: string;
  type: ToastType;
  message: string;
  duration: number;
  action?: ToastAction;
  /** The error behind an error toast, for its details and copy actions. */
  captured?: CapturedError;
  /** Text shown whole and selectable under the message. */
  text?: string;
}

let nextId = 0;

let toasts = $state.raw<Toast[]>([]);
const store = createStore();
/** Each toast's armed dismiss timer, by id, as its release. */
const timers = store.collection(new Map<string, () => void>());

export function getToasts(): Toast[] {
  return toasts;
}

export function addToast(
  type: ToastType,
  message: string,
  duration = TOAST_MS,
  action?: ToastAction,
  captured?: CapturedError,
): string {
  if (type === 'error' && captured === undefined && action === undefined) {
    const repeat = repeatOfShownError(message, undefined);
    if (repeat !== undefined) return repeat;
  }
  const id = `toast-${++nextId}`;
  toasts = [...toasts, { id, type, message, duration, action, captured }];
  startTimer(id, duration);
  return id;
}

/**
 * An error toast that keeps the error it reports: `message` is what the
 * toast reads, and `err` is what its details and copy actions describe. A
 * computer's refusal of the call stays until dismissed, its reason shown
 * whole beside `message` (ToastItem.svelte): it says what to do, which
 * takes longer to read than a toast's usual delay.
 *
 * A failure already on screen is shown once: an error toast with no
 * action, the same message and the same reason returns the id of the toast
 * already showing it, whose dismiss delay starts over. Calls that fail
 * together (several waiting on one computer's connection) read as one
 * toast, while the same headline for a different reason (another computer)
 * stays apart. A toast with an action is its own: each holds something to
 * do for its own failure (a copy of text the person typed, a retry). A
 * refusal folds into the one showing the same refusal under the same
 * headline, action or not: it stays until dismissed and says the same
 * thing each time.
 */
export function addErrorToast(
  message: string,
  err: unknown,
  duration = TOAST_MS,
  action?: ToastAction,
): string {
  const refusal = refusalReason(err);
  const repeat = refusal !== undefined ? shownRefusal(message, refusal)
    : action === undefined ? repeatOfShownError(message, userFacingError(err)) : undefined;
  if (repeat !== undefined) return repeat;
  const captured = captureError(err, { context: message });
  return addToast('error', message, refusal === undefined ? duration : 0, action, captured);
}

// The error toast with no action on screen that already says this, or
// undefined. An error toast built without its error (addToast) matches only
// another such toast with the same message. It failed again, so the toast
// showing it stays its full time from now; one the person is holding keeps
// being held.
function repeatOfShownError(message: string, reason: string | undefined): string | undefined {
  const showing = toasts.find((toast) => toast.type === 'error' && toast.action === undefined && toast.text === undefined
    && toast.message === message && toast.captured?.report.reason === reason && toast.captured?.report.refusal === undefined);
  if (showing === undefined) return undefined;
  if (timers.has(showing.id)) {
    holdToast(showing.id);
    startTimer(showing.id, showing.duration);
  }
  return showing.id;
}

// The toast already showing this refusal under this headline. It stays
// until dismissed, so there is no delay to restart.
function shownRefusal(message: string, refusal: string): string | undefined {
  return toasts.find((toast) => toast.type === 'error' && toast.message === message
    && toast.captured?.report.refusal === refusal)?.id;
}

/**
 * Turns a toast still on screen into one that stays until dismissed and
 * shows `text` whole and selectable under `message`, without its action:
 * the only copy of something the reader typed, when the clipboard cannot
 * take it. A toast already dismissed stays dismissed.
 */
export function showToastText(id: string, message: string, text: string): void {
  holdToast(id);
  toasts = toasts.map((toast) => toast.id === id ? { ...toast, message, text, duration: 0, action: undefined } : toast);
}

/**
 * Takes the action off a toast still on screen, which stays up as a notice
 * for the rest of its time: what the action named is gone. A toast already
 * dismissed stays dismissed.
 */
export function withdrawToastAction(id: string): void {
  toasts = toasts.map((toast) => toast.id === id ? { ...toast, action: undefined } : toast);
}

// An actionable failure may remain until retried or explicitly dismissed.
function startTimer(id: string, duration: number): void {
  if (duration <= 0 || timers.has(id)) return;
  timers.set(id, store.lifetime.timeout(() => { removeToast(id); }, duration));
}

/** Keep a toast up while the person is reading or using it. */
export function holdToast(id: string): void {
  const release = timers.get(id);
  if (!release) return;
  release();
  timers.delete(id);
}

/** Restart a held toast's full dismiss delay. */
export function releaseToast(id: string): void {
  const toast = toasts.find((t) => t.id === id);
  if (toast) startTimer(id, toast.duration);
}

export function removeToast(id: string): void {
  holdToast(id);
  toasts = toasts.filter((t) => t.id !== id);
}

/** Test-only: no toasts, no dismiss timers, ids from the start. */
export function resetToastsForTest(): void {
  for (const release of timers.values()) release();
  timers.clear();
  toasts = [];
  nextId = 0;
}
