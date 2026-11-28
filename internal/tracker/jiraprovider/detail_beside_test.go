package jiraprovider

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/tracker/jira/jiratest"
)

// besideSite is detailSite whose comment reads answer with Jira's clock at
// date (no Date header when zero) and one comment more on each read after
// the first, and whose issue read is held until a comment read has been
// asked for. order is the requests on the issue's two paths as they were
// answered.
func besideSite(t *testing.T, date time.Time) (f *jiratest.Server, p *Provider, order func() []string) {
	t.Helper()
	f, p = detailSite(t, 1)
	var (
		mu       sync.Mutex
		reads    int
		answered []string
		asked    = make(chan struct{})
	)
	f.On("GET", issuePath+"/comment", func(w http.ResponseWriter, r *http.Request, b []byte) {
		mu.Lock()
		reads++
		n := reads
		if n == 1 {
			close(asked)
		}
		answered = append(answered, "comments")
		mu.Unlock()
		if date.IsZero() {
			w.Header()["Date"] = nil
		} else {
			w.Header().Set("Date", date.UTC().Format(http.TimeFormat))
		}
		commentsJSON(t, n)(w, r, b)
	})
	f.Before(func(r *http.Request) {
		if r.URL.Path != issuePath {
			return
		}
		select {
		case <-asked:
		case <-time.After(5 * time.Second):
			t.Error("the issue was answered before its comments were asked for")
		}
		mu.Lock()
		answered = append(answered, "issue")
		mu.Unlock()
	})
	return f, p, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), answered...)
	}
}

// Detail asks for the comments while the issue's read is out, and keeps
// that answer only when Jira's clock on it shows they were read after the
// issue's update. Otherwise it reads them again once the issue has
// answered, and that later answer is the one it holds.
func TestDetailReadsTheCommentsBesideTheIssue(t *testing.T) {
	updated := mustTime(t, updatedAt)
	for _, tc := range []struct {
		name     string
		date     time.Time
		reads    int
		comments int
	}{
		{"comments read well after the update stand", updated.Add(time.Hour), 1, 1},
		{"comments read as the issue changed are read again", updated.Add(time.Second), 2, 2},
		{"comments read before the update are read again", updated.Add(-time.Minute), 2, 2},
		{"an answer with no date is read again", time.Time{}, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p, order := besideSite(t, tc.date)
			d, err := p.Detail(t.Context(), "10001")
			if err != nil {
				t.Fatal(err)
			}
			if n := f.Count("GET", issuePath+"/comment"); n != tc.reads {
				t.Errorf("%d comment reads, want %d", n, tc.reads)
			}
			if len(d.Comments.Comments) != tc.comments {
				t.Errorf("holds %d comments, want the %d of the last read", len(d.Comments.Comments), tc.comments)
			}
			want := []string{"comments", "issue", "comments"}[:tc.reads+1]
			if got := order(); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("answered in the order %v, want %v", got, want)
			}
		})
	}
}

// A failure of the issue's read is the error whatever its comments
// answered, and a failure of the comments fails a read whose issue
// answered.
func TestDetailFailuresOfTheTwoReads(t *testing.T) {
	t.Run("the issue", func(t *testing.T) {
		f, p := detailSite(t, 1)
		f.On("GET", issuePath, jiratest.Reply(http.StatusInternalServerError, `{"errorMessages":["test"]}`))
		f.On("GET", issuePath+"/comment", jiratest.Reply(http.StatusNotFound, notFoundJSON))
		if _, err := p.Detail(t.Context(), "10001"); err == nil || !isStatus(err, http.StatusInternalServerError) {
			t.Fatalf("got %v, want the issue's failure", err)
		}
	})
	t.Run("the comments", func(t *testing.T) {
		f, p := detailSite(t, 1)
		f.On("GET", issuePath+"/comment", jiratest.Reply(http.StatusInternalServerError, `{"errorMessages":["test"]}`))
		if _, err := p.Detail(t.Context(), "10001"); err == nil || !isStatus(err, http.StatusInternalServerError) {
			t.Fatalf("got %v, want the comments' failure", err)
		}
	})
}

func TestCommentsCover(t *testing.T) {
	updated := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		date time.Time
		took time.Duration
		want bool
	}{
		{"the margin past the update", updated.Add(commentsMargin), 0, true},
		{"short of the margin", updated.Add(commentsMargin - time.Millisecond), 0, false},
		{"the request's time counts against it", updated.Add(commentsMargin + time.Second), 2 * time.Second, false},
		{"the margin past the update after the request's time", updated.Add(commentsMargin + time.Second), time.Second, true},
		{"no date", time.Time{}, 0, false},
		{"an issue with no update time", updated, 0, true},
	} {
		at := updated
		if tc.name == "an issue with no update time" {
			at = time.Time{}
		}
		if got := commentsCover(tc.date, tc.took, at); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// mustTime is s, a time as Jira writes one.
func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse("2006-01-02T15:04:05.000-0700", s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}
