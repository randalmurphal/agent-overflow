// Renderer memory trim — the input-quiet half of the pipeline in
// app_webview_trim.go.
//
// Blink only decommits its pooled Oilpan pages on a memory-reducing GC,
// which it triggers on page-hide or OS memory pressure. An always-visible
// desktop window gets neither, so the renderer parks at its high-water
// mark for hours (measured 2026-08-25: 5 idle hours flat at ~293MB with
// ~20MB live). This module reports "the user is not interacting" to the
// backend, which is the only side that knows whether a provider turn is
// streaming; when both are true it directs the process owning the webview
// to force one memory-reducing GC (CDP HeapProfiler.collectGarbage).
//
// The threshold is short on purpose. The GC's whole cost is one ~58ms
// main-thread stall (soak A/B 2026-08-25: -25.5MB private on a 127MB
// renderer, one 58ms gap, zero LoAF; pressure signals returned nothing),
// so the trim fires in the first quiet window AFTER EVERY TURN rather
// than waiting out a coffee break — active sessions return to floor
// between turns instead of ratcheting until the user walks away. Sending
// a message is input (resets the clock) and the turn itself makes the
// backend answer "skipped", so the earliest fire is ~10s after the last
// turn completed with hands off the input. The backend's 4-minute floor
// is the pacer; the stall budget is one 58ms hit per floor interval,
// always with no turn running and no input for 10s.
//
// "Quiet" is three facts, not two: no input here, no provider turn on
// the backend, AND no pane still draining its reveal queue. The drain
// outlives `turn_completed` by ten seconds or more, and a reader
// watching text glide in has hands off the input by definition — so
// input silence plus turn-complete is exactly the window where a GC
// stall lands mid-glide and reads as a stutter (live 1h capture
// 2026-08-26: the trim's 30-58ms stalls on a 5s wall grid, one per
// 5-6min quiet window, several mid-drain). The drain read is the same
// cheap pane-registry fold the harness drain probe uses; a draining
// pane skips the attempt WITHOUT stamping the floor, so the trim lands
// on the first check after the reader has actually seen the stream.
//
// The same quiet window releases cold frontend caches on every platform
// (`trimColdCaches`). Only Windows WebView2 has the CDP relay for the
// forced GC; elsewhere the backend answers "unsupported" and the cache
// release alone remains, collected by the engine's own incremental GC.
//
// The cache release has its own, shorter pacing. It is due after new
// input OR new streamed frames (`utils/cacheActivity.ts`) since the last
// release, at most once a minute, and only once frames have been quiet
// for half a minute: an unattended turn brings no input, yet fills the
// caches as much as an attended one. The GC request waits only for the
// input threshold's quiet after the last frame, so it still lands ~10s
// after a turn ends, and a release with anything new to release runs
// right before it whatever the half-minute gate says.
//
// Cost while active: four passive listeners doing one timestamp
// assignment, and one comparison every few seconds. No per-event
// allocation, no reactive state.
import { RequestWebviewMemoryTrim } from './bindings';
import { isMethodUnavailableError } from './transportStatus.svelte';
import { runMode } from '../transport/runMode';
import { hasScope, pageGrantsResolved } from '../transport/scopes';
import { revealDrainStats } from './revealDrainProbe';
import { trimColdCaches } from './idleCacheTrim';
import { cacheActivityCount } from '../utils/cacheActivity';
import { createLifetime, type Lifetime } from '../utils/lifetime';

/** Input silence before a trim request. A pause this long means reading,
 * not typing; a 58ms GC stall under a still hand is invisible. */
export const IDLE_TRIM_THRESHOLD_MS = 10_000;

/** Floor between two requests while idleness persists. The backend keeps
 * its own floor (webviewTrimMinInterval) below this, so pacing here is a
 * courtesy, not the guard. Only stamped on accepted/no-activity/recent
 * replies; an active-turn skip uses the shorter retry below so the trim
 * still lands promptly once the turn finishes. */
export const IDLE_TRIM_REATTEMPT_MS = 5 * 60_000;

/** Retry delay after the backend skips a trim because a provider turn is
 * still active. Short enough that the trim lands shortly after the turn
 * completes instead of locking out for the full 5-minute floor. */
export const IDLE_TRIM_ACTIVE_TURN_RETRY_MS = 10_000;

/** Floor between two local cache releases. A release costs a couple of
 * milliseconds and forces no GC, so it may run far more often than the
 * GC request. */
export const LOCAL_TRIM_COOLDOWN_MS = 60_000;

/** Quiet after the last streamed frame before a cache release or a GC
 * request: a turn's frames arrive in bursts, and a release between two
 * bursts would drop entries the next burst reads again. */
export const LOCAL_TRIM_ACTIVITY_QUIET_MS = 30_000;

/** Maximum time cold frontend caches may stay un-trimmed under sustained
 * streaming. Once this ceiling elapses since the first streamed frame after
 * the last local trim, cold caches trim without waiting for frame/input quiet
 * (and without issuing the forced GC RPC, so active streaming never sees a GC
 * stall). Normal non-streaming interaction still waits for an input-quiet pause. */
export const LOCAL_TRIM_MAX_WAIT_MS = 120_000;

/** How often idleness is re-evaluated. Must stay below the threshold or
 * short quiet windows are missed entirely. */
export const IDLE_TRIM_CHECK_MS = 5_000;

/** The complete "user is interacting" event set. pointermove is included
 * deliberately: a reader keeping a hand on the mouse is present, and a
 * trim under a moving cursor is exactly the hitch this gate exists to
 * avoid. All passive, all capture (nothing downstream can swallow them). */
const INPUT_EVENTS = ['pointerdown', 'pointermove', 'keydown', 'wheel'] as const;

/**
 * Install the idle detector. Two legs share it:
 *
 * - The passive leg runs on every page: the first quiet check after new
 *   input or streamed frames releases cold frontend caches
 *   (`trimColdCaches`) so the engine's own GC reclaims them. It forces no
 *   GC.
 * - The GC leg asks the backend for a forced memory-reducing GC. Only the
 *   desktop's own screen sends it: a `--connect` client's or a remote
 *   browser's idleness says nothing about the desktop renderer, and the
 *   RPC is host-scoped. A backend that answers "unsupported" (no CDP relay:
 *   macOS, Linux) or refuses the method turns the GC leg off for the page;
 *   the passive leg stays armed.
 *
 * Returns an idempotent stop that removes every listener and timer.
 */
export function startIdleMemoryTrim(): () => void {
  const life = createLifetime();
  // Two axes decide the GC leg, both needed. `runMode` is the process-boot
  // fact: a --connect stub trims the wrong renderer. Host presence is
  // authorization, and a remote LAN browser boots with mode 'local' too, so
  // only the manifest's locality marks it. The manifest is fetched by the
  // WS client, which connects after App mounts, so `hasScope('host')` read
  // now would answer the placeholder "no" (2026-09-03: zero renderer GCs in
  // an hour on the merged build). Until the answer lands the detector
  // waits, so a GC-capable page keeps its trim-then-GC pairing.
  const gc: GcLeg = { state: runMode() === 'local' ? 'pending' : 'off' };
  if (gc.state === 'pending') {
    void pageGrantsResolved().then(() => {
      gc.state = hasScope('host') ? 'on' : 'off';
    });
  }
  installIdleMemoryTrim(life, gc);
  return life.dispose;
}

/** Whether this page sends the GC request. `pending` until the manifest
 * answers locality; `off` for good once it says no or the backend refuses. */
interface GcLeg {
  state: 'pending' | 'on' | 'off';
}

const INPUT_LISTENER_OPTIONS = { passive: true, capture: true };

/** Runs until `life` is disposed. */
function installIdleMemoryTrim(life: Lifetime, gc: GcLeg): void {
  let lastInputAt = Date.now();
  let lastAttemptAt = 0;
  let lastLocalTrimAt = 0;
  let retryAfterAt = 0;
  let inFlight = false;
  // When streamed frame activity first arrived since the last local cache
  // trim; 0 when no streamed frames have landed since the last trim.
  let streamDirtySinceAt = 0;
  // When the backend last ACCEPTED a trim from this page. The input fact
  // sent with each request — "did input land after that" — is this side's
  // half of the backend's activity gate: with no input here and no provider
  // turn there, the renderer is already at floor and the backend answers
  // "skipped-no-activity" instead of forcing a ~50ms GC stall that
  // reclaims nothing (717 of those in one overnight window, 2026-08-26).
  let lastTrimAcceptedAt = 0;

  // When a streamed frame was last seen: the activity count is sampled on
  // each check, so this is late by at most one check interval.
  let seenActivity = cacheActivityCount();
  let lastActivityAt = 0;

  const onInput = () => {
    lastInputAt = Date.now();
  };
  for (const name of INPUT_EVENTS) {
    life.listen(window, name, onInput, INPUT_LISTENER_OPTIONS);
  }

  const activityQuiet = (now: number): boolean =>
    now - lastActivityAt >= LOCAL_TRIM_ACTIVITY_QUIET_MS;
  // Whether any new input or streamed frame landed since the last local trim
  // (or no local trim has run yet). Checked without the cooldown when a GC
  // request is about to fire so Windows GC always has a fresh release ahead of it.
  const localTrimHasWork = (): boolean =>
    lastLocalTrimAt === 0 || lastInputAt >= lastLocalTrimAt || lastActivityAt >= lastLocalTrimAt;
  // Local cache trims are gated on input or streamed frames since the last
  // LOCAL trim (not backend acceptance), so long active turns returning
  // skipped-active-turn and overnight idle never repeat cache trimmers
  // with nothing new to release.
  const localTrimPending = (now: number): boolean =>
    localTrimHasWork() && now - lastLocalTrimAt >= LOCAL_TRIM_COOLDOWN_MS;
  const localTrimDue = (now: number): boolean => localTrimPending(now) && activityQuiet(now);
  // Sustained streaming cannot starve cold-cache eviction past
  // LOCAL_TRIM_MAX_WAIT_MS (even if the user is also moving the pointer).
  const localTrimOverdue = (now: number): boolean =>
    gc.state !== 'pending'
    && lastActivityAt >= lastLocalTrimAt
    && streamDirtySinceAt > 0
    && now - streamDirtySinceAt >= LOCAL_TRIM_MAX_WAIT_MS
    && now - lastLocalTrimAt >= LOCAL_TRIM_COOLDOWN_MS;
  // Frames quiet for the input threshold, as input is: the GC lands in the
  // first quiet window after a turn, not half a minute later.
  const requestDue = (now: number): boolean =>
    gc.state === 'on'
    && now >= retryAfterAt
    && now - lastAttemptAt >= IDLE_TRIM_REATTEMPT_MS
    && now - lastActivityAt >= IDLE_TRIM_THRESHOLD_MS;
  // Until the manifest answers whether the GC leg is on, neither leg runs,
  // so a GC-capable page's first GC follows a cache release.
  const due = (now: number): boolean =>
    gc.state !== 'pending' && (localTrimDue(now) || requestDue(now));

  const check = async () => {
    const activity = cacheActivityCount();
    if (activity !== seenActivity) {
      seenActivity = activity;
      const now = Date.now();
      lastActivityAt = now;
      if (streamDirtySinceAt === 0) streamDirtySinceAt = now;
    }
    if (inFlight) return;
    if (document.hidden) {
      // Background/occluded windows keep streaming into mounted panes without
      // input or visibilitychange events; enforce the max-wait local cache trim
      // ceiling in hidden mode without probing reveal drains or requesting the
      // visible-window forced GC RPC.
      const now = Date.now();
      if (localTrimOverdue(now)) {
        trimColdCaches('hidden');
        lastLocalTrimAt = now;
        streamDirtySinceAt = 0;
      }
      return;
    }
    let now = Date.now();
    const quietCandidate = now - lastInputAt >= IDLE_TRIM_THRESHOLD_MS && due(now);
    if (!quietCandidate && !localTrimOverdue(now)) return;
    // A pane mid-reveal means the reader is watching motion; a GC stall
    // there is a visible stutter, not an invisible pause. Skip the GC path
    // WITHOUT stamping the floor so the next 5s check retries — the GC lands
    // on the first quiet check after the drain, not a floor later. When only
    // the max-wait local trim ceiling fired while draining, run in `busy` mode
    // so cold caches still release without dropping live reveal spans.
    const drain = await revealDrainStats().catch(() => null);
    // A stop can land while the probe answers.
    if (life.disposed || document.hidden || inFlight) return;
    // Re-read the clocks: input may have landed during the await, and
    // the stamp must be the send time, not the pre-await time.
    now = Date.now();
    const draining = drain !== null && drain.draining > 0;
    const quietReady = !draining && now - lastInputAt >= IDLE_TRIM_THRESHOLD_MS && due(now);
    if (!quietReady) {
      if (localTrimOverdue(now)) {
        trimColdCaches(draining ? 'busy' : 'idle');
        lastLocalTrimAt = now;
        streamDirtySinceAt = 0;
      }
      return;
    }
    // Release cold unretained frontend caches BEFORE sending the trim RPC so
    // the objects are already unreachable when the backend emits webview:trim
    // -> CDP HeapProfiler.collectGarbage (and a late RPC reply can never run
    // cache trimmers after input resumes or the lifetime is disposed).
    // When `request` is due, bypass `LOCAL_TRIM_COOLDOWN_MS` so Windows GC
    // always gets a fresh release right ahead of it even if a max-wait trim
    // ran less than a minute earlier.
    const request = requestDue(now);
    if (localTrimHasWork() && (request || (now - lastLocalTrimAt >= LOCAL_TRIM_COOLDOWN_MS && activityQuiet(now)))) {
      trimColdCaches('idle');
      lastLocalTrimAt = now;
      streamDirtySinceAt = 0;
    }
    if (!request) return;
    inFlight = true;
    const inputSinceLastTrim = lastInputAt >= lastTrimAcceptedAt;
    // Captured before the round trip so input landing DURING it stays
    // "since the last trim" for the next request. `>=` because the idle
    // threshold guarantees the accepted request's own input was seconds
    // older than the marker — a same-millisecond timestamp can only be
    // input that landed after the accept.
    const requestedAt = now;
    RequestWebviewMemoryTrim(inputSinceLastTrim).then(
      (outcome) => {
        inFlight = false;
        if (outcome === 'requested') {
          lastTrimAcceptedAt = requestedAt;
          lastAttemptAt = requestedAt;
          retryAfterAt = 0;
        } else if (outcome === 'skipped-active-turn') {
          // Do not stamp the 5-minute floor when a turn blocked the trim;
          // retry promptly once the turn finishes.
          retryAfterAt = Date.now() + IDLE_TRIM_ACTIVE_TURN_RETRY_MS;
        } else if (outcome === 'unsupported') {
          // No forced GC on this platform (no CDP relay). The passive leg
          // stays armed.
          gc.state = 'off';
        } else {
          // 'skipped-no-activity' / 'skipped-recent': honor the normal floor.
          lastAttemptAt = requestedAt;
        }
      },
      (err: unknown) => {
        inFlight = false;
        if (isMethodUnavailableError(err)) {
          // Not the desktop webview after all (or an old backend). Final
          // for the GC leg; the passive leg stays armed.
          gc.state = 'off';
          return;
        }
        // Transient (reconnect window, timeout): stay armed, the next
        // check past the reattempt floor retries.
        lastAttemptAt = requestedAt;
      },
    );
  };
  life.interval(check, IDLE_TRIM_CHECK_MS);
}
