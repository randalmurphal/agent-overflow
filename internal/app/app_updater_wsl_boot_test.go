package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/selfupdate"
	"agent-overflow/internal/wsldistro"
)

func newBootUpdaterTestApp(currentVersion string) *App {
	return &App{updater: appupdate.New(currentVersion, appupdate.Deps{})}
}

// A dev build, a launch without the launcher-injected AppData path, and a
// launch without a marker directory each leave WSL self-update unconfigured.
func TestInitWSLUpdaterSkipsWithoutItsInputs(t *testing.T) {
	appData, markerDir := t.TempDir(), t.TempDir()
	for name, test := range map[string]struct{ version, appData, markerDir string }{
		"dev build":       {"dev", appData, markerDir},
		"no launcher env": {"0.0.10", "", markerDir},
		"no marker dir":   {"0.0.10", appData, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(wsldistro.AppDataEnv, test.appData)
			a := newBootUpdaterTestApp(test.version)
			initWSLUpdaterIn(a, test.version, test.markerDir, appupdate.LauncherFailure{})

			availability, err := a.CheckForUpdate()
			if err != nil {
				t.Fatalf("CheckForUpdate: %v", err)
			}
			if availability.Supported {
				t.Fatal("WSL self-update configured")
			}
		})
	}
}

func TestInitWSLUpdaterConfiguresService(t *testing.T) {
	t.Setenv(wsldistro.AppDataEnv, t.TempDir())
	a := newBootUpdaterTestApp("0.0.10")
	initWSLUpdaterIn(a, "0.0.10", t.TempDir(), appupdate.LauncherFailure{})

	// A build without remote access updates only from the GitLab project its
	// release links in, and stays unconfigured without one. Run with
	// -ldflags=-X=agent-overflow/internal/appupdate.gitlabProject=HOST/GROUP/PROJECT
	// to check the shipped configuration.
	want := ErrUpdateNotReady
	if !buildvariant.RemoteAccess && !appupdate.ReleaseProjectLinked() {
		want = appupdate.ErrUpdatesUnsupported
	}
	if err := a.RestartToUpdate(); !errors.Is(err, want) {
		t.Fatalf("RestartToUpdate error = %v, want %v", err, want)
	}
}

// The GitLab release feed reads through the App's forge API transport,
// resolved per call: before Start there is none, and once the Core has one
// the request goes to the feed's host with the transport's token, bounded
// by the caller's deadline rather than the transport's read timeout.
func TestGitLabReleaseClientUsesTheAppsForgeAPI(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen []*http.Request
	delay := make(chan time.Duration, 1)
	fake := newForgeFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Clone(context.Background()))
		mu.Unlock()
		select {
		case d := <-delay:
			// The answer must outlast the transport's real-clock read
			// timeout, which no barrier can stand in for.
			time.Sleep(d)
		default:
		}
		_, _ = w.Write([]byte(`[{"tag_name":"v1"}]`))
	}))
	a := &App{}
	client := a.gitlabReleaseClient("gitlab.example.com")
	var out bytes.Buffer
	if err := client.Stream(t.Context(), "projects/grp%2Fapp/releases", &out, 1<<20); !errors.Is(err, gitops.ErrNoForgeAPI) {
		t.Fatalf("Stream before Start = %v, want ErrNoForgeAPI", err)
	}

	svc, err := forgeapi.New(forgeapi.Options{Version: "test", ReadTimeout: 250 * time.Millisecond,
		Isolated: &forgeapi.Isolated{BaseURL: fake.URL, Token: "fake-token"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	a.git = gitops.NewCore(gitops.WithForgeAPI(svc))
	if err := client.Stream(t.Context(), "projects/grp%2Fapp/releases", &out, 1<<20); err != nil || out.String() != `[{"tag_name":"v1"}]` {
		t.Fatalf("Stream = %q, %v", out.String(), err)
	}
	mu.Lock()
	got := seen[0]
	mu.Unlock()
	if got.URL.EscapedPath() != "/gitlab/api/v4/projects/grp%2Fapp/releases" || got.Host != "gitlab.example.com" ||
		got.Header.Get("Private-Token") != "fake-token" || got.Header.Get("Accept") != "*/*" {
		t.Fatalf("request = %s %s host %q accept %q", got.Method, got.URL.EscapedPath(), got.Host, got.Header.Get("Accept"))
	}

	// A call that outlasts the read timeout completes inside the caller's
	// deadline, and fails without one.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	delay <- 750 * time.Millisecond
	out.Reset()
	if err := client.Stream(ctx, "projects/grp%2Fapp/releases", &out, 1<<20); err != nil {
		t.Fatalf("Stream under a 10s deadline = %v", err)
	}
	delay <- 750 * time.Millisecond
	if err := client.Stream(t.Context(), "projects/grp%2Fapp/releases", io.Discard, 1<<20); err == nil {
		t.Fatal("Stream without a deadline outlasted the read timeout")
	}
}

// The WSL backend reports an update it handed the launcher on the first
// boot after it, once. The launcher passes a settled failure on every
// launch, so a later boot is handed the same failure; that boot finds no
// install marker and announces nothing, on the channel or as a
// notification. A commit the launcher names is reported as one.
func TestAWSLFailureIsAnnouncedOnTheFirstBootOnly(t *testing.T) {
	if !buildvariant.RemoteAccess && !appupdate.ReleaseProjectLinked() {
		t.Skip("a build without remote access configures no WSL updater without a release project")
	}
	t.Setenv(wsldistro.AppDataEnv, t.TempDir())
	markerDir := t.TempDir()
	if err := selfupdate.SaveMarker(markerDir, selfupdate.Marker{
		ExpectedVersion: "2.0.0", PriorVersion: "1.0.0", StagedAt: time.Now(),
	}); err != nil {
		t.Fatalf("SaveMarker: %v", err)
	}
	failure := appupdate.LauncherFailure{To: "2.0.0", Reason: "the new version reported no progress"}
	boot := func() (outcomes []ServiceUpdateOutcome, sends []notify.Send) {
		t.Helper()
		app, recorder, phone := updateNoticeApp(t)
		app.version = "1.0.0"
		app.updater = appupdate.New("1.0.0", appupdate.Deps{})
		var mu sync.Mutex
		app.setTestEmitHook(func(name string, data any) {
			if outcome, ok := data.(ServiceUpdateOutcome); ok && eventchan.Channel(name) == eventchan.ServiceUpdateOutcome {
				mu.Lock()
				outcomes = append(outcomes, outcome)
				mu.Unlock()
			}
		})
		initWSLUpdaterIn(app, "1.0.0", markerDir, failure)
		RecordWSLBootUpdateOutcome(app, "", failure)
		NotifyBootUpdateOutcome(app)
		sends, pushes := updateNotices(app, recorder, phone)
		if len(pushes) != len(sends) {
			t.Fatalf("%d screens but %d phones were told", len(sends), len(pushes))
		}
		mu.Lock()
		defer mu.Unlock()
		return outcomes, sends
	}

	outcomes, sends := boot()
	if len(outcomes) != 1 || outcomes[0].Outcome != "failed" || outcomes[0].Target != "2.0.0" ||
		outcomes[0].Reason != failure.Reason || outcomes[0].UpdateID == "" {
		t.Fatalf("the first boot announced %+v, want the failure of 2.0.0 with its reason", outcomes)
	}
	if len(sends) != 1 || !strings.HasPrefix(sends[0].ID, "service-update:") {
		t.Fatalf("the first boot notified %+v, want the outcome once", sends)
	}

	outcomes, sends = boot()
	if len(outcomes) != 0 || len(sends) != 0 {
		t.Fatalf("a later boot handed the same failure announced %+v and notified %+v", outcomes, sends)
	}

	app := &App{version: "2.0.0"}
	RecordWSLBootUpdateOutcome(app, "2.0.0", appupdate.LauncherFailure{})
	if status, _ := app.GetServiceUpdateStatus(); status.LastOutcome == nil || status.LastOutcome.Outcome != "committed" {
		t.Fatalf("a commit the launcher named recorded %+v", status.LastOutcome)
	}
}
