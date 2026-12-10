package app

import (
	"context"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/transport"
)

// The bound methods of the forge pumps: the review pane's PR updates, the
// Pipelines tab's pipeline, the Pull requests page's list and their CI
// actions. Each forwards to forgeapp.Service (forgeService), which owns
// the pumps, their validation and their lifetime.

// SubscribePRUpdates begins polling a pull request for detail/review-thread
// changes and returns the current snapshot plus the handle that releases it.
//
// One PR gets one pump however many callers subscribe to it: the first
// acquire starts the ticker, later ones take a reference, and the last
// release tears it down. The subscription is also released automatically
// when the calling WS connection drops (transport.ConnState cleanup); the
// frontend SHOULD still unsubscribe on unmount — the connection-tied
// cleanup is the safety net for unclean disconnects.
//
// A JOINER DOES NOT FETCH. The pump already holds the PR's current
// snapshot, so a second pane opening the same PR costs zero forge
// requests and, more importantly, cannot be handed a DIFFERENT snapshot
// than the one every other subscriber of that pump is showing. One pump,
// one snapshot: the fetch happens only on the path that creates a pump, and
// even there a pump that appeared concurrently wins and its snapshot is
// what the caller gets.
//
//ao:scope git:operate
//ao:route selected
func (a *App) SubscribePRUpdates(ctx context.Context, pr gitops.PRReference) (PRUpdateSubscriptionResult, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return PRUpdateSubscriptionResult{}, err
	}
	return a.forgeService().SubscribePRUpdates(ctx, conn, pr)
}

// UnsubscribePRUpdates releases a subscription, from whichever connection
// asks; the connection that subscribed is untied with the handle.
//
//ao:scope git:operate
//ao:route home
func (a *App) UnsubscribePRUpdates(ctx context.Context, subscriptionID string) error {
	return a.forgeService().UnsubscribePRUpdates(ctx, subscriptionID)
}

// SetPRUpdatesActive reports whether ONE subscriber currently wants its PR
// polled. The frontend drives it from document visibility so a hidden
// window stops sending forge requests every tick.
//
// The reports compose: a PR's pump polls while ANY of its subscribers is
// active, and pauses only once every one of them has gone quiet. Each
// handle remembers its own last report, so repeated calls in the same
// direction are idempotent and a hidden client that unsubscribes cannot
// leave a phantom vote behind.
//
// An unknown id is a no-op, not an error: visibility flips race scope
// switches and pane disposal, and losing that race is benign.
//
//ao:scope git:operate
//ao:route home
func (a *App) SetPRUpdatesActive(subscriptionID string, active bool) error {
	return a.forgeService().SetPRUpdatesActive(subscriptionID, active)
}

// RunPRCIAction runs one CI action on a subscribed pull request's head
// pipeline (SubscribePRUpdates' id).
//
//ao:scope git:operate
//ao:route home
func (a *App) RunPRCIAction(ctx context.Context, subscriptionID string, req CIActionRequest) (CIActionResult, error) {
	return a.forgeService().RunPRCIAction(ctx, subscriptionID, req)
}

// RunPipelineAction runs one CI action on a subscribed pipeline
// (SubscribePipeline's id).
//
//ao:scope git:operate
//ao:route home
func (a *App) RunPipelineAction(ctx context.Context, subscriptionID string, req CIActionRequest) (CIActionResult, error) {
	return a.forgeService().RunPipelineAction(ctx, subscriptionID, req)
}

// SubscribePipeline starts following one pipeline of repo and returns its
// current state and the handle that releases it. The first caller reads
// the pipeline (its action, so interactive) and creates the pump; a
// joiner is handed the pump's own state without a forge call. A failed
// first read still creates the pump, carrying the failure, which retries.
// The subscription is released when the calling connection drops.
//
//ao:scope git:operate
//ao:route selected
func (a *App) SubscribePipeline(ctx context.Context, repo gitops.RepoReference, id string) (PipelineSubscriptionResult, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return PipelineSubscriptionResult{}, err
	}
	return a.forgeService().SubscribePipeline(ctx, conn, repo, id)
}

// SetPipelineActive reports whether one subscriber currently shows its
// pipeline; the pump pauses while every subscriber is hidden. An unknown
// id is a no-op, as SetPRUpdatesActive's.
//
//ao:scope git:operate
//ao:route home
func (a *App) SetPipelineActive(ctx context.Context, subscriptionID string, active bool) error {
	return a.forgeService().SetPipelineActive(ctx, subscriptionID, active)
}

// SetPipelineFollows replaces the job logs one pipeline subscription
// follows, as SetPRCILogFollows does for a PR's: the pump fetches each
// requested job now and the reply carries their logs; later changes ride
// pr:ci_log frames carrying the pipeline's key.
//
//ao:scope git:operate
//ao:route home
func (a *App) SetPipelineFollows(ctx context.Context, subscriptionID string, jobIDs []string) (PRCILogFollowResult, error) {
	return a.forgeService().SetPipelineFollows(ctx, subscriptionID, jobIDs)
}

// RefreshPipeline reads a subscribed pipeline now; the change reaches
// every subscriber on ci:pipeline_updated and the error is the read's
// failure, for the button that asked.
//
//ao:scope git:operate
//ao:route home
func (a *App) RefreshPipeline(ctx context.Context, subscriptionID string) error {
	return a.forgeService().RefreshPipeline(ctx, subscriptionID)
}

// UnsubscribePipeline releases a subscription, from whichever connection
// asks; the connection that subscribed is untied with the handle.
//
//ao:scope git:operate
//ao:route home
func (a *App) UnsubscribePipeline(ctx context.Context, subscriptionID string) error {
	return a.forgeService().UnsubscribePipeline(ctx, subscriptionID)
}

// SubscribePRList starts the list pump, or joins it, and answers at once:
// with the pump's last frame when it published one, else the snapshot
// assembled from the stored copy (app_pr_list_store.go). The pump starts
// after that read, so its first tick, the user's action and so
// interactive, follows the answer with a frame per project as each read
// lands. The subscription ends with the calling
// connection. Routed to the selected computer like SubscribePRUpdates;
// the handle calls route home, and the caller pins them to the computer
// that answered.
//
//ao:scope git:operate
//ao:route selected
//ao:callerbound
func (a *App) SubscribePRList(ctx context.Context) (PRListSubscriptionResult, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return PRListSubscriptionResult{}, err
	}
	return a.forgeService().SubscribePRList(ctx, conn)
}

// SetPRListActive reports whether one subscriber shows the list; the pump
// reads nothing while every subscriber is hidden. An unknown id is a
// no-op.
//
//ao:scope git:operate
//ao:route home
func (a *App) SetPRListActive(ctx context.Context, subscriptionID string, active bool) error {
	return a.forgeService().SetPRListActive(ctx, subscriptionID, active)
}

// RefreshPRList has the pump read every project now, as the user's
// action. Per-project failures are in the frames that follow.
//
//ao:scope git:operate
//ao:route home
func (a *App) RefreshPRList(ctx context.Context, subscriptionID string) error {
	return a.forgeService().RefreshPRList(ctx, subscriptionID)
}

// UnsubscribePRList releases a subscription, from whichever connection
// asks; the connection that subscribed is untied with the handle.
//
//ao:scope git:operate
//ao:route home
func (a *App) UnsubscribePRList(ctx context.Context, subscriptionID string) error {
	return a.forgeService().UnsubscribePRList(ctx, subscriptionID)
}
