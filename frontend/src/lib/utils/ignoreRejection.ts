// Waits for a promise to settle and discards its rejection, for a reason
// the caller must name. It imports nothing, so any layer can use it,
// `lib/transport/` included. A failure nobody else reports goes through
// `reportedAction` or `backgroundAction` (`utils/reportedAction.ts`)
// instead; `lib/swallowedFailures.static.test.ts` refuses a bare
// `.catch(() => {})` or an empty `catch {}`.

/**
 * Why a rejection may be dropped here:
 * - `owner-reports`: the callee already put the failure on screen (a pane
 *   or inline error) before rejecting; the rejection only tells callers
 *   that await it.
 * - `observed-elsewhere`: another owner observes and reports this
 *   promise's outcome; this site only waits for it to settle.
 */
export type IgnoredRejection = 'owner-reports' | 'observed-elsewhere';

/** Resolves once `promise` settles (at once when there is none); never rejects. */
export async function ignoreRejection(
  promise: PromiseLike<unknown> | null | undefined,
  reason: IgnoredRejection,
): Promise<void> {
  void reason;
  try {
    await promise;
  } catch {
    // Discarded for `reason`.
  }
}
