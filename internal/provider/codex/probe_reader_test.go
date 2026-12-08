package codex

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/workgroup"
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
		select {
		case got := <-out:
			if !errors.Is(got.err, want) {
				t.Fatalf("got %v, want first error %v", got.err, want)
			}
		default:
			t.Fatal("reader exited without delivering first error")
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

// Exercise the launcher after an early response, with a trailing frame filling
// its buffer and teardown producing EOF. The bubble fails if the worker leaks.
func TestStartLineReaderStopsAfterEarlyResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &probeTestReader{make(chan readResult), make(chan struct{}, 1)}
		var readers workgroup.Group
		defer readers.Close()
		out := startLineReader(ctx, r, &readers)
		<-r.entered
		r.reads <- readResult{line: []byte("response")}
		if got := string((<-out).line); got != "response" {
			t.Fatalf("got %q", got)
		}
		<-r.entered
		r.reads <- readResult{line: []byte("trailing")}
		<-r.entered
		r.reads <- readResult{err: io.EOF}
		synctest.Wait() // EOF is waiting to send behind the trailing frame.
		cancel()
		synctest.Wait()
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
	oneshotReads := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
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
				if path == "oneshot_client.go" && fn.Name.Name == "readLine" && fn.Recv != nil && len(fn.Recv.List) == 1 {
					if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
						if name, ok := star.X.(*ast.Ident); ok && name.Name == "oneshotClient" {
							oneshotReads++
							return true
						}
					}
				}
				if (path == "conn.go" || path == "login.go") && fn.Name.Name == "readLoop" {
					return true
				}
				t.Errorf("%s: probe ReadLine must use readProbeLines", fset.Position(call.Pos()))
				return true
			})
		}
	}
	if oneshotReads != 1 {
		t.Fatalf("want one one-shot read, found %d", oneshotReads)
	}
	if owners != 1 {
		t.Fatalf("want one probe reader, found %d", owners)
	}
}
