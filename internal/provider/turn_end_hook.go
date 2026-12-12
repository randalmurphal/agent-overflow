package provider

// TurnEndHook is a posts session's turn-end check: the command the provider
// runs as its Stop hook when the model ends a turn, and the time limit the
// provider gives one run (internal/postshook).
type TurnEndHook struct {
	Command        string
	TimeoutSeconds int
}
