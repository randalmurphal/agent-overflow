// The transport a call is routed through, resolved rather than imported.
//
// Every RPC and every event subscription in this app lands on a
// connection, and the layers that issue them used to reach the `wsClient`
// singleton by importing it. That is the assumption a second attached
// backend breaks, and it breaks it in every one of those layers at once,
// which is why the seam landed before the feature did
// (docs/specs/remote-access.md §10: "`bindings.ts` routes RPCs through a
// resolvable transport handle rather than importing a singleton").
//
// Phase 7 gives the seam its parameter. `resolveTransport(backendId)`
// answers the handle for one attached backend; omitting the argument
// answers the page's own — which is what every existing call site means
// and why none of them had to change. The registry behind it is
// ./backends.ts, and the layers above (the generated bindings, the
// runtime shim, the event hub) still do not know it exists.
//
// Cost is one Map lookup per RPC and no allocation. `origin` is rebuilt
// only when a backend's identity moves, so a fan-out that stamps every
// event with it pays a string compare, never a new object.

import { HOME_BACKEND, type BackendKey } from './backendKey';
import { backendById, type EventOrigin, type TransportHandle } from './backends';

// Declared in ./backends.ts, which builds every handle; this module only resolves them.
export type { EventOrigin, TransportHandle };

/**
 * The transport to route through.
 *
 * Omitted means the home connection. An explicit unknown target is an
 * error: a disappeared computer must never turn a path-based mutation into
 * an action against another computer's filesystem.
 *
 * The argument accepts either spelling of a backend — its registry id or
 * its live UUID off an event's origin stamp — because both are in the
 * registry's index.
 */
export function resolveTransport(backendId: BackendKey = HOME_BACKEND): TransportHandle {
  const backend = backendById(backendId);
  if (!backend) throw new Error('The selected computer is no longer connected. Choose a computer and try again.');
  return backend.handle;
}
