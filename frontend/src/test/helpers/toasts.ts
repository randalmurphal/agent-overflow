// Dismisses every toast on screen, as closing each one does, for a test
// that reads a later step's toasts on their own.
import { getToasts, removeToast } from '../../lib/stores/toast.svelte';

export function dismissToasts(): void {
  for (const toast of getToasts()) removeToast(toast.id);
}
