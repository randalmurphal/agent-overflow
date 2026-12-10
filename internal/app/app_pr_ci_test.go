package app

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/forgeapp"
	gitops "agent-overflow/internal/git"
)

func TestCILogFileName(t *testing.T) {
	t.Parallel()
	name := ciLogFileName("1234", "unit tests (linux/amd64)")
	if name != "1234-unit-tests--linux-amd64.log" {
		t.Fatalf("name = %q", name)
	}
	if strings.ContainsAny(name, "/\\ ") {
		t.Fatalf("name contains unsafe characters: %q", name)
	}

	long := strings.Repeat("x", 200)
	if got := sanitizeCIFileSegment(long); len(got) > 60 {
		t.Fatalf("segment not capped: %d chars", len(got))
	}
}

// The saved files of a repository are under a directory that is its
// whole identity, so two repositories never share a file, whatever their
// names: another host, a namespace that sanitizes alike, a port.
func TestCIRepoDirIsTheRepositoryIdentity(t *testing.T) {
	t.Parallel()
	repos := []gitops.RepoReference{
		{Forge: "gitlab", Host: "gitlab.com", Namespace: "group/sub", Repo: "repo"},
		{Forge: "gitlab", Host: "gitlab.example", Namespace: "group/sub", Repo: "repo"},
		{Forge: "gitlab", Host: "gitlab.example:8443", Namespace: "group/sub", Repo: "repo"},
		{Forge: "gitlab", Host: "gitlab.com", Namespace: "group-sub", Repo: "repo"},
		{Forge: "gitlab", Host: "gitlab.com", Namespace: "group", Repo: "sub-repo"},
		{Forge: "github", Host: "gitlab.com", Namespace: "group/sub", Repo: "repo"},
	}
	seen := map[string]gitops.RepoReference{}
	for _, repo := range repos {
		dir := ciRepoDir(repo)
		if other, ok := seen[dir]; ok {
			t.Fatalf("%s and %s share %s", repo.Key(), other.Key(), dir)
		}
		seen[dir] = repo
		if filepath.IsAbs(dir) || strings.Contains(dir, "..") || strings.ContainsAny(dir, ":") {
			t.Fatalf("dir %q is not a safe relative path", dir)
		}
	}
	if got := ciRepoDir(repos[2]); got != filepath.Join("gitlab", "gitlab.example%3A8443", "group", "sub", "repo") {
		t.Fatalf("dir = %q", got)
	}
}

// savedLogs lists the saved logs under the ci-logs directory, leaving out
// the cache beside them.
func savedLogs(t *testing.T, app *App) []string {
	t.Helper()
	root := filepath.Join(app.configDir, "ci-logs")
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "cache" && filepath.Dir(path) == root {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			out = append(out, filepath.Base(path))
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

// Save writes the whole log, downloading it into the cache when the cache
// does not hold it; a re-save copies the cached log without asking the
// forge and refreshes the same file.
func TestSavePRCIJobLogWritesFullLog(t *testing.T) {
	t.Parallel()
	app := NewApp()
	app.configDir = t.TempDir()
	const content = "full log content\nsecond line\n"
	var requests atomic.Int32
	app.git = githubAPITestCore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/github/rest/repos/acme/widgets/actions/jobs/901/logs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		_, _ = io.WriteString(w, content)
	})

	pr := gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "acme", Repo: "widgets", Number: 7}
	path, err := app.SavePRCIJobLog(t.Context(), pr.Repository(), "901", "build")
	if err != nil {
		t.Fatalf("SavePRCIJobLog: %v", err)
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("path %q is not absolute", path)
	}
	if path != filepath.Join(app.configDir, "ci-logs", "github", "github.com", "acme", "widgets", "901-build.log") {
		t.Fatalf("unexpected file name %q", filepath.Base(path))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved log: %v", err)
	}
	if string(data) != content {
		t.Fatalf("saved content = %q", data)
	}
	again, err := app.SavePRCIJobLog(t.Context(), pr.Repository(), "901", "build")
	if err != nil || again != path || requests.Load() != 1 {
		t.Fatalf("re-save = %q, %v after %d requests; want the same file from the cache", again, err, requests.Load())
	}
	if got := savedLogs(t, app); !slices.Equal(got, []string{filepath.Base(path)}) {
		t.Fatalf("ci-logs holds %v", got)
	}

	if _, err := app.SavePRCIJobLog(t.Context(), pr.Repository(), "not-a-number", "build"); err == nil {
		t.Fatal("expected error for invalid job id")
	}
}

func TestSavePRCIJobLogNamesAnUnpublishedLog(t *testing.T) {
	t.Parallel()
	app := NewApp()
	app.configDir = t.TempDir()
	app.git = githubAPITestCore(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Not Found"}`)
	})

	pr := gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "acme", Repo: "widgets", Number: 7}
	_, err := app.SavePRCIJobLog(t.Context(), pr.Repository(), "901", "build")
	if !errors.Is(err, forgeapp.ErrCIJobLogUnpublished) {
		t.Fatalf("SavePRCIJobLog error = %v, want the unpublished-log answer", err)
	}
	if got := savedLogs(t, app); len(got) != 0 {
		t.Fatalf("a file was written for a log the forge does not have: %v", got)
	}
}

func TestSavePRCIJobLogDropsGitLabSectionMarkers(t *testing.T) {
	t.Parallel()
	app := NewApp()
	app.configDir = t.TempDir()
	const trace = "Running with gitlab-runner\n" +
		"section_start:1714557600:step_script\r\x1b[0KExecuting\n" +
		"$ make test\n" +
		"section_end:1714557605:step_script\r\x1b[0K\n"
	app.git = githubAPITestCore(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/jobs/901/trace") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, trace)
	})

	pr := gitops.PRReference{Forge: "gitlab", Host: "gitlab.com", Namespace: "acme", Repo: "widgets", Number: 7}
	path, err := app.SavePRCIJobLog(t.Context(), pr.Repository(), "901", "unit")
	if err != nil {
		t.Fatalf("SavePRCIJobLog: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved log: %v", err)
	}
	if want := "Running with gitlab-runner\nExecuting\n$ make test\n"; string(data) != want {
		t.Fatalf("saved content = %q, want %q", data, want)
	}
}

// A download the forge cuts off is resumed until the log is whole before
// it is saved; a failed save leaves no file under the name.
func TestSavePRCIJobLogResumesACutDownload(t *testing.T) {
	t.Parallel()
	f := newPRCIFixture(t, true)
	body := strings.Repeat("0123456789abcdef\n", 1000)
	f.setLog("7", body, nil)
	f.cutLog("7", 5000)
	path, err := f.app.SavePRCIJobLog(t.Context(), testPR.Repository(), "7", "unit")
	if err != nil {
		t.Fatalf("SavePRCIJobLog: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != body {
		t.Fatalf("saved %d bytes, %v; want the whole %d", len(data), err, len(body))
	}
	if requests := f.requests(); len(requests) != 2 || requests[1].From != 5000 {
		t.Fatalf("requests %+v, want the cut download and its resume from 5000", requests)
	}
	// A cache cleared under the saved log is downloaded again by the next
	// save.
	if err := os.RemoveAll(filepath.Join(f.app.configDir, "ci-logs", "cache")); err != nil {
		t.Fatal(err)
	}
	if again, err := f.app.SavePRCIJobLog(t.Context(), testPR.Repository(), "7", "unit"); err != nil || again != path {
		t.Fatalf("save after the cache was cleared = %q, %v", again, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != body {
		t.Fatalf("saved %d bytes after the cache was cleared, %v", len(data), err)
	}

	f.setLog("8", "", errors.New("forge down"))
	if _, err := f.app.SavePRCIJobLog(t.Context(), testPR.Repository(), "8", "lint"); err == nil {
		t.Fatal("a failed download was saved")
	}
	if got := savedLogs(t, f.app); !slices.Equal(got, []string{filepath.Base(path)}) {
		t.Fatalf("ci-logs holds %v after a failed save", got)
	}
}

// githubStepLog is a GitHub job log of two steps, as the jobs API times
// them in githubSteps.
const githubStepLog = "2026-10-11T00:00:00.1000000Z Current runner version: '2.329.0'\n" +
	"2026-10-11T00:00:01.1000000Z ##[group]Run make test\n" +
	"2026-10-11T00:00:01.2000000Z \x1b[32mok\x1b[0m\n"

var githubSteps = []gitops.CIStep{
	{Number: 1, Name: "Set up job", Status: gitops.CIStatusSuccess, StartedAt: "2026-10-11T00:00:00Z", CompletedAt: "2026-10-11T00:00:01Z"},
	{Number: 2, Name: "Run make test", Status: gitops.CIStatusSuccess, StartedAt: "2026-10-11T00:00:01Z", CompletedAt: "2026-10-11T00:00:02Z"},
}

// A section is saved from the cached log by the key the follow's index
// names, server-side, whatever its size.
func TestSavePRCIJobLogSectionWritesTheSection(t *testing.T) {
	t.Parallel()
	f := newPRCIFixture(t, true)
	f.publish(pipelineWith(gitops.CIStatusSuccess, gitops.CIJob{ID: "901", Name: "build", Status: gitops.CIStatusSuccess, LogsAvailable: true, Steps: githubSteps}), nil)
	f.setLog("901", githubStepLog, nil)
	sub := f.subscribe(t)
	awaitCIEvent(t, f.ciEvents, "pipeline frame")
	pr := testPR
	if _, err := f.app.SavePRCIJobLogSection(pr.Repository(), "901", "build", "step:2"); !errors.Is(err, forgeapp.ErrCILogNotDownloaded) {
		t.Fatalf("section of a log not downloaded = %v", err)
	}
	result, err := f.app.SetPRCILogFollows(t.Context(), sub.ID, []string{"901"})
	if err != nil {
		t.Fatalf("SetPRCILogFollows: %v", err)
	}
	sections := result.Logs["901"].Sections
	if len(sections) != 2 || sections[1].Key != "step:2" || sections[1].Start != 1 || sections[1].Lines != 2 {
		t.Fatalf("sections = %+v", sections)
	}

	path, err := f.app.SavePRCIJobLogSection(pr.Repository(), "901", "build", "step:2")
	if err != nil {
		t.Fatalf("SavePRCIJobLogSection: %v", err)
	}
	if filepath.Base(path) != "901-build-Run-make-test.log" {
		t.Fatalf("unexpected file name %q", filepath.Base(path))
	}
	// The file is plain text: the escape sequences the view colors with
	// are dropped.
	want := "2026-10-11T00:00:01.1000000Z ##[group]Run make test\n2026-10-11T00:00:01.2000000Z ok\n"
	if data, err := os.ReadFile(path); err != nil || string(data) != want {
		t.Fatalf("saved content = %q, %v; want %q", data, err, want)
	}
	// A re-save refreshes the same file.
	if again, err := f.app.SavePRCIJobLogSection(pr.Repository(), "901", "build", "step:2"); err != nil || again != path {
		t.Fatalf("re-save = %q, %v; want %q", again, err, path)
	}

	if _, err := f.app.SavePRCIJobLogSection(pr.Repository(), "901", "build", "step:9"); err == nil {
		t.Fatal("a section the index does not name was saved")
	}
	if _, err := f.app.SavePRCIJobLogSection(pr.Repository(), "../x", "build", "step:2"); err == nil {
		t.Fatal("expected error for invalid job id")
	}
	if _, err := f.app.SavePRCIJobLogSection(gitops.RepoReference{Forge: "github"}, "901", "build", "step:2"); err == nil {
		t.Fatal("expected error for an invalid pull request")
	}
	if _, err := f.app.SavePRCIJobLogSection(pr.Repository(), "901", "build", ""); err == nil {
		t.Fatal("expected error for an empty section key")
	}
	if got := savedLogs(t, f.app); !slices.Equal(got, []string{filepath.Base(path)}) {
		t.Fatalf("ci-logs holds %v, want only the saved section", got)
	}
}

// GetPRCILogLines validates its window inside the method and bounds each
// reply by lines and by bytes.
func TestGetPRCILogLinesIsBounded(t *testing.T) {
	t.Parallel()
	f := newPRCIFixture(t, true)
	f.publish(pipelineWith(gitops.CIStatusSuccess, gitops.CIJob{ID: "7", Name: "unit", Status: gitops.CIStatusSuccess, LogsAvailable: true}), nil)
	// 3000 lines of 1 KB: past both bounds.
	line := strings.Repeat("y", 1023)
	f.setLog("7", strings.Repeat(line+"\n", 3000), nil)
	sub := f.subscribe(t)
	awaitCIEvent(t, f.ciEvents, "pipeline frame")
	if _, err := f.app.SetPRCILogFollows(context.Background(), sub.ID, []string{"7"}); err != nil {
		t.Fatalf("SetPRCILogFollows: %v", err)
	}
	window, err := f.app.GetPRCILogLines(testPR.Repository(), "7", 100, maxCILogLinesPerRead)
	if err != nil {
		t.Fatal(err)
	}
	bytes := 0
	for _, l := range window.Lines {
		bytes += len(l)
	}
	if window.From != 100 || window.TotalLines != 3000 || len(window.Lines) == 0 || bytes > maxCILogBytesPerRead || len(window.Lines) != maxCILogBytesPerRead/len(line) {
		t.Fatalf("window from %d: %d lines, %d bytes of %d lines", window.From, len(window.Lines), bytes, window.TotalLines)
	}
	if window, err := f.app.GetPRCILogLines(testPR.Repository(), "7", 2990, 50); err != nil || len(window.Lines) != 10 {
		t.Fatalf("window at the end = %d lines, %v", len(window.Lines), err)
	}
	if window, err := f.app.GetPRCILogLines(testPR.Repository(), "7", 3000, 5); err != nil || len(window.Lines) != 0 || window.Lines == nil {
		t.Fatalf("window past the end = %+v, %v", window.Lines, err)
	}
	// A line past the line bound is shown clipped, and listed.
	f.publish(pipelineWith(gitops.CIStatusSuccess, gitops.CIJob{ID: "8", Name: "build", Status: gitops.CIStatusSuccess, LogsAvailable: true}), nil)
	f.setLog("8", "before\n"+strings.Repeat("z", 3*maxCILogLineBytes)+"\nafter\n", nil)
	if _, err := f.app.SetPRCILogFollows(context.Background(), sub.ID, []string{"8"}); err != nil {
		t.Fatalf("SetPRCILogFollows: %v", err)
	}
	long, err := f.app.GetPRCILogLines(testPR.Repository(), "8", 0, 3)
	if err != nil || len(long.Lines) != 3 || len(long.Lines[1]) != maxCILogLineBytes || !slices.Equal(long.Clipped, []int{1}) || long.Lines[2] != "after" {
		t.Fatalf("long line read = %d lines, clipped %v, %v", len(long.Lines), long.Clipped, err)
	}
	for _, bad := range []struct {
		pr          gitops.PRReference
		job         string
		from, count int
	}{
		{testPR, "7", -1, 1},
		{testPR, "7", 0, 0},
		{testPR, "7", 0, maxCILogLinesPerRead + 1},
		{testPR, "7; rm", 0, 1},
		{gitops.PRReference{Forge: "github"}, "7", 0, 1},
	} {
		if _, err := f.app.GetPRCILogLines(bad.pr.Repository(), bad.job, bad.from, bad.count); err == nil {
			t.Fatalf("GetPRCILogLines(%+v, %q, %d, %d) was accepted", bad.pr, bad.job, bad.from, bad.count)
		}
	}
}
