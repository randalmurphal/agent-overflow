// The thread tools' request states a request never leaves once it reaches
// one (threadtools.Request* in Go). The request ledger
// (GetThreadRequestStates) and a tool reply spell them the same.
const SETTLED_STATES = new Set(['replied', 'finished', 'errored', 'cancelled', 'interrupted', 'expired', 'refused']);

/** Whether a request state is one the request will not leave. */
export function isSettledRequestState(state: string): boolean {
  return SETTLED_STATES.has(state);
}
