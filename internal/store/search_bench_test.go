package store

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkSearchGlobalItemHitsHeavySummaries(b *testing.B) {
	s, err := seededTestTemplate.open(b.Context(), newTestStorePath(b))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })

	const (
		threads        = 10
		itemsPerThread = 40 // 400 matching items total (~25 MiB summaries)
		summaryBytes   = 64 << 10
	)
	pad := strings.Repeat("lorem ipsum dolor sit amet ", summaryBytes/27)
	for ti := range threads {
		tid := fmt.Sprintf("bench-t-%02d", ti)
		mustCreateThread(b, s, tid)
		var batch ThreadHistoryBatch
		for ii := range itemsPerThread {
			// Insert in ascending created_at order (matches production B-tree order),
			// so every matching row beats the previous top-50 cutoff in DESC order.
			created := int64(ti*1000 + ii + 1)
			batch.Rows = append(batch.Rows, HistoryRow{
				Item: Item{
					ID:        fmt.Sprintf("item-%02d-%03d", ti, ii),
					TurnIndex: ii,
					ItemIndex: 0,
					Kind:      "assistant_text",
					Role:      "assistant",
					Status:    "completed",
					Summary:   pad + fmt.Sprintf(" needle-%02d-%03d", ti, ii),
					CreatedAt: created,
					UpdatedAt: created,
				},
			})
		}
		if err := s.InsertThreadHistory(tid, batch); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		hits, err := s.SearchThreadMessages("needle", 50)
		if err != nil {
			b.Fatal(err)
		}
		if len(hits) != 50 {
			b.Fatalf("got %d hits, want 50", len(hits))
		}
	}
}
