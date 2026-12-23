package app

import (
	"context"
	"fmt"

	"agent-overflow/internal/slicesx"
	"agent-overflow/internal/store"
)

// SearchThreadMessages runs a global substring search across thread titles
// and item summaries. Intended to back the message-search overlay in the
// frontend — kept thin so the store owns the query shape.
//
// A zero or empty query short-circuits to an empty slice in the store; this
// binding returns the same without an error so the frontend can call it on
// every keystroke cheaply. limit caps the result set; callers should pass a
// reasonable ceiling (50–100) for interactive UIs.
//
//ao:scope threads:read
//ao:route all
func (a *App) SearchThreadMessages(query string, limit int) ([]store.ThreadMessageHit, error) {
	hits, err := a.store.SearchThreadMessages(query, limit)
	if err != nil {
		return nil, fmt.Errorf("search thread messages: %w", err)
	}
	return slicesx.OrEmpty(hits), nil
}

// SearchTimelineItems answers the find bar over the selected transcript of
// one thread: the visible rows that may hold a match, in document order, as
// timeline pages serve them (an agent scope answers its direct children); the
// find bar decides which hold one. A blank query answers no rows without an
// error. limit caps the rows. since, an earlier answer's state, answers only
// what changed after it when the store can. A cancelled call (the connection
// closed) stops the read.
//
//ao:scope threads:read
//ao:callerbound
func (a *App) SearchTimelineItems(ctx context.Context, threadID, query string, selection store.TimelineSelection, limit int, since *store.ThreadFindSince) (store.ThreadFindAnswer, error) {
	answer, err := a.store.SearchThreadItems(ctx, threadID, query, selection, limit, since)
	if err != nil {
		return store.ThreadFindAnswer{}, fmt.Errorf("search thread items: %w", err)
	}
	return answer, nil
}
