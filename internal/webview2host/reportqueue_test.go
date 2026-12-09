package webview2host

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// While delivery stalls, a download's waiting progress is replaced in its
// place by its newer progress, so the reports behind it wait for one
// snapshot, not one per interval. Answers, terminal snapshots and every
// other kind are delivered as submitted, in order.
func TestReportQueueCoalescesWaitingProgressInPlace(t *testing.T) {
	stall := make(chan struct{})
	delivered := make(chan string, 64)
	q := NewReportQueue(func(pageID string, kind ReportKind, detail string) {
		if kind == ReportCreated && pageID == "stall" {
			<-stall
		}
		delivered <- fmt.Sprintf("%s %s %s", pageID, kind, detail)
	})
	snapshot := func(id string, seq uint64, state string, answer bool) string {
		detail, err := DownloadReport{ID: id, Seq: seq, State: state, Answer: answer, Received: int64(seq)}.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return detail
	}
	q.Submit("stall", ReportCreated, "")
	q.Submit("p", ReportDownload, snapshot("d1", 1, DownloadRunning, false))
	q.Submit("p", ReportDownload, snapshot("d2", 1, DownloadRunning, false))
	for seq := uint64(2); seq <= 20; seq++ {
		q.Submit("p", ReportDownload, snapshot("d1", seq, DownloadRunning, false))
	}
	q.Submit("p", ReportPopup, "popup")
	q.Submit("p", ReportDownload, snapshot("d1", 21, DownloadRunning, true))
	q.Submit("p", ReportDownload, snapshot("d2", 2, DownloadRunning, false))
	q.Submit("p", ReportDownload, snapshot("d1", 22, DownloadCompleted, false))
	q.Submit("p", ReportClosed, "")
	close(stall)

	want := []string{
		"stall created ",
		"p download " + snapshot("d1", 20, DownloadRunning, false),
		"p download " + snapshot("d2", 2, DownloadRunning, false),
		"p popup popup",
		"p download " + snapshot("d1", 21, DownloadRunning, true),
		"p download " + snapshot("d1", 22, DownloadCompleted, false),
		"p closed ",
	}
	var got []string
	for range want {
		select {
		case report := <-delivered:
			got = append(got, report)
		case <-time.After(5 * time.Second):
			t.Fatalf("delivered %v, then stalled", got)
		}
	}
	q.serial.Wait()
	select {
	case extra := <-delivered:
		t.Fatalf("delivered %v, then %q", got, extra)
	default:
	}
	if !slices.Equal(got, want) {
		t.Fatalf("delivered\n%v\nwant\n%v", got, want)
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.progress) != 0 {
		t.Fatalf("drained queue holds %d progress entries", len(q.progress))
	}
}

// A download's newer progress replaces its waiting snapshot while the
// worker takes that snapshot to deliver it. The worker reads the detail
// under the queue's lock, so the race detector sees no unordered read, and
// the terminal snapshot is still delivered last.
func TestReportQueueReplacesProgressWhileDelivering(t *testing.T) {
	var mu sync.Mutex
	var got []string
	q := NewReportQueue(func(_ string, _ ReportKind, detail string) {
		mu.Lock()
		got = append(got, detail)
		mu.Unlock()
	})
	snapshot := func(seq uint64, state string) string {
		detail, err := DownloadReport{ID: "d1", Seq: seq, State: state, Received: int64(seq)}.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return detail
	}
	const reports = 2000
	for seq := uint64(1); seq < reports; seq++ {
		q.Submit("p", ReportDownload, snapshot(seq, DownloadRunning))
	}
	final := snapshot(reports, DownloadCompleted)
	q.Submit("p", ReportDownload, final)
	q.serial.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 || got[len(got)-1] != final {
		t.Fatalf("delivered %d reports, the last not the terminal snapshot", len(got))
	}
}
