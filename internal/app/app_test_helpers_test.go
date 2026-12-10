package app

import (
	"agent-overflow/internal/provider"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/coder/websocket"
)

// waitOutOtherParties gives app the test's budget (testutil.WaitBudget)
// for each limit after which it stops waiting for another goroutine,
// process or computer, in place of its product value: those parties run in
// this test process, where a crowded machine can hold one past that value.
// An App a fixture builds waits that long; a test of a limit sets the limit
// itself after it builds the fixture.
func waitOutOtherParties(t *testing.T, app *App) {
	t.Helper()
	budget := testutil.WaitBudget(t)
	app.threadAgentPeerListOverride = budget
	app.ownerOpReachOverride = budget
	app.providerEvents.drainStall = budget
}

// stopSessionChecked stops threadID's session and fails t with the stop's
// error. A test stops a session through it, in a cleanup or inline, so a
// stop that fails or waits out a provider timeout (a fake app-server that
// never answers thread/unsubscribe) fails the test that caused it.
func stopSessionChecked(t testing.TB, a *App, threadID string) {
	t.Helper()
	if err := a.StopSession(threadID); err != nil {
		t.Errorf("StopSession(%s): %v", threadID, err)
	}
}

// closeSessionChecked is stopSessionChecked for a provider session the test
// opened itself.
func closeSessionChecked(t testing.TB, sess interface{ Close() error }) {
	t.Helper()
	closeChecked(t, "provider session", sess)
}

// closeChecked closes c and fails t with the close's error, naming c as
// what. A test defers it for a resource it opened, so a close that fails
// is reported rather than dropped.
func closeChecked(t testing.TB, what string, c interface{ Close() error }) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("close %s: %v", what, err)
	}
}

// closeWebSocketNow is closeChecked for a test's socket. CloseNow reports
// net.ErrClosed for a socket that already closed, which a test that saw
// its peer go away expects.
func closeWebSocketNow(t testing.TB, conn *websocket.Conn) {
	t.Helper()
	if err := conn.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Errorf("close websocket: %v", err)
	}
}

// defaultTestProjectID is the stable project id that test-only helpers
// seed into every test store so inline `store.Thread{}` literals satisfy
// the v13 project_id FK without each test having to call CreateProject.
const defaultTestProjectID = "default-test-project"

// ensureDefaultTestProject inserts the default test project if it's not
// already present. Idempotent so helpers that call it multiple times
// within the same test don't trip the UNIQUE constraint.
func ensureDefaultTestProject(t *testing.T, a *App) {
	t.Helper()
	if a.store == nil {
		return
	}
	if _, err := a.store.GetProject(defaultTestProjectID); err == nil {
		return
	}
	now := time.Now().UnixMilli()
	if _, err := a.store.CreateProject(store.Project{
		ID:        defaultTestProjectID,
		Path:      "/tmp/workspace",
		Name:      "Default Test Project",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("ensureDefaultTestProject: %v", err)
	}
}

// testWorkspaceRef registers workspacePath as a project and returns the ref
// that addresses its root — the fixture every workspace-keyed git binding
// needs now that none of them read a thread row.
func testWorkspaceRef(t *testing.T, a *App, workspacePath string) WorkspaceRef {
	t.Helper()
	project, err := a.ensureProjectForWorkspace(workspacePath)
	if err != nil {
		t.Fatalf("ensureProjectForWorkspace(%s): %v", workspacePath, err)
	}
	return WorkspaceRef{ProjectID: project.ID}
}

// createTestThread is a test-only convenience that preserves the four
// positional args tests used to pass to CreateThread (provider, workspace,
// model, mode) by wrapping the v13 CreateThreadOptions struct. It auto-
// creates a project row for the workspace path when one doesn't yet
// exist — every v13+ thread requires a project_id FK, and threading that
// through every test call-site by hand is noise.
//
// Returns the Thread and any error from the binding. The test should
// pass through errors verbatim (`_, err := createTestThread(...)`) so
// failure modes are the same as calling a.CreateThread directly.
func createTestThread(t *testing.T, a *App, providerName, workspacePath, model, mode string) (store.Thread, error) {
	t.Helper()
	project, err := a.ensureProjectForWorkspace(workspacePath)
	if err != nil {
		return store.Thread{}, err
	}
	return a.CreateThread(t.Context(), CreateThreadOptions{
		ProjectID: project.ID,
		Provider:  providerName,
		Model:     model,
		Mode:      strings.TrimSpace(mode),
	})
}

// projectPathForThread returns the project.Path associated with a
// thread's ProjectID. Tests that used to read the now-removed
// thread.ProjectPath field call this to get the equivalent value.
// Fails the test on lookup error so callers can treat the return as a
// plain string.
func projectPathForThread(t *testing.T, a *App, thread store.Thread) string {
	t.Helper()
	if thread.ProjectID == "" {
		return ""
	}
	p, err := a.store.GetProject(thread.ProjectID)
	if err != nil {
		t.Fatalf("projectPathForThread %s: %v", thread.ID, err)
	}
	return p.Path
}

// waitForThreadLockRefs proves a concurrent caller is parked on a keyed thread
// action lock without depending on scheduler sleeps.
func waitForThreadLockRefs(t *testing.T, locks interface{ Refs(string) int }, threadID string, want int) {
	t.Helper()
	waitfor.Until(t, fmt.Sprintf("%d lock refs on %s", want, threadID), func() bool {
		return locks.Refs(threadID) == want
	})
}

// goroutineParked reports whether some goroutine is in state (as a stack
// dump's header names it, such as "[select" or "[IO wait") with every one
// of frames in its stack.
func goroutineParked(state string, frames ...string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if !strings.Contains(header, state) {
			continue
		}
		matched := true
		for _, frame := range frames {
			if !strings.Contains(g, frame) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// mockScript returns the script a mockexec.Write mock runs. The mock's own
// path is a link to the shared wrapper; mockexec keeps the script beside it.
func mockScript(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path + ".payload")
	if err != nil {
		t.Fatalf("read mock script %s: %v", path, err)
	}
	return string(data)
}

// migratedDatabaseAt places a database migrated by this build at path, as a
// previous boot leaves it, without replaying the migration chain. A test of
// the migration chain itself starts from an empty data directory instead.
func migratedDatabaseAt(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(storetest.ClonePath(t), path); err != nil {
		t.Fatal(err)
	}
}

// NewApp is NewAppWithVersion for tests: an unstamped "dev" App.
func NewApp() *App { return NewAppWithVersion("dev") }

// waitMarkThreadReads blocks until every read-state stamp already
// registered has landed, WITHOUT refusing later ones. It is the
// observation point for tests that need the durable row.
func (a *App) waitMarkThreadReads() {
	a.markThreadRead.wg.Wait()
}

func (a *App) claudeProbeModelKey() provider.ProbeCacheKey {
	return a.providerDiscoveryService().ClaudeProbeKey()
}
