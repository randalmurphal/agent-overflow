package store

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// runReadFanOut runs the reads a client issues when it opens a thread, at
// once, each on its own goroutine, and returns how long the slowest took.
func runReadFanOut(tb testing.TB, s *Store, threadID, itemID string) time.Duration {
	tb.Helper()
	reads := []func() error{
		func() error {
			_, err := s.SyncThreadWindow(context.Background(), threadID, "", 100, testRunWindowRows, HistoryStamp{}, nil, TimelineSelection{}, MembersOnSight)
			return err
		},
		func() error { _, err := s.ListThreads(); return err },
		func() error { _, err := s.ListProjects(); return err },
		func() error { _, err := s.GetThread(threadID); return err },
		func() error { _, _, err := s.GetThreadItem(threadID, itemID); return err },
	}
	errs := make([]error, len(reads))
	var wg sync.WaitGroup
	start := time.Now()
	for i, read := range reads {
		wg.Go(func() { errs[i] = read() })
	}
	wg.Wait()
	took := time.Since(start)
	for _, err := range errs {
		if err != nil {
			tb.Fatal(err)
		}
	}
	return took
}

// BenchmarkReadFanOutAfterIdleTrim times a client's first reads after an
// idle period: on hot connections; after one ReleaseIdleMemory, which keeps
// the statements the reads ran since the previous one; after two with no
// read between, which finalize every cached statement; and after the read
// pool closed its idle connections, the alternative ReleaseIdleMemory
// rejects. Each round is one fan-out; p50 and p95 are of the rounds.
//
//	make go-test GO_TEST_PKGS=./internal/store GO_TEST_FLAGS='-run NONE -bench ReadFanOutAfterIdleTrim -benchtime 300x'
func BenchmarkReadFanOutAfterIdleTrim(b *testing.B) {
	for _, mode := range []string{"hot", "trimmed", "flushed", "reopened"} {
		b.Run(mode, func(b *testing.B) {
			s, err := New(newTestStorePath(b))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := s.Close(); err != nil {
					b.Error(err)
				}
			})
			const thread = "fan-out"
			ids := localHistoryFixture(b, s, thread, 200)
			item := ids[len(ids)/2]
			runReadFanOut(b, s, thread, item)
			rounds := make([]time.Duration, 0, b.N)
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				switch mode {
				case "trimmed", "flushed":
					trims := 1
					if mode == "flushed" {
						trims = 2
					}
					for range trims {
						if err := s.ReleaseIdleMemory(context.Background()); err != nil {
							b.Fatal(err)
						}
					}
				case "reopened":
					s.read.SetMaxIdleConns(0)
					s.read.SetMaxIdleConns(readPoolConns)
				}
				b.StartTimer()
				rounds = append(rounds, runReadFanOut(b, s, thread, item))
			}
			b.StopTimer()
			slices.Sort(rounds)
			b.ReportMetric(float64(rounds[len(rounds)/2].Microseconds())/1000, "p50-ms")
			b.ReportMetric(float64(rounds[len(rounds)*95/100].Microseconds())/1000, "p95-ms")
		})
	}
}

// BenchmarkFirstWriteAfterIdleTrim times a turn's first writes on hot
// writer statements and after two ReleaseIdleMemory calls with no write
// between, which finalize every cached statement.
//
//	make go-test GO_TEST_PKGS=./internal/store GO_TEST_FLAGS='-run NONE -bench FirstWriteAfterIdleTrim -benchtime 300x'
func BenchmarkFirstWriteAfterIdleTrim(b *testing.B) {
	for _, mode := range []string{"hot", "flushed"} {
		b.Run(mode, func(b *testing.B) {
			s, err := New(newTestStorePath(b))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := s.Close(); err != nil {
					b.Error(err)
				}
			})
			const thread = "first-write"
			ids := localHistoryFixture(b, s, thread, 50)
			write := func(i int) time.Duration {
				at := int64(1_700_000_000_000 + i)
				start := time.Now()
				item := Item{ID: fmt.Sprint("w-", i), ThreadID: thread, TurnIndex: 9, Kind: "assistant_text",
					Role: "assistant", Status: "streaming", Meta: "{}", CreatedAt: at, UpdatedAt: at}
				if _, err := s.AppendItem(item); err != nil {
					b.Fatal(err)
				}
				summary := fmt.Sprint("settled ", i)
				if _, err := s.UpdateItemFields(thread, ids[i%len(ids)], ItemPartialUpdate{Summary: &summary}); err != nil {
					b.Fatal(err)
				}
				return time.Since(start)
			}
			write(0)
			rounds := make([]time.Duration, 0, b.N)
			b.ResetTimer()
			for i := range b.N {
				b.StopTimer()
				if mode == "flushed" {
					for range 2 {
						if err := s.ReleaseIdleMemory(context.Background()); err != nil {
							b.Fatal(err)
						}
					}
				}
				b.StartTimer()
				rounds = append(rounds, write(i+1))
			}
			b.StopTimer()
			slices.Sort(rounds)
			b.ReportMetric(float64(rounds[len(rounds)/2].Microseconds())/1000, "p50-ms")
			b.ReportMetric(float64(rounds[len(rounds)*95/100].Microseconds())/1000, "p95-ms")
		})
	}
}
