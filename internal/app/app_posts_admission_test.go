package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"

	"github.com/google/uuid"
)

// postsMarks maps each top-level row of threadID to whether it carries
// the posts marker, once the thread holds an answer.
func postsMarks(t *testing.T, a *App, threadID string) map[string]bool {
	t.Helper()
	var rows []store.Item
	waitfor.Until(t, "the thread to hold the answer", func() bool {
		var err error
		if rows, err = a.store.ListItems(threadID); err != nil {
			t.Fatalf("list items: %v", err)
		}
		for _, row := range rows {
			if row.Kind == "assistant_text" {
				return true
			}
		}
		return false
	})
	marks := map[string]bool{}
	for _, row := range rows {
		if row.ParentID == "" {
			marks[row.Kind] = marks[row.Kind] || row.Posts == store.PostsTurn
		}
	}
	return marks
}

// A message another thread sends to an assistant with no session starts
// the assistant's session, a posts session, and the turn the message
// opens is a posts turn: the message's row, which the send persisted
// before the session existed, ends marked, as does the answer.
func TestAColdSendFromAnotherThreadOpensAPostsTurn(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.app.postsSessionsOn = true
	f.mockClaude(t, "on it")
	target, _ := f.assistantTarget(t, "Reviewer.")

	ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{ThreadID: target.ID, Message: "look", WaitSeconds: 20})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)

	marks := postsMarks(t, f.app, target.ID)
	if !marks["user_text"] || !marks["assistant_text"] {
		t.Fatalf("rows of the posts turn marked by kind = %v, want the message and the answer marked", marks)
	}
}

// Admission is one answer at the session's registration: an assistant's
// current thread given the thread tools, with the tools switched on. Each
// input that is missing leaves the session ordinary, and no row of its
// turn is marked; so does an app that does not admit posts sessions,
// which is every running app until the feature ships.
func TestPostsAdmissionNeedsEveryInput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		feature   bool
		assistant bool
		setup     func(*testing.T, *App, store.Thread)
		want      bool
	}{
		{name: "admitted", feature: true, assistant: true, want: true},
		{name: "feature off", feature: false, assistant: true},
		{name: "not an assistant's thread", feature: true, assistant: false},
		{name: "thread tools switched off", feature: true, assistant: true, setup: func(t *testing.T, a *App, _ store.Thread) {
			if _, err := a.settings.Update(map[string]any{"threadToolsEnabled": false}); err != nil {
				t.Fatalf("switch thread tools off: %v", err)
			}
		}},
		{name: "thread tools off for the thread", feature: true, assistant: true, setup: func(_ *testing.T, a *App, thread store.Thread) {
			a.threadMCPServer().SetThreadEnabled(thread.ID, false)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			f.app.postsSessionsOn = tc.feature
			f.mockClaude(t, "on it")
			thread := f.caller
			if tc.assistant {
				thread, _ = f.assistantTarget(t, "Helper.")
			}
			if tc.setup != nil {
				tc.setup(t, f.app, thread)
			}
			if _, err := f.app.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
				t.Fatalf("SendMessage: %v", err)
			}
			marks := postsMarks(t, f.app, thread.ID)
			if marks["user_text"] != tc.want || marks["assistant_text"] != tc.want {
				t.Fatalf("rows marked by kind = %v, want marked %v", marks, tc.want)
			}
		})
	}
}

// No running app admits a posts session or runs a turn-end check:
// postsSessionsOn, the one place "off" lives, is assigned nowhere in the
// package's production code, so it keeps its zero value outside tests;
// postsOn is its only reader, and postsAdmission and the agy process hooks
// are postsOn's only callers.
func TestPostsSessionsAreOffOutsideTests(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	readers := map[string]bool{"postsOn": true}
	callers := map[string]bool{"postsAdmission": true, "agyProcessHooks": true}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			within := ""
			if fn != nil {
				within = fn.Name.Name
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "postsSessionsOn" {
							t.Errorf("%s assigns postsSessionsOn: only tests may turn posts sessions on", fset.Position(n.Pos()))
						}
					}
				case *ast.KeyValueExpr:
					if key, ok := n.Key.(*ast.Ident); ok && key.Name == "postsSessionsOn" {
						t.Errorf("%s sets postsSessionsOn in a literal: only tests may turn posts sessions on", fset.Position(n.Pos()))
					}
				case *ast.UnaryExpr:
					if sel, ok := n.X.(*ast.SelectorExpr); ok && n.Op == token.AND && sel.Sel.Name == "postsSessionsOn" {
						t.Errorf("%s takes postsSessionsOn's address: only tests may turn posts sessions on", fset.Position(n.Pos()))
					}
				case *ast.SelectorExpr:
					if n.Sel.Name == "postsSessionsOn" && !readers[within] {
						t.Errorf("%s reads postsSessionsOn outside postsOn", fset.Position(n.Pos()))
					}
					if n.Sel.Name == "postsOn" && !callers[within] {
						t.Errorf("%s calls postsOn outside postsAdmission and agyProcessHooks", fset.Position(n.Pos()))
					}
				}
				return true
			})
		}
	}
}
