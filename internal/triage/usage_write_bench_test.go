package triage

import (
	"fmt"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
)

// BenchmarkUsageWrite times what the router does for one usage event of an
// open turn on a file-backed store: the store reads that attribute the rows
// and the write. "settled" is a settle's ledger append, and "progress" a
// reported progress snapshot.
//
// Run with `make go-test GO_TEST_PKGS=./internal/triage GO_TEST_FLAGS='-run NONE -bench UsageWrite -benchmem'`.
func BenchmarkUsageWrite(b *testing.B) {
	for _, write := range []string{"settled", "progress"} {
		b.Run(write, func(b *testing.B) {
			st, err := store.New(storetest.ClonePath(b))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := st.Close(); err != nil {
					b.Error(err)
				}
			})
			now := time.Now().UnixMilli()
			if _, err := st.CreateProject(store.Project{ID: "p", Path: "/tmp/p", Name: "p", CreatedAt: now, UpdatedAt: now}); err != nil {
				b.Fatal(err)
			}
			const thread = "usage-write"
			if err := st.CreateThread(store.Thread{ID: thread, ProjectID: "p", Title: "t", Provider: "codex", WorkspacePath: "/tmp/p",
				CreatedAt: now, UpdatedAt: now}); err != nil {
				b.Fatal(err)
			}
			router := NewRouter(RouterConfig{Store: st, Emit: func(eventchan.Event) {}})
			holdWireRefresh(router)
			b.Cleanup(router.flushAllUsage)
			if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: thread, TurnID: "turn", TurnIndex: 0,
				Timestamp: time.UnixMilli(now)}); err != nil {
				b.Fatal(err)
			}
			settled := []provider.ModelTokenUsage{{Model: "m", TokenUsage: provider.TokenUsage{OutputTokens: 1, TotalCostUSD: 0.01}, CostReported: true}}
			progress := []provider.ModelTokenUsage{{Model: "m", TokenUsage: provider.TokenUsage{OutputTokens: 1}}}
			b.ResetTimer()
			for i := range b.N {
				evt := provider.ProviderEvent{ThreadID: thread, TurnID: "turn", Timestamp: time.UnixMilli(now + int64(i))}
				if write == "settled" {
					if err := router.appendUsageLedger(evt, "turn", 0, turnCompleteMeta{ModelUsage: settled}, now+int64(i)); err != nil {
						b.Fatal(err)
					}
					continue
				}
				evt.Kind = provider.EventUsageProgress
				evt.UsageProgress = &provider.UsageProgress{Scope: "process", Segment: fmt.Sprint("segment-", i), ModelUsage: progress}
				if err := router.handleUsageProgress(evt); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
