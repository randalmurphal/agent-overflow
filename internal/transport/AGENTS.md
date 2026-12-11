# transport/

This package implements the HTTP and WebSocket protocol shared by the embedded
webview, `agent-overflow --connect`, remote browsers, the CLI RPC surface, and
attached backends. See
[transport.md](../../docs/architecture/transport.md) for protocol mechanics and
[remote-access.md](../../docs/specs/remote-access.md) for the trust model.

## Package boundary

Transport owns listeners, HTTP routes, WebSocket framing, credential carriers,
request dispatch, authorization metadata, event replay, and live-connection
teardown. Callers inject ports, certificates, backend identity, session checks,
and receivers. Do not import `internal/identity` or `internal/store`; use the
narrow hooks in `Config`.

`Server.Start` returns after binding. Asynchronous serving failures arrive on
`Server.ServeErr()`. Every listener created by this package must go through
`bindListener`, including startup, fallback, and rebind. A rebind never closes
a socket bound to an address it still needs, because closing a listening
socket resets the connections queued on it. Auxiliary listeners are
already-owned transport endpoints and retain their documented local-only
restrictions.

TLS and cleartext HTTP share one bound address. Certificate selection is by
SNI: the configured canonical domain receives the domain certificate and every
other name receives the pinned self-signed certificate. Certificate swaps must
take effect on the next handshake without rebinding or dropping connections.
Explicit IPv4 addresses, including `0.0.0.0`, must bind as IPv4 for WSL relay
compatibility, and inside WSL a port-0 bind becomes an explicit bind of a
probed port (`ListenTCP`) so WSL 2.7.x virtioproxy forwards it to Windows.

## Routes and authorization

Every route on the mux belongs in `internal/surfaces`. Preserve the route's
locality, authentication, origin, scope, request-size, and rate-limit policy.
`/healthz` is the intentional unauthenticated exception and advertises
`protocolVersion` (absent means 1) so paired peers can classify wire-protocol
compatibility before minting tickets or dialing WebSockets. Activation gating
covers the rest of the handler, including credentials, transfers, bundles, and
WebSocket upgrades.

Ordinary SPA, authentication, attachment, bundle, and RPC responses use
`WriteSecurityHeaders` with the server-selected CSP. Preview proxy responses
are the explicit exception because their bytes and policy belong to the
development server.

Browser-facing credential failures use the documented non-disclosing HTTP
shape. RPC authorization failures use the wire error envelope. A method
failure answers with its own error text and wrap chain on every origin; a
panic's value stays in the log. Log each failure with a correlation ID and
return it as `ErrorDetail.ref` (see
[RPC failures](../../docs/architecture/transport.md#rpc-failures)).
Classify missing durable rows as `not_found`, distinct from
`method_not_found`.

Origin validation is part of browser authentication because cookies are not
port-scoped. Derive the scheme from the TLS state, not forwarding headers.
Requests without `Origin` remain eligible for the separate credential and peer
checks used by native clients.

The launch credential identifies one backend process. It is acceptable without
a durable session only for a kernel-reported loopback peer. Every off-host
WebSocket upgrade must name a live session whose binding admits that peer.
Apply the same session liveness, binding, and device-proof checks to every
credential carrier, including a redeemed single-use ticket.

Per-peer budgets on invitation, redemption, token, and ticket routes are part
of the protocol. Derive peer identity from the accepted socket unless a
specifically trusted proxy boundary has already established another source.

## RPC metadata and generation

Every exported bound method is a wire RPC. It requires `//ao:scope <name>` and
a route. `thread`, `project`, and `workspace` routes are inferred only from the
supported first-parameter shapes; all other methods declare
`//ao:route home|selected|all`. Home-parked methods keyed by an entity family
emit into `ROUTE_BY_ID_FAMILY` in `methodRoutes.ts` either by first-parameter
inference (`itemID`, `terminalID`, `subscriptionID`, `connectionID`) or via
`//ao:family <family>` / `//ao:family <family>:<field>`. Scope answers whether a
caller may act. Route answers which attached backend receives the call.

Fresh-confirmation operations also declare the supported step-up metadata and
must pass the runtime step-up check. A method that only serves remote access
declares `//ao:remote`; a build without remote access refuses it in the
dispatcher ([build without remote access](../../docs/architecture/noremote-build.md)).
A method that must remain callable across a `peer-outdated` wire protocol
mismatch (the service-update and step-up upgrade bridge) declares
`//ao:bridge`; methodgen emits the allowlist into both Go (`MethodMeta.Bridge`,
consumed by bridge contract tests) and TS (`BRIDGE_METHOD_IDS` /
`BRIDGE_METHOD_NAMES` / `isBridgeMethod`, enforced by `WSClient`). Method IDs
remain FNV-1a 32-bit hashes of `<package>.<typeName>.<methodName>` for Wails
compatibility.

A method whose server side can run past `DefaultMethodBudget` declares
`//ao:budget <duration>` covering it, and every client derives its wait from
that declaration (`ClientWait`, `rpcWaitMs`), never from a number of its
own ([method budgets](../../docs/architecture/transport.md#method-budgets)).

Run `make methodgen` after changing bound methods, scope or route vocabulary, or
generator inputs. Commit both generated outputs. If the generator learns a new
input, add it to its input manifest so cached tests remain valid.

Additional receivers widen the production RPC surface. Register only the
intended receiver and preserve stable package/type labels when moving its Go
implementation. Harness-only receivers remain local-only. `ReleasedMethods`
answers, with empty values, retired methods a previous-release window calls
outside the retired feature's own screens; nothing else belongs there.

## Events and connection state

Register every event channel with one `ChannelPolicy`. Scope, audience,
retention, entity filtering, and background behavior are policy, not emitter
choices. An unregistered channel is restricted to local clients and logged once
when its ring is created. When widening a channel's audience, recheck the scope
of every producer because receive exposure can turn a remotely callable
producer into a remote steering path. Keep the backend registry and frontend
channel mirrors aligned through their cross-language tests.

The per-channel ring is a bounded reconnect buffer. It is not durable history.
Default-retention rings also release frames older than `RingRetainFor`.
A cursor outside the current sequence space receives `gap:true`; clients then
reload authoritative state. Include `seq` even when it is zero. A full
subscriber buffer records the affected channel and announces the loss on the
next deliverable frame. Latest-only channels instead let the next value
supersede the dropped one.

Frames withheld by the watch set or lease are answered with per-connection
`watermark:true` event frames every `WatermarkEvery`, so the client cursor
keeps up with the head. A watermark follows every lower-seq frame queued for
the connection, is never recorded past an unannounced loss, and never enters a
ring.

Live frames and replay may interleave. Preserve per-channel ordering and the
replay completion marker. Entity and scope filters run before drop accounting:
an event a client chose not to watch is not a transport gap, and gap
attribution names threads, never scopes. Unknown or empty entity keys fail
open to delivery; an empty scope reads as root scope.

`watch` frames replace the connection's complete watched-thread set and its
watched-scope set together and must be re-sent before replay after reconnect.
An absent scope set admits every scope of a watched thread; `[]` admits only
root-scope rows; `scopeThreads` admits every scope of the threads it names.
`lease` describes a platform-paused client, not page focus or visibility. New
connections start active. Flush coalesced item deltas in sequence order before
pass-through frames or return to active state.

A connection never receives an RPC reply ahead of an event queued for it
before the reply was written: the pump writes those events, then the reply
(`writeReply`), so a method's own announcements precede its answer. Item
deltas a background lease is merging stay held, and an event emitted after
the reply has no order against it.

All connections coalesce event frames to bound webview message overhead.
Non-loopback connections may additionally use compression. Keep memory costs
bounded per connection and preserve write deadlines so a peer that stops
reading cannot stall delivery.

## Session teardown and client identity

Recheck durable session liveness on every RPC. Session-bearing connections also
recheck at the current access deadline and periodically, and observe their
lifetime cap. Recheck a deadline before closing because renewal may extend it.
A liveness refusal sends `session-ended` and closes the connection; refused
operation proofs and scopes do not end a live session. After attaching a new
connection to `SessionConns`, check liveness again to close the race with a
concurrent revocation.

A bound method marked `//ao:callerbound` runs on its caller's context, which
ends when the WebSocket's read loop exits or the `/rpc` request ends. Every
other method runs on the caller's values with the server's lifetime
(`callcontext.go`); its caller leaving never affects it.
When the read loop exits, close the subscriber and cancel the connection
context first, then join the RPC handlers and the connection's loops, then
run the cleanup stack; a handler still running when its resources are
released is a bug. Replies written after the socket is gone must fail
without blocking. `Server.Shutdown` joins every handler without a bound, so
a method's work ends with the server's lifetime or under its own short
timeout. A join that outlasts the shutdown context logs that once with the
aggregated goroutine profile and keeps waiting (`joinHandlers`).

Revocation teardown stops event delivery, cancels connection work, and closes
the socket. Call close callbacks outside the registry lock and use the shared
connection cleanup stack. Do not store revocation tombstones in transport;
durable identity remains authoritative. Never register an empty session ID.

`transport.ClientFromContext` distinguishes the durable browser-profile device
ID from the per-page-load connection ID. Use the connection ID for echo
suppression. Two tabs share a device ID and must still receive one another's
writes. Empty identity is valid for in-process and background calls.

## Wire compatibility and validation

All WebSocket messages are JSON text frames. Within a wire `ProtocolVersion`,
unknown additive fields and frame types remain compatible; malformed frames
fail visibly. Preserve `protocolVersion`, backend and launch identity, bundle
fields, replay baselines, `//ao:bridge` methods, and refusal codes across
protocol bumps.

Test policy boundaries through the real HTTP or WebSocket seam where practical:
loopback versus off-host peers, every credential carrier, origin variants,
revocation during upgrade, cursor gaps on both sides of the ring, subscriber
overflow, reconnect ordering, rebind rollback, and temporary accept failures.
