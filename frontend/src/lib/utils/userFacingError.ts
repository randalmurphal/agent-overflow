// userFacingError trims Go wrap chains, drops UUIDs, and normalizes
// connection / shutdown errors so toasts read like product strings,
// not log lines. Call from every catch path that hands an error to
// addToast.
//
// The Go wrap convention is `outer: middle: inner`; the inner segment
// is usually the message the user actually needs. We keep the last
// segment unless it's so short (<= 6 chars) that dropping the prefix
// would lose useful context — e.g. `bad request: timeout` reduces to
// `Timeout.` after capitalisation, which is fine, but `db: i/o` would
// reduce to `I/o.`, which loses the cause.
//
// UUIDs are stripped: nobody hand-types a thread id, and surfacing them in
// a toast just adds visual noise. The `\s*` before the UUID is intentional
// so `for thread <uuid>` collapses to `for thread` rather than `for thread `
// with a trailing space, and quotes around one go with it. A UUID that is
// a path segment stays, or the folder a message names would break. The full text stays in the error's report
// (errorReport.ts), which is where a person reads ids.
//
// A backend failure that carries its wrap chain (TransportError.detail)
// reads from the chain's innermost layer instead of re-splitting the
// message, which the transport clamps. A reviewed message
// (errorsx.Public) is already the sentence to show and is not split.

import { scopeRefusalMessage } from '../transport/scopeRefusal';
import { DisconnectedError, TransportError } from '../transport/wsClient';

// Codes whose message is internal prose rather than a reviewed sentence.
const UNREVIEWED_CODES = new Set(['method_error', 'internal', 'temporarily_unavailable']);

/** What an error that says nothing usable reads as. */
export const UNKNOWN_REASON = 'Something went wrong.';

export function userFacingError(err: unknown, fallback = UNKNOWN_REASON): string {
  if (err === null || err === undefined) return fallback;
  // Authorization refusals carry the missing capability as a wire FIELD
  // (scope_required / step_up_required), and the one presentation module
  // phrases it — running those through the wrap-trimmer below would
  // instead surface the tail of a server sentence and drift per surface.
  const refusal = scopeRefusalMessage(err);
  if (refusal !== null) return refusal;
  // The connected computer's dispatcher refused the call: the transport
  // already wrote the whole sentence (transport/dispatchRefusal.ts), and a
  // computer's name in it may hold a colon or an id the trimming below
  // would cut.
  if (err instanceof TransportError && err.dispatchRefusal !== undefined) return err.message;
  // A computer passing on another computer's refusal: its message names
  // that computer and says what to do, so it is shown whole.
  if (err instanceof TransportError && err.forwardedRefusal) return err.message;
  // A computer's connection failed: the transport worded the sentence that
  // names it (transport/disconnectWording.ts). The trimming below would cut
  // a name holding a colon, and for an error built without a backend it
  // would keep only the cause, which never says which computer.
  if (err instanceof DisconnectedError && err.backend !== undefined) return err.message;
  let raw = '';
  if (err instanceof Error) {
    raw = err.message;
  } else if (typeof err === 'string') {
    raw = err;
  } else if (typeof err === 'object') {
    const maybe = (err as { message?: unknown }).message;
    if (typeof maybe === 'string') {
      raw = maybe;
    } else {
      raw = String(err);
    }
  } else {
    raw = String(err);
  }
  if (!raw) return fallback;
  const detail = err instanceof TransportError ? err.detail : undefined;
  if (detail) {
    // A reviewed message is shown whole; internal prose reads from the
    // innermost cause.
    if (UNREVIEWED_CODES.has((err as TransportError).code)) {
      raw = detail.chain.at(-1) ?? 'The backend could not complete this request';
    }
  } else {
    const parts = raw.split(/:\s+/);
    if (parts.length > 1 && parts[parts.length - 1].length > 6) {
      raw = parts[parts.length - 1];
    }
  }
  raw = raw.replace(/(?<![\\/])\s*"?[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"?/gi, '');
  raw = raw.trim();
  if (!raw) return fallback;
  return asSentence(raw);
}

// asSentence is how error text reads wherever it is shown: Go error strings
// start lowercase and carry no closing punctuation, so the first letter is
// capitalised and a period added unless the text already ends a sentence.
export function asSentence(text: string): string {
  const sentence = text.charAt(0).toUpperCase() + text.slice(1);
  return /[.!?]$/.test(sentence) ? sentence : `${sentence}.`;
}
