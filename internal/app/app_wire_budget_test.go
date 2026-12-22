package app

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// The wire budget gate docs/specs/remote-access.md §14 calls for: seed a
// deterministic heavy thread, serialize the cold window exactly as the
// socket does, and fail on ceilings for the bytes that leave the
// process. A budget kept in a commit message decays; a budget kept in a
// test fails on the commit that breaks it.
//
// Why a Go test and not a harness scenario (docs/architecture/
// agent-harness.md): the harness boots the real SPA under a browser
// driven by Playwright, which buys UI fidelity this measurement does not
// need and costs determinism it does. Counting here puts the gate in
// `make go-test` on every commit rather than in `make e2e`, and lets it
// deflate the frame with the socket's own settings instead of reading a
// number back out through the browser.
//
// What "exactly as the wire does" means here: the RPC result is
// marshalled into transport.ServerFrame — the struct the connection
// writes — and deflated at flate.BestSpeed, the level coder/websocket
// uses for permessage-deflate (compress.go). Production negotiates that
// mode for non-loopback peers, which is the client this budget exists
// for. Context takeover carries the window across messages, and a cold
// attach is the first message on a fresh connection, so a fresh flate
// stream is byte-for-byte what that client receives.
//
// Two fixtures, because a page's cost now depends on its SHAPE
// (docs/architecture/timeline-window-pages.md §2): the rows it ships are
// its prose plus `RunWindowRows` members of each activity run, and a run
// of any length costs one stub beyond that. heavyThreadShape is the
// run-dominated extreme — one 91-member run holding most of the thread's
// weight — and proseRunThreadShape is the ordinary conversation, where
// prose rows the page must ship whole carry the bytes.

// wireRunWindowRows is the client setting both fixtures state their
// ceilings for: the `activityRunWindowRows` default. The numbers below
// describe pages of this shape and no other.
const wireRunWindowRows = 30

// coldWindowWire returns the raw and deflated size of one RPC response
// frame carrying the given page.
func coldWindowWire(t *testing.T, page store.PagedItems) (raw int, compressed int) {
	t.Helper()
	result, err := json.Marshal(page)
	if err != nil {
		t.Fatalf("marshal page: %v", err)
	}
	frame, err := json.Marshal(transport.ServerFrame{
		Type:   "rpc",
		ID:     "1",
		Result: result,
	})
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	var buf bytes.Buffer
	writer, err := flate.NewWriter(&buf, flate.BestSpeed)
	if err != nil {
		t.Fatalf("flate writer: %v", err)
	}
	if _, err := writer.Write(frame); err != nil {
		t.Fatalf("deflate frame: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close deflate: %v", err)
	}
	return len(frame), buf.Len()
}

// proseRunThreadShape is the ordinary conversation: 18 turns of one prose
// answer followed by a 10-member tool run, 198 rows in all. No run is
// longer than the run window, so nothing here is shortened by shipping
// fewer members — every row the page covers rides the wire, which is the
// shape the run window cannot help with and the one most threads have.
// The prose rows carry 1,400 B summaries, a real assistant answer's
// preview, against the 240 B a tool row's summary averages.
func proseRunThreadShape() []heavyThreadRow {
	rows := make([]heavyThreadRow, 0, 198)
	for range 18 {
		rows = append(rows, heavyThreadRow{kind: "assistant_text", summaryBytes: 1400})
		for j := range 5 {
			size := 90
			if j == 0 {
				size = 4200
			}
			rows = append(rows, heavyThreadRow{kind: "tool_call", inputBytes: size})
			rows = append(rows, heavyThreadRow{
				kind: "tool_completion", previewBytes: 600, patchBytes: 400, spanBytes: 200,
			})
		}
	}
	return rows
}

// What each fixture's cold window ships, at wireRunWindowRows.
//
// heavyThreadShape's 200 rows group into ONE 91-member run (its rows
// alternate tool_call and tool_completion until the completions run out
// at row 90), then 55 prose rows alternating with 54 single-member runs.
// The page therefore ships 30 members of the long run, all 54 singletons
// and all 55 prose rows, and carries a stub for each of the 55 runs. The
// 61 members the long run did not ship cost one stub between them, which
// is the whole point: the run could have been 5,000 rows for the same
// bytes.
//
// proseRunThreadShape's 198 rows group into 18 runs of 10, none longer
// than the run window, so every row ships and each run still carries the
// stub that accounts for it.
const (
	heavyPageRows  = 139
	heavyPageStubs = 55
	prosePageRows  = 198
	prosePageStubs = 18
)

// Ceilings for the cold window on each fixture. Both directions are
// budgets, for different clients. Deflated bytes are what a remote peer
// pays and what §14 states its ~50 KB budget in; raw bytes are what the
// embedded webview and any loopback peer pay, since permessage-deflate is
// only negotiated off-loopback.
//
// Headroom is sized to absorb incidental growth — a field added to
// store.Item, a longer status string — without absorbing a lost elision
// or a run window that stopped bounding, either of which is worth tens of
// KB on these windows.
const (
	// Run-dominated, default client (collapseDiffPreviews on): measured
	// 130,885 raw / 22,853 deflated for 139 rows and 55 stubs. The
	// deflated ceiling is set below §14's budget on purpose: passing this
	// test is the statement that a cold attach fits, not that it nearly
	// fits.
	coldWindowRawCeiling        = 136 << 10 // 6.4% over measured
	coldWindowCompressedCeiling = 25 << 10  // 12% over measured, under the §14 budget

	// The same window for a client that asked for inline previews and
	// pays for its patch text: measured 149,320 raw / 25,951 deflated. It
	// stays under the unprojected window because meta.input elision
	// applies to every client — the preference governs previews, not the
	// whole projection.
	coldWindowPreviewsOnRawCeiling        = 156 << 10 // 7.0% over measured
	coldWindowPreviewsOnCompressedCeiling = 28 << 10  // 10% over measured

	// The conversation shape, where all 198 rows ship: measured 239,521
	// raw / 42,208 deflated with previews off, 301,981 / 50,315 with them
	// on. Nearly twice the run-dominated page's bytes for 1.4x the rows,
	// which is the point of pinning both — a budget stated only against a
	// page that ships 30 of a run's 91 members says nothing about the
	// page a normal thread loads.
	proseWindowRawCeiling                  = 250 << 10 // 6.9% over measured
	proseWindowCompressedCeiling           = 46 << 10  // 12% over measured
	proseWindowPreviewsOnRawCeiling        = 310 << 10 // 5.1% over measured
	proseWindowPreviewsOnCompressedCeiling = 56 << 10  // 14% over measured
)

func TestColdWindowWireBudget(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := seedHeavyThread(t, app, heavyThreadShape())

	page, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200, TimelinePageOptions{PageShape: PageShape{RunWindowRows: wireRunWindowRows}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround: %v", err)
	}
	assertPageShape(t, "run-dominated", page, heavyPageRows, heavyPageStubs)
	raw, compressed := coldWindowWire(t, page)
	t.Logf("cold window, previews off: %d raw, %d deflated", raw, compressed)
	assertWireCeilings(t, "cold window", raw, compressed,
		coldWindowRawCeiling, coldWindowCompressedCeiling)

	on, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200,
		TimelinePageOptions{PageShape: PageShape{InlinePreviews: true, RunWindowRows: wireRunWindowRows}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(previews on): %v", err)
	}
	assertPageShape(t, "run-dominated, previews on", on, heavyPageRows, heavyPageStubs)
	rawOn, compressedOn := coldWindowWire(t, on)
	t.Logf("cold window, previews on: %d raw, %d deflated", rawOn, compressedOn)
	assertWireCeilings(t, "previews-on window", rawOn, compressedOn,
		coldWindowPreviewsOnRawCeiling, coldWindowPreviewsOnCompressedCeiling)
}

// The run-dominated fixture proves a long run costs a stub; this proves
// the other half of the shape rule, that a page whose runs all fit the
// window ships every row it covers and still pays a stub for each run.
func TestProseWindowWireBudget(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := seedHeavyThread(t, app, proseRunThreadShape())

	page, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200, TimelinePageOptions{PageShape: PageShape{RunWindowRows: wireRunWindowRows}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround: %v", err)
	}
	assertPageShape(t, "prose-dominated", page, prosePageRows, prosePageStubs)
	for _, stub := range page.Runs {
		if stub.UnshippedBefore != 0 || stub.UnshippedAfter != 0 {
			t.Fatalf("run %s left %d/%d members unshipped; no run here is longer than the window",
				stub.FirstItemID, stub.UnshippedBefore, stub.UnshippedAfter)
		}
	}
	raw, compressed := coldWindowWire(t, page)
	t.Logf("prose window, previews off: %d raw, %d deflated", raw, compressed)
	assertWireCeilings(t, "prose window", raw, compressed,
		proseWindowRawCeiling, proseWindowCompressedCeiling)

	on, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200,
		TimelinePageOptions{PageShape: PageShape{InlinePreviews: true, RunWindowRows: wireRunWindowRows}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(previews on): %v", err)
	}
	assertPageShape(t, "prose-dominated, previews on", on, prosePageRows, prosePageStubs)
	rawOn, compressedOn := coldWindowWire(t, on)
	t.Logf("prose window, previews on: %d raw, %d deflated", rawOn, compressedOn)
	assertWireCeilings(t, "prose previews-on window", rawOn, compressedOn,
		proseWindowPreviewsOnRawCeiling, proseWindowPreviewsOnCompressedCeiling)
}

// TestColdWindowWireBudget_ProjectionIsWhatMakesIt keeps the gate
// honest. Ceilings a fixture would meet on its own pass forever while
// the mechanism rots underneath them, so this measures the same window
// unprojected and fails if the difference has gone.
//
// It measures the PROSE fixture: every row of that page ships, so the
// projection is the only thing between the store's rows and the wire.
// On the run-dominated fixture the run window has already dropped most
// of the rows carrying elidable fields, which is the other mechanism and
// is measured on its own below.
func TestColdWindowWireBudget_ProjectionIsWhatMakesIt(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := seedHeavyThread(t, app, proseRunThreadShape())

	projected, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200, TimelinePageOptions{PageShape: PageShape{RunWindowRows: wireRunWindowRows}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround: %v", err)
	}
	// The same page from the store, so the difference measured is the
	// projection alone and not the run window the shape already applied.
	unprojected, err := app.store.ListThreadSliceAround(context.Background(), thread.ID, "", 200, store.RunShipPolicy{WindowRows: wireRunWindowRows}, store.TimelineSelection{})
	if err != nil {
		t.Fatalf("store.ListThreadSliceAround: %v", err)
	}
	if len(unprojected.Items) != len(projected.Items) {
		t.Fatalf("store page has %d rows, projected page %d; the difference must be bytes, not rows",
			len(unprojected.Items), len(projected.Items))
	}

	beforeRaw, beforeCompressed := coldWindowWire(t, unprojected)
	afterRaw, afterCompressed := coldWindowWire(t, projected)
	t.Logf("unprojected: %d raw, %d deflated", beforeRaw, beforeCompressed)
	t.Logf("projected:   %d raw, %d deflated (%.0f%% / %.0f%% of it)",
		afterRaw, afterCompressed,
		100*float64(afterRaw)/float64(beforeRaw),
		100*float64(afterCompressed)/float64(beforeCompressed))

	// Asserting a fifth leaves the fixture room to drift without letting
	// a projection that stopped eliding through.
	if beforeRaw-afterRaw < beforeRaw/5 {
		t.Errorf("projection saved %d of %d raw bytes; expected at least a fifth",
			beforeRaw-afterRaw, beforeRaw)
	}
	if beforeCompressed-afterCompressed < beforeCompressed/5 {
		t.Errorf("projection saved %d of %d deflated bytes; expected at least a fifth",
			beforeCompressed-afterCompressed, beforeCompressed)
	}
}

// The run window is the other mechanism holding these ceilings, and the
// one the new page shape adds: on a thread whose weight is one long run,
// the page's cost is set by how many of its members ship, not by how
// many rows the range covers. Measured against the same page with the
// window opened to its ceiling, both projected, so the run window is the
// only difference.
func TestColdWindowWireBudget_TheRunWindowIsWhatMakesIt(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := seedHeavyThread(t, app, heavyThreadShape())

	windowed, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200, TimelinePageOptions{PageShape: PageShape{RunWindowRows: wireRunWindowRows}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround: %v", err)
	}
	wide, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200, TimelinePageOptions{PageShape: PageShape{RunWindowRows: 200}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(wide run window): %v", err)
	}
	if len(wide.Items) != 200 {
		t.Fatalf("wide window ships %d rows, want the whole 200-row range", len(wide.Items))
	}

	wideRaw, wideCompressed := coldWindowWire(t, wide)
	rawBytes, compressed := coldWindowWire(t, windowed)
	t.Logf("run window %d: %d raw, %d deflated; run window 200: %d raw, %d deflated",
		wireRunWindowRows, rawBytes, compressed, wideRaw, wideCompressed)

	// The 61 members the window leaves behind are the fixture's heaviest
	// rows. Asserting a third leaves room for the fixture to drift
	// without letting a page that ships whole runs through.
	if wideRaw-rawBytes < wideRaw/3 {
		t.Errorf("the run window saved %d of %d raw bytes; expected at least a third",
			wideRaw-rawBytes, wideRaw)
	}
	if wideCompressed-compressed < wideCompressed/3 {
		t.Errorf("the run window saved %d of %d deflated bytes; expected at least a third",
			wideCompressed-compressed, wideCompressed)
	}
	// And the rows it left behind are still accounted for: the page's
	// range did not shrink with them.
	if got := totalRunMembers(windowed); got != totalRunMembers(wide) {
		t.Errorf("the windowed page accounts for %d run members, the wide one %d",
			got, totalRunMembers(wide))
	}
}

// TestCollapsedRunsWireBudget verifies that shipping historical collapsed runs
// with one anchor member cuts wire bytes dramatically while accounting for
// every run member in the page range.
func TestCollapsedRunsWireBudget(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread := seedHeavyThread(t, app, proseRunThreadShape())

	expanded, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200,
		TimelinePageOptions{PageShape: PageShape{RunWindowRows: wireRunWindowRows}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(expanded): %v", err)
	}
	collapsed, err := app.ListThreadSliceAround(context.Background(), thread.ID, "", 200,
		TimelinePageOptions{PageShape: PageShape{RunWindowRows: wireRunWindowRows, CollapsedRuns: true, OpenTailRun: true}})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(collapsed): %v", err)
	}
	if got := totalRunMembers(collapsed); got != totalRunMembers(expanded) {
		t.Fatalf("collapsed page accounts for %d run members, want %d", got, totalRunMembers(expanded))
	}
	// 18 prose rows + 1 anchor for each of 17 historical runs + 10 members of the open tail run = 45 shipped rows (vs 198).
	if len(collapsed.Items) != 45 {
		t.Fatalf("collapsed page shipped %d rows, want 45", len(collapsed.Items))
	}
	expRaw, expDef := coldWindowWire(t, expanded)
	colRaw, colDef := coldWindowWire(t, collapsed)
	t.Logf("prose fixture: expanded %d raw / %d def -> collapsed %d raw / %d def (%.0f%% / %.0f%% saved)",
		expRaw, expDef, colRaw, colDef,
		100*float64(expRaw-colRaw)/float64(expRaw),
		100*float64(expDef-colDef)/float64(expDef))
	if expRaw-colRaw < expRaw*6/10 {
		t.Errorf("collapsed runs saved %d of %d raw bytes; expected at least 60%%", expRaw-colRaw, expRaw)
	}
	if expDef-colDef < expDef*5/10 {
		t.Errorf("collapsed runs saved %d of %d deflated bytes; expected at least 50%%", expDef-colDef, expDef)
	}
}

func TestProjectPageKeepsCodeSpansAndDedupesInPageCompletionLaunch(t *testing.T) {
	t.Parallel()
	spansMeta := `{"codeSpans":{"hv":"v1","blocks":[{"lang":"go","contentKey":"10:abc","lines":[{"r":[3,1]}]}]},"pathRefs":["a.go"]}`
	launchInPage := store.Item{ID: "launch-in", Kind: "tool_call", ToolName: "Agent", TurnIndex: 0, ItemIndex: 0}
	launchOutside := store.Item{ID: "launch-out", Kind: "tool_call", ToolName: "Agent", TurnIndex: 0, ItemIndex: 0}
	paged := store.PagedItems{
		Items: []store.Item{
			{ID: "a0", Kind: "assistant_text", TurnIndex: 0, ItemIndex: 0, Meta: spansMeta},
			{ID: "a1", Kind: "assistant_text", TurnIndex: 1, ItemIndex: 0, Meta: spansMeta},
			launchInPage,
			{ID: "comp-in", Kind: "tool_completion", CompletionOf: "launch-in", CompletionLaunch: &launchInPage, TurnIndex: 2, ItemIndex: 1},
			{ID: "comp-out", Kind: "tool_completion", CompletionOf: "launch-out", CompletionLaunch: &launchOutside, TurnIndex: 2, ItemIndex: 2},
			{ID: "a2", Kind: "assistant_text", TurnIndex: 3, ItemIndex: 0, Meta: spansMeta},
			{ID: "a3", Kind: "assistant_text", TurnIndex: 4, ItemIndex: 0, Meta: spansMeta},
		},
	}
	shape := PageShape{RunWindowRows: wireRunWindowRows}.normalize()
	projected := projectPage(paged, shape, len(paged.Items)-1)
	byID := make(map[string]store.Item, len(projected.Items))
	for _, it := range projected.Items {
		byID[it.ID] = it
	}
	// Every shipped assistant_text row preserves persisted codeSpans so cold
	// loads and scroll-up paint highlighted without an unhighlighted flash.
	for _, id := range []string{"a0", "a1", "a2", "a3"} {
		if !bytes.Contains([]byte(byID[id].Meta), []byte(`"codeSpans"`)) {
			t.Errorf("%s lost codeSpans: %s", id, byID[id].Meta)
		}
	}
	// Completion launches stay attached so eviction or filtering never drops context.
	if byID["comp-in"].CompletionLaunch == nil || byID["comp-in"].CompletionLaunch.ID != "launch-in" {
		t.Errorf("comp-in lost CompletionLaunch: %+v", byID["comp-in"].CompletionLaunch)
	}
	if byID["comp-out"].CompletionLaunch == nil || byID["comp-out"].CompletionLaunch.ID != "launch-out" {
		t.Errorf("comp-out lost off-page CompletionLaunch: %+v", byID["comp-out"].CompletionLaunch)
	}
}

func TestSyncThreadsCatalogConditionalDigest(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	threads := make([]store.Thread, 0, 35)
	for range 35 {
		threads = append(threads, seedHeavyThread(t, app, []heavyThreadRow{{kind: "assistant_text", summaryBytes: 80}}))
	}
	thread1 := threads[0]
	thread2 := threads[1]

	ctx := context.Background()
	full, err := app.SyncThreadsCatalog(ctx, ThreadsCatalogSyncRequest{})
	if err != nil {
		t.Fatalf("SyncThreadsCatalog(empty): %v", err)
	}
	if full.Status != "full" || len(full.Threads) != 35 || len(full.RowDigests) != 35 {
		t.Fatalf("full sync = status=%s len=%d digests=%d", full.Status, len(full.Threads), len(full.RowDigests))
	}
	// Pin one literal FNV-1a 64-bit order digest shared with
	// frontend/src/lib/stores/threads.svelte.test.ts so Go and TS cannot drift.
	const wantPinnedOrderDigest = "2f55d2251a27eaa7"
	gotPinnedOrderDigest := catalogOrderDigest(
		[]string{"t-fresh-1", "t-fresh-2", "t-fresh-3"},
		map[string]string{"t-fresh-1": "h1", "t-fresh-2": "h2", "t-fresh-3": "h3"},
	)
	if gotPinnedOrderDigest != wantPinnedOrderDigest {
		t.Fatalf("catalogOrderDigest = %q, want %q (must match frontend threads.svelte.test.ts)", gotPinnedOrderDigest, wantPinnedOrderDigest)
	}

	fullDigest, _, err := computeThreadCatalogDigests(full.Threads)
	if err != nil {
		t.Fatalf("computeThreadCatalogDigests: %v", err)
	}

	// Matching HaveDigest answers "fresh" with no rows.
	fresh, err := app.SyncThreadsCatalog(ctx, ThreadsCatalogSyncRequest{HaveDigest: fullDigest, KnownDigests: full.RowDigests})
	if err != nil {
		t.Fatalf("SyncThreadsCatalog(fresh): %v", err)
	}
	if fresh.Status != "fresh" || len(fresh.Threads) != 0 {
		t.Fatalf("fresh sync = %+v, want status=fresh and empty Threads", fresh)
	}

	// Mutating thread1 and deleting thread2 returns a single-RTT delta with exact server OrderedIDs.
	if err := app.RenameThread(thread1.ID, "Renamed Title"); err != nil {
		t.Fatalf("RenameThread: %v", err)
	}
	if _, err := app.DeleteThread(thread2.ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	delta, err := app.SyncThreadsCatalog(ctx, ThreadsCatalogSyncRequest{HaveDigest: fullDigest, KnownDigests: full.RowDigests})
	if err != nil {
		t.Fatalf("SyncThreadsCatalog(delta): %v", err)
	}
	if delta.Status != "delta" || len(delta.Threads) != 1 || delta.Threads[0].ID != thread1.ID || delta.Threads[0].Title != "Renamed Title" {
		t.Fatalf("delta sync = status=%s threads=%+v, want only thread1 (%s)", delta.Status, delta.Threads, thread1.ID)
	}
	authoritative, err := app.ListThreads()
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	wantOrder := make([]string, len(authoritative))
	for i, row := range authoritative {
		wantOrder[i] = row.ID
	}
	if len(delta.OrderedIDs) != len(wantOrder) {
		t.Fatalf("delta orderedIds len = %d, want %d", len(delta.OrderedIDs), len(wantOrder))
	}
	for i := range wantOrder {
		if delta.OrderedIDs[i] != wantOrder[i] {
			t.Fatalf("delta orderedIds[%d] = %s, want %s", i, delta.OrderedIDs[i], wantOrder[i])
		}
	}
	// Shared cross-language FNV-1a 64-bit literal pinned with threads.svelte.test.ts.
	if got := catalogOrderDigest([]string{"t1", "t2"}, map[string]string{"t1": "d1", "t2": "d2"}); got != "9865131790c8fa4b" {
		t.Fatalf("catalogOrderDigest parity literal = %q, want 9865131790c8fa4b", got)
	}
}

func TestByteTrimDoesNotEraseActivityRunCoveredByBell(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	ctx := context.Background()
	thread := store.Thread{
		ID: "t-trim-bell", Provider: "claude", Title: "Trim Bell",
		CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	// Heavy Bash cover (~3 KB summary) + small covered bell + small prose.
	rows := []store.Item{
		{
			ID: "bash-1", ThreadID: thread.ID, TurnIndex: 0, ItemIndex: 0,
			Kind: "tool_call", Role: "assistant", ToolName: "Bash", Status: "completed",
			Summary: strings.Repeat("b", 3000), Meta: `{"task_id":"task-trim"}`, CreatedAt: 1, UpdatedAt: 1,
		},
		{
			ID: "bell-1", ThreadID: thread.ID, TurnIndex: 0, ItemIndex: 1,
			Kind: "notification", Role: "system", ToolName: "task_notification", Status: "completed",
			Summary: "done", Meta: `{"task_id":"task-trim"}`, CreatedAt: 2, UpdatedAt: 2,
		},
		{
			ID: "prose-1", ThreadID: thread.ID, TurnIndex: 0, ItemIndex: 2,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: "final answer", CreatedAt: 3, UpdatedAt: 3,
		},
	}
	for _, it := range rows {
		if _, err := app.store.UpsertItem(it, nil); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.ID, err)
		}
	}

	// 1. Tail-anchored tight byte budget fits prose-1 + bell-1 but NOT bash-1:
	// TrimShippedForAnchor must drop the whole edge run instead of shipping only
	// the suppressed bell, so OldestCursor stays at prose-1 and loadOlder reaches bash-1.
	tailPage, err := app.ListThreadSliceAround(ctx, thread.ID, "", 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 1200, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(tail): %v", err)
	}
	if len(tailPage.Items) != 1 || tailPage.Items[0].ID != "prose-1" || len(tailPage.Runs) != 0 {
		t.Fatalf("tailPage = items=%d runs=%d (ids=%v), want only prose-1 with 0 runs",
			len(tailPage.Items), len(tailPage.Runs), func() []string {
				ids := make([]string, len(tailPage.Items))
				for i, it := range tailPage.Items {
					ids[i] = it.ID
				}
				return ids
			}())
	}
	if !tailPage.HasMoreOlder || tailPage.OldestCursor.ItemID != "prose-1" {
		t.Fatalf("tailPage cursor = %+v hasMoreOlder=%v, want prose-1 + hasMoreOlder=true", tailPage.OldestCursor, tailPage.HasMoreOlder)
	}
	older, err := app.ListItemsBeforeCursor(ctx, thread.ID, tailPage.OldestCursor, 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 160 << 10, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListItemsBeforeCursor: %v", err)
	}
	if len(older.Items) == 0 || older.Items[0].ID != "bash-1" {
		t.Fatalf("older items = %+v, want bash-1 reachable", older.Items)
	}

	// 2. Bell-anchored tight byte budget: must widen to retain bash-1 so the
	// anchor run has a renderable visible cover instead of disappearing.
	bellPage, err := app.ListThreadSliceAround(ctx, thread.ID, "bell-1", 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 1200, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(bell-1): %v", err)
	}
	hasBash := false
	for _, it := range bellPage.Items {
		if it.ID == "bash-1" {
			hasBash = true
		}
	}
	if !hasBash {
		t.Fatalf("bell-anchored page dropped covering bash-1: items=%+v runs=%+v", bellPage.Items, bellPage.Runs)
	}

	// 3. Cross-prose cover outside the trimmed page: [b1(Bash task=t), a0(prose),
	// r2(heavy Read), n2(bell task=t), a1(prose)]. Even though b1 is outside the
	// tail budget, TrimShippedForAnchor must NOT keep lone hideable bell n2 while
	// folding r2 (which would erase r2 once paging older brings in b1).
	crossThread := store.Thread{
		ID: "t-trim-cross-bell", Provider: "claude", Title: "Trim Cross Bell",
		CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(crossThread); err != nil {
		t.Fatalf("CreateThread cross: %v", err)
	}
	crossRows := []store.Item{
		{
			ID: "b1", ThreadID: crossThread.ID, TurnIndex: 0, ItemIndex: 0,
			Kind: "tool_call", Role: "assistant", ToolName: "Bash", Status: "completed",
			Summary: "run bg", Meta: `{"task_id":"task-cross"}`, CreatedAt: 1, UpdatedAt: 1,
		},
		{
			ID: "a0", ThreadID: crossThread.ID, TurnIndex: 0, ItemIndex: 1,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: "middle prose", CreatedAt: 2, UpdatedAt: 2,
		},
		{
			ID: "r2", ThreadID: crossThread.ID, TurnIndex: 0, ItemIndex: 2,
			Kind: "tool_call", Role: "assistant", ToolName: "Read", Status: "completed",
			Summary: strings.Repeat("r", 3000), CreatedAt: 3, UpdatedAt: 3,
		},
		{
			ID: "n2", ThreadID: crossThread.ID, TurnIndex: 0, ItemIndex: 3,
			Kind: "notification", Role: "system", ToolName: "task_notification", Status: "completed",
			Summary: "done", Meta: `{"task_id":"task-cross"}`, CreatedAt: 4, UpdatedAt: 4,
		},
		{
			ID: "a1", ThreadID: crossThread.ID, TurnIndex: 0, ItemIndex: 4,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: "final", CreatedAt: 5, UpdatedAt: 5,
		},
	}
	for _, it := range crossRows {
		if _, err := app.store.UpsertItem(it, nil); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.ID, err)
		}
	}
	crossTail, err := app.ListThreadSliceAround(ctx, crossThread.ID, "", 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 1200, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(cross tail): %v", err)
	}
	if len(crossTail.Items) != 1 || crossTail.Items[0].ID != "a1" || len(crossTail.Runs) != 0 {
		t.Fatalf("crossTail = items=%d runs=%d, want only a1 with 0 runs", len(crossTail.Items), len(crossTail.Runs))
	}
	if !crossTail.HasMoreOlder || crossTail.OldestCursor.ItemID != "a1" {
		t.Fatalf("crossTail cursor = %+v hasMoreOlder=%v, want a1 + hasMoreOlder=true", crossTail.OldestCursor, crossTail.HasMoreOlder)
	}
	crossOlder, err := app.ListItemsBeforeCursor(ctx, crossThread.ID, crossTail.OldestCursor, 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 160 << 10, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListItemsBeforeCursor(cross): %v", err)
	}
	hasR2 := false
	for _, it := range crossOlder.Items {
		if it.ID == "r2" {
			hasR2 = true
		}
	}
	if !hasR2 {
		t.Fatalf("crossOlder missed r2: items=%+v", crossOlder.Items)
	}
	crossAnchor, err := app.ListThreadSliceAround(ctx, crossThread.ID, "n2", 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 1200, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(n2): %v", err)
	}
	anchorHasR2 := false
	for _, it := range crossAnchor.Items {
		if it.ID == "r2" {
			anchorHasR2 = true
		}
	}
	if !anchorHasR2 {
		t.Fatalf("n2-anchored page dropped non-hideable r2: items=%+v runs=%+v", crossAnchor.Items, crossAnchor.Runs)
	}

	// 4. Bounded all-bell run across prose: [b1(Bash task=task1), a0(prose),
	// u2(heavy uncovered bell task=task2), n1(covered bell task=task1), a1(prose)].
	// A tight tail byte cap admitting only n1+a1 MUST NOT split the all-bell run
	// (which would strand u2 behind n1 once b1 suppresses n1); tail-anchored drops
	// the edge all-bell run whole and n1-anchored widens to keep u2 intact.
	allBellThread := store.Thread{
		ID: "t-trim-all-bell", Provider: "claude", Title: "Trim All Bell",
		CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(allBellThread); err != nil {
		t.Fatalf("CreateThread allBell: %v", err)
	}
	allBellRows := []store.Item{
		{
			ID: "ab-b1", ThreadID: allBellThread.ID, TurnIndex: 0, ItemIndex: 0,
			Kind: "tool_call", Role: "assistant", ToolName: "Bash", Status: "completed",
			Summary: "run bg", Meta: `{"task_id":"task1"}`, CreatedAt: 1, UpdatedAt: 1,
		},
		{
			ID: "ab-a0", ThreadID: allBellThread.ID, TurnIndex: 0, ItemIndex: 1,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: "prose", CreatedAt: 2, UpdatedAt: 2,
		},
		{
			ID: "ab-u2", ThreadID: allBellThread.ID, TurnIndex: 0, ItemIndex: 2,
			Kind: "notification", Role: "system", ToolName: "task_notification", Status: "completed",
			Summary: strings.Repeat("u", 3000), Meta: `{"task_id":"task2"}`, CreatedAt: 3, UpdatedAt: 3,
		},
		{
			ID: "ab-n1", ThreadID: allBellThread.ID, TurnIndex: 0, ItemIndex: 3,
			Kind: "notification", Role: "system", ToolName: "task_notification", Status: "completed",
			Summary: "covered bell", Meta: `{"task_id":"task1"}`, CreatedAt: 4, UpdatedAt: 4,
		},
		{
			ID: "ab-a1", ThreadID: allBellThread.ID, TurnIndex: 0, ItemIndex: 4,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: "tail", CreatedAt: 5, UpdatedAt: 5,
		},
	}
	for _, it := range allBellRows {
		if _, err := app.store.UpsertItem(it, nil); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.ID, err)
		}
	}
	abTail, err := app.ListThreadSliceAround(ctx, allBellThread.ID, "", 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 1200, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(allBell tail): %v", err)
	}
	if len(abTail.Items) != 1 || abTail.Items[0].ID != "ab-a1" || len(abTail.Runs) != 0 {
		t.Fatalf("abTail = items=%d runs=%d, want only ab-a1 with 0 runs", len(abTail.Items), len(abTail.Runs))
	}
	abOlder, err := app.ListItemsBeforeCursor(ctx, allBellThread.ID, abTail.OldestCursor, 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 160 << 10, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListItemsBeforeCursor(allBell): %v", err)
	}
	hasU2 := false
	for _, it := range abOlder.Items {
		if it.ID == "ab-u2" {
			hasU2 = true
		}
	}
	if !hasU2 {
		t.Fatalf("abOlder missed uncovered ab-u2: items=%+v", abOlder.Items)
	}
	abAnchor, err := app.ListThreadSliceAround(ctx, allBellThread.ID, "ab-n1", 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: 1200, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(ab-n1): %v", err)
	}
	anchorHasU2 := false
	for _, it := range abAnchor.Items {
		if it.ID == "ab-u2" {
			anchorHasU2 = true
		}
	}
	if !anchorHasU2 {
		t.Fatalf("ab-n1-anchored page dropped uncovered ab-u2: items=%+v runs=%+v", abAnchor.Items, abAnchor.Runs)
	}

	// 5. Front-bell anchor in a multi-member run: [prose0, prose1, bell0(anchor),
	// read1..read10, prose_after]. Widening must select the NEAREST visible member
	// (read1, NOT read10), leaving read2..read10 folded in the stub.
	frontBellThread := store.Thread{
		ID: "t-trim-front-bell", Provider: "claude", Title: "Trim Front Bell",
		CreatedAt: 1, UpdatedAt: 1,
	}
	if err := app.store.CreateThread(frontBellThread); err != nil {
		t.Fatalf("CreateThread frontBell: %v", err)
	}
	frontRows := []store.Item{
		{
			ID: "fb-p0", ThreadID: frontBellThread.ID, TurnIndex: 0, ItemIndex: 0,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: strings.Repeat("p", 500), CreatedAt: 1, UpdatedAt: 1,
		},
		{
			ID: "fb-p1", ThreadID: frontBellThread.ID, TurnIndex: 0, ItemIndex: 1,
			Kind: "assistant_text", Role: "assistant", Status: "completed",
			Summary: strings.Repeat("q", 500), CreatedAt: 2, UpdatedAt: 2,
		},
		{
			ID: "fb-bell0", ThreadID: frontBellThread.ID, TurnIndex: 0, ItemIndex: 2,
			Kind: "notification", Role: "system", ToolName: "task_notification", Status: "completed",
			Summary: "done", Meta: `{"task_id":"task-front"}`, CreatedAt: 3, UpdatedAt: 3,
		},
	}
	for i := 1; i <= 10; i++ {
		frontRows = append(frontRows, store.Item{
			ID: fmt.Sprintf("fb-r%d", i), ThreadID: frontBellThread.ID, TurnIndex: 0, ItemIndex: 2 + i,
			Kind: "tool_call", Role: "assistant", ToolName: "Read", Status: "completed",
			Summary: strings.Repeat("r", 700), CreatedAt: int64(3 + i), UpdatedAt: int64(3 + i),
		})
	}
	frontRows = append(frontRows, store.Item{
		ID: "fb-after", ThreadID: frontBellThread.ID, TurnIndex: 0, ItemIndex: 13,
		Kind: "assistant_text", Role: "assistant", Status: "completed",
		Summary: strings.Repeat("z", 500), CreatedAt: 14, UpdatedAt: 14,
	})
	for _, it := range frontRows {
		if _, err := app.store.UpsertItem(it, nil); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.ID, err)
		}
	}
	const frontBudget = 1200
	frontAnchor, err := app.ListThreadSliceAround(ctx, frontBellThread.ID, "fb-bell0", 80, TimelinePageOptions{
		PageShape: PageShape{RunWindowRows: 30, MaxBytes: frontBudget, CollapsedRuns: true},
	})
	if err != nil {
		t.Fatalf("ListThreadSliceAround(fb-bell0): %v", err)
	}
	hasBell0, hasR1, hasR2 := false, false, false
	for _, it := range frontAnchor.Items {
		switch it.ID {
		case "fb-bell0":
			hasBell0 = true
		case "fb-r1":
			hasR1 = true
		case "fb-r2":
			hasR2 = true
		}
	}
	if !hasBell0 || !hasR1 || hasR2 {
		t.Fatalf("frontAnchor items = %+v, want fb-bell0 and nearest neighbor fb-r1 without fb-r2", frontAnchor.Items)
	}
	if len(frontAnchor.Runs) != 1 || frontAnchor.Runs[0].UnshippedAfter != 9 {
		t.Fatalf("frontAnchor runs = %+v, want 1 stub with UnshippedAfter=9 (fb-r2..fb-r10 folded)", frontAnchor.Runs)
	}
}

// totalRunMembers is every physical member the page's stubs describe.
func totalRunMembers(page store.PagedItems) int {
	total := 0
	for _, stub := range page.Runs {
		total += stub.MemberCount
	}
	return total
}

// assertPageShape pins what the ceilings are stated for: the rows and
// stubs a page of this shape ships. A ceiling met by shipping fewer rows
// than the shape calls for is not the budget this file records.
func assertPageShape(t *testing.T, what string, page store.PagedItems, rows, stubs int) {
	t.Helper()
	if len(page.Items) != rows {
		t.Fatalf("%s: page ships %d rows, want the %d these ceilings are stated for",
			what, len(page.Items), rows)
	}
	if len(page.Runs) != stubs {
		t.Fatalf("%s: page carries %d run stubs, want %d", what, len(page.Runs), stubs)
	}
}

func assertWireCeilings(t *testing.T, what string, raw, compressed, rawCeiling, compressedCeiling int) {
	t.Helper()
	if raw > rawCeiling {
		t.Errorf("%s is %d raw bytes, over the %d ceiling", what, raw, rawCeiling)
	}
	if compressed > compressedCeiling {
		t.Errorf("%s is %d deflated bytes, over the %d ceiling", what, compressed, compressedCeiling)
	}
}
