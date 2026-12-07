import { addErrorToast } from '../stores/toast.svelte';
import { errString } from './errors';
import { reportFrontendDiagnostic } from './frontendErrorCapture';

// Runs an action whose failure must be observable, so a call site never
// hand-rolls try/catch/toast or drops a rejection. Neither helper rejects:
// a caller can `void` it, or await it and continue (clear a busy flag,
// reload) whatever the outcome.
//
// - `reportedAction`: something the person asked for. A failure is an
//   error toast that carries the error (details, copy report, a paired
//   computer's refusal wording).
// - `backgroundAction`: work nobody is waiting on. A failure is a console
//   warning plus a frontend diagnostic.
// - `ignoreRejection` (`./ignoreRejection.ts`): a rejection already
//   reported by its owner.
//
// The toast and diagnostic stores reach `transport/wsClient.ts` through
// the bindings, so transport code and those stores never import this
// module (`lib/swallowedFailures.static.test.ts`); the transport reports
// through its injected diagnostics sink.

/**
 * Runs `run` (synchronous or async) and toasts `${what}: <error>` when it
 * throws, unless `expected` says the error is not a failure (a dismissed
 * prompt, an abort).
 */
export async function reportedAction(
  what: string,
  run: () => unknown,
  options: { expected?: (err: unknown) => boolean } = {},
): Promise<void> {
  try {
    await run();
  } catch (err) {
    try {
      if (options.expected?.(err)) return;
      addErrorToast(`${what}: ${errString(err)}`, err);
    } catch (reportErr) {
      console.error(what, err, reportErr);
    }
  }
}

/**
 * Runs `run` (synchronous or async) and records a diagnostic when it
 * throws. `label` must be a constant: it is the diagnostic's dedupe
 * signature, and the error's text goes in its detail.
 */
export async function backgroundAction(label: string, run: () => unknown): Promise<void> {
  try {
    await run();
  } catch (err) {
    try {
      console.warn(label, err);
      reportFrontendDiagnostic(label, errString(err));
    } catch (reportErr) {
      console.error(label, err, reportErr);
    }
  }
}
