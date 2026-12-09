import type { ThreadActionCtx } from './threadRowActions';
import { createStore } from '../utils/store.svelte';

export type ThreadActionConfirmationKind = 'archive' | 'delete';

export interface ThreadActionConfirmation {
  kind: ThreadActionConfirmationKind;
  ctx: ThreadActionCtx;
}

const store = createStore();
const pendingConfirmation = store.raw<ThreadActionConfirmation | null>(() => null);

export function getPendingThreadActionConfirmation(): ThreadActionConfirmation | null {
  return pendingConfirmation.current;
}

export function requestThreadActionConfirmation(
  kind: ThreadActionConfirmationKind,
  ctx: ThreadActionCtx,
): void {
  pendingConfirmation.current = { kind, ctx };
}

export function clearThreadActionConfirmation(): void {
  pendingConfirmation.current = null;
}
