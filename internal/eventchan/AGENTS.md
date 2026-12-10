# internal/eventchan

Dependency-free typed constants and event tokens for backend event channels.

A registered channel requires:

1. a `Channel` constant in `internal/eventchan/channels.go`;
2. a `ChannelPolicy` row in `internal/transport/event_channels.go` defining
   audience, scope, retention, and entity filtering;
3. one package-level `eventchan.Typed[P]`, `eventchan.Signal`, or
   `eventchan.EmptySignal` declaration in the package that owns the wire
   contract (if `EntityFiltered` is true, `P` must implement
   `eventscope.ThreadIDProvider`);
4. running `make eventgen` to regenerate `internal/eventchan/all_gen.go` and
   `frontend/src/lib/generated/eventContracts.ts`; and
5. classifying the channel's gap recovery in
   `frontend/src/lib/stores/eventsTransportGap.ts`; and
6. an emitter (production code that uses the token; `make eventgen` refuses
   a channel without one) and a subscriber in a wire client
   (`frontend/src/lib/wireContractCallers.test.ts`). A reaction only Go code
   has to an event is a Go callback, not a channel.

`internal/eventgen` and `internal/treecheck` enforce every channel binding,
reject `Typed[any]`, raw map payloads, ad hoc token construction, and
untyped emission outside the harness adapters. Wire-selected subscription
names remain strings and are looked up in the registry; converting them to
`Channel` does not register or authorize them.

Keep this package free of imports so all emitting layers can depend on it. When
another package exports the same cross-process channel name, derive that value
from this constant rather than spelling it twice.

Choose retention from the event semantics. A directive whose waiter expires
should not replay; a time-series sample or state update needed after reconnect
uses the bounded replay ring or latest-only coalescing. Transport policy
details are in [transport.md](../../docs/architecture/transport.md).
