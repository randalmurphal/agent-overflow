package store

import (
	"fmt"
	"testing"
)

// BenchmarkUsageInsert times the two usage writes a turn makes, each its own
// transaction on a file-backed store, on a thread with history and no
// closed session: a reported progress snapshot (PutUsageProgress) and a
// settled row (AppendUsage).
//
// Run with `make go-test GO_TEST_PKGS=./internal/store GO_TEST_FLAGS='-run NONE -bench UsageInsert'`.
func BenchmarkUsageInsert(b *testing.B) {
	for _, write := range []string{"settled", "progress"} {
		b.Run(write, func(b *testing.B) {
			s, err := New(newTestStorePath(b))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := s.Close(); err != nil {
					b.Error(err)
				}
			})
			const thread = "usage-insert"
			localHistoryFixture(b, s, thread, 50)
			attribution, err := s.UsageAttributionForTurn(thread, 0)
			if err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := range b.N {
				row := UsageLedgerRow{CreatedAt: int64(1_700_000_000_000 + i), ThreadID: thread, TurnID: fmt.Sprint(thread, ":", i),
					Session: attribution.Session, Provider: "codex", Model: "m", OutputTokens: 1}
				if write == "settled" {
					row.CostUSD, row.CostSource = 0.01, "wire"
					if err := s.AppendUsage([]UsageLedgerRow{row}); err != nil {
						b.Fatal(err)
					}
					continue
				}
				if _, err := s.PutUsageProgress("scope", fmt.Sprint("segment-", i), []UsageLedgerRow{row}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
