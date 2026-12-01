package eventchan

// Typed binds a wire channel name to its single Go payload type P.
// Declare each pairing as a package-level const beside the producer that owns
// P so emitting any other payload type is a compile error.
type Typed[P any] string

// Channel returns the underlying wire channel name.
func (c Typed[P]) Channel() Channel { return Channel(c) }

// With builds a typed Event carrying payload on channel c.
func (c Typed[P]) With(payload P) Event { return Event{name: Channel(c), data: payload} }

// Signal identifies a payload-less invalidation or notification channel whose
// wire data is always JSON null.
type Signal string

// Channel returns the underlying wire channel name.
func (s Signal) Channel() Channel { return Channel(s) }

// Event builds a payload-less Event on channel s.
func (s Signal) Event() Event { return Event{name: Channel(s), data: nil} }

// EmptySignal identifies a payload-less channel whose wire data is always JSON
// `{}` (preserving the empty-object wire shape).
type EmptySignal string

// Channel returns the underlying wire channel name.
func (s EmptySignal) Channel() Channel { return Channel(s) }

// Event builds an empty-object Event on channel s.
func (s EmptySignal) Event() Event { return Event{name: Channel(s), data: struct{}{}} }

// Event is a channel+payload pair built from a Typed, Signal, or EmptySignal
// declaration. Emit APIs accept Event rather than (Channel, any) so callers
// cannot pair a channel with an unrelated payload type.
type Event struct {
	name Channel
	data any
}

// Name returns the wire channel name.
func (e Event) Name() Channel { return e.name }

// Data returns the payload value for transport serialization and in-process
// taps.
func (e Event) Data() any { return e.data }

// Raw constructs an Event for an arbitrary caller-named wire channel and
// untrusted payload. Restricted to the --harness frame-forging and replay
// escape hatches and tests; treecheck forbids production calls elsewhere.
func Raw(name Channel, data any) Event { return Event{name: name, data: data} }
