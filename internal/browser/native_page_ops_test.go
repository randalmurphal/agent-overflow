//go:build linux || darwin

package browser

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// opsView is a nativeView whose answers a test sets: evaluate answers
// every body with result, and the rest answer as their fields say. steps
// records the history steps taken.
type opsView struct {
	mu      sync.Mutex
	result  string
	evalErr error
	can     bool
	canErr  error
	loading bool
	loadErr error
	steps   []nativeHistoryStep
}

func (v *opsView) evaluate(ctx context.Context, _, _ string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.result, v.evalErr
}

func (v *opsView) canGo(bool) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.can, v.canErr
}

func (v *opsView) isLoading() (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.loading, v.loadErr
}

func (v *opsView) history(step nativeHistoryStep) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.steps = append(v.steps, step)
	return nil
}

func newOps(t *testing.T, view *opsView) *nativePageOps {
	t.Helper()
	return &nativePageOps{view: view, life: t.Context()}
}

// A view that cannot answer for its history or loading state fails the
// operation that asked, rather than reading as no history or as loaded.
func TestNativePageOpsReportViewFailures(t *testing.T) {
	gone := errors.New("the view is gone")
	t.Run("history state", func(t *testing.T) {
		ops := newOps(t, &opsView{canErr: gone})
		if _, _, err := ops.HistoryState(t.Context()); !errors.Is(err, gone) {
			t.Fatalf("HistoryState = %v", err)
		}
	})
	t.Run("history step", func(t *testing.T) {
		view := &opsView{canErr: gone}
		if err := newOps(t, view).History(t.Context(), "back"); !errors.Is(err, gone) {
			t.Fatalf("History(back) = %v", err)
		}
		if len(view.steps) != 0 {
			t.Fatalf("a step was taken without a readable history: %v", view.steps)
		}
	})
	t.Run("load wait", func(t *testing.T) {
		ops := newOps(t, &opsView{loadErr: gone})
		if err := ops.awaitLoad(t.Context()); !errors.Is(err, gone) {
			t.Fatalf("awaitLoad = %v", err)
		}
	})
	t.Run("page status", func(t *testing.T) {
		ops := newOps(t, &opsView{result: `{"URL":"https://example.test/","Ready":"complete"}`, loadErr: gone})
		if _, err := ops.PageStatus(t.Context()); !errors.Is(err, gone) {
			t.Fatalf("PageStatus = %v", err)
		}
	})
	t.Run("selection", func(t *testing.T) {
		ops := newOps(t, &opsView{evalErr: gone})
		if _, err := ops.SelectionText(t.Context()); !errors.Is(err, gone) {
			t.Fatalf("SelectionText = %v", err)
		}
	})
}

func TestNativePageOpsHistory(t *testing.T) {
	view := &opsView{}
	ops := newOps(t, view)
	if err := ops.History(t.Context(), "back"); err == nil || !strings.Contains(err.Error(), "no previous history entry") {
		t.Fatalf("back with no history = %v", err)
	}
	if err := ops.History(t.Context(), "forward"); err == nil || !strings.Contains(err.Error(), "no forward history entry") {
		t.Fatalf("forward with no history = %v", err)
	}
	view.can = true
	for _, action := range []string{"back", "forward", "reload", "stop"} {
		if err := ops.History(t.Context(), action); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}
	want := []nativeHistoryStep{nativeHistoryBack, nativeHistoryForward, nativeHistoryReload, nativeHistoryStop}
	if len(view.steps) != len(want) {
		t.Fatalf("steps = %v, want %v", view.steps, want)
	}
	for i := range want {
		if view.steps[i] != want[i] {
			t.Fatalf("steps = %v, want %v", view.steps, want)
		}
	}
	if err := ops.History(t.Context(), "sideways"); err == nil {
		t.Fatal("an unknown history action was accepted")
	}
}

// An operation ends with the page's lifetime as well as its caller's.
func TestNativePageOpsEndWithThePage(t *testing.T) {
	life, closePage := context.WithCancel(t.Context())
	ops := &nativePageOps{view: &opsView{loading: true}, life: life}
	closePage()
	if err := ops.awaitLoad(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("a load wait on a closed page = %v", err)
	}
	if _, err := ops.evalBody(t.Context(), "return 1;"); !errors.Is(err, context.Canceled) {
		t.Fatalf("an evaluation on a closed page = %v", err)
	}
}

func TestNativePageOpsDecodeResults(t *testing.T) {
	view := &opsView{result: "null"}
	ops := newOps(t, view)
	if raw, err := ops.evalBody(t.Context(), "return null;"); err != nil || raw != nil {
		t.Fatalf("a null result = %q, %v", raw, err)
	}
	view.result = `"picked text"`
	if selected, err := ops.SelectionText(t.Context()); err != nil || selected != "picked text" {
		t.Fatalf("SelectionText = %q, %v", selected, err)
	}
	view.result = `{"contentType":" text/plain ","base64":"aGVsbG8="}`
	fetch, err := ops.AssetFetcher(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	asset, err := fetch("https://example.test/a.txt")
	if err != nil || asset.ContentType != "text/plain" {
		t.Fatalf("asset = %+v, %v", asset, err)
	}
	var out strings.Builder
	if _, err := asset.Copy(&out, 4, 100); err == nil {
		t.Fatal("an asset past the per-file limit was copied")
	}
	if n, err := asset.Copy(&out, 5, 5); err != nil || n != 5 || out.String() != "hello" {
		t.Fatalf("copy = %d, %q, %v", n, out.String(), err)
	}
}

// heldView is an opsView whose evaluations report on started, then answer once
// answer is closed, as a promise that is still pending.
type heldView struct {
	opsView
	started chan struct{}
	answer  chan struct{}
}

func (v *heldView) evaluate(ctx context.Context, world, body string) (string, error) {
	v.started <- struct{}{}
	select {
	case <-v.answer:
		return v.opsView.evaluate(ctx, world, body)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// WebKit never answers for a script whose document the page left. One the page
// was sent as the document changed still answers, and so does a later one.
func TestNativePageOpsEndScriptsOfAReplacedDocument(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		view := &heldView{opsView: opsView{result: `{"URL":"https://example.test/","Title":"new"}`}, started: make(chan struct{}, 4), answer: make(chan struct{})}
		ops := &nativePageOps{view: view, life: t.Context()}
		run := func(start func() error) <-chan error {
			done := make(chan error, 1)
			go func() { done <- start() }()
			<-view.started
			return done
		}
		script := func() error {
			_, err := ops.evalBody(t.Context(), "return await never;")
			return err
		}
		began := time.Now()
		left := run(script)
		ops.documentReplaced()
		later := run(script)
		if err := <-left; !errors.Is(err, errDocumentReplaced) || time.Since(began) != replacedScriptGrace {
			t.Fatalf("the script of the document left = %v after %v", err, time.Since(began))
		}

		// A read is made again in the new document.
		read := run(func() error {
			_, title, err := ops.Info(t.Context())
			if err == nil && title != "new" {
				err = errors.New("read " + title)
			}
			return err
		})
		ops.documentReplaced()
		if err := <-later; !errors.Is(err, errDocumentReplaced) {
			t.Fatalf("the later script = %v", err)
		}
		<-view.started
		close(view.answer)
		if err := <-read; err != nil {
			t.Fatalf("the read = %v", err)
		}

		// An asset is fetched by the page itself, so never by another document.
		view.answer = make(chan struct{})
		fetch, err := ops.AssetFetcher(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		asset := run(func() error {
			_, err := fetch("https://example.test/signed.png")
			return err
		})
		ops.documentReplaced()
		if err := <-asset; !errors.Is(err, errDocumentReplaced) {
			t.Fatalf("the asset = %v", err)
		}
		if _, err := fetch("https://example.test/next.png"); !errors.Is(err, errDocumentReplaced) || len(view.started) != 0 {
			t.Fatalf("the bundle's next asset = %v, with %d scripts sent to the new document", err, len(view.started))
		}

		crossed := run(script)
		ops.documentReplaced()
		<-time.After(100 * time.Millisecond)
		close(view.answer)
		if err := <-crossed; err != nil {
			t.Fatalf("a script that answered as the document changed = %v", err)
		}
	})
}
