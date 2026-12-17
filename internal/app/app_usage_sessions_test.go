package app

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usageledger"
)

// newUsageTestApp is a test app whose provider events run through a triage
// router.
func newUsageTestApp(t *testing.T) (*App, *triage.Router) {
	t.Helper()
	app := newTestAppWithStore(t)
	router := triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})
	app.setTriageRouter(router)
	return app, router
}

// codexSpend is a settled turn's wire-reported spend of usd on model.
func codexSpend(model string, usd float64) *provider.WireTurnCompleteMeta {
	usage := provider.ModelTokenUsage{Model: model, CostReported: true, TokenUsage: provider.TokenUsage{OutputTokens: 1, TotalCostUSD: usd}}
	return &provider.WireTurnCompleteMeta{StopReason: "end_turn", Usage: &usage.TokenUsage, ModelUsage: []provider.ModelTokenUsage{usage}}
}

// subagentSpend is a subagent's usage of usd under batch key.
func subagentSpend(key string, usd float64) *provider.SubagentUsageBatch {
	return &provider.SubagentUsageBatch{BatchKey: key, Models: []provider.ModelTokenUsage{{
		Model: "m-" + key, CostReported: true, TokenUsage: provider.TokenUsage{OutputTokens: 1, TotalCostUSD: usd},
	}}}
}

// A Codex thread's lifetime total is Codex's figure for the live session
// plus the ledger spend of a closed session without a figure, and a usage
// row counts with the session of the turn that spent it, however late it
// lands, and with the thread's project. A reverted turn's spend stays with
// its session, and so does the reported progress of a turn that never
// settled. A settle, a late settle and a subagent's
// usage written after the switch for a turn of the closed session count as
// closed spend. Rows of the live session do not, nor does subagent usage
// for a turn a revert deleted.
func TestClosedSessionSpendIsPlacedByTheTurnThatSpentIt(t *testing.T) {
	t.Parallel()
	app, router := newUsageTestApp(t)
	thread := createAppTestThread(t, app, "codex-closed-spend", "codex", t.TempDir())
	handle := func(evt provider.ProviderEvent) {
		t.Helper()
		evt.ThreadID, evt.Timestamp = thread.ID, time.Now()
		if err := router.Handle(evt); err != nil {
			t.Fatal(err)
		}
	}

	// A turn that reports progress and settles with no usage leaves its
	// progress pending, priced by no rate.
	handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "unsettled", TurnIndex: 0})
	handle(provider.ProviderEvent{Kind: provider.EventUsageProgress, UsageProgress: &provider.UsageProgress{Scope: "process", Segment: "s",
		ModelUsage: []provider.ModelTokenUsage{{Model: "no-such-model", TokenUsage: provider.TokenUsage{OutputTokens: 128}}}}})
	handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "unsettled", TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}})
	// A turn whose spend a revert keeps after deleting the turn.
	handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "gone", TurnIndex: 1})
	handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "gone", TurnComplete: codexSpend("m-gone", 16)})
	if _, _, _, err := app.store.DeleteConversationFromTurn(mustLiveSession(t, app.store, thread.ID), 1); err != nil {
		t.Fatal(err)
	}

	handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "first", TurnIndex: 1})
	if _, err := app.store.AppendItem(store.Item{ID: "launch", ThreadID: thread.ID, TurnIndex: 1, Kind: "tool_call", Role: "assistant",
		Status: "completed", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	// The switch runs after the turn's end is written and before its usage
	// is: the settle's own window.
	switched := false
	router.SetTurnSettleGate(func(string) {
		if switched {
			return
		}
		switched = true
		if err := app.store.UpdateTurnCompleted(store.ScopedTurnID(thread.ID, "first", 1), time.Now().UnixMilli(), "end_turn", "", "", ""); err != nil {
			t.Error(err)
		}
		closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "codex", Model: thread.Model})
	})
	handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "first", TurnComplete: codexSpend("m-settle", 1)})
	if !switched {
		t.Fatal("the settle did not switch the session")
	}
	handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "first", TurnComplete: codexSpend("m-late", 2)})
	handle(provider.ProviderEvent{Kind: provider.EventSubagentUsage, TurnID: "first", ItemID: "launch", SubagentUsage: subagentSpend("by-launch", 4)})
	handle(provider.ProviderEvent{Kind: provider.EventSubagentUsage, TurnID: "first", SubagentUsage: subagentSpend("by-turn", 32)})
	handle(provider.ProviderEvent{Kind: provider.EventSubagentUsage, TurnID: "gone", SubagentUsage: subagentSpend("reverted-turn", 64)})

	live := mustLiveSession(t, app.store, thread.ID)
	handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "live", TurnIndex: live.FirstTurn()})
	handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "live", TurnComplete: codexSpend("m-live", 8)})
	handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "live-unsettled", TurnIndex: live.FirstTurn() + 1})
	handle(provider.ProviderEvent{Kind: provider.EventUsageProgress, UsageProgress: &provider.UsageProgress{Scope: "process", Segment: "live",
		ModelUsage: []provider.ModelTokenUsage{{Model: "no-such-model", TokenUsage: provider.TokenUsage{OutputTokens: 256}}}}})
	handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "live-unsettled", TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}})

	putFigure(t, app, thread.ID, thread.ID+"-codex", 100)
	bucket := threadLifetimeBucket(t, app, thread.ID)
	if bucket.OutputTokens != 391 {
		t.Fatalf("the ledger holds %d tokens, want all 391", bucket.OutputTokens)
	}
	// Every writer attributes its rows to the thread's project.
	projectBuckets, err := app.store.QueryUsage(store.UsageQuery{ProjectID: thread.ProjectID})
	if err != nil {
		t.Fatal(err)
	}
	if len(projectBuckets) != 1 || projectBuckets[0].OutputTokens != 391 {
		t.Fatalf("the project's usage = %+v, want all 391 tokens", projectBuckets)
	}
	if bucket.CostUSD != 155 || bucket.UnpricedRows != 1 || bucket.CostSource != store.ProviderThreadCostSourceEstimate {
		t.Fatalf("lifetime total = $%v with %d unpriced rows (%q), want Codex's 100 + the closed session's 16 + 1 + 2 + 4 + 32, and its one pending row unpriced",
			bucket.CostUSD, bucket.UnpricedRows, bucket.CostSource)
	}
}

// putFigure stores Codex's own figure of usd for the thread's live
// provider thread, which it points at ref.
func putFigure(t *testing.T, app *App, threadID, ref string, usd float64) {
	t.Helper()
	if _, err := app.store.UpdateSessionRef(threadID, ref); err != nil {
		t.Fatal(err)
	}
	if err := app.store.PutProviderThreadCost(store.ProviderThreadCost{ThreadID: threadID, SessionRef: ref,
		Provider: "codex", CostUSDMicros: int64(usd * 1_000_000), UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
}

// ledgerSum is the thread's plain ledger total: every usage row priced
// by the ledger's own rule, with no provider figure.
func ledgerSum(t *testing.T, app *App, threadID string) usageledger.Spend {
	t.Helper()
	groups, err := app.store.QueryUsageDetail(store.UsageQuery{ThreadID: threadID})
	if err != nil {
		t.Fatal(err)
	}
	spend, err := usageledger.PriceGroups(groups)
	if err != nil {
		t.Fatal(err)
	}
	return spend
}

// A thread's lifetime total does not move when its session closes: the
// closed session keeps Codex's figure for its provider thread, the next
// session adds its own spend, and the next Codex session's figure counts
// in place of that session's ledger spend. A closed session without a
// figure counts its ledger spend. Usage that lands for a closed session's
// turn after the switch counts with that session and its provider, so a
// total filtered by provider counts it there.
func TestALifetimeTotalHoldsAcrossASwitch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name          string
		figure        bool
		next          string
		want          []float64
		codex, claude float64
	}{
		{"codex to codex", true, "codex", []float64{100, 100, 100, 108, 120}, 120, 0},
		{"codex to claude", true, "claude", []float64{100, 100, 100, 108}, 100, 8},
		{"codex to claude without a figure", false, "claude", []float64{5, 5, 8, 16}, 8, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			app, router := newUsageTestApp(t)
			thread := createAppTestThread(t, app, "switch", "codex", t.TempDir())
			handle := func(evt provider.ProviderEvent) {
				t.Helper()
				evt.ThreadID, evt.Timestamp = thread.ID, time.Now()
				if err := router.Handle(evt); err != nil {
					t.Fatal(err)
				}
			}
			var got []float64
			read := func() { got = append(got, threadLifetimeBucket(t, app, thread.ID).CostUSD) }
			handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "first", TurnIndex: 0})
			handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "first", TurnComplete: codexSpend("m-first", 5)})
			if c.figure {
				putFigure(t, app, thread.ID, "first-codex", 100)
			}
			read()
			model := thread.Model
			if c.next == "claude" {
				model = "claude-test"
			}
			live := closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: c.next, Model: model})
			read()
			// A late settle of the closed session's turn.
			handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "first", TurnComplete: codexSpend("m-late", 3)})
			read()
			handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "next", TurnIndex: live.FirstTurn()})
			handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "next", TurnComplete: codexSpend("m-next", 8)})
			read()
			if c.next == "codex" {
				putFigure(t, app, thread.ID, "next-codex", 20)
				read()
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("lifetime totals = %v, want %v", got, c.want)
			}
			for name, want := range map[string]float64{"codex": c.codex, "claude": c.claude} {
				buckets, err := app.GetUsageStats(store.UsageQuery{ThreadID: thread.ID, Provider: name})
				if err != nil {
					t.Fatal(err)
				}
				var total float64
				for _, b := range buckets {
					total += b.CostUSD
				}
				if total != want {
					t.Errorf("%s total = $%v, want $%v", name, total, want)
				}
			}
		})
	}
}

// A thread at its first session reads what it read before sessions
// existed: a Codex thread with a figure reads exactly that figure, with
// no unpriced rows, and a thread with no figure reads exactly its plain
// ledger sum. So does a thread whose sessions have no figure at all.
func TestATotalWithoutAClosedFigureIsUnchanged(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		provider string
		figure   bool
		switched bool
	}{
		{"codex at its first session", "codex", true, false},
		{"claude at its first session", "claude", false, false},
		{"sessions without a figure", "codex", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			app, router := newUsageTestApp(t)
			thread := createAppTestThread(t, app, "unchanged", c.provider, t.TempDir())
			turn := 0
			spend := func(usd float64) {
				t.Helper()
				// The turn's spend is reported, and its tokens on a model
				// with no rate are not priced.
				meta := codexSpend("m", usd)
				meta.ModelUsage = append(meta.ModelUsage, provider.ModelTokenUsage{Model: "no-such-model", TokenUsage: provider.TokenUsage{OutputTokens: 4}})
				for _, evt := range []provider.ProviderEvent{
					{Kind: provider.EventTurnStart, TurnID: fmt.Sprint("t", turn), TurnIndex: turn},
					{Kind: provider.EventTurnComplete, TurnID: fmt.Sprint("t", turn), TurnComplete: meta},
				} {
					evt.ThreadID, evt.Timestamp = thread.ID, time.Now()
					if err := router.Handle(evt); err != nil {
						t.Fatal(err)
					}
				}
				turn++
			}
			// Amounts whose sum rounds, so the figure is exact only if the
			// replaced spend comes off before the figure goes on.
			spend(0.1)
			spend(1.1)
			if c.switched {
				live := closeLiveSession(t, app, thread.ID, store.ThreadModelSettings{Provider: "claude", Model: "claude-test"})
				turn = live.FirstTurn()
				spend(0.7)
			}
			if c.figure {
				putFigure(t, app, thread.ID, "codex-ref", 10.1)
			}
			bucket := threadLifetimeBucket(t, app, thread.ID)
			want, source := ledgerSum(t, app, thread.ID), ""
			if want.UnpricedRows == 0 {
				t.Fatal("the thread has no unpriced row to keep or drop")
			}
			if c.figure {
				want, source = usageledger.Spend{WireUSD: 10.1}, store.ProviderThreadCostSourceEstimate
			}
			if bucket.CostUSD != want.TotalUSD() || bucket.UnpricedRows != want.UnpricedRows || bucket.CostSource != source {
				t.Fatalf("lifetime total = $%v with %d unpriced rows (%q), want exactly $%v with %d (%q)",
					bucket.CostUSD, bucket.UnpricedRows, bucket.CostSource, want.TotalUSD(), want.UnpricedRows, source)
			}
		})
	}
}

// usageSessionOf is the session of threadID that holds its first turn, for
// a usage row a test writes directly.
func usageSessionOf(t *testing.T, st *store.Store, threadID string) store.UsageSession {
	t.Helper()
	if threadID == "" {
		return store.UsageSession{}
	}
	attribution, err := st.UsageAttributionForTurn(threadID, 0)
	if err != nil {
		t.Fatal(err)
	}
	return attribution.Session
}
