// Drops an expected failure, for a reason the caller must name. It imports
// nothing, so any module can use it. A failure nobody else reports goes
// through `reportedAction` or `backgroundAction` (`stores/reportedAction.ts`)
// instead; `lib/swallowedFailures.static.test.ts` refuses a bare
// `.catch(() => {})` or an empty `catch {}`.

/**
 * Why a failure may be dropped here:
 * - `owner-reports`: the callee already put the failure on screen (a pane
 *   or inline error) before failing; the failure only tells callers that
 *   await it.
 * - `observed-elsewhere`: another owner observes and reports this
 *   promise's outcome; this site only waits for it to settle.
 * - `best-effort`: an optional write or cleanup (a local cache, a listener
 *   on an object going away) whose failure leaves nothing the person relies
 *   on wrong.
 */
export type IgnoredFailure = 'owner-reports' | 'observed-elsewhere' | 'best-effort';

/**
 * Resolves once `work` settles; never rejects. `work` is a promise, or a
 * function that is called at once and whose synchronous throw or returned
 * promise's rejection is dropped. Nothing to wait for resolves at once.
 */
export async function ignoreRejection(
  work: PromiseLike<unknown> | (() => unknown) | null | undefined,
  reason: IgnoredFailure,
): Promise<void> {
  void reason;
  try {
    await (typeof work === 'function' ? work() : work);
  } catch {
    // Dropped for `reason`.
  }
}

/** A synchronous result: a promise here would reject where nothing catches it. */
type Synchronous<R> = R extends PromiseLike<unknown> ? never : R;

/**
 * Runs synchronous `run` and drops what it throws, for `reason`. A
 * function that returns a promise does not compile; use `ignoreRejection`.
 */
export function ignoreThrow<R>(run: () => Synchronous<R>, reason: IgnoredFailure): void {
  void reason;
  try {
    run();
  } catch {
    // Dropped for `reason`.
  }
}
