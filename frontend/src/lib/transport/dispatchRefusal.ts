import { errString } from '../utils/errors';
// The refusals a computer's dispatcher gives before any method runs: a call
// it does not have (`method_not_found`) and a call whose arguments it cannot
// read (`bad_params`). Neither ran, and the page and the computer were often
// built from different releases.
//
// Who refused is never inferred from the code. A dispatcher marks its own
// refusal with the frame's `dispatch` field (internal/dispatchrefusal's
// Refusal); a failure a method returned never carries it, whatever its code.
// A field whose kind this page does not know reads as no field. A computer
// passing on another computer's refusal (`forwardedRefusal`) sends
// `remote_unsupported` and keeps its message. Anything else is shown as sent.
//
// Every RPC refusal becomes a `TransportError` (./wsClient.ts). For a
// dispatcher refusal it captures the refusing computer's facts when the
// frame is accepted (`captureRefusingComputer`), and its message is the
// sentence `dispatchRefusalMessage` builds from them when the message is
// first read. What did not fit stays as the error's `cause`, which Details
// and a copied report list.
//
// The two sentences here are complete on their own, so an entry point,
// worker or test that never installs a wording still says what happened.
// They are generated from internal/dispatchrefusal. The app installs a
// wording (stores/versionMismatch.ts) that names the computer and says what
// the page knows about the versions.

import type { BackendKey } from './backendKey';
import { createStore } from '../utils/store.svelte';
import {
  DISPATCH_REFUSAL_UNREADABLE,
  DISPATCH_REFUSAL_UNSUPPORTED,
} from '../generated/dispatchRefusalConstants';

export const UNSUPPORTED_SENTENCE = DISPATCH_REFUSAL_UNSUPPORTED;
export const UNREADABLE_SENTENCE = DISPATCH_REFUSAL_UNREADABLE;

/** `unsupported`: no such call there. `unreadable`: its arguments did not fit. */
export type DispatchRefusalKind = 'unsupported' | 'unreadable';

/** The frame's `dispatch` field, as read. */
export interface DispatchMark {
  readonly kind: DispatchRefusalKind;
  /** The method, for an unreadable refusal. */
  readonly method?: string;
  /** The 1-based argument that did not decode; absent for a wrong count. */
  readonly param?: number;
  /** What did not fit, from the dispatcher's closed set of shapes. */
  readonly problem?: string;
}

const MAX_METHOD = 128;
const MAX_PROBLEM = 160;

/** The `dispatch` field of a frame, or undefined when it is absent or malformed. */
export function parseDispatchMark(raw: unknown): DispatchMark | undefined {
  if (raw === null || typeof raw !== 'object') return undefined;
  const { refusal, method, param, problem } = raw as Record<string, unknown>;
  if (refusal !== 'unsupported' && refusal !== 'unreadable') return undefined;
  if (refusal === 'unsupported') return { kind: 'unsupported' };
  return {
    kind: 'unreadable',
    method: typeof method === 'string' && method.length > 0 && method.length <= MAX_METHOD ? method : undefined,
    param: typeof param === 'number' && Number.isInteger(param) && param > 0 && param <= 64 ? param : undefined,
    problem: typeof problem === 'string' && problem.length > 0 && problem.length <= MAX_PROBLEM ? problem : undefined,
  };
}

/** What did not fit, as internal/dispatchrefusal's Diagnostic says it, or ''. */
export function dispatchDiagnostic(mark: DispatchMark): string {
  if (mark.kind !== 'unreadable' || mark.method === undefined) return '';
  const what = mark.param === undefined ? mark.method : `${mark.method} argument ${mark.param}`;
  return mark.problem === undefined ? `${what} could not be read` : `${what}: ${mark.problem}`;
}

/**
 * Which dispatcher refusal a wire error carries, or null for a method's own
 * failure (or an unknown refusal kind from a later release).
 */
export function dispatchRefusalKind(mark: DispatchMark | undefined): DispatchRefusalKind | null {
  return mark?.kind ?? null;
}

/**
 * The code a computer answers when the computer it called for this page
 * refused the call (internal/app/app_remote_errors.go,
 * internal/attachedbackends/agent.go). Its message names that computer and
 * says what to do.
 */
export const REMOTE_UNSUPPORTED_CODE = 'remote_unsupported';

/**
 * Whether a frame without the `dispatch` mark is a computer passing on
 * another computer's refusal of the call (`remote_unsupported`), whose
 * message is already complete.
 */
export function forwardedRefusal(code: unknown, mark: DispatchMark | undefined): boolean {
  return mark === undefined && code === REMOTE_UNSUPPORTED_CODE;
}

/** The computer that refused, as it was when its refusal arrived. */
export interface RefusingComputer {
  readonly backend: BackendKey;
  /** Its name then, or null when it was no longer attached. */
  readonly name: string | null;
  /** The release its connection's hello reported then, or ''. */
  readonly version: string;
}

/**
 * The app's wording (stores/versionMismatch.ts). `capture` reads the
 * refusing computer's facts when its frame is accepted; `word` builds the
 * sentence from them when the message is first read, or answers null for
 * the sentence above. Both are synchronous and free of I/O.
 */
export interface DispatchRefusalWording {
  capture(backend: BackendKey): RefusingComputer;
  word(kind: DispatchRefusalKind, computer: RefusingComputer): string | null;
}

/** Where a wording failure is reported (utils/frontendErrorCapture.ts). */
export type DispatchRefusalDiagnosticsSink = (message: string, detail: string) => void;

// A test that installs its own wording, or none, leaves the next test the
// app's again (testResets.ts installs it before each test that loads it).
const store = createStore();
const wording = store.value<DispatchRefusalWording | null>(() => null);
let diagnosticsSink: DispatchRefusalDiagnosticsSink | null = null;

/** Installed once at boot by `src/main.ts`; null uninstalls (tests). */
export function installDispatchRefusalWording(next: DispatchRefusalWording | null): void {
  wording.current = next;
}

export function setDispatchRefusalDiagnosticsSink(sink: DispatchRefusalDiagnosticsSink | null): void {
  diagnosticsSink = sink;
}

/**
 * The refusing computer's facts now, for the frame just accepted from
 * `backend`. Never throws: a capture that fails is reported and leaves no
 * name, which words the refusal with the sentences above.
 */
export function captureRefusingComputer(backend: BackendKey): RefusingComputer {
  if (wording.current !== null) {
    try {
      return wording.current.capture(backend);
    } catch (err) {
      report(err);
    }
  }
  return { backend, name: null, version: '' };
}

/**
 * What a person reads for a refusal of `kind` by `computer`. Never throws:
 * a wording that fails is reported and the sentence above stands in for it.
 */
export function dispatchRefusalMessage(kind: DispatchRefusalKind, computer: RefusingComputer): string {
  const fallback = kind === 'unsupported' ? UNSUPPORTED_SENTENCE : UNREADABLE_SENTENCE;
  if (wording.current === null) return fallback;
  try {
    return wording.current.word(kind, computer) || fallback;
  } catch (err) {
    report(err);
    return fallback;
  }
}

// A wording failure goes to the diagnostics sink, and to the console when
// the sink is missing or fails too.
function report(err: unknown): void {
  try {
    if (diagnosticsSink === null) throw new Error('no diagnostics sink is installed');
    diagnosticsSink('transport: dispatch refusal wording failed', errString(err));
  } catch (sinkErr) {
    console.error('transport: dispatch refusal wording failed', err, sinkErr);
  }
}
