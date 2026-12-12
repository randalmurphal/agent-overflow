package triage

import (
	"encoding/json"
	"fmt"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"

	"github.com/google/uuid"
)

// A posts turn's output: the posts its main agent writes (PublishPost) and
// its quiet end (EndTurnQuiet). Either is taken only from the session's
// main agent (postsCallerLocked), only into the registration's open posts
// turn, and only before that turn's settlement is claimed. A post is
// written outside r.mu, so the claim waits for the posts in flight
// (waitPostsPublishedLocked): a turn is classified only once every post
// admitted into it is written or has failed, and none is admitted after.

// PostRefusal is why the router took no post or quiet end.
type PostRefusal uint8

const (
	// PostTaken: the post is written, or the turn ends quiet.
	PostTaken PostRefusal = iota
	// PostNotMain: a subagent, a child, another conversation or another
	// turn made the call.
	PostNotMain
	// PostUnconfirmed: nothing the session's stream said places the call.
	PostUnconfirmed
	// PostNoTurn: the registration is retired, or has no open posts turn
	// whose settlement is unclaimed.
	PostNoTurn
)

// Post is one post: the caller, its text, and what it does to the
// thread's attention flag.
type Post struct {
	Caller    provider.ToolCaller
	Text      string
	Attention store.PostAttention
}

// PostResult is what PublishPost did: the refusal, or the post row and,
// when the flag changed, the thread row.
type PostResult struct {
	Refusal     PostRefusal
	Row         store.Item
	Thread      store.Thread
	FlagChanged bool
}

// admitPostsOutputLocked is the posts turn the caller may end with a post
// or quietly, with its index, or why it may not.
func (r *Router) admitPostsOutputLocked(threadID, sessionToken string, caller provider.ToolCaller) (*postsTurn, int, PostRefusal) {
	if r.frameRetiredLocked(threadID, sessionToken) {
		return nil, 0, PostNoTurn
	}
	st := r.threadStateIfPresent(threadID)
	if st == nil || !st.openTurnSet || st.settledTurns[st.openTurn] {
		return nil, 0, PostNoTurn
	}
	pt := st.postsTurns[st.openTurn]
	if pt == nil {
		return nil, 0, PostNoTurn
	}
	switch st.postsCallerLocked(pt, caller) {
	case callerMain:
		return pt, st.openTurn, PostTaken
	case callerNotMain:
		return nil, 0, PostNotMain
	case callerUnconfirmed:
	}
	return nil, 0, PostUnconfirmed
}

// PublishPost writes post into the open posts turn of sessionToken's
// session of threadID, with its flag change in the same write
// (store.InsertPost), and counts it once written. A refused post writes
// nothing.
func (r *Router) PublishPost(threadID, sessionToken string, post Post) (PostResult, error) {
	r.mu.Lock()
	pt, turn, refusal := r.admitPostsOutputLocked(threadID, sessionToken, post.Caller)
	if refusal != PostTaken {
		r.mu.Unlock()
		return PostResult{Refusal: refusal}, nil
	}
	pt.publishing++
	gate := r.postWriteGate
	r.mu.Unlock()

	written := false
	defer func() {
		r.mu.Lock()
		pt.publishing--
		if written {
			pt.committed++
		}
		r.postsPublished.Broadcast()
		r.mu.Unlock()
	}()
	if gate != nil {
		gate(threadID)
	}
	now := time.Now().UnixMilli()
	item := store.Item{
		ID: "post:" + uuid.NewString(), ThreadID: threadID, TurnIndex: turn,
		Kind: "assistant_text", Role: "assistant", Status: statusCompleted,
		Summary: post.Text, Posts: store.PostsPost, CreatedAt: now, UpdatedAt: now,
	}
	// A post renders as a settled assistant message does.
	r.stampSettledProse(&item, post.Text, nil)
	row, thread, changed, err := r.store.InsertPost(item, post.Attention)
	if err != nil {
		return PostResult{}, fmt.Errorf("triage: write post of %s/%d: %w", threadID, turn, err)
	}
	written = true
	r.afterItemPersisted(row, nil, nil, false, true)
	return PostResult{Row: row, Thread: thread, FlagChanged: changed}, nil
}

// EndTurnQuiet ends the open posts turn of sessionToken's session of
// threadID quietly: it shows the person nothing.
func (r *Router) EndTurnQuiet(threadID, sessionToken string, caller provider.ToolCaller) PostRefusal {
	r.mu.Lock()
	defer r.mu.Unlock()
	pt, _, refusal := r.admitPostsOutputLocked(threadID, sessionToken, caller)
	if refusal == PostTaken {
		pt.quiet = true
	}
	return refusal
}

// waitPostsPublishedLocked waits, holding r.mu between waits, until no
// post admitted into threadID's posts turn turnIndex is in flight. What
// bounds the wait: a post is admitted only while the turn's settlement is
// unclaimed, and each admitted post is one store.InsertPost transaction,
// which ends, written or failed, and then wakes the waiter. A post's write
// waits on nothing the caller of this holds: it takes r.mu only after the
// write.
func (r *Router) waitPostsPublishedLocked(threadID string, turnIndex int) {
	for {
		st := r.threadStateIfPresent(threadID)
		if st == nil {
			return
		}
		pt := st.postsTurns[turnIndex]
		if pt == nil || pt.publishing == 0 {
			return
		}
		if r.postsClaimWaitHook != nil {
			r.postsClaimWaitHook(threadID)
		}
		r.postsPublished.Wait()
	}
}

// PostCallerWarningText is the warning a posts session gets when its
// output calls do not say who made them, so none can be accepted.
const PostCallerWarningText = "Agent Overflow cannot accept the assistant's posts in this session: its calls do not say who made them. " +
	"Turns that end without a post are flagged."

// WarnPostCaller warns, once per registration, that sessionToken's posts
// session of threadID made an output call that does not say who made it
// (provider.ErrNoToolCaller), which is refused. The warning is a standing
// one (store.PostCallerNotificationKind).
func (r *Router) WarnPostCaller(threadID, sessionToken string) error {
	r.mu.Lock()
	if r.frameRetiredLocked(threadID, sessionToken) {
		r.mu.Unlock()
		return nil
	}
	st := r.state(threadID)
	if !st.postsSession || st.postCallerWarned {
		r.mu.Unlock()
		return nil
	}
	st.postCallerWarned = true
	r.mu.Unlock()
	return r.HandleSynthetic(provider.ProviderEvent{
		Kind:      provider.EventNotification,
		ThreadID:  threadID,
		Content:   PostCallerWarningText,
		Meta:      json.RawMessage(`{"kind":"` + store.PostCallerNotificationKind + `"}`),
		Timestamp: time.Now(),
	})
}
