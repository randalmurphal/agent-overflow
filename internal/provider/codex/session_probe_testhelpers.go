package codex

import (
	"context"
	"maps"

	"agent-overflow/internal/provider"
)

// NewProbeOnlyTestSession returns a *Session whose Probe method
// resolves exclusively from the supplied function, skipping the
// app-server wire call. The rest of the session is left at zero —
// callers MUST NOT call Send / Interrupt / Close on it. The only
// supported entry point is Probe.
//
// This helper exists so the app-layer `codexthread` reconciler can be
// tested without spinning up
// a real Codex app-server. Production code never constructs Session
// through this path; NewSession in session_start.go is the only
// supported production constructor.
//
// Scoped out of `_test.go` so sibling packages (notably the root
// `main` package's integration tests) can import it; the package's
// own tests use it too. If we grow more seams we may move this into
// a `codextest` subpackage — for now the single helper lives here.
func NewProbeOnlyTestSession(probeFn func(ctx context.Context) (ProbeResult, error)) *Session {
	return &Session{
		probeFn: probeFn,
	}
}

// NewProbeAndResumeTestSession extends NewProbeOnlyTestSession with a
// Resume override. The on-reopen reconcile flow calls Probe first, then
// (on notLoaded) Resume — wiring both as stubs lets the app-layer test
// assert the sequenced behaviour without any subprocess.
//
// Either function may be nil: callers typically pass both. A nil probe
// falls back to the wire path (which will fail because proc is nil), so
// only production-shaped tests should leave it unset.
func NewProbeAndResumeTestSession(
	probeFn func(ctx context.Context) (ProbeResult, error),
	resumeFn func(ctx context.Context) error,
) *Session {
	return &Session{
		probeFn:  probeFn,
		resumeFn: resumeFn,
	}
}

// NewCleanBackgroundTerminalsTestSession returns a *Session whose
// CleanBackgroundTerminals method resolves exclusively from the supplied
// function, skipping the app-server wire call. Like the probe-only
// helper, the rest of the session is left at zero — callers MUST NOT
// call Send / Interrupt / Close on it.
//
// The app-layer binding test (app_codex_background_test.go) uses this to
// verify session lookup + provider-mismatch plumbing without spinning up
// a real Codex app-server. Production code never constructs Session
// through this path.
func NewCleanBackgroundTerminalsTestSession(cleanFn func(ctx context.Context) error) *Session {
	return &Session{
		cleanBackgroundTerminalsFn: func(ctx context.Context, _ string) error { return cleanFn(ctx) },
	}
}

// NewTerminateBackgroundTerminalTestSession is the per-row sibling of
// NewCleanBackgroundTerminalsTestSession: the returned *Session resolves
// TerminateBackgroundTerminal from the supplied function instead of the
// app-server wire, so the binding test can assert that the tray's Stop
// button forwards the right process id (and a deadline) without a real
// subprocess. Argument validation still runs before the override, so a
// blank process id is refused here exactly as it is in production.
//
// Same caveat as the other helpers: the rest of the session is zero, so
// callers MUST NOT call Send / Interrupt / Close on it.
func NewTerminateBackgroundTerminalTestSession(
	terminateFn func(ctx context.Context, processID string) (bool, error),
) *Session {
	return &Session{
		terminateBackgroundTerminalFn: func(ctx context.Context, _ string, processID string) (bool, error) {
			return terminateFn(ctx, processID)
		},
	}
}

// NewAgentBackgroundTerminalsTestSession returns a session that owns the
// agent threads in agentLaunches (agent thread id to spawn launch id) and
// resolves every background-terminal terminate and clean from the supplied
// functions, which receive the agent thread a request named, "" for the
// root's. Ownership validation runs as in production. Same caveat as the
// other helpers: callers MUST NOT call Send / Interrupt / Close on it.
func NewAgentBackgroundTerminalsTestSession(
	agentLaunches map[string]string,
	terminateFn func(ctx context.Context, agentThreadID, processID string) (bool, error),
	cleanFn func(ctx context.Context, agentThreadID string) error,
) *Session {
	return &Session{
		collab:                        sessionCollabState{childParentByThread: maps.Clone(agentLaunches)},
		terminateBackgroundTerminalFn: terminateFn,
		cleanBackgroundTerminalsFn:    cleanFn,
	}
}

// NewInterruptSubagentTestSession returns a session with one pending child
// owned by launchID. Only the child turn/interrupt wire write is replaced, so
// the same launch ownership and repeated-stop checks run as in production.
func NewInterruptSubagentTestSession(
	launchID string,
	interruptFn func(ctx context.Context, childThreadID, turnID string) error,
) *Session {
	const childThreadID = "test-child-thread"
	session := &Session{
		threadID: "test-thread",
		collab: sessionCollabState{
			childParentByThread: map[string]string{childThreadID: launchID},
			childRuntimeByThread: map[string]childRuntimeState{
				childThreadID: {phase: childRuntimePending},
			},
		},
		onEvent:              func(provider.ProviderEvent) {},
		interruptChildTurnFn: interruptFn,
	}
	session.setRootThreadID("test-root-thread")
	return session
}

// NewThreadUsageTestSession returns a *Session whose ReadThreadUsage
// resolves from usageFn instead of the app-server wire, so the
// codexthread cost tests can answer a read with a figure. Same caveat as
// the other helpers: the rest of the session is zero, so callers MUST NOT
// call Send / Interrupt / Close on it.
func NewThreadUsageTestSession(usageFn func(ctx context.Context) (ThreadUsage, error)) *Session {
	return &Session{threadUsageFn: usageFn}
}
