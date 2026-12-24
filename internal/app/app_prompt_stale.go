package app

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"agent-overflow/internal/promptoverride"
	"agent-overflow/internal/providerstatus"
	"agent-overflow/internal/settings"
)

// The per-thread "system prompt changed" banner (docs/decisions.md
// 2026-10-14).
//
// A prompt change never applies to a running session: it applies at the
// thread's next session start. A live thread whose next start would use a
// different settings-level prompt is flagged here, and the flag is pushed as
// a thread-scoped `provider:status` of kind `prompt_stale` the frontend shows
// with a Restart button and a dismiss. Like the stale-binary flag
// (app_provider_binary_watch.go) it is a claim about one running process: it
// is pinned to the session token that earned it, withdrawn the moment that
// session leaves, and mirrored into GetThreadLiveState for a reconnecting
// pane.
//
// "Differs" is decided on the stored, unrendered override text
// (SessionOptions.SystemPromptOverrideSource), the same value the spawn
// records. A rendered comparison would flag every session whose workspace's
// git state moved under a {{GIT_BLOCK}}.

// promptStaleMessage is the banner text.
const promptStaleMessage = "The system prompt for this thread changed. Restart the session to use it."

// sessionBannerState is the set of flagged threads. Process-local: the flag
// describes a running subprocess and dies with the process.
type sessionBannerState struct {
	// mu serializes every reconcile, dismissal and withdrawal end to end,
	// emission included, so two triggers racing cannot publish an enter and
	// a withdraw in the opposite order from the state they leave behind.
	mu sync.Mutex
	// revision is the counter every transition into or within stale draws
	// from. One process-wide counter keeps each thread's revisions
	// increasing without a per-thread map, and a revision is never reused,
	// so a dismissal of one change can never hide a later one.
	revision int
	stale    map[string]sessionBannerEntry
}

// sessionBannerEntry is one flagged thread.
type sessionBannerEntry struct {
	provider string
	// token is the session the flag describes.
	token string
	// next is the stored override text the thread's next start would use,
	// "" for none. A change to it while flagged is a new revision.
	next     string
	revision int
	// dismissed is the revision the user dismissed, 0 for none. The banner
	// shows while revision != dismissed.
	dismissed int
}

func (e sessionBannerEntry) visible() bool { return e.revision != e.dismissed }

// A banner is tied to one provider session and its next configuration.
type bannerVerdict struct {
	provider string
	token    string
	next     string
	stale    bool
}

// reconcileStalePromptSessions recomputes the flag for every live session.
// Triggers: a settings change to either override key (an edit in the app or
// a prompt file reload), and the start of any session. Cheap: one settings
// snapshot, then per live session a thread row read and a slug comparison;
// nothing is rendered.
func (a *App) reconcileStalePromptSessions() {
	if a.settings == nil || a.store == nil {
		return
	}
	snapshot := a.settings.Get()
	ps := &a.promptStale
	ps.mu.Lock()
	defer ps.mu.Unlock()
	live := a.sessionManager().runtime.Snapshot()
	for threadID, entry := range live {
		verdict, ok := a.promptStaleVerdict(threadID, entry, snapshot)
		if !ok {
			continue
		}
		ps.applyLocked(a, threadID, verdict, providerstatus.KindPromptStale, promptStaleMessage)
	}
	for threadID, flagged := range ps.stale {
		if current, ok := live[threadID]; ok && current.Token == flagged.token {
			continue
		}
		ps.withdrawLocked(a, threadID, flagged, providerstatus.KindPromptStale)
	}
}

// reconcileStalePromptSession recomputes the flag for one thread. Used where
// only that thread's answer can have moved: its session just started, or
// its model changed.
func (a *App) reconcileStalePromptSession(threadID string) {
	if a.settings == nil || a.store == nil {
		return
	}
	snapshot := a.settings.Get()
	ps := &a.promptStale
	ps.mu.Lock()
	defer ps.mu.Unlock()
	entry, live := a.sessionManager().get(threadID)
	if !live {
		if flagged, ok := ps.stale[threadID]; ok {
			ps.withdrawLocked(a, threadID, flagged, providerstatus.KindPromptStale)
		}
		return
	}
	verdict, ok := a.promptStaleVerdict(threadID, entry, snapshot)
	if !ok {
		return
	}
	ps.applyLocked(a, threadID, verdict, providerstatus.KindPromptStale, promptStaleMessage)
}

// promptStaleVerdict answers one live session. ok is false when the thread
// row cannot be read; the flag is then left as it was, with a log line, and
// the next trigger retries.
func (a *App) promptStaleVerdict(threadID string, entry session, snapshot settings.Settings) (bannerVerdict, bool) {
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		log.Printf("thread %s: prompt change check: load thread: %v", threadID, err)
		return bannerVerdict{}, false
	}
	// The override is matched by provider and model, which no model list
	// changes, so the row is read as saved.
	verdict := bannerVerdict{provider: entry.Provider, token: entry.Token}
	launch := entry.LaunchOptions
	// Match skips an entry whose text is empty, which is also what an entry
	// whose file has a Problem loads as: neither is an override.
	if matched, ok := promptoverride.Match(snapshot.PromptOverridesForProvider(thread.Provider), thread.Provider, thread.Model); ok {
		verdict.next = matched.Prompt
	}
	verdict.stale = verdict.next != launch.SystemPromptOverrideSource
	return verdict, true
}

func (ps *sessionBannerState) applyLocked(a *App, threadID string, verdict bannerVerdict, kind, message string) {
	flagged, had := ps.stale[threadID]
	if !verdict.stale {
		if had {
			ps.withdrawLocked(a, threadID, flagged, kind)
		}
		return
	}
	if had && flagged.token == verdict.token && flagged.next == verdict.next {
		return
	}
	ps.revision++
	next := sessionBannerEntry{
		provider: verdict.provider,
		token:    verdict.token,
		next:     verdict.next,
		revision: ps.revision,
	}
	if ps.stale == nil {
		ps.stale = make(map[string]sessionBannerEntry, 1)
	}
	ps.stale[threadID] = next
	a.emitProviderStatus(providerstatus.Event{
		Provider:   next.provider,
		Kind:       kind,
		ThreadID:   threadID,
		Message:    message,
		Actionable: true,
		Revision:   next.revision,
	})
}

func (ps *sessionBannerState) withdrawLocked(a *App, threadID string, flagged sessionBannerEntry, kind string) {
	delete(ps.stale, threadID)
	if len(ps.stale) == 0 {
		ps.stale = nil
	}
	a.emitSessionBannerWithdraw(threadID, flagged.provider, kind)
}

func (a *App) emitSessionBannerWithdraw(threadID, providerName, kind string) {
	a.emitProviderStatus(providerstatus.Event{
		Provider:     providerName,
		Status:       "ready",
		ThreadID:     threadID,
		WithdrawKind: kind,
	})
}

func (ps *sessionBannerState) ended(a *App, threadID, kind string) {

	ps.mu.Lock()
	defer ps.mu.Unlock()
	flagged, ok := ps.stale[threadID]
	if !ok {
		return
	}
	if current, live := a.sessionManager().get(threadID); live && current.Token == flagged.token {
		return
	}
	ps.withdrawLocked(a, threadID, flagged, kind)
}

func (ps *sessionBannerState) shown(a *App, threadID string) (bool, int) {

	ps.mu.Lock()
	flagged, ok := ps.stale[threadID]
	ps.mu.Unlock()
	if !ok || !flagged.visible() {
		return false, 0
	}
	if current, live := a.sessionManager().get(threadID); !live || current.Token != flagged.token {
		return false, 0
	}
	return true, flagged.revision
}

func (ps *sessionBannerState) dismiss(a *App, threadID, kind string) {

	ps.mu.Lock()
	defer ps.mu.Unlock()
	flagged, ok := ps.stale[threadID]
	if !ok || !flagged.visible() {
		return
	}
	flagged.dismissed = flagged.revision
	ps.stale[threadID] = flagged
	a.emitSessionBannerWithdraw(threadID, flagged.provider, kind)
}

func (a *App) promptStaleRevision(threadID string) (bool, int) {
	return a.promptStale.shown(a, threadID)
}

// DismissSessionBanner hides a thread's session banner of one kind until
// the condition behind it changes again: `prompt_stale` until the prompt
// the next start would use changes again, `binary_stale` until the
// installed CLI version changes again. Either way the change still applies
// when the session next restarts. Every attached client gets the withdraw.
//
//ao:scope threads:operate
func (a *App) DismissSessionBanner(threadID, kind string) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return fmt.Errorf("dismiss session banner: empty thread id")
	}
	switch kind {
	case providerstatus.KindPromptStale:
		a.promptStale.dismiss(a, threadID, kind)
	case providerstatus.KindContextPending:
		a.contextPending.dismiss(a, threadID, kind)
	case providerstatus.KindBinaryStale:
		a.dismissBinaryStale(threadID)
	default:
		return fmt.Errorf("dismiss session banner: unknown banner kind %q", kind)
	}
	return nil
}
