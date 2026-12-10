package app

import (
	"context"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// thread_attention: the calling thread's own attention flag
// (docs/specs/agent-thread-tools.md#thread_attention). The flag is a read
// target, so opening the thread lowers it the way it clears a completion.
// Raising it notifies at once (notify.MapAttentionRaised), and lowering it
// or a read that covers it takes that back (withdrawAttention).

// FlagAttention raises or lowers the caller's attention flag. Raising it
// moves the thread up the sidebar as new activity does and says it. Lowering
// it takes back what the raise said.
func (t threadToolsApp) FlagAttention(ctx context.Context, caller threadtools.Caller, call threadtools.AttentionCall) (threadtools.AttentionAck, error) {
	if threadtools.Forwarded(ctx) {
		return threadtools.AttentionAck{}, errorsx.Public(threadtools.CodeInvalidRequest,
			"thread_attention flags the calling thread on its own computer and is never forwarded.", nil)
	}
	thread, err := t.localThread(caller.ThreadID)
	if err != nil {
		return threadtools.AttentionAck{}, err
	}
	if call.Kind == threadtools.AttentionNone {
		_, changed, err := t.app.store.ClearThreadAttention(thread.ID)
		if err != nil {
			return threadtools.AttentionAck{}, err
		}
		t.app.announceThreadIfChanged(triage.ThreadActionFull, thread.ID, changed)
		if changed {
			t.app.withdrawAttention(thread.ID)
		}
		return threadtools.AttentionAck{}, nil
	}
	// A write that changes nothing found the flag already as asked.
	_, changed, err := t.app.store.SetThreadAttention(thread.ID, call.Kind, call.Reason, time.Now().UnixMilli())
	if err != nil {
		return threadtools.AttentionAck{}, err
	}
	t.app.announceThreadIfChanged(triage.ThreadActionFull, thread.ID, changed)
	if changed {
		t.app.queueNotification(func() (notify.Notification, bool) {
			return notify.MapAttentionRaised(notify.AttentionRaised{Thread: t.app.notificationThreadRef(thread.ID)})
		})
	}
	return threadtools.AttentionAck(call), nil
}

// withdrawAttention takes back what the raise of each thread's flag said:
// its agent lowered the flag, or a read covered it. It withdraws only the
// flag's own notification, never a completion or a failure beside it, and
// not while the thread has a pending flag when the job runs, which a raise
// after the lower or the read put there.
func (a *App) withdrawAttention(threadIDs ...string) {
	for _, threadID := range threadIDs {
		a.queueNotification(func() (notify.Notification, bool) {
			return notify.MapAttentionCleared(notify.AttentionCleared{Thread: a.notificationThreadRef(threadID)})
		})
	}
}
