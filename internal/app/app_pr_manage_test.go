package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/testutil/waitfor"
)

// Two description edits of one PR opened on the same text: the second
// waits for the first's write and then re-reads, so the precondition
// refuses it instead of both passing it. The PR is one PR however its
// owner and repository are cased, as both forges resolve them.
func TestOverlappingDescriptionEditsRunOneAtATime(t *testing.T) {
	t.Parallel()
	shouted := testGitLabPR
	shouted.Namespace, shouted.Repo = "Group", "Widget"
	for _, tc := range []struct {
		name          string
		first, second gitops.PRReference
	}{
		{"one spelling", testGitLabPR, testGitLabPR},
		{"two spellings", testGitLabPR, shouted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			overlappingDescriptionEdits(t, tc.first, tc.second)
		})
	}
}

func overlappingDescriptionEdits(t *testing.T, firstPR, secondPR gitops.PRReference) {
	var mu sync.Mutex
	description := "old"
	inPut := make(chan struct{})
	release := make(chan struct{})
	puts, readsDuringPut := 0, 0
	putting := false
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/v4/metadata") {
			_, _ = w.Write([]byte(`{"version":"19.6.0-ee"}`))
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/merge_requests/12") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPut {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			puts++
			first := puts == 1
			putting = true
			mu.Unlock()
			if first {
				close(inPut)
				<-release
			}
			mu.Lock()
			description, putting = body["description"], false
			mu.Unlock()
			_, _ = w.Write([]byte(`{"iid":12}`))
			return
		}
		mu.Lock()
		if putting {
			readsDuringPut++
		}
		current := description
		mu.Unlock()
		out, _ := json.Marshal(map[string]any{"iid": 12, "title": "T", "description": current, "state": "opened", "sha": "h"})
		_, _ = w.Write(out)
	})
	app := NewApp()
	isolatedForgeCore(t, app, handler)
	// Registered after the server's close, so a failed wait below still
	// lets the held write go before the server waits on its handlers.
	let := sync.OnceFunc(func() { close(release) })
	t.Cleanup(let)
	edit := func(pr gitops.PRReference, text string) error {
		expected := "old"
		_, err := app.EditPR(context.Background(), pr, gitops.PREdit{Description: &text, ExpectedDescription: &expected})
		return err
	}
	first := make(chan error, 1)
	go func() { first <- edit(firstPR, "from A") }()
	<-inPut
	second := make(chan error, 1)
	go func() { second <- edit(secondPR, "from B") }()
	// B parks on A's management lock, past anything it could (wrongly) read
	// first; a B that reads, writes or returns instead ends the wait for the
	// assertions below to report.
	waitfor.Until(t, "the second edit to wait on the first's lock", func() bool {
		mu.Lock()
		strayed := readsDuringPut != 0 || puts != 1
		mu.Unlock()
		return strayed || len(second) > 0 || app.prManage.Refs(firstPR.Identity()) == 2
	})
	let()
	if err := <-first; err != nil {
		t.Fatalf("first edit: %v", err)
	}
	err := <-second
	if !errors.Is(err, gitops.ErrDescriptionChanged) {
		t.Fatalf("second edit = %v, want ErrDescriptionChanged", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if readsDuringPut != 0 || puts != 1 || description != "from A" {
		t.Fatalf("reads during the first write %d, writes %d, description %q", readsDuringPut, puts, description)
	}
}

// A management call whose context has already ended takes no lock and runs no
// forge write. Low-level keyedlock concurrency/refcounting lives in
// internal/keyedlock/keyedlock_test.go.
func TestPRManageRefusesAnEndedContext(t *testing.T) {
	t.Parallel()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var app App
	wrote := false
	if _, err := app.runPRManage(canceled, testGitLabPR, gitops.ActionEditPR, func(context.Context) error { wrote = true; return nil }); !errors.Is(err, context.Canceled) || wrote {
		t.Fatalf("a canceled management call = %v, wrote %v", err, wrote)
	}
}

// Marking a PR ready, from the title bar's menu (SetPRState) or the draft
// blocker (MarkPRReady), waits for a conversion to draft still being
// written, so the later press is what the forge ends on, and a failure
// names marking ready.
func TestMarkReadyWaitsForTheDraftWrite(t *testing.T) {
	t.Parallel()
	for name, ready := range map[string]func(*App) error{
		"SetPRState": func(app *App) error {
			_, err := app.SetPRState(context.Background(), testGitLabPR, gitops.PRStateReady)
			return err
		},
		"MarkPRReady": func(app *App) error {
			_, err := app.MarkPRReady(context.Background(), testGitLabPR)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var writes []bool
			lost := false
			inWrite := make(chan struct{})
			release := make(chan struct{})
			sent := func() []bool {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(writes)
			}
			app := NewApp()
			isolatedForgeCore(t, app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/api/v4/metadata") {
					_, _ = w.Write([]byte(`{"version":"19.6.0-ee"}`))
					return
				}
				var body struct {
					Variables struct {
						Draft bool `json:"draft"`
					} `json:"variables"`
				}
				if !strings.HasSuffix(r.URL.Path, "/api/graphql") || json.NewDecoder(r.Body).Decode(&body) != nil {
					http.NotFound(w, r)
					return
				}
				mu.Lock()
				writes = append(writes, body.Variables.Draft)
				first, fail := len(writes) == 1, lost
				mu.Unlock()
				if first {
					close(inWrite)
					<-release
				}
				if fail {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				out, _ := json.Marshal(map[string]any{"data": map[string]any{"mergeRequestSetDraft": map[string]any{"errors": []string{}, "mergeRequest": map[string]any{"draft": body.Variables.Draft}}}})
				_, _ = w.Write(out)
			}))
			let := sync.OnceFunc(func() { close(release) })
			t.Cleanup(let)
			drafting := make(chan error, 1)
			go func() {
				_, err := app.SetPRState(context.Background(), testGitLabPR, gitops.PRStateToDraft)
				drafting <- err
			}()
			<-inWrite
			readying := make(chan error, 1)
			go func() { readying <- ready(app) }()
			waitfor.Until(t, "marking ready to wait on the draft's lock", func() bool {
				return len(sent()) > 1 || len(readying) > 0 || app.prManage.Refs(testGitLabPR.Identity()) == 2
			})
			if got := sent(); len(got) != 1 {
				t.Fatalf("writes while the draft was held = %v, want the draft's alone", got)
			}
			let()
			if err := <-drafting; err != nil {
				t.Fatalf("convert to draft: %v", err)
			}
			if err := <-readying; err != nil {
				t.Fatalf("mark ready: %v", err)
			}
			if got := sent(); !slices.Equal(got, []bool{true, false}) {
				t.Fatalf("draft writes = %v, want true, then false", got)
			}
			mu.Lock()
			lost = true
			mu.Unlock()
			explained, isExplained := errors.AsType[*gitops.ForgeActionError](ready(app))
			if !isExplained || explained.Kind != gitops.ForgeErrorUnconfirmed || !strings.Contains(explained.Message, "mark ready") {
				t.Fatalf("a lost answer = %+v, want unconfirmed and naming mark ready", explained)
			}
		})
	}
}
