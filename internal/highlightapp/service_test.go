package highlightapp

import (
	"context"
	"errors"
	"testing"
)

// A failed content lookup degrades to the unprimed result; a lookup whose
// context ended is the caller's error, not an unprimed success.
func TestPatchWithContextDegradesOnlyForLookupFailures(t *testing.T) {
	t.Parallel()
	lookupErr := errors.New("file gone at ref")
	var resolvedUnder error
	service := New(Config{
		ResolveContext: func(ctx context.Context, _, _ string, _ ContextRequest, _ int64) (string, error) {
			resolvedUnder = ctx.Err()
			if resolvedUnder != nil {
				return "", resolvedUnder
			}
			return "", lookupErr
		},
	})
	req := ContextRequest{Scope: "commit", Path: "demo.go", Patch: testPatch}

	res, err := service.PatchWithContext(t.Context(), "/w", "", req)
	if err != nil || res.Primed || len(res.Lines) == 0 {
		t.Fatalf("PatchWithContext(failed lookup) = %+v, %v; want unprimed lines, nil", res, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if res, err := service.PatchWithContext(ctx, "/w", "", req); !errors.Is(err, context.Canceled) {
		t.Fatalf("PatchWithContext(cancelled) = %+v, %v; want context.Canceled", res, err)
	}
	// The lookup runs on the request's context, so its git and store reads
	// stop with it.
	if !errors.Is(resolvedUnder, context.Canceled) {
		t.Fatalf("ResolveContext ran under a context with error %v, want the cancelled request's", resolvedUnder)
	}
}
