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
	service := New(Config{
		ResolveContext: func(ctx context.Context, _, _ string, _ ContextRequest, _ int64) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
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
}
