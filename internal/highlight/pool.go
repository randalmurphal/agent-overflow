package highlight

import (
	"math"
	"sync"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

// maxPooledSourceBytes is the largest source whose parser or query cursor
// goes back to its pool. Both keep the C buffers their largest use grew
// until Close: a parser its parse stacks and subtree pool, a query cursor
// its capture lists, which it allocates one by one and frees only in
// ts_query_cursor_delete. A pooled object that served a large source would
// keep that growth for the life of the process, so it is closed instead; a
// new one costs microseconds against a parse of that size.
const maxPooledSourceBytes = 64 << 10

// idlePool holds idle tree-sitter C objects for reuse. Parsers are not
// thread-safe and not tied to a language until SetLanguage, so one pool
// serves every grammar; query cursors are language-independent. An object
// is borrowed by one caller at a time.
type idlePool[T any] struct {
	idle  chan T
	close func(T)
}

func newIdlePool[T any](size int, close func(T)) *idlePool[T] {
	return &idlePool[T]{idle: make(chan T, size), close: close}
}

func (p *idlePool[T]) get() (T, bool) {
	select {
	case v := <-p.idle:
		return v, true
	default:
		var zero T
		return zero, false
	}
}

// put pools v, or closes it when the pool is full.
func (p *idlePool[T]) put(v T) {
	select {
	case p.idle <- v:
	default:
		p.close(v)
	}
}

// drain closes every idle object. Borrowed objects are not in the pool and
// are unaffected; they return to it, or close, when released.
func (p *idlePool[T]) drain() {
	for {
		select {
		case v := <-p.idle:
			p.close(v)
		default:
			return
		}
	}
}

func (p *idlePool[T]) len() int { return len(p.idle) }

var (
	parserPool = newIdlePool(8, (*tree_sitter.Parser).Close)
	// Query cursors are reused across paintCaptures calls to avoid per-chunk
	// C malloc/free churn during live code streaming.
	queryCursorPool = newIdlePool(8, (*tree_sitter.QueryCursor).Close)
)

// drainPools closes every idle parser and query cursor, freeing the C
// buffers they kept. The next parse creates fresh ones.
func drainPools() {
	parserPool.drain()
	queryCursorPool.drain()
}

func acquireQueryCursor() *tree_sitter.QueryCursor {
	if qc, ok := queryCursorPool.get(); ok {
		return qc
	}
	return tree_sitter.NewQueryCursor()
}

// releaseQueryCursor pools qc, or closes it when the queries it ran
// covered more than maxPooledSourceBytes of source.
func releaseQueryCursor(qc *tree_sitter.QueryCursor, queriedBytes int) {
	if queriedBytes > maxPooledSourceBytes {
		qc.Close()
		return
	}
	qc.SetByteRange(0, math.MaxUint)
	queryCursorPool.put(qc)
}

const maxRetainedPaintSpanCap = 4096

var paintSpanPool = sync.Pool{
	New: func() any {
		s := make([]paintSpan, 0, 256)
		return &s
	},
}

const maxRetainedClassSlabCap = 64 * 1024

var classSlabPool = sync.Pool{
	New: func() any {
		s := make([]uint16, 0, 4096)
		return &s
	},
}

func acquireClassSlab(n int) (*[]uint16, []uint16) {
	if n <= 0 {
		return nil, nil
	}
	if n > maxRetainedClassSlabCap {
		return nil, make([]uint16, n)
	}
	ptr := classSlabPool.Get().(*[]uint16)
	buf := *ptr
	if cap(buf) < n {
		buf = make([]uint16, n)
	} else {
		buf = buf[:n]
		clear(buf)
	}
	return ptr, buf
}

func releaseClassSlab(ptr *[]uint16, buf []uint16) {
	if ptr == nil || cap(buf) > maxRetainedClassSlabCap {
		return
	}
	*ptr = buf[:0]
	classSlabPool.Put(ptr)
}

func acquireParser() *tree_sitter.Parser {
	p, ok := parserPool.get()
	if !ok {
		p = tree_sitter.NewParser()
	}
	// Timeout via the parser-level deadline, NOT ParseWithOptions:
	// go-tree-sitter v0.25.0's ParseWithOptions leaks its options
	// payload on every call (pointer.Save with no matching Unref,
	// parser.go:350), permanently retaining each parse's callback.
	// SetTimeoutMicros is deprecated upstream but leak-free. It is set
	// on every acquire so a pooled parser carries the current
	// parseTimeout. Revisit when upgrading past v0.25 (0.26 removes
	// this API).
	p.SetTimeoutMicros(uint64(parseTimeout.Microseconds())) //nolint:staticcheck // SA1019: the replacement leaks per call in v0.25.0, see above.
	return p
}

// releaseParser returns a parser whose last parse COMPLETED to the
// pool, or closes it when that parse covered more than
// maxPooledSourceBytes (parsedBytes is 0 when it parsed nothing). Parsers
// whose parse was cancelled must be Closed instead: upstream's
// ts_parser_reset does not clear canceled_balancing, so a parse cancelled
// during tree balancing trips a C assertion (and aborts the process) on
// the parser's next use — Reset is not enough.
func releaseParser(p *tree_sitter.Parser, parsedBytes int) {
	if parsedBytes > maxPooledSourceBytes {
		p.Close()
		return
	}
	// A previous use may have narrowed the parser to injection ranges;
	// clear that before the next borrower.
	if err := p.SetIncludedRanges(nil); err != nil {
		p.Close()
		return
	}
	parserPool.put(p)
}

// parsedBytes is how much of src a parse restricted to included (all of
// src when included is nil) reads.
func parsedBytes(src []byte, included []tree_sitter.Range) int {
	if included == nil {
		return len(src)
	}
	n := 0
	for _, r := range included {
		n += int(r.EndByte - r.StartByte)
	}
	return n
}

// parseWithDeadline parses src (incrementally reusing oldTree when non-nil),
// halting at the parser's configured timeout (set by acquireParser). Returns
// nil on timeout; the caller must Close the parser (see releaseParser) and
// degrade to plain text.
func parseWithDeadline(p *tree_sitter.Parser, src []byte, oldTree *tree_sitter.Tree) *tree_sitter.Tree {
	return p.Parse(src, oldTree)
}
