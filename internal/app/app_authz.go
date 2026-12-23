package app

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/transport"
)

// Argument-dependent authorization for bound methods
// (docs/specs/remote-access.md §16 phase 3: "the annotation is the FLOOR").
//
// A method's //ao:scope directive is checked once, before dispatch, against
// the method NAME. That is all the generated table can know. Two authorities
// are decided by what the call CARRIES instead: selecting an autonomous
// runtime mode (§5, threads:autonomy) and writing a host-tier settings key
// (§6). Both are rechecked here, inside the method, against the same session.
//
// One helper set rather than a copy per method. Six methods can select a
// runtime mode today and a seventh will be added by somebody who greps for
// how the sixth did it; a per-method copy is how one of them ends up with a
// subtly different rule.
//
// Every helper ADMITS a caller with no session context. That is the
// in-process caller — a background saga, a workflow phase, a test — and the
// launch-credential connection, which names no session and is judged by the
// origin gate exactly as it was before this existed.

// callerGrants reads the scopes the calling connection's session holds right
// now, or the closed-vocabulary reason it holds none.
//
// The third return distinguishes "this call has no session behind it" from
// "the session grants nothing", which are opposite answers: the first
// admits and the second refuses.
func (a *App) callerGrants(ctx context.Context) (granted []string, refusal string, hasSession bool) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return nil, "", false
	}
	granted, refusal = SessionScopes(a, sessionID)
	return granted, refusal, true
}

// requireScope refuses when the calling session does not hold scope.
// detail names what asked for it, and rides the refusal message.
func (a *App) requireScope(ctx context.Context, scope transport.Scope, detail string) error {
	granted, refusal, hasSession := a.callerGrants(ctx)
	if !hasSession {
		return nil
	}
	if refusal != "" {
		return transport.AuthRefused(refusal)
	}
	if holdsScope(granted, scope) {
		return nil
	}
	return transport.ScopeRequired(scope, detail)
}

// callerHolds reports whether the calling session holds scope, for a read
// that projects its answer rather than refusing it. A call with no session
// holds every scope, for the reason the file header gives; a session that
// is no longer live holds none (callerGrants returns no grants for it).
func (a *App) callerHolds(ctx context.Context, scope transport.Scope) bool {
	granted, _, hasSession := a.callerGrants(ctx)
	return !hasSession || holdsScope(granted, scope)
}

// requireStepUp refuses when the call carries no fresh step-up proof.
//
// Two proofs satisfy it — standing at the machine, or a passkey assertion
// this backend verified moments ago — and both are resolved ONCE by the
// transport for this call, then read here. Resolving it again would be
// wrong rather than merely wasteful: the token half is single-use and the
// pre-call gate already spent it (transport.stepUpProven has the argument).
//
// A call with no session behind it is in-process and passes, for the reason
// the file header gives.
func (a *App) requireStepUp(ctx context.Context, detail string) error {
	if transport.SessionFromContext(ctx) == "" {
		return nil
	}
	if transport.StepUpProvenFromContext(ctx) {
		return nil
	}
	return transport.StepUpRequired(detail)
}

// requireComputerControl refuses a call that decides what this computer runs,
// or what it lets an agent do, unless the caller already controls the computer.
// A session holding terminal:operate does: it can run any command here, so a
// proof on top would guard nothing. Any other session needs one
// (requireStepUp). The step-up set itself (//ao:stepup) is what lets somebody
// new in: pairing, passkeys, network exposure and push keys.
func (a *App) requireComputerControl(ctx context.Context, detail string) error {
	if a.callerHolds(ctx, transport.ScopeTerminalOperate) {
		return nil
	}
	return a.requireStepUp(ctx, detail)
}

// requireAutonomy refuses when mode hands the agent action without a human
// in the loop and the calling session was not granted threads:autonomy
// (docs/specs/remote-access.md §5).
//
// The mode passed here is the EFFECTIVE one — what the call will actually
// leave the thread running in — never the literal argument. §5 draws the
// boundary by outcome: threads:operate covers driving a thread "in
// read-only or approval-required modes only", so a call whose effective
// mode is autonomous is an autonomy act however it was spelled. An omitted
// argument is not a free pass, because provider.DefaultRuntimeMode is
// full-access and omitting it lands there. Resolving the effective mode is
// the caller's job (requireAutonomyForThread, and the
// AuthorizeRuntimeMode hook on threadapp's create paths); this function
// only judges the answer.
//
// An EMPTY mode passes, which now means "nothing resolved to judge" rather
// than "the caller selected nothing" — no create or drive path can reach
// here with one. An unparseable mode passes too, because refusing it here
// would answer scope_required for what is really a bad argument, and the
// method's own validator gives the caller the truthful error a moment
// later.
func (a *App) requireAutonomy(ctx context.Context, mode string) error {
	parsed, present, err := threadmode.ParseOptionalRuntime(mode)
	if err != nil || !present {
		return nil
	}
	if !threadmode.RuntimeNeedsAutonomy(parsed) {
		return nil
	}
	return a.requireScope(ctx, transport.ScopeThreadsAutonomy,
		"selecting the "+string(parsed)+" runtime mode")
}

// requireAutonomyForThread judges the effective mode of a call that DRIVES
// an existing thread — send, steer, queue.
//
// Effective mode is the override when one was selected, and otherwise the
// mode the thread already runs in. That is not a second copy of a
// resolution rule: it is the same answer the method's own code produces,
// which applies an override if given and leaves the thread's mode alone if
// not. Sending into a full-access thread commits the agent to acting
// without approval gates just as surely as selecting full-access does, and
// §5's boundary is the outcome. A message that could join a running turn
// is also judged on that turn's access (requireAutonomyForRunningTurn): an
// override does not reach a turn already under way.
//
// The thread is read only when there is a session to judge, so an
// in-process caller costs nothing. A thread that cannot be loaded passes:
// the method's own lookup is a step away and answers with the truthful
// error.
func (a *App) requireAutonomyForThread(ctx context.Context, threadID, selected string) error {
	if transport.SessionFromContext(ctx) == "" {
		return nil
	}
	overridden := strings.TrimSpace(selected) != ""
	if overridden {
		if err := a.requireAutonomy(ctx, selected); err != nil {
			return err
		}
	}
	if a.store == nil {
		return nil
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return nil
	}
	if !overridden {
		if err := a.requireAutonomy(ctx, thread.RuntimeMode); err != nil {
			return err
		}
	}
	return a.requireAutonomyForRunningTurn(ctx, thread)
}

// requireSettingsTier refuses a settings patch that reaches further than the
// calling session may write. One rule per tier, exactly as
// docs/specs/remote-access.md §6 states them:
//
//   - device tier rides ANY valid session. It is a property of the screen in
//     front of the person, and refusing it would mean a phone cannot set its
//     own font size.
//   - user tier needs settings:write. It is the person's working preference
//     and follows them between machines.
//   - host tier needs settings:write and control of the computer
//     (requireComputerControl). It configures the backend machine itself: the
//     binaries it spawns, the authorities it hands a provider session.
//
// An unknown key is refused with ErrCodeUnknownSetting for every caller
// (host-present and remote alike) before tier evaluation, after session
// liveness is checked. That keeps unknown keys fail-closed without
// misclassifying them as host-tier step-up prompts or silently dropping them
// on host-present writes.
//
// The METHOD's own //ao:scope floor is `session` — any live session — so a
// device-tier-only patch reaches this function on session presence alone and
// the three rules above are the whole answer.
func (a *App) requireSettingsTier(ctx context.Context, patch map[string]any) error {
	granted, refusal, hasSession := a.callerGrants(ctx)
	if hasSession && refusal != "" {
		return transport.AuthRefused(refusal)
	}

	// Sorted, so a patch touching several keys always names the same one in
	// its refusal. A message that varies run to run is one nobody can search
	// for in a bug report.
	keys := make([]string, 0, len(patch))
	for key := range patch {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		if _, ok := settings.TierForKey(key); !ok {
			return errorsx.Public(
				transport.ErrCodeUnknownSetting,
				fmt.Sprintf("unknown setting %q", key),
				nil,
			)
		}
	}
	if !hasSession {
		return nil
	}

	for _, key := range keys {
		tier, _ := settings.TierForKey(key)
		switch tier {
		case settings.TierHost:
			// The grant first: a proof cannot supply it, so a session without
			// it must not be asked for one.
			detail := "writing the host-tier setting " + key
			if !holdsScope(granted, transport.ScopeSettingsWrite) {
				return transport.ScopeRequired(transport.ScopeSettingsWrite, detail)
			}
			if err := a.requireComputerControl(ctx, detail); err != nil {
				return err
			}
		case settings.TierUser:
			if !holdsScope(granted, transport.ScopeSettingsWrite) {
				return transport.ScopeRequired(transport.ScopeSettingsWrite,
					"writing the user-tier setting "+key)
			}
		case settings.TierDevice:
			// A live session is the whole requirement, and callerGrants just
			// re-read it.
		}
	}
	return nil
}

// holdsScope reports whether a grant set carries scope.
func holdsScope(granted []string, scope transport.Scope) bool {
	for _, name := range granted {
		if name == string(scope) {
			return true
		}
	}
	return false
}
