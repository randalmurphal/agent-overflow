package codex

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type probeTestReader struct {
	reads   chan readResult
	entered chan struct{}
}

func (r *probeTestReader) ReadLine() ([]byte, error) {
	r.entered <- struct{}{}
	result := <-r.reads
	return result.line, result.err
}

func waitProbeReader(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not progress")
	}
}

func TestProbeLineReaderLifecycle(t *testing.T) {
	t.Run("first error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &probeTestReader{make(chan readResult), make(chan struct{}, 1)}
		out := make(chan readResult, 1)
		done := make(chan struct{})
		go func() { defer close(done); readProbeLines(ctx, r, out) }()
		waitProbeReader(t, r.entered)
		want := errors.New("first read failed")
		r.reads <- readResult{err: want}
		waitProbeReader(t, done)
		if got := <-out; !errors.Is(got.err, want) {
			t.Fatalf("got %v, want first error %v", got.err, want)
		}
	})
	t.Run("cancel blocked send", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &probeTestReader{make(chan readResult), make(chan struct{}, 1)}
		out := make(chan readResult, 1)
		done := make(chan struct{})
		go func() { defer close(done); readProbeLines(ctx, r, out) }()
		waitProbeReader(t, r.entered)
		r.reads <- readResult{line: []byte("first")}
		waitProbeReader(t, r.entered)
		r.reads <- readResult{line: []byte("second")}
		cancel()
		waitProbeReader(t, done)
		if got := string((<-out).line); got != "first" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("cancel blocked read and teardown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &probeTestReader{make(chan readResult), make(chan struct{}, 1)}
		out := make(chan readResult, 1)
		done := make(chan struct{})
		go func() { defer close(done); readProbeLines(ctx, r, out) }()
		waitProbeReader(t, r.entered)
		cancel()
		// Process teardown unblocks ReadLine; cancellation alone cannot interrupt it.
		r.reads <- readResult{err: errors.New("process closed")}
		waitProbeReader(t, done)
	})
}

// Probe readers must use the shared pump. The one-shot client has a distinct
// single-read contract; connection and login readers own long-lived streams.
func TestProbeReaderHasOneOwner(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	owners := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") || path == "oneshot_client.go" {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "ReadLine" {
					return true
				}
				if path == "probe.go" && fn.Name.Name == "readProbeLines" {
					owners++
					return true
				}
				if (path == "conn.go" || path == "login.go") && fn.Name.Name == "readLoop" {
					return true
				}
				t.Errorf("%s: probe ReadLine must use readProbeLines", fset.Position(call.Pos()))
				return true
			})
		}
	}
	if owners != 1 {
		t.Fatalf("want one probe reader, found %d", owners)
	}
}
