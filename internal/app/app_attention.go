package app

import (
	"agent-overflow/internal/notify"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// A thread's attention flag: a post's needs raises or lowers it
// (triage.RouterConfig.PostFlagChanged, sayPostFlag). The flag is a read
// target, so opening the thread lowers it the way it clears a completion.
// Raising it notifies at once (notify.MapAttentionRaised), and lowering it
// or a read that covers it takes that back (withdrawAttention).

// sayPostFlag announces the flag a post changed on threadID, whose row is
// now thread: a raise moves the thread up the sidebar and notifies at once,
// and a lower takes back what the raise said.
func (a *App) sayPostFlag(threadID string, thread store.Thread) {
	a.announceThreadIfChanged(triage.ThreadActionFull, threadID, true)
	if thread.Attention == nil {
		a.withdrawAttention(threadID)
		return
	}
	a.queueNotification(func() (notify.Notification, bool) {
		return notify.MapAttentionRaised(notify.AttentionRaised{Thread: a.notificationThreadRef(threadID)})
	})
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
