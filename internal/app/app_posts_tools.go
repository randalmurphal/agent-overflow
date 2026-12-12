package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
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
// before the call is handled. A call whose _meta does not say who made it
// is refused, and the session is warned once (Router.WarnPostCaller).

// postRefusedCode is the public code of a refused post or quiet end.
const postRefusedCode = "post_refused"

// What a refused post and a refused quiet end each open with.
const (
	postNothing  = "Nothing was posted"
	quietNothing = "The turn was not ended"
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
	return errorsx.Public(postRefusedCode, nothing+": no turn of yours is open right now. If you are in a turn, call this again.", nil)
}

// Post writes call into the caller's open posts turn, with its flag change.
func (t threadToolsApp) Post(ctx context.Context, caller threadtools.Caller, call threadtools.PostCall) error {
	who, err := t.postsCaller(ctx, caller, postNothing)
	if err != nil {
		return err
	}
	result, err := t.app.triageRouter().PublishPost(caller.ThreadID, caller.Session, triage.Post{
		Caller: who, Text: call.Text, Attention: postAttention(call, time.Now().UnixMilli()),
	})
	if err != nil {
		return err
	}
	if err := postRefusal(result.Refusal, postNothing); err != nil {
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
	who, err := t.postsCaller(ctx, caller, quietNothing)
	if err != nil {
		return err
	}
	return postRefusal(t.app.triageRouter().EndTurnQuiet(caller.ThreadID, caller.Session, who), quietNothing)
}

// postsCaller is who made caller's call, as its session's provider reads
// the call's _meta, once the provider events queued before the call are
// handled: the router's record of the session's stream then holds what
// preceded the call. A call whose context ended by then is refused.
// nothing opens the refusal of a call whose _meta does not say.
func (t threadToolsApp) postsCaller(ctx context.Context, caller threadtools.Caller, nothing string) (provider.ToolCaller, error) {
	live, ok := t.app.sessionManager().get(caller.ThreadID)
	if !ok || live.Token != caller.Session || live.ToolCaller == nil {
		return provider.ToolCaller{}, noTurnRefusal(nothing)
	}
	if err := t.app.providerEvents.drainUnless(ctx.Done(), caller.ThreadID); err != nil {
		return provider.ToolCaller{}, fmt.Errorf("posts: handle %s's queued events: %w", caller.ThreadID, err)
	}
	// A call its provider abandoned while it waited is not admitted.
	if err := ctx.Err(); err != nil {
		return provider.ToolCaller{}, fmt.Errorf("posts: %s's call was abandoned: %w", caller.ThreadID, err)
	}
	who, err := live.ToolCaller(caller.Meta)
	if errors.Is(err, provider.ErrNoToolCaller) {
		if warnErr := t.app.triageRouter().WarnPostCaller(caller.ThreadID, caller.Session); warnErr != nil {
			return provider.ToolCaller{}, fmt.Errorf("posts: warn %s: %w", caller.ThreadID, warnErr)
		}
		return provider.ToolCaller{}, errorsx.Public(postRefusedCode, nothing+": this call does not say who made it, so it cannot be accepted. The user has been told.", nil)
	}
	if err != nil {
		return provider.ToolCaller{}, fmt.Errorf("posts: read %s's caller: %w", caller.ThreadID, err)
	}
	return who, nil
}

// postRefusal is the public refusal of refusal; nil when the call was taken.
func postRefusal(refusal triage.PostRefusal, nothing string) error {
	switch refusal {
	case triage.PostTaken:
		return nil
	case triage.PostNotMain:
		return errorsx.Public(postRefusedCode, "Only the main assistant can post or end the turn quiet. Report this to the assistant instead.", nil)
	case triage.PostUnconfirmed:
		return errorsx.Public(postRefusedCode, nothing+": Agent Overflow could not confirm this call came from the main assistant. If you are the main assistant, call it again.", nil)
	case triage.PostNoTurn:
	}
	return noTurnRefusal(nothing)
}

// postAttention is what call's needs does to the thread's flag: raise it
// with the post's first line as its reason, lower it, or nothing.
func postAttention(call threadtools.PostCall, at int64) store.PostAttention {
	switch call.Needs {
	case "":
		return store.PostAttention{}
	case threadtools.AttentionNone:
		return store.PostAttention{Lower: true}
	}
	return store.PostAttention{Kind: call.Needs, Reason: postReason(call.Text), At: at}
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
