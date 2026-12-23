package app

import (
	"context"
	"fmt"
	"log"

	"agent-overflow/internal/provider/contextpolicy"
	"agent-overflow/internal/providerstatus"
	"agent-overflow/internal/store"
)

const contextPendingMessage = "Context settings will apply when background work finishes. Restarting stops that work."

func (a *App) contextDelta(id string) (store.Thread, session, contextpolicy.Overrides, bool, error) {
	live, ok := a.sessionManager().get(id)
	if !ok || live.LaunchOptions.Context == nil {
		return store.Thread{}, live, contextpolicy.Overrides{}, false, nil
	}
	t, err := a.store.GetThread(id)
	if err != nil {
		return store.Thread{}, live, contextpolicy.Overrides{}, false, err
	}
	l := a.threadLimits(t)
	layers := a.contextLayers(a.settings.Get(), t, l)
	next := contextpolicy.Resolve(t.Provider, l, contextpolicy.Native{}, layers).Send
	return t, live, next, live.LaunchOptions.Context.Send != next, nil
}

func (a *App) clearContextPending(id string) {
	ps := &a.contextPending
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.applyLocked(a, id, bannerVerdict{}, providerstatus.KindContextPending, contextPendingMessage)
}

func (a *App) showContextPending(id string, idle bool) {
	if !idle {
		return
	}
	var verdict bannerVerdict
	running, err := a.hasRunningBackgroundTasks(id)
	if err != nil {
		log.Printf("context restart: %v", err)
		return
	}
	if running {
		_, live, next, changed, err := a.contextDelta(id)
		if err != nil {
			log.Printf("context restart: %v", err)
			return
		}
		verdict = bannerVerdict{token: live.Token, provider: live.Provider, next: fmt.Sprint(next), stale: changed}
	}
	ps := &a.contextPending
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if verdict.stale {
		current, ok := a.sessionManager().get(id)
		if !ok || current.Token != verdict.token {
			return
		}
	}
	ps.applyLocked(a, id, verdict, providerstatus.KindContextPending, contextPendingMessage)
}

// The action lock also fences the queue dispatcher. Only a new turn may
// replace a session here. A steer stays on the process running its turn.
func (a *App) applyContextBeforeTurn(ctx context.Context, id string) error {
	if !a.sessionManager().runtime.PendingConfigReconnect(id) || a.threadTurnInFlight(id) {
		return nil
	}
	_, _, _, changed, err := a.contextDelta(id)
	if err != nil || !changed {
		return err
	}
	running, err := a.hasRunningBackgroundTasks(id)
	if err != nil || running {
		return err
	}
	return a.reconnectSessionPreservingQueueLocked(ctx, id)
}

//ao:scope threads:operate
func (a *App) RestartForContext(ctx context.Context, threadID string, revision int) error {
	unlock, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return err
	}
	defer unlock()
	shown, current := a.contextPending.shown(a, threadID)
	if !shown || current != revision {
		return fmt.Errorf("that pending context change is no longer current")
	}
	t, _, _, changed, err := a.contextDelta(threadID)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("that pending context change is no longer current")
	}
	if a.threadTurnInFlight(threadID) {
		return fmt.Errorf("the thread is running a turn")
	}
	if err := a.killRunningBackgroundTasks(t, "restart for context settings"); err != nil {
		return err
	}
	return a.reconnectSessionPreservingQueueLocked(ctx, threadID)
}
