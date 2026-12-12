package app

import "agent-overflow/internal/store"

// postsAdmission is the one answer to whether a session start makes a
// posts session: a session whose model output reaches the person only
// through posts (docs: the assistant post tool). It is answered once, at
// the session's registration, from what that registration gives the
// session: t is the thread being started, and threadServers the thread
// tools registration startSessionNow made for it (nil when it made none).
//
// A posts session is an assistant's current thread (t.AgentID names the
// assistant whose current thread t is) given the thread tools: a
// registration and the tools switched on for it at this moment. A
// registration alone is not enough, because it stays while the switch is
// off. The answer holds for the session's whole life; a change of either
// input takes effect at the next registration.
func (a *App) postsAdmission(t store.Thread, threadServers map[string]any) bool {
	return a.postsSessionsOn && t.AgentID != "" && threadServers != nil && a.threadToolsEnabledFor(t.ID)
}
