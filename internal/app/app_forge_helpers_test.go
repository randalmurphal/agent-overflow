package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/forgeapp"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/harness/forgefake"
	"agent-overflow/internal/store"
)

// The forge pump fixtures of the application tests: a pump behind a bound
// method, with forgeapp.Fakes standing in for the forge. The pumps' own
// tests are in internal/forgeapp.

// testPR is the reference every pump test polls; its Key is the wire key
// its events carry.
var testPR = gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo", Number: 9}

// setForgeInterval sets the pumps' snapshot interval, keeping every other
// cadence at its default.
func setForgeInterval(app *App, interval time.Duration) {
	app.forgeService().SetTiming(forgeapp.Timing{Interval: interval})
}

// stubPRSnapshot answers every snapshot poll with pr's detail at headSHA.
func stubPRSnapshot(app *App, headSHA string) {
	app.forgeService().SetFakes(forgeapp.Fakes{Snapshot: func(_ context.Context, got gitops.PRReference) (forgeapp.PRSnapshot, error) {
		return forgeapp.PRSnapshot{Detail: gitops.PRDetail{Number: got.Number, HeadSHA: headSHA}}, nil
	}})
}

// stubPRCIFetch gives a bare App a forge-free CI phase: an empty pipeline
// and empty logs. Every pump polls CI on start, and a test about the
// snapshot half must not reach for a forge to answer that poll.
func stubPRCIFetch(app *App) {
	streams := true
	app.forgeService().SetFakes(forgeapp.Fakes{
		CI: func(context.Context, gitops.PRReference, *gitops.CIPipeline, []string) (gitops.CIPipeline, error) {
			return gitops.CIPipeline{}, nil
		},
		CILogStream:  emptyCILogStream,
		CILogStreams: &streams,
	})
}

// emptyCILogStream answers every log request with an empty log.
func emptyCILogStream(_ context.Context, _ gitops.RepoReference, _ gitops.CIJobLogRequest, begin func(gitops.CIJobLogStart) (io.Writer, error)) (bool, error) {
	_, err := begin(gitops.CIJobLogStart{Status: http.StatusOK, ETag: `"empty"`})
	return false, err
}

// closeForgeOnCleanup releases every pump subscription and joins the
// pumps when the test ends. Registered before a test subscribes, it runs
// after the subscriptions' own cleanups.
func closeForgeOnCleanup(t *testing.T, app *App) {
	t.Helper()
	t.Cleanup(app.forgeService().Close)
}

// capturePRUpdates routes "pr:updated" emissions into a channel. Buffered
// deep enough that a pump ticking during an assertion cannot block.
func capturePRUpdates(t *testing.T, app *App) chan PRUpdatedEvent {
	t.Helper()
	events := make(chan PRUpdatedEvent, 16)
	app.setTestEmitHook(func(name string, data any) {
		if name != "pr:updated" {
			return
		}
		evt, ok := data.(PRUpdatedEvent)
		if !ok {
			t.Errorf("event payload type = %T", data)
			return
		}
		events <- evt
	})
	return events
}

func awaitPRUpdate(t *testing.T, events <-chan PRUpdatedEvent, why string) PRUpdatedEvent {
	t.Helper()
	select {
	case evt := <-events:
		return evt
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", why)
		return PRUpdatedEvent{}
	}
}

func expectNoPRUpdate(t *testing.T, events <-chan PRUpdatedEvent, why string) {
	t.Helper()
	select {
	case evt := <-events:
		t.Fatalf("unexpected emit (%s): %+v", why, evt)
	case <-time.After(60 * time.Millisecond):
	}
}

// scriptedFetch answers the pump's snapshot polls from a script: each
// poll takes the next step (the last repeats), a nil error answering a
// fixed snapshot, or respond's when it is set. It records when each poll
// ran. A test changes steps or respond under mu.
type scriptedFetch struct {
	mu      sync.Mutex
	steps   []func() error
	respond func(pr gitops.PRReference) forgeapp.PRSnapshot
	at      []time.Time
}

func (s *scriptedFetch) fetch(_ context.Context, pr gitops.PRReference) (forgeapp.PRSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	step := s.steps[min(len(s.at), len(s.steps)-1)]
	s.at = append(s.at, time.Now())
	if err := step(); err != nil {
		return forgeapp.PRSnapshot{}, err
	}
	if s.respond != nil {
		return s.respond(pr), nil
	}
	return forgeapp.PRSnapshot{Detail: gitops.PRDetail{Number: pr.Number, HeadSHA: "head-a"}}, nil
}

func (s *scriptedFetch) calls() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.at)
}

func ok() error { return nil }

// settlePump returns once the subscription's pump served a CI refresh: a
// pump takes a request only between turns, so no snapshot poll that began
// before the call is still running, and the refresh polls no snapshot.
func settlePump(t *testing.T, app *App, subscriptionID string) {
	t.Helper()
	if err := app.forgeService().RefreshPRCI(t.Context(), subscriptionID); err != nil {
		t.Fatalf("settle the pump: %v", err)
	}
}

// newScriptedPump subscribes a bare App whose snapshot polls follow
// steps, ticking every 5ms.
func newScriptedPump(t *testing.T, steps ...func() error) (*App, *scriptedFetch, chan PRUpdatedEvent, PRUpdateSubscriptionResult) {
	t.Helper()
	app := NewApp()
	closeForgeOnCleanup(t, app)
	stubPRCIFetch(app)
	app.forgeService().SetTiming(forgeapp.Timing{Interval: 5 * time.Millisecond, RetryBase: 5 * time.Millisecond})
	script := &scriptedFetch{steps: steps}
	app.forgeService().SetFakes(forgeapp.Fakes{Snapshot: script.fetch, Stagger: func() time.Duration { return 0 }})
	events := capturePRUpdates(t, app)
	sub, err := app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("SubscribePRUpdates: %v", err)
	}
	t.Cleanup(func() { _ = app.UnsubscribePRUpdates(context.Background(), sub.ID) })
	return app, script, events, sub
}

// isolatedForgeCore builds the App's git core over an isolated transport
// pointed at handler.
func isolatedForgeCore(t *testing.T, app *App, handler http.Handler) {
	t.Helper()
	fake := newForgeFake(t, handler)
	app.version = "1.2.3"
	ConfigureIsolation(app, IsolationConfig{})
	SetForgeAPI(app, ForgeAPI{BaseURL: fake.URL, Token: "fake-token-1"})
	core, err := app.newGitCore()
	if err != nil {
		t.Fatalf("newGitCore: %v", err)
	}
	t.Cleanup(func() { core.ForgeAPI().Close() })
	app.git = core
}

// pipelineConnectionTie is SubscribePipeline's row of connectionTieChecks:
// a handle on the pipeline's pump, released by any caller.
func pipelineConnectionTie(t *testing.T) connectionTie {
	app := NewApp()
	setForgeInterval(app, time.Hour)
	app.forgeService().SetFakes(forgeapp.Fakes{Pipeline: func(context.Context, gitops.RepoReference, string, *gitops.CIPipeline, []string) (gitops.CIPipeline, error) {
		return pipelineWith(gitops.CIStatusSuccess), nil
	}})
	lifetime := newCountedLifetime()
	app.appCtx = lifetime
	t.Cleanup(app.forgeService().Close)
	return connectionTie{
		open: func(ctx context.Context) (string, error) {
			sub, err := app.SubscribePipeline(ctx, testPR.Repository(), "41")
			return sub.ID, err
		},
		// The handle and its pump's lifetime context.
		held: func() int {
			return app.forgeService().Holds().PipelineHandles + lifetime.count()
		},
		unit:      2,
		release:   app.UnsubscribePipeline,
		anyCaller: true,
		key:       forgeapp.PipelineCleanupKey,
	}
}

// prListConnectionTie is SubscribePRList's row of connectionTieChecks: a
// handle on the list pump, released by any caller.
func prListConnectionTie(t *testing.T) connectionTie {
	app := newTestAppWithStore(t)
	setForgeInterval(app, time.Hour)
	newPRListFake(t, app)
	t.Cleanup(app.forgeService().Close)
	return connectionTie{
		open: func(ctx context.Context) (string, error) {
			sub, err := app.SubscribePRList(ctx)
			return sub.ID, err
		},
		held: func() int {
			return app.forgeService().Holds().ListHandles
		},
		release:   app.UnsubscribePRList,
		anyCaller: true,
		key:       forgeapp.PRListCleanupKey,
	}
}

// prUpdatesConnectionTie is SubscribePRUpdates' row of connectionTieChecks:
// a handle on the PR's pump, released by any caller.
func prUpdatesConnectionTie(t *testing.T) connectionTie {
	app := NewApp()
	stubPRCIFetch(app)
	setForgeInterval(app, time.Hour)
	stubPRSnapshot(app, "head-a")
	lifetime := newCountedLifetime()
	app.appCtx = lifetime
	t.Cleanup(app.forgeService().Close)
	return connectionTie{
		open: func(ctx context.Context) (string, error) {
			sub, err := app.SubscribePRUpdates(ctx, testPR)
			return sub.ID, err
		},
		// The handle and its pump's lifetime context.
		held: func() int {
			return app.forgeService().Holds().PRHandles + lifetime.count()
		},
		unit:      2,
		release:   app.UnsubscribePRUpdates,
		anyCaller: true,
		key:       forgeapp.PRUpdatesCleanupKey,
	}
}

var (
	ciActionsGitHub = gitops.RepoReference{Forge: "github", Host: "github.com", Namespace: "acme", Repo: "acts"}
	ciActionsGitLab = gitops.RepoReference{Forge: "gitlab", Host: "gitlab.com", Namespace: "grp", Repo: "acts"}
)

// ciActionsRepos are a GitHub repository and a GitLab project each with
// a finished pipeline holding a failed and a passing job (GitHub run 400
// keeps an artifact, GitLab's failed build an archive), a running one, a
// GitLab manual job, and a GitLab merge request whose head pipeline is
// pipeline 81.
func ciActionsRepos() []forgefake.Repo {
	return []forgefake.Repo{
		{Forge: "github", Project: "acme/acts", Pipelines: []forgefake.Pipeline{
			{ID: 400, Name: "CI", Ref: "main", Jobs: []forgefake.Job{{ID: 4001, Name: "unit", Status: "failed"}, {ID: 4002, Name: "lint", Status: "success"}},
				Artifacts: []forgefake.Artifact{{ID: 71, Name: "coverage", Text: "PK-gh-coverage"}}},
			{ID: 401, Name: "CI", Ref: "feature", Jobs: []forgefake.Job{{ID: 4011, Name: "unit", Status: "running"}}},
		}},
		{Forge: "gitlab", Project: "grp/acts", ID: 8181,
			Pulls: []forgefake.Pull{{Number: 3, Title: "Acts", HeadRef: "acts", CI: &forgefake.Pipeline{ID: 81, Jobs: []forgefake.Job{
				{ID: 8101, Name: "unit", Stage: "test", Status: "failed", Artifacts: &forgefake.Artifact{Text: "PK-gl-unit"}},
				{ID: 8102, Name: "lint", Stage: "test", Status: "success"},
			}}}},
			Pipelines: []forgefake.Pipeline{
				{ID: 40, Ref: "main", Jobs: []forgefake.Job{{ID: 4101, Name: "unit", Stage: "test", Status: "failed"}, {ID: 4102, Name: "lint", Stage: "test", Status: "success"}}},
				{ID: 41, Ref: "feature", Jobs: []forgefake.Job{{ID: 4111, Name: "unit", Stage: "test", Status: "running"}, {ID: 4112, Name: "release", Stage: "deploy", Status: "manual"}}},
			}},
	}
}

// newCIActionsApp is an App whose git core reads the fake forge seeded
// with repos, with the pumps' own cadences out of the way.
func newCIActionsApp(t *testing.T, repos []forgefake.Repo) (*App, *forgefake.Engine) {
	t.Helper()
	app := NewApp()
	closeForgeOnCleanup(t, app)
	app.configDir = t.TempDir()
	app.forgeService().SetTiming(forgeapp.Timing{Interval: time.Hour, CILiveInterval: time.Hour})
	engine := forgefake.New(forgefake.Options{APIToken: mergeForgeToken})
	if _, err := engine.Seed(forgefake.Fixture{Repos: repos}); err != nil {
		t.Fatal(err)
	}
	useForgefake(t, app, engine)
	return app, engine
}

func subscribeCIPipeline(t *testing.T, app *App, repo gitops.RepoReference, id string) PipelineSubscriptionResult {
	t.Helper()
	sub, err := app.SubscribePipeline(connCtx(t), repo, id)
	if err != nil || sub.Pipeline == nil {
		t.Fatalf("SubscribePipeline(%s) = %+v, %v", id, sub, err)
	}
	t.Cleanup(func() { _ = app.UnsubscribePipeline(context.Background(), sub.ID) })
	return sub
}

// prCIFixture is a bare App whose pump halves are all stubbed: the snapshot
// fetch answers a fixed detail, the CI fetch answers whatever pipeline the
// test currently publishes, the log fetch answers the test's current text
// per job.
type prCIFixture struct {
	app         *App
	mu          sync.Mutex
	pipeline    gitops.CIPipeline
	pipelineErr error
	logs        map[string]string
	logErrs     map[string]error
	// logCuts cuts the next download of a job off after that many bytes.
	logCuts map[string]int
	// logRequests is every log request, in order.
	logRequests []gitops.CIJobLogRequest
	ciEvents    chan PRCIUpdatedEvent
	logEvents   chan PRCILogEvent
}

func newPRCIFixture(t *testing.T, streams bool) *prCIFixture {
	t.Helper()
	f := &prCIFixture{
		app:       NewApp(),
		logs:      map[string]string{},
		logErrs:   map[string]error{},
		logCuts:   map[string]int{},
		ciEvents:  make(chan PRCIUpdatedEvent, 64),
		logEvents: make(chan PRCILogEvent, 64),
	}
	closeForgeOnCleanup(t, f.app)
	f.app.configDir = t.TempDir()
	f.app.forgeService().SetTiming(forgeapp.Timing{Interval: time.Hour, CILiveInterval: 5 * time.Millisecond, CIFollowInterval: 5 * time.Millisecond})
	stubPRSnapshot(f.app, "head-a")
	f.app.forgeService().SetFakes(forgeapp.Fakes{
		CILogStreams: &streams,
		CI: func(context.Context, gitops.PRReference, *gitops.CIPipeline, []string) (gitops.CIPipeline, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.pipeline, f.pipelineErr
		},
		CILogStream: f.streamLog,
	})
	f.app.setTestEmitHook(func(name string, data any) {
		switch name {
		case "pr:ci_updated":
			f.ciEvents <- data.(PRCIUpdatedEvent)
		case "pr:ci_log":
			f.logEvents <- data.(PRCILogEvent)
		}
	})
	return f
}

// streamLog answers a log request with the job's current text. The log's
// ETag is its text: a fetch naming the text it holds is answered 304, a
// resume of it 206 from its offset, and a resume from its end or past it
// 416, as the forges answer.
func (f *prCIFixture) streamLog(_ context.Context, _ gitops.RepoReference, req gitops.CIJobLogRequest, begin func(gitops.CIJobLogStart) (io.Writer, error)) (bool, error) {
	f.mu.Lock()
	f.logRequests = append(f.logRequests, req)
	text, err, cut := f.logs[req.JobID], f.logErrs[req.JobID], f.logCuts[req.JobID]
	delete(f.logCuts, req.JobID)
	f.mu.Unlock()
	if err != nil {
		return false, err
	}
	etag := strconv.Quote(text)
	start := gitops.CIJobLogStart{Status: http.StatusOK, ETag: etag}
	body := text
	switch {
	case req.From > 0 && req.From >= int64(len(text)):
		return false, fmt.Errorf("%w: HTTP 416", gitops.ErrCIJobLogRangeUnsatisfiable)
	case req.From > 0:
		start.Status, start.Offset, body = http.StatusPartialContent, req.From, text[req.From:]
	case req.ETag == etag:
		return true, nil
	}
	w, err := begin(start)
	if err != nil {
		return false, err
	}
	// A cut at the body's length delivers every byte and then fails,
	// before the end was seen.
	if cut > 0 && cut <= len(body) {
		_, _ = io.WriteString(w, body[:cut])
		return false, errLogCut
	}
	_, err = io.WriteString(w, body)
	return false, err
}

func (f *prCIFixture) publish(pipeline gitops.CIPipeline, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pipeline = pipeline
	f.pipelineErr = err
}

// errLogCut is the fixture's download cut off mid-body.
var errLogCut = errors.New("log download cut off")

// cutLog cuts the job's next download off after n bytes of its body.
func (f *prCIFixture) cutLog(jobID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logCuts[jobID] = n
}

func (f *prCIFixture) requests() []gitops.CIJobLogRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.logRequests)
}

func (f *prCIFixture) setLog(jobID, text string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs[jobID] = text
	f.logErrs[jobID] = err
}

func (f *prCIFixture) subscribe(t *testing.T) PRUpdateSubscriptionResult {
	t.Helper()
	sub, err := f.app.SubscribePRUpdates(connCtx(t), testPR)
	if err != nil {
		t.Fatalf("SubscribePRUpdates: %v", err)
	}
	t.Cleanup(func() {
		if err := f.app.UnsubscribePRUpdates(context.Background(), sub.ID); err != nil {
			t.Errorf("UnsubscribePRUpdates: %v", err)
		}
	})
	return sub
}

func awaitCIEvent(t *testing.T, events <-chan PRCIUpdatedEvent, why string) PRCIUpdatedEvent {
	t.Helper()
	select {
	case evt := <-events:
		return evt
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", why)
		return PRCIUpdatedEvent{}
	}
}

func pipelineWith(status string, jobs ...gitops.CIJob) gitops.CIPipeline {
	return gitops.CIPipeline{Status: status, Stages: []gitops.CIStage{{Name: "test", Status: status, Jobs: jobs}}}
}

var (
	prListRepoA = gitops.RepoReference{Forge: "github", Host: "github.com", Namespace: "acme", Repo: "widgets"}
	prListRepoB = gitops.RepoReference{Forge: "gitlab", Host: "gitlab.com", Namespace: "team", Repo: "app"}
)

// prListFake stands in for the forge behind the list pump: each
// repository's rows and the projects listed.
type prListFake struct {
	mu       sync.Mutex
	projects []ForgeProject
	rows     map[string][]gitops.PRListRow
}

func newPRListFake(t *testing.T, app *App) *prListFake {
	f := &prListFake{
		projects: []ForgeProject{
			{ProjectID: "p-a", Name: "Widgets", Path: "/w", Repo: prListRepoA},
			{ProjectID: "p-b", Name: "App", Path: "/a", Repo: prListRepoB},
		},
		rows: map[string][]gitops.PRListRow{},
	}
	closeForgeOnCleanup(t, app)
	app.forgeService().SetFakes(forgeapp.Fakes{
		Projects: func(context.Context) ([]ForgeProject, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Clone(f.projects), nil
		},
		List: func(_ context.Context, repo gitops.RepoReference) ([]gitops.PRListRow, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Clone(f.rows[repo.Key()]), nil
		},
	})
	return f
}

func (f *prListFake) set(fn func(f *prListFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func prListRow(repo gitops.RepoReference, number int, mutate func(*gitops.PRListRow)) gitops.PRListRow {
	row := gitops.PRListRow{
		Ref:       gitops.PRReference{Forge: repo.Forge, Host: repo.Host, Namespace: repo.Namespace, Repo: repo.Repo, Number: number},
		Title:     fmt.Sprintf("PR %d", number),
		UpdatedAt: "2026-01-01T00:00:00Z",
		HeadSHA:   fmt.Sprintf("%040x", number),
	}
	if mutate != nil {
		mutate(&row)
	}
	return row
}

// prListEvents are the list's pulls:updated snapshots a test captured.
type prListEvents struct {
	updates chan PRListSnapshot
}

func capturePRList(t *testing.T, app *App) prListEvents {
	t.Helper()
	events := prListEvents{updates: make(chan PRListSnapshot, 64)}
	app.setTestEmitHook(func(name string, data any) {
		if name != "pulls:updated" {
			return
		}
		snapshot, ok := data.(PRListSnapshot)
		if !ok {
			t.Errorf("pulls:updated payload type = %T", data)
			return
		}
		events.updates <- snapshot
	})
	return events
}

// awaitPRListRead waits for the frame that ends the first tick.
func awaitPRListRead(t *testing.T, events prListEvents) PRListSnapshot {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case snapshot := <-events.updates:
			if !snapshot.Stale {
				return snapshot
			}
		case <-deadline:
			t.Fatal("timed out waiting for the first tick's last frame")
			return PRListSnapshot{}
		}
	}
}

func prListProject(t *testing.T, snapshot PRListSnapshot, projectID string) ProjectPRList {
	t.Helper()
	for _, project := range snapshot.Projects {
		if project.ProjectID == projectID {
			return project
		}
	}
	t.Fatalf("snapshot has no project %s: %+v", projectID, snapshot.Projects)
	return ProjectPRList{}
}

func subscribePRList(t *testing.T, app *App) PRListSubscriptionResult {
	t.Helper()
	sub, err := app.SubscribePRList(connCtx(t))
	if err != nil {
		t.Fatalf("SubscribePRList: %v", err)
	}
	t.Cleanup(func() {
		if err := app.UnsubscribePRList(context.Background(), sub.ID); err != nil {
			t.Errorf("UnsubscribePRList: %v", err)
		}
	})
	return sub
}

// prListSnapshotNow is the list pump's last frame, as a joining
// subscriber is handed it.
func prListSnapshotNow(t *testing.T, app *App) PRListSnapshot {
	t.Helper()
	return subscribePRList(t, app).Snapshot
}

// storePRList writes a repository's read into the store as a tick would,
// readAt ago.
func storePRList(t *testing.T, app *App, projectID string, repo gitops.RepoReference, rows []gitops.PRListRow, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago)
	encoded, err := json.Marshal(forgeapp.PRListRead(projectID, "stored", repo, rows, nil, at, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.store.PutPRListProject(store.PRListProject{RepoKey: repo.Key(), ProjectJSON: encoded, ReadAt: at.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
}

// storedPRLists reads every stored list, by repository key.
func storedPRLists(t *testing.T, app *App) map[string]ProjectPRList {
	t.Helper()
	records, err := app.store.ListPRListProjects()
	if err != nil {
		t.Fatal(err)
	}
	lists := make(map[string]ProjectPRList, len(records))
	for key, record := range records {
		var list ProjectPRList
		if err := json.Unmarshal(record.ProjectJSON, &list); err != nil {
			t.Fatalf("stored list of %s: %v", key, err)
		}
		lists[key] = list
	}
	return lists
}

// prReadRetryArmed subscribes a live pump for pr and returns a check of
// whether a failed PR read armed its forced emit (Service.NotePRReadFailed):
// the check has the pump poll now, and an armed pump emits that poll's
// unchanged snapshot. The poll disarms it, as the pump's own poll does.
func prReadRetryArmed(t *testing.T, app *App, pr gitops.PRReference) func() bool {
	t.Helper()
	closeForgeOnCleanup(t, app)
	stubPRCIFetch(app)
	setForgeInterval(app, time.Hour)
	stubPRSnapshot(app, "head-a")
	events := capturePRUpdates(t, app)
	sub, err := app.SubscribePRUpdates(connCtx(t), pr)
	if err != nil {
		t.Fatalf("SubscribePRUpdates: %v", err)
	}
	t.Cleanup(func() { _ = app.UnsubscribePRUpdates(context.Background(), sub.ID) })
	return func() bool {
		// The pump emits before it answers the refresh.
		app.forgeService().RefreshPRSnapshot(context.Background(), pr)
		select {
		case <-events:
			return true
		default:
			return false
		}
	}
}

func fails(err error) func() error { return func() error { return err } }
