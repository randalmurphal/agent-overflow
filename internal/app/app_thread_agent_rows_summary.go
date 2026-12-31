package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
)

// A sidebar row's worker summary: the threads the open rows of its Agents
// listing went to, and those of them waiting on the person.

// ThreadWorkerSummary is what a thread's sidebar row says of its open Agents
// listing and Background tray: Open counts the threads its open Agents rows
// went to (nested rows included, each once), Background counts active items in
// its Background tray (running background tasks, native subagents, remote
// watches, loops, watches, reminders, provider-native session timers, and
// bound active workflow runs), and NeedYou counts open workers blocked on a
// prompt no agent was given.
type ThreadWorkerSummary struct {
	ThreadID   string   `json:"threadId"`
	Open       int      `json:"open"`
	Background int      `json:"background,omitempty"`
	NeedYou    int      `json:"needYou"`
	NeedYouIDs []string `json:"needYouIds,omitempty"`
}

// threadWorkerSummaryPage bounds one page of ListThreadWorkerSummaries:
// each summary reads its thread's listing.
const threadWorkerSummaryPage = 64

// ThreadWorkerSummaryPage is one page of the threads whose Agents listing
// may show an open row, in thread id order. Summaries holds those that
// show one. Next continues after the last thread the page read; it is
// empty on the last page, and only the pages read up to it together say
// which threads have no open row.
type ThreadWorkerSummaryPage struct {
	Summaries []ThreadWorkerSummary `json:"summaries"`
	Next      string                `json:"next,omitempty"`
}

// ListThreadWorkerSummaries summarizes one page of the threads whose
// Agents listing shows an open row, after the thread id `after` (empty for
// the first page), by thread id. A thread with none is left out.
//
//ao:scope threads:read
//ao:route all
func (a *App) ListThreadWorkerSummaries(ctx context.Context, after string) (ThreadWorkerSummaryPage, error) {
	view := newThreadAgentView(a)
	view.counts = true
	var memoryBg []string
	if a.triageRouter() != nil {
		memoryBg = append(memoryBg, a.triageRouter().ThreadsWithLiveSessionTimers(time.Now())...)
		memoryBg = append(memoryBg, a.triageRouter().ThreadsWithLiveCodexBackground()...)
	}
	ids, more, err := a.store.ThreadsWithActiveSummary(view.waiting, view.live, memoryBg, after, threadWorkerSummaryPage)
	if err != nil {
		return ThreadWorkerSummaryPage{}, fmt.Errorf("list worker summaries: %w", err)
	}
	page := ThreadWorkerSummaryPage{Summaries: make([]ThreadWorkerSummary, 0, len(ids))}
	for _, id := range ids {
		summary, err := a.threadWorkerSummary(ctx, view, id)
		if err != nil {
			return ThreadWorkerSummaryPage{}, fmt.Errorf("list worker summaries: %w", err)
		}
		if summary.Open > 0 || summary.Background > 0 {
			page.Summaries = append(page.Summaries, summary)
		}
	}
	if more {
		page.Next = ids[len(ids)-1]
	}
	return page, nil
}

// GetThreadWorkerSummary summarizes the thread's Agents listing as it stands
// now: zero counts when it shows no open row, or the thread is gone.
//
//ao:scope threads:read
func (a *App) GetThreadWorkerSummary(ctx context.Context, threadID string) (ThreadWorkerSummary, error) {
	if _, err := a.store.GetThread(threadID); errors.Is(err, store.ErrNotFound) {
		// Deleted since the frame that asked: it has no open worker.
		return ThreadWorkerSummary{ThreadID: threadID}, nil
	} else if err != nil {
		return ThreadWorkerSummary{}, fmt.Errorf("read the thread: %w", err)
	}
	view := newThreadAgentView(a)
	view.counts = true
	return a.threadWorkerSummary(ctx, view, threadID)
}

// threadWorkerSummary counts the threads the open rows of the thread's
// listing went to, read as a pane reads it, through view, so the counts
// are the rows the pane shows.
func (a *App) threadWorkerSummary(ctx context.Context, view threadAgentView, threadID string) (ThreadWorkerSummary, error) {
	listing, _, err := a.threadAgentTreeDepth(ctx, view, threadID, threadAgentRowDepth, threadAgentPeersCached)
	if err != nil {
		return ThreadWorkerSummary{}, err
	}
	summary := ThreadWorkerSummary{ThreadID: threadID}
	open, needYou := map[string]bool{}, map[string]bool{}
	for _, row := range listing.Rows {
		if !row.open() {
			continue
		}
		open[row.worker()] = true
		if row.needsYou() {
			needYou[row.needYouID()] = true
		}
	}
	summary.Open, summary.NeedYou = len(open), len(needYou)
	if len(needYou) > 0 {
		ids := make([]string, 0, len(needYou))
		for id := range needYou {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		summary.NeedYouIDs = ids
	}
	bgCount, err := a.threadBackgroundCount(threadID)
	if err != nil {
		return ThreadWorkerSummary{}, err
	}
	summary.Background = bgCount
	return summary, nil
}

// threadBackgroundCount sums the active items in threadID's Background tray
// using indexed store counts and in-memory triage state (no tray hydration):
// running background tool calls, Codex background agents/terminals, running
// remote watches, active loops/watches, open reminders, bound active root
// workflow runs, and live provider-native session timers.
func (a *App) threadBackgroundCount(threadID string) (int, error) {
	if a.store == nil || threadID == "" {
		return 0, nil
	}
	if err := a.store.CheckForkReady(threadID); err != nil {
		if errors.Is(err, store.ErrForkPreparing) {
			return 0, nil
		}
		return 0, err
	}
	bgTasks, err := a.countRunningBackgroundTasks(threadID)
	if err != nil {
		return 0, err
	}
	extras, err := a.store.CountThreadBackgroundTrayExtras(threadID)
	if err != nil {
		return 0, err
	}
	sessionTimers := 0
	if a.triageRouter() != nil {
		sessionTimers = len(a.triageRouter().LiveSessionTimers(threadID, time.Now()))
	}
	return bgTasks + extras + sessionTimers, nil
}

// worker names the thread the row went to, with its computer, so requests
// to one thread count it once; a row whose thread is not made yet is its
// own.
func (row ThreadAgentRow) worker() string {
	if row.ThreadID == "" {
		return "request:" + row.Token
	}
	return row.ComputerID + "/" + row.ThreadID
}

// needYouID identifies a blocked worker by its thread ID so callers can
// deduplicate a standalone/grouped worker listed beside its spawner.
func (row ThreadAgentRow) needYouID() string {
	if row.ThreadID == "" {
		return "request:" + row.Token
	}
	return row.ThreadID
}

// open reports whether the row is open: its request has not settled, or
// its run is open on a thread not at rest.
func (row ThreadAgentRow) open() bool {
	if row.Worker != "" {
		return true
	}
	switch row.State {
	case threadtools.RequestUnconfirmed, threadtools.RequestAccepted, threadtools.RequestRunning, threadtools.RequestBlocked:
		return true
	default:
		return false
	}
}

// needsYou reports whether the row waits on the user, as its blocked
// fields say: blocked on a prompt no agent was given.
func (row ThreadAgentRow) needsYou() bool {
	return row.BlockedOn != "" && row.BlockedRoutedTo == ""
}
