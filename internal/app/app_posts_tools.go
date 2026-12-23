package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// thread_post and thread_quiet: a posts session's main agent ends its turn
// with text the user sees, or with nothing. The router decides who may and
// into which turn (triage.Router.PublishPost, EndTurnQuiet) from what the
// call's _meta says about its caller, read by the session's provider
// (sessionruntime.Entry.ToolCaller), once every provider event queued
// before the call is handled. A call the stream has not placed yet waits
// for it in the router. A call whose _meta does not say who made it is
// refused, and the session is warned once (Router.WarnPostCaller). Both
// waits last as long as the call: until its provider abandons it, its
// ceiling (threadMCPCallCeiling), or shutdown (liveCallContext).

// postRefusedCode is the public code of a refused post or quiet end.
const postRefusedCode = "post_refused"

// What a refused post and a refused quiet end each open with.
const (
	postNothing  = "Nothing was posted"
	quietNothing = "The turn was not ended"
)

// What a refused post or quiet end tells its caller after that opening,
// by why it was refused.
const (
	// refusedNoTurn: no turn of the caller's session is open, or the
	// session is still starting.
	refusedNoTurn = ". No open turn. Retry only if you're the main assistant still in this turn."
	// refusedNoIdentity: the call's _meta does not say who made it.
	refusedNoIdentity = ". Caller identity missing. Do not retry. The user was warned."
	// refusedNotMain is the whole refusal of a subagent's or a child's
	// call.
	refusedNotMain = "Subagents cannot post or end quietly. Report your findings to the main assistant."
)

// postNoTurnRefusal refuses the posts tool named tool when no turn of the
// caller's session is open to take it.
func postNoTurnRefusal(tool string) error {
	nothing := postNothing
	if tool == threadtools.ToolQuiet {
		nothing = quietNothing
	}
	return noTurnRefusal(nothing)
}

func noTurnRefusal(nothing string) error {
	return errorsx.Public(postRefusedCode, nothing+refusedNoTurn, nil)
}

// Post writes call into the caller's open posts turn, with its flag change.
func (t threadToolsApp) Post(ctx context.Context, caller threadtools.Caller, call threadtools.PostCall) error {
	ctx, cancel := t.app.liveCallContext(ctx, threadMCPCallCeiling)
	defer cancel()
	who, err := t.postsCaller(ctx, caller, postNothing)
	if err != nil {
		return err
	}
	result, err := t.app.triageRouter().PublishPost(ctx, caller.ThreadID, caller.Session, triage.Post{
		Caller: who, Text: call.Text, Attention: postAttention(call),
	})
	if err != nil {
		return err
	}
	if err := postRefusal(ctx, caller.ThreadID, result.Refusal, postNothing); err != nil {
		return err
	}
	t.app.sayPostFlag(caller.ThreadID, result)
	return nil
}

// sayPostFlag announces what a written post did to threadID's flag and
// says it: a raise moves the thread up the sidebar and notifies at once,
// and a lower takes back what the raise said.
func (a *App) sayPostFlag(threadID string, result triage.PostResult) {
	a.announceThreadIfChanged(triage.ThreadActionFull, threadID, result.FlagChanged)
	switch {
	case !result.FlagChanged:
	case result.Thread.Attention != nil:
		a.queueNotification(func() (notify.Notification, bool) {
			return notify.MapAttentionRaised(notify.AttentionRaised{Thread: a.notificationThreadRef(threadID)})
		})
	default:
		a.withdrawAttention(threadID)
	}
}

// EndTurnQuiet ends the caller's open posts turn showing nothing.
func (t threadToolsApp) EndTurnQuiet(ctx context.Context, caller threadtools.Caller) error {
	ctx, cancel := t.app.liveCallContext(ctx, threadMCPCallCeiling)
	defer cancel()
	who, err := t.postsCaller(ctx, caller, quietNothing)
	if err != nil {
		return err
	}
	return postRefusal(ctx, caller.ThreadID, t.app.triageRouter().EndTurnQuiet(ctx, caller.ThreadID, caller.Session, who), quietNothing)
}

// postsCaller is who made caller's call, as its session's provider reads
// the call's _meta, once the provider events queued before the call are
// handled. That drain opens the turn the call ran in when its start is
// still queued: the router answers a call with no open turn at once,
// since a turn may never open, and waits only to place a call inside an
// open turn. A call whose context ended by then is refused. nothing opens
// the refusal of a call whose _meta does not say.
func (t threadToolsApp) postsCaller(ctx context.Context, caller threadtools.Caller, nothing string) (provider.ToolCaller, error) {
	live, ok := t.app.sessionManager().get(caller.ThreadID)
	if !ok || live.Token != caller.Session || live.ToolCaller == nil {
		return provider.ToolCaller{}, noTurnRefusal(nothing)
	}
	if err := t.app.providerEvents.drainContext(ctx, caller.ThreadID); err != nil {
		return provider.ToolCaller{}, fmt.Errorf("posts: %s's call ended before its queued events were handled: %w", caller.ThreadID, err)
	}
	who, err := live.ToolCaller(caller.Meta)
	if errors.Is(err, provider.ErrNoToolCaller) {
		if warnErr := t.app.triageRouter().WarnPostCaller(caller.ThreadID, caller.Session); warnErr != nil {
			return provider.ToolCaller{}, fmt.Errorf("posts: warn %s: %w", caller.ThreadID, warnErr)
		}
		return provider.ToolCaller{}, errorsx.Public(postRefusedCode, nothing+refusedNoIdentity, nil)
	}
	if err != nil {
		return provider.ToolCaller{}, fmt.Errorf("posts: read %s's caller: %w", caller.ThreadID, err)
	}
	return who, nil
}

// postRefusal is the public refusal of refusal; nil when the call was
// taken. A call abandoned while it waited (ctx ended) gets ctx's error.
func postRefusal(ctx context.Context, threadID string, refusal triage.PostRefusal, nothing string) error {
	switch refusal {
	case triage.PostTaken:
		return nil
	case triage.PostNotMain:
		return errorsx.Public(postRefusedCode, refusedNotMain, nil)
	case triage.PostAbandoned:
		return fmt.Errorf("posts: %s's call was abandoned: %w", threadID, context.Cause(ctx))
	case triage.PostNoTurn:
	}
	return noTurnRefusal(nothing)
}

// postAttention is what call's needs does to the thread's flag: raise it
// with the post's first line as its reason, lower it, or nothing. The
// router stamps a raise's time when it writes the post.
func postAttention(call threadtools.PostCall) store.PostAttention {
	switch call.Needs {
	case "":
		return store.PostAttention{}
	case threadtools.AttentionNone:
		return store.PostAttention{Lower: true}
	}
	return store.PostAttention{Kind: call.Needs, Reason: postReason(call.Text)}
}

// postReason is a post's first line that has text, as one plain line of at
// most threadtools.MaxAttentionReasonRunes characters: the sidebar shows it
// on the thread's row.
func postReason(text string) string {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			switch {
			case r == '\t':
				return ' '
			case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Zl, unicode.Zp):
				return -1
			}
			return r
		}, line))
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > threadtools.MaxAttentionReasonRunes {
			line = strings.TrimSpace(string([]rune(line)[:threadtools.MaxAttentionReasonRunes]))
		}
		return line
	}
	return ""
}
