import { addErrorToast } from './toast.svelte';
import { errString } from '../utils/errors';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';

// Runs an action whose failure must be observable, so a call site never
// hand-rolls try/catch/toast or drops a rejection. Neither helper rejects
// for the action's failure: a caller can `void` it, or await it and
// continue (clear a busy flag, reload) whatever the outcome. A throw while
// reporting (a caller's `expected`) rejects, and reaches the page's
// unhandled-rejection capture.
//
// - `reportedAction`: something the person asked for. A failure is an
//   error toast that carries the error (details, copy report, a paired
//   computer's refusal wording).
// - `backgroundAction`: work nobody is waiting on. A failure is a console
//   warning plus a frontend diagnostic.
// - `ignoreRejection` and `ignoreThrow` (`../utils/ignoreFailure.ts`): an expected
//   failure dropped for a named reason.
//
// The toast and diagnostic stores load the bindings and the transport, so
// no module this one loads may import it back
// (`lib/swallowedFailures.static.test.ts`).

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
    if (options.expected?.(err)) return;
    addErrorToast(`${what}: ${errString(err)}`, err);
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
    console.warn(label, err);
    reportFrontendDiagnostic(label, errString(err));
  }
}
