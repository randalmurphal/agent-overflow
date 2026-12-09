package highlight

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/memtrim"
)

// productionParseHeap is the release the package runs with.
var productionParseHeap = parseHeap

// TestMain keeps parses from arming the production release, which drains
// the pools: a release that one test's parse armed would otherwise drain
// them under another test's assertions.
func TestMain(m *testing.M) {
	parseHeap = &heapRelease{release: memtrim.ReleaseFreedMemory, maxDelay: releaseMaxDelay}
	os.Exit(m.Run())
}

// A pooled parser takes the parse deadline current when it is acquired, so
// a test that lifts parseTimeout leaves no pooled parser without one.
func TestAcquiredParserCarriesCurrentTimeout(t *testing.T) {
	prevTimeout := parseTimeout
	defer func() { parseTimeout = prevTimeout }()
	drainPools()

	parseTimeout = 0
	lifted := acquireParser()
	if got := lifted.TimeoutMicros(); got != 0 { //nolint:staticcheck // SA1019: acquireParser sets this deprecated deadline (pool.go).
		t.Fatalf("lifted deadline: parser timeout %d µs, want 0", got)
	}
	releaseParser(lifted, 0)

	parseTimeout = prevTimeout
	p := acquireParser()
	defer p.Close()
	if p != lifted {
		t.Fatal("acquire did not reuse the pooled parser")
	}
	if got, want := p.TimeoutMicros(), uint64(prevTimeout.Microseconds()); got != want { //nolint:staticcheck // SA1019: acquireParser sets this deprecated deadline (pool.go).
		t.Fatalf("pooled parser timeout %d µs, want %d", got, want)
	}
}

// goSource returns Go source of at least n bytes.
func goSource(n int) []byte {
	var b strings.Builder
	b.WriteString("package main\n\n")
	for i := 0; b.Len() < n; i++ {
		b.WriteString("var v = []int{1, 2, 3} // padding line\n")
	}
	return []byte(b.String())
}

// liftParseTimeout runs every parse in the test to completion, so a parser
// is closed for its size and never because its parse timed out.
func liftParseTimeout(t *testing.T) {
	t.Helper()
	prev := parseTimeout
	parseTimeout = 0
	t.Cleanup(func() { parseTimeout = prev })
}

// A parse or query over more than maxPooledSourceBytes closes its parser
// and query cursor instead of pooling the C buffers it grew; a small one
// pools them.
func TestOversizedParsesAreNotPooled(t *testing.T) {
	liftParseTimeout(t)
	t.Cleanup(drainPools)

	drainPools()
	if res := Highlight(LangGo, goSource(1<<10)); res.Incomplete {
		t.Fatal("the small parse did not complete")
	}
	if parserPool.len() == 0 || queryCursorPool.len() == 0 {
		t.Fatalf("a small parse pooled %d parsers and %d query cursors, want both pooled", parserPool.len(), queryCursorPool.len())
	}

	drainPools()
	if res := Highlight(LangGo, goSource(maxPooledSourceBytes+1)); res.Incomplete {
		t.Fatal("the large parse did not complete")
	}
	if parserPool.len() != 0 || queryCursorPool.len() != 0 {
		t.Fatalf("a large parse pooled %d parsers and %d query cursors, want none", parserPool.len(), queryCursorPool.len())
	}

	drainPools()
	s := NewStream(LangGo)
	defer s.Close()
	if _, state := s.Append(goSource(maxPooledSourceBytes+1), true); state != StreamOK {
		t.Fatalf("the large stream append ended in state %v", state)
	}
	if parserPool.len() != 0 {
		t.Fatalf("a large stream parse pooled %d parsers, want none", parserPool.len())
	}

	// An injection is sized by the ranges it parses, not by its host: a
	// small fence in a large document pools its parser.
	drainPools()
	doc := strings.Repeat("\n", maxPooledSourceBytes+1) + "```python\ndef f():\n    return 1\n```\n"
	if res := Highlight(LangMarkdown, []byte(doc)); res.Incomplete {
		t.Fatal("the markdown parse did not complete")
	}
	if parserPool.len() == 0 || queryCursorPool.len() == 0 {
		t.Fatalf("a small injection in a large document pooled %d parsers and %d query cursors, want both pooled", parserPool.len(), queryCursorPool.len())
	}

	// Same for paintTargetRanges (whole-doc diff highlighting): a small
	// injected fence inside an oversized hunk clamps its queried bytes to the
	// injected tree's root span and pools its query cursor.
	drainPools()
	var patchBody strings.Builder
	lines := maxPooledSourceBytes/64 + 8
	for range lines {
		patchBody.WriteString("+" + strings.Repeat("x", 63) + "\n")
	}
	patchBody.WriteString("+```python\n+def f():\n+    return 1\n+```\n")
	totalLines := lines + 4
	patch := "diff --git a/doc.md b/doc.md\n--- a/doc.md\n+++ b/doc.md\n@@ -0,0 +1," + strconv.Itoa(totalLines) + " @@\n" + patchBody.String()
	newFile := strings.ReplaceAll(strings.TrimPrefix(patchBody.String(), "+"), "\n+", "\n")
	if res := HighlightPatchTextPrimed(LangMarkdown, patch, newFile); res.Incomplete {
		t.Fatal("the markdown patch parse did not complete")
	}
	if parserPool.len() == 0 || queryCursorPool.len() == 0 {
		t.Fatalf("a small injection in an oversized patch hunk pooled %d parsers and %d query cursors, want both pooled", parserPool.len(), queryCursorPool.len())
	}

	// Same for collectInjectionsBounded on a small injected tree that itself
	// has an injection query (HTML inside an oversized Markdown document):
	// querying injections on the small HTML tree must clamp to root's span
	// instead of retiring its cursor on len(src).
	drainPools()
	htmlDoc := strings.Repeat("\n", maxPooledSourceBytes+1) + "```html\n<p>hi</p>\n```\n"
	if res := Highlight(LangMarkdown, []byte(htmlDoc)); res.Incomplete {
		t.Fatal("the nested markdown/html parse did not complete")
	}
	if parserPool.len() == 0 || queryCursorPool.len() == 0 {
		t.Fatalf("a small nested injection in a large document pooled %d parsers and %d query cursors, want both pooled", parserPool.len(), queryCursorPool.len())
	}
}

// An idlePool closes what it cannot hold and, on drain, everything idle.
func TestIdlePoolClosesOverflowAndDrained(t *testing.T) {
	var closed []int
	p := newIdlePool(2, func(v int) { closed = append(closed, v) })
	for v := range 3 {
		p.put(v)
	}
	if p.len() != 2 || len(closed) != 1 || closed[0] != 2 {
		t.Fatalf("a full pool holds %d and closed %v, want 2 held and [2] closed", p.len(), closed)
	}
	p.drain()
	if p.len() != 0 || len(closed) != 3 {
		t.Fatalf("after drain the pool holds %d and closed %v, want none held and all 3 closed", p.len(), closed)
	}
	if _, ok := p.get(); ok {
		t.Fatal("a drained pool handed out an object")
	}
}

// fillPools pools parsers and query cursors through a small parse.
func fillPools(t *testing.T) {
	t.Helper()
	Highlight(LangGo, goSource(1<<10))
	if parserPool.len() == 0 || queryCursorPool.len() == 0 {
		t.Fatalf("a small parse pooled %d parsers and %d query cursors, want both pooled", parserPool.len(), queryCursorPool.len())
	}
}

// The idle release every parse reports to closes the pooled parsers and
// query cursors before it trims the C heap, so the buffers they kept are
// among what it returns.
func TestParseHeapReleaseDrainsThePools(t *testing.T) {
	liftParseTimeout(t)
	fillPools(t)
	productionParseHeap.release()
	if parserPool.len() != 0 || queryCursorPool.len() != 0 {
		t.Fatalf("after the idle release the pools hold %d parsers and %d query cursors, want none", parserPool.len(), queryCursorPool.len())
	}
}

// The backend's idle release drains the pools through the Cache.
func TestCacheReleaseIdleMemoryDrainsThePools(t *testing.T) {
	liftParseTimeout(t)
	fillPools(t)
	NewCache().ReleaseIdleMemory()
	if parserPool.len() != 0 || queryCursorPool.len() != 0 {
		t.Fatalf("after ReleaseIdleMemory the pools hold %d parsers and %d query cursors, want none", parserPool.len(), queryCursorPool.len())
	}
}
