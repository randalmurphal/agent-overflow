import type { CapturedError } from './errorReports.svelte';

/** A failure shown on the surface that caused it. */
export interface PRManageError {
  readonly message: string;
  readonly captured: CapturedError;
}
