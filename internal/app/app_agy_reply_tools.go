package app

import (
	"errors"
	"fmt"
	"log"
	"slices"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// A message that carries another thread's request tells the agent to answer
// with thread_reply. An agy session keeps the servers it was opened with, so
// one opened while the thread had no thread tools (this computer's switch
// off, and no request of a paired computer open) could not. Such a message
// waits in the thread's queue until the session is reopened with the tools,
// which happens once nothing runs that reopening would cut. A thread whose
// own switch has the tools off takes its messages without them.

// errFlushAwaitsReplyTools is a queued request whose agy session must be
// reopened with the thread tools first, while the thread is busy.
var errFlushAwaitsReplyTools = errors.New("the agy session has no thread tools to answer with; the message waits until the session can be reopened")

// lacksReplyTools reports whether thread's live agy session was opened
// without the thread tools the thread has now.
func (a *App) lacksReplyTools(thread store.Thread) (bool, error) {
	live, ok := a.sessionManager().get(thread.ID)
	if !ok || !provider.CapabilitiesForProvider(live.Provider).SharesMCPConnections {
		return false, nil
	}
	if _, attached := live.MCPCatalogs[threadMCPName]; attached {
		return false, nil
	}
	return a.threadToolsWanted(thread)
}

// attachReplyToolsLocked readies thread's session for a message with
// sendIDs. It reopens an agy session that needs the thread tools for it, and
// reports held when the thread is busy: the message must then stay queued,
// and is sent once the thread is quiet (flushHeldForReplyTools). The queue is
// left as it is. Caller holds the thread action lock.
func (a *App) attachReplyToolsLocked(thread store.Thread, sendIDs []string) (held bool, err error) {
	if !slices.ContainsFunc(sendIDs, func(id string) bool { return threadRequestSendIDToken(id) != "" }) {
		return false, nil
	}
	lacks, err := a.lacksReplyTools(thread)
	if err != nil || !lacks {
		return false, err
	}
	free, err := a.threadFreeForReplyTools(thread.ID)
	if err != nil {
		return false, fmt.Errorf("give the session its thread tools: %w", err)
	}
	if !free {
		a.schedulePendingConfigReconnect(thread.ID)
		return true, nil
	}
	if err := a.reconnectSessionPreservingQueueLocked(a.lifeCtx(), thread.ID); err != nil {
		return false, fmt.Errorf("give the session its thread tools: %w", err)
	}
	if lacks, err = a.lacksReplyTools(thread); err == nil && lacks {
		err = errors.New("the session did not get its thread tools; retry after its reconnect finishes")
	}
	return false, err
}

// threadFreeForReplyTools reports whether reopening threadID's session would
// cut neither a turn nor a background task.
func (a *App) threadFreeForReplyTools(threadID string) (bool, error) {
	live, ok := a.sessionManager().get(threadID)
	if !ok {
		return true, nil
	}
	if quiet, err := a.threadQuietForSessionMove(threadID, live); err != nil || !quiet {
		return false, err
	}
	running, err := a.hasRunningBackgroundTasks(threadID)
	return !running, err
}

// flushHeldForReplyTools sends the messages waiting in an agy thread's queue
// for its session's thread tools, once the thread is free. A turn's end
// sends them too; this covers background work that ends without a turn, and
// the thread losing the tools again while they wait.
func (a *App) flushHeldForReplyTools(threadID string) {
	live, ok := a.sessionManager().get(threadID)
	if !ok || !provider.CapabilitiesForProvider(live.Provider).SharesMCPConnections || a.triageRouter() == nil || !a.triageRouter().HasQueuedFlushItems(threadID) {
		return
	}
	free, err := a.threadFreeForReplyTools(threadID)
	if err != nil {
		log.Printf("thread %s: messages waiting for the thread tools: %v", threadID, err)
		return
	}
	if free {
		a.triageRouter().FlushQueuedItems(threadID)
	}
}
