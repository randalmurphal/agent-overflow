package forgeapp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/cilog"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/harness/forgefake"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/transport"
)

// ErrShuttingDown is the fixture's Deps.ShutdownError.
var ErrShuttingDown = errors.New("app: shutting down")

// testPR is the reference every pump test polls; prUpdateKey(testPR) is the
// wire key its events carry.
var testPR = gitops.PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo", Number: 9}

// testApp is a Service over the dependencies an application gives it,
// each one a field a test sets: the lifetime (appCtx, background when
// nil), the shutdown flag, the data directory, the PR list's store, the
// forge client (git; an isolated Core that resolves no forge CLI when
// nil), the forge projects and the frames emitted, by channel name.
type testApp struct {
	*Service
	appCtx       context.Context
	shuttingDown atomic.Bool
	configDir    string
	store        *store.Store
	git          *gitops.Core
	gitOnce      sync.Once
	isolatedGit  *gitops.Core
	projects     func(ctx context.Context) ([]ForgeProject, error)
	rowTickets   func(repoKey, projectID string, rows []gitops.PRListRow) [][]store.KeyedTicket
	emitHook     atomic.Pointer[func(name string, data any)]
}

func newTestApp() *testApp {
	app := &testApp{}
	app.Service = New(Deps{
		Context: func() context.Context {
			if app.appCtx != nil {
				return app.appCtx
			}
			return context.Background()
		},
		Git: func() *gitops.Core {
			if app.git != nil {
				return app.git
			}
			app.gitOnce.Do(func() { app.isolatedGit = gitops.NewCore(gitops.WithIsolatedForgeCLIs("", nil)) })
			return app.isolatedGit
		},
		Store: func() PRListStore { return app.store },
		Projects: func(ctx context.Context) ([]ForgeProject, error) {
			if app.projects == nil {
				return nil, nil
			}
			return app.projects(ctx)
		},
		RowTickets: func(repoKey, projectID string, rows []gitops.PRListRow) [][]store.KeyedTicket {
			if app.rowTickets == nil {
				return nil
			}
			return app.rowTickets(repoKey, projectID, rows)
		},
		Emit:         app.emit,
		ShuttingDown: app.shuttingDown.Load,
		CILogDir: func() string {
			if app.configDir == "" {
				return ""
			}
			return filepath.Join(app.configDir, "ci-logs")
		},
		ShutdownError: ErrShuttingDown,
	})
	return app
}

// newTestAppWithStore is a testApp over a scratch clone of the migrated
// store.
func newTestAppWithStore(t *testing.T) *testApp {
	t.Helper()
	app := newTestApp()
	app.store = storetest.Clone(t)
	return app
}

// emit hands a frame to the test's hook under its channel's name.
func (a *testApp) emit(evt Event) {
	p := a.emitHook.Load()
	if p == nil {
		return
	}
	var name eventchan.Channel
	switch evt.(type) {
	case PRUpdatedEvent:
		name = eventchan.PRUpdated
	case PRCIUpdatedEvent:
		name = eventchan.PRCIUpdated
	case PRCILogEvent:
		name = eventchan.PRCILog
	case PipelineUpdatedEvent:
		name = eventchan.PipelineUpdated
	case PRListSnapshot:
		name = eventchan.PullsUpdated
	}
	(*p)(string(name), evt)
}

func (a *testApp) setTestEmitHook(fn func(name string, data any)) {
	if fn == nil {
		a.emitHook.Store(nil)
		return
	}
	a.emitHook.Store(&fn)
}

func (a *testApp) loadTestEmitHook() func(name string, data any) {
	if p := a.emitHook.Load(); p != nil {
		return *p
	}
	return nil
}

// newTestConnection opens a client connection for a test: the context a
// call over it carries and its state. Its cleanups run when the test
// ends, as a closed socket's do.
func newTestConnection(t testing.TB, principal transport.ConnPrincipal) (context.Context, *transport.ConnState) {
	t.Helper()
	ctx, state := transport.WithConnState(context.Background(), principal)
	t.Cleanup(state.RunCleanups)
	return ctx, state
}

// testConnections holds the connection each test's calls arrive on when it
// does not name one.
var testConnections sync.Map // testing.TB -> context.Context

// connCtx is the context of the one connection a test's calls arrive on
// when the test does not name one.
func connCtx(t testing.TB) context.Context {
	t.Helper()
	if ctx, ok := testConnections.Load(t); ok {
		return ctx.(context.Context)
	}
	ctx, _ := newTestConnection(t, transport.ConnPrincipal{})
	if prior, loaded := testConnections.LoadOrStore(t, ctx); loaded {
		return prior.(context.Context)
	}
	t.Cleanup(func() { testConnections.Delete(t) })
	return ctx
}

// testConnection is ctx's connection, for a test that calls below the
// subscribe.
func testConnection(t testing.TB, ctx context.Context) *transport.ConnState {
	t.Helper()
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// newForgeFake serves handler as a fake forge until the test ends. A
// request not from the forge client is answered 404.
func newForgeFake(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.UserAgent(), "agent-overflow/") {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(fake.Close)
	return fake
}

// forgeToken is the token the fake forge expects.
const forgeToken = "forgeapp-test-token"

// useForgefake points app's forge client at engine.
func useForgefake(t *testing.T, app *testApp, engine http.Handler, opts ...gitops.CoreOption) {
	t.Helper()
	srv := newForgeFake(t, engine)
	svc, err := forgeapi.New(forgeapi.Options{Version: "test", Isolated: &forgeapi.Isolated{BaseURL: srv.URL, Token: forgeToken}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	app.git = gitops.NewCore(append([]gitops.CoreOption{gitops.WithForgeAPI(svc)}, opts...)...)
}

// expectForgeCallsHandled fails the test on any request the fake did not
// implement, as the e2e specs' expectEveryForgeCallHandled does.
func expectForgeCallsHandled(t *testing.T, engine *forgefake.Engine) {
	t.Helper()
	for _, inv := range engine.Invocations(0).Invocations {
		if inv.Unhandled {
			t.Errorf("unhandled forge call %s %s: %s", inv.Method, inv.Path, inv.Detail)
		}
	}
}

// githubPRRunReposArtifacts gives run 500 of acme/runs an artifact.
func githubPRRunReposArtifacts(t *testing.T, engine *forgefake.Engine) {
	t.Helper()
	repos := githubPRRunRepos()
	repos[0].Pulls[0].CI.Artifacts = []forgefake.Artifact{{ID: 81, Name: "coverage", Text: "PK"}}
	if _, err := engine.Seed(forgefake.Fixture{Repos: repos}); err != nil {
		t.Fatal(err)
	}
}

var testGitLabPR = gitops.PRReference{Forge: "gitlab", Host: "gitlab.com", Namespace: "group", Repo: "widget", Number: 12}

// maxCILogLinesPerRead is the most lines one GetPRCILogLines reads.
const maxCILogLinesPerRead = 2000

// GetPRCILogLines reads lines of a job's cached log as the application's
// bound read does: a log the cache does not hold is ErrCILogNotDownloaded.
func (a *testApp) GetPRCILogLines(repo gitops.RepoReference, jobID string, fromLine, count int) (cilog.Lines, error) {
	store, err := a.CILogs()
	if err != nil {
		return cilog.Lines{}, err
	}
	lines, err := store.Lines(CILogKey(repo, jobID), fromLine, count, 1<<20, 64<<10)
	if errors.Is(err, cilog.ErrNoLog) {
		return cilog.Lines{}, ErrCILogNotDownloaded
	}
	return lines, err
}

// SubscribePRUpdates subscribes over ctx's connection, as the bound
// method does.
func (a *testApp) SubscribePRUpdates(ctx context.Context, pr gitops.PRReference) (PRUpdateSubscriptionResult, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return PRUpdateSubscriptionResult{}, err
	}
	return a.Service.SubscribePRUpdates(ctx, conn, pr)
}

// SubscribePipeline subscribes over ctx's connection, as the bound method
// does.
func (a *testApp) SubscribePipeline(ctx context.Context, repo gitops.RepoReference, id string) (PipelineSubscriptionResult, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return PipelineSubscriptionResult{}, err
	}
	return a.Service.SubscribePipeline(ctx, conn, repo, id)
}

// SubscribePRList subscribes over ctx's connection, as the bound method
// does.
func (a *testApp) SubscribePRList(ctx context.Context) (PRListSubscriptionResult, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return PRListSubscriptionResult{}, err
	}
	return a.Service.SubscribePRList(ctx, conn)
}
