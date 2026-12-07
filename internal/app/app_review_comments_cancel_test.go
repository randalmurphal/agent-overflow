package app

import (
	"context"
	"testing"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
)

// A review-comment write waiting on the thread's mutation lock gives up
// when its request context ends, and writes nothing.
func TestReviewCommentWritesHonorTheirContext(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := testThread("thread-review-comment-cancel")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	now := time.Now().UnixMilli()
	if err := app.store.InsertItemWithPayload(store.Item{
		ID: "plan-item", ThreadID: thread.ID, Kind: "tool_call", Role: "assistant", Status: "completed",
		PayloadID: "plan-payload", ToolName: "plan", CreatedAt: now, UpdatedAt: now,
	}, store.Payload{
		ID: "plan-payload", Kind: "proposed_plan", Data: []byte("# Plan\n\nOne"), CreatedAt: now,
	}); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	planInput := store.ProposedPlanCommentInput{PlanItemID: "plan-item", StartLine: 3, EndLine: 3, Body: "Kept."}
	plan, err := app.CreateProposedPlanComment(t.Context(), thread.ID, planInput)
	if err != nil {
		t.Fatalf("CreateProposedPlanComment(live) error = %v", err)
	}
	diffInput := diffReviewPRInput("Kept.")
	diff, err := app.CreateDiffReviewComment(t.Context(), thread.ID, diffInput)
	if err != nil {
		t.Fatalf("CreateDiffReviewComment(live) error = %v", err)
	}

	edit := "Changed."
	for name, write := range map[string]func(context.Context) error{
		"CreateProposedPlanComment": func(ctx context.Context) error {
			_, err := app.CreateProposedPlanComment(ctx, thread.ID, planInput)
			return err
		},
		"UpdateProposedPlanComment": func(ctx context.Context) error {
			_, err := app.UpdateProposedPlanComment(ctx, thread.ID, plan.ID, store.ProposedPlanCommentUpdate{Body: edit})
			return err
		},
		"DeleteProposedPlanComment": func(ctx context.Context) error {
			return app.DeleteProposedPlanComment(ctx, thread.ID, plan.ID)
		},
		"CreateDiffReviewComment": func(ctx context.Context) error {
			_, err := app.CreateDiffReviewComment(ctx, thread.ID, diffInput)
			return err
		},
		"UpdateDiffReviewComment": func(ctx context.Context) error {
			_, err := app.UpdateDiffReviewComment(ctx, thread.ID, diff.ID, store.DiffReviewCommentUpdate{Body: edit})
			return err
		},
		"DeleteDiffReviewComment": func(ctx context.Context) error {
			return app.DeleteDiffReviewComment(ctx, thread.ID, diff.ID)
		},
	} {
		unlock := app.threadApplication().LockMutations(thread.ID)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- write(ctx) }()
		waitfor.Until(t, name+" waits on the mutation lock", func() bool {
			return app.threadApplication().MutationLockRefs(thread.ID) == 2
		})
		cancel()
		var err error
		select {
		case err = <-done:
		case <-time.After(waitfor.Budget(t)):
			unlock()
			<-done
			t.Fatalf("%s kept waiting on the mutation lock after its context ended", name)
		}
		unlock()
		wantCanceled(t, name, err)
	}

	plans, err := app.ListProposedPlanComments(thread.ID, "plan-item")
	if err != nil || len(plans) != 1 || plans[0].Body != "Kept." || plans[0].Status != plan.Status {
		t.Fatalf("plan comments after cancelled writes = %+v, %v; want only the unchanged one", plans, err)
	}
	diffs, err := app.ListDiffReviewComments(thread.ID, diff.Scope, diff.SourceKey)
	if err != nil || len(diffs) != 1 || diffs[0].Body != "Kept." || diffs[0].Status != diff.Status {
		t.Fatalf("diff comments after cancelled writes = %+v, %v; want only the unchanged one", diffs, err)
	}
}
