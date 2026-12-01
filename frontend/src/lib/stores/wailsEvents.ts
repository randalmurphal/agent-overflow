// Shared typed wrapper over the Wails runtime event bus.
//
// This lives in its own leaf module — at runtime it imports only
// `@wailsio/runtime`, the type import below being erased — so any store can
// subscribe to a backend-emitted event without importing the heavy
// `events.ts` handler module. Importing `events.ts` from a low-level
// store (e.g. gitStatusStore.svelte) would re-form the `events →
// thread.svelte → gitStatusStore → events` ESM cycle that previously
// corrupted `events.ts` init-order and silently dropped its handler
// registration. Subscribing through this leaf keeps those stores decoupled
// from the event graph.
//
// `events.ts` re-exports `wailsEventOn` so existing `./events` import sites keep
// their path; new low-level subscribers should import it from here directly.
import { Events } from '@wailsio/runtime';
// Type-only imports, so the leaf stays a runtime leaf: neither the WS client
// nor the generated event contract table is pulled into the module init graph.
import type { EventPayloadMap } from '../generated/eventContracts';
import type { EventOrigin } from '../transport/handle';
import type { TransportGap } from '../transport/wsClient';

/**
 * Every event channel a frontend subscriber can listen to, combining the
 * Go-generated server-to-client channels with the client-side synthetic
 * `transport:gap` marker emitted by `wsClient.ts`.
 */
export type ClientEventMap = EventPayloadMap & {
  'transport:gap': TransportGap;
};

export type ClientEventChannel = keyof ClientEventMap;

/**
 * Origin handed to a subscriber when the runtime delivered an event
 * without one. Stated as unknown rather than assumed to be the attached
 * backend: a client that ends up holding two connections must not read a
 * missing stamp as "mine".
 */
const UNKNOWN_EVENT_ORIGIN: EventOrigin = { backendId: '' };

/**
 * What the app's transports actually deliver. `@wailsio/runtime` is
 * replaced at build time (`lib/transport/runtime.ts`) and at test time
 * (the mock), but the VENDORED package is what type-checks this file, and
 * its `WailsEvent` predates the origin stamp both replacements set. This
 * is the one place the two meet, so the narrowing lives here rather than
 * as an augmentation of a vendored type nobody else reads.
 */
interface DeliveredEvent {
  data: unknown;
  origin?: EventOrigin;
  sequence?: number;
  replayed?: boolean;
}

/**
 * Subscribes to a backend-emitted Wails event and returns an unsubscribe fn.
 *
 * Unwraps the runtime envelope so the handler receives the inner Go payload
 * directly. The transport (wsClient.ts) is payload-agnostic and already hands
 * `ev.data` through as the bare payload, so this is purely an unwrap + a single
 * import path for subscribers.
 *
 * Per-channel gap detection lives in the transport, not here: the wsClient
 * surfaces gaps via the synthetic `transport:gap` channel and the `gap:true`
 * flag on `event` frames. Subscribers that care about gap recovery consume that
 * channel directly rather than re-implementing seq tracking.
 *
 * The handler's second argument is the connection the event arrived on
 * (docs/specs/remote-access.md §10, "event fan-out carries connection
 * origin"). Every subscriber today serves one backend and ignores it;
 * the stores that will have to tell two backends apart read it instead of
 * being re-plumbed when a second connection attaches. Passed as an
 * argument rather than folded into the payload so no channel's shape
 * changes and nothing has to be unwrapped.
 *
 * The third argument is the frame's transport sequence on its channel,
 * absent for a delivery the transport did not sequence. A subscriber that
 * fences frames against a cut taken over RPC reads it
 * (`stores/eventsItemStream.ts`).
 *
 * The fourth, `replayed`, marks a frame the transport delivered out of its
 * RECONNECT REPLAY window rather than as it happened. A subscriber that
 * converges state must ignore it — applying a replayed row is exactly what
 * replay is for — and only a subscriber that INTERRUPTS a person has any
 * business reading it, because for those the same frame means two different
 * things. `stores/browserNotificationPresenter.svelte.ts` is the one such
 * consumer today: it re-raises a replayed banner (the tag replaces it, so a
 * duplicate costs nothing) and plays no cue for one, because a cue names a
 * moment and a replayed moment has already passed. False means live, which
 * is also the answer a transport that never buffered gives.
 */
export function wailsEventOn<K extends ClientEventChannel>(
  name: K,
  handler: (data: ClientEventMap[K], origin: EventOrigin, sequence: number | undefined, replayed: boolean) => void,
): () => void {
  return Events.On(name, (ev) => {
    const delivered = ev as DeliveredEvent;
    handler(
      delivered.data as ClientEventMap[K],
      delivered.origin ?? UNKNOWN_EVENT_ORIGIN,
      delivered.sequence,
      delivered.replayed === true,
    );
  });
}
