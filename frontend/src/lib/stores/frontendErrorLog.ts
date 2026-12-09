// The host's frontend error log (<configDir>/ui-trace/frontend-errors.jsonl),
// as the sink utils/frontendErrorCapture.ts persists captured lines through.

import { ReportFrontendErrorBatch } from './bindings';
import { isMethodUnavailableError } from './transportStatus.svelte';
import { isScopeRefusal } from '../transport/scopeRefusal';
import type { FrontendErrorSink } from '../utils/frontendErrorCapture';

export const frontendErrorLog: FrontendErrorSink = Object.freeze({
  append: (lines: string[]) => ReportFrontendErrorBatch(lines),
  // A backend without the method, or one that refuses this connection the
  // host scope, refuses every batch after this one too.
  refusesForever: (err: unknown) => isMethodUnavailableError(err) || isScopeRefusal(err),
});
