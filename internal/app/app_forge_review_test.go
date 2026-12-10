package app

import (
	"errors"
	"net/http"
	"reflect"
	"testing"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
)

func TestMapSubmitPRReviewResult(t *testing.T) {
	t.Parallel()
	reviewRef := gitops.PRReference{Forge: "gitlab", Host: "gitlab.example.com", Namespace: "team", Repo: "app", Number: 42}
	cases := []struct {
		name    string
		result  gitops.SubmitReviewResult
		err     error
		want    SubmitPRReviewResult
		wantErr bool
	}{
		{
			name:   "success",
			result: gitops.SubmitReviewResult{PostedReview: true, PostedFileComments: 2},
			want:   SubmitPRReviewResult{PostedReview: true, PostedFileComments: 2},
		},
		{
			name: "partial",
			err: &gitops.PartialSubmitError{
				PostedReview:       true,
				PostedFileComments: 1,
				FailedPath:         "README.md",
				Err:                errors.New("denied"),
			},
			want: SubmitPRReviewResult{
				PostedReview:       true,
				PostedFileComments: 1,
				PartialFailurePath: "README.md",
				PartialFailure:     "GitLab did not review team/app!42: denied",
				PartialFailureKind: gitops.ForgeErrorForge,
			},
		},
		{
			// The follow-up's failure reads as the reviewed sentence and
			// kind, not the forge's error text.
			name: "partial refused for a scope",
			err: &gitops.PartialSubmitError{
				PostedReview: true,
				Err:          &forgeapi.ForbiddenError{Status: &forgeapi.StatusError{Status: http.StatusForbidden, Body: `{"error":"insufficient_scope"}`}, Scope: "api"},
			},
			want: SubmitPRReviewResult{
				PostedReview:       true,
				PartialFailure:     "Your gitlab.example.com token lacks the `api` scope, so the app cannot review team/app!42. Create a token with that scope and log glab in with it.",
				PartialFailureKind: gitops.ForgeErrorForbidden,
			},
		},
		{
			name:    "hard error",
			err:     errors.New("no auth"),
			wantErr: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mapSubmitPRReviewResult(reviewRef, gitops.ActionReview, tt.result, tt.err)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v want %+v", got, tt.want)
			}
		})
	}
}

// SetPRThreadResolved refuses a bad argument before it can reach a forge;
// a call that went on would fail with a different error than the one
// asserted.
func TestSetPRThreadResolvedValidatesItsArguments(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	app := &App{}
	cases := []struct {
		name     string
		pr       gitops.PRReference
		threadID string
	}{
		{name: "zero number", pr: gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo"}, threadID: "PRRT_1"},
		{name: "unsplittable project", pr: gitops.PRReference{Forge: "github", Host: "github.com", Repo: "repo", Number: 9}, threadID: "PRRT_1"},
		{name: "blank thread id", pr: testPR, threadID: "   "},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := app.SetPRThreadResolved(t.Context(), tt.pr, tt.threadID, true); err == nil {
				t.Fatal("SetPRThreadResolved returned nil")
			}
		})
	}
}

func TestSetPRThreadResolvedRefusedDuringShutdown(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.shuttingDown.Store(true)
	if _, err := app.SetPRThreadResolved(t.Context(), testPR, "PRRT_1", true); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("error = %v, want ErrShuttingDown", err)
	}
}
