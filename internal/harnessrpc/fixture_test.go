package harnessrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/keybindings"
	"agent-overflow/internal/notify"
	replaylog "agent-overflow/internal/observability/replay"
	"agent-overflow/internal/provider/claude/claudefake"
	"agent-overflow/internal/providerupdate/updatefake"
	"agent-overflow/internal/remotejobs"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil/providerpath"
	"agent-overflow/internal/transport"

	"github.com/google/uuid"
)

func TestMain(m *testing.M) { os.Exit(providerpath.Guard(func() int { return storetest.Run(m) })) }

type testHost struct {
	forgeCachesReset    int
	usageReset          int
	loginsCancelled     int
	fetchPasses         int
	gitFetchesForgotten int
	store               *store.Store
	replay              *replaylog.Manager
	emit                func(eventchan.Channel, any)
	eventBus            *transport.EventBus
	origin              string
	published           *store.Identity
	sent                []string
	browserScroll       func(string, string, float64, float64) error
	browserScreenshot   func(string, string) ([]byte, error)
	pushSent            []PushMessage
	updateWorkReason    string
	requestWaits        map[string]bool
	threadWork          map[string]ThreadWork
	claudeUsage         *claudefake.Usage
	usageReadings       int
	usageReadErr        error
	usageReadDeadline   time.Time
	usageReadBounded    bool
	updateFeed          *updatefake.Feed
	updateRechecks      int
	onUpdateRecheck     func()
	droppedRetained     int
	droppedImages       int
	// seededAttachments are the images ImportSeedAttachment stored, in order.
	seededAttachments []store.Attachment
	// remoteJobs, when set, is the destination runner ResetRemoteJobs resets.
	remoteJobs     *remotejobs.Manager
	broadcastRows  []string
	highlightCache HighlightCacheStats
	// stopped is every StopSession call, in order. liveAfterStop is what
	// each AwaitSessionEndWork returns in turn: the sessions the stops'
	// work started. Exhausted, it reports none.
	stopped         []string
	liveAfterStop   [][]string
	mergedPRPauses  int
	mergedPRResumes int
	mergedPRPolled  time.Time
	onPause         func()
	onResume        func()
	// trackerResets counts ResetTrackerConnections.
	trackerResets    int
	forgeHosts       map[string]string
	onAddForgeHosts  func(map[string]string)
	onSetForgeHosts  func(map[string]string)
	cloneOrigins     map[string]string
	startWorkflowRun func(projectID, workflow, goal string, seeds json.RawMessage, stepMode bool) (store.WorkItem, error)
	onSubscribe      func(*transport.Subscriber)
}

func newHarnessTestHost(t *testing.T) (*Harness, *testHost) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "agent-overflow")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	host := &testHost{store: storetest.Clone(t)}
	host.replay = replaylog.NewManager(replaylog.ManagerConfig{
		RootDir: filepath.Join(dataDir, "replay"),
		Enabled: true,
	})
	t.Cleanup(func() { host.replay.SetEnabled(false) })
	return New(Config{
		Host:     host,
		Version:  "test-version",
		DataRoot: root,
		DataDir:  dataDir,
	}), host
}

func TestHarnessResolvesStoreAfterConstruction(t *testing.T) {
	host := &testHost{}
	receiver := New(Config{Host: host})
	if _, err := receiver.HarnessListThreadRows(); err == nil {
		t.Fatal("HarnessListThreadRows succeeded before App-style store initialization")
	}
	host.store = storetest.Clone(t)
	rows, err := receiver.HarnessListThreadRows()
	if err != nil || len(rows) != 0 {
		t.Fatalf("HarnessListThreadRows after store initialization = %+v, %v", rows, err)
	}
}

func (h *testHost) Store() *store.Store            { return h.store }
func (h *testHost) ReplayLog() *replaylog.Manager  { return h.replay }
func (h *testHost) Shutdown(context.Context) error { return nil }
func (h *testHost) ExpectedOrigin() string         { return h.origin }
func (h *testHost) ConnectedClients() (int, bool) {
	if h.eventBus == nil {
		return 0, false
	}
	return h.eventBus.SubscriberCount(), true
}
func (h *testHost) ListVisibleThreads() ([]store.Thread, error) {
	return h.store.ListThreads()
}
func (h *testHost) Emit(evt eventchan.Event) {
	if h.emit != nil {
		h.emit(evt.Name(), evt.Data())
	}
}
func (h *testHost) EmitRaw(channel eventchan.Channel, data any) {
	if h.emit != nil {
		h.emit(channel, data)
	}
}
func (h *testHost) Notify(string, string, notify.Target) error { return nil }

// The fixture never installs a push recorder, which is what a boot with no
// push configured looks like.
func (h *testHost) PushSent() []PushMessage { return h.pushSent }
func (h *testHost) ForgetPushSent()         { h.pushSent = nil }
func (h *testHost) UpdateWorkReason() (string, error) {
	return h.updateWorkReason, nil
}
func (h *testHost) StallProviderEvents(string) error         { return nil }
func (h *testHost) ReleaseProviderEvents(string) error       { return nil }
func (h *testHost) PendingProviderEvents(string) int         { return 0 }
func (h *testHost) HighlightCacheStats() HighlightCacheStats { return h.highlightCache }

func (h *testHost) RequestWaits(tokens []string) map[string]bool {
	out := make(map[string]bool, len(tokens))
	for _, token := range tokens {
		out[token] = h.requestWaits[token]
	}
	return out
}
func (h *testHost) ThreadWork(threadID string) ThreadWork { return h.threadWork[threadID] }
func (h *testHost) ClaudeUsageFake() *claudefake.Usage    { return h.claudeUsage }
func (h *testHost) ProviderUpdateFeed() *updatefake.Feed  { return h.updateFeed }
func (h *testHost) ReadClaudeUsage(ctx context.Context) error {
	h.usageReadings++
	h.usageReadDeadline, h.usageReadBounded = ctx.Deadline()
	return h.usageReadErr
}
func (h *testHost) RecheckProviderUpdates() {
	h.updateRechecks++
	if h.onUpdateRecheck != nil {
		h.onUpdateRecheck()
	}
}
func (h *testHost) BrowserPressKey(string, string, keybindings.Accelerator) error {
	return errors.New("no browser engine in the fixture")
}
func (h *testHost) BrowserScroll(threadID, pageID string, x, y float64) error {
	if h.browserScroll == nil {
		return errors.New("no browser engine in the fixture")
	}
	return h.browserScroll(threadID, pageID, x, y)
}
func (h *testHost) BrowserScreenshot(threadID, pageID string) ([]byte, error) {
	if h.browserScreenshot == nil {
		return nil, errors.New("no browser engine in the fixture")
	}
	return h.browserScreenshot(threadID, pageID)
}
func (h *testHost) CreateProject(path string) (store.Project, error) {
	now := time.Now().UnixMilli()
	project := store.Project{ID: uuid.NewString(), Path: path, Name: filepath.Base(path), CreatedAt: now, UpdatedAt: now}
	return h.store.CreateProject(project)
}
func (h *testHost) CreateThread(options ThreadOptions) (store.Thread, error) {
	now := time.Now().UnixMilli()
	thread := store.Thread{
		ID: uuid.NewString(), ProjectID: options.ProjectID, Title: options.Title,
		Provider: options.Provider, Model: options.Model, Mode: options.Mode,
		RuntimeMode: options.RuntimeMode, CreatedAt: now, UpdatedAt: now,
	}
	project, err := h.store.GetProject(options.ProjectID)
	if err != nil {
		return store.Thread{}, err
	}
	thread.WorkspacePath = project.Path
	return thread, h.store.CreateThread(thread)
}
func (h *testHost) ArchiveThread(threadID string) error {
	_, _, err := h.store.ArchiveThread(threadID)
	return err
}
func (h *testHost) MakeAssistant(threadID string) (store.StandingAgent, error) {
	agent := store.StandingAgent{ID: threadID, ThreadID: threadID, Home: "/agents/" + threadID, CreatedAt: 1}
	if err := h.store.PlaceThreadInHome(threadID, agent.Home); err != nil {
		return store.StandingAgent{}, err
	}
	return agent, h.store.CreateStandingAgent(agent)
}
func (h *testHost) BroadcastThreadRow(threadID string) {
	h.broadcastRows = append(h.broadcastRows, threadID)
}
func (h *testHost) ImportSeedAttachment(threadID, filename string, data []byte, createdAt int64) (store.Attachment, error) {
	if !bytes.HasPrefix(data, []byte("\x89PNG")) {
		return store.Attachment{}, errors.New("attachment: payload is not an image a browser displays")
	}
	stored := store.Attachment{
		ID: uuid.NewString(), ThreadID: threadID, Filename: filename, MimeType: "image/png",
		Size: int64(len(data)), CreatedAt: createdAt, Kind: "image",
	}
	h.seededAttachments = append(h.seededAttachments, stored)
	return stored, nil
}
func (h *testHost) StartSession(string) error { return nil }
func (h *testHost) StopSession(threadID string) error {
	h.stopped = append(h.stopped, threadID)
	return nil
}
func (h *testHost) ListItems(string, bool) ([]store.Item, error) { return nil, nil }
func (h *testHost) AwaitSessionEndWork() []string {
	if len(h.liveAfterStop) == 0 {
		return nil
	}
	live := h.liveAfterStop[0]
	h.liveAfterStop = h.liveAfterStop[1:]
	return live
}
func (h *testHost) DeleteProject(projectID string) error  { return h.store.DeleteProject(projectID) }
func (h *testHost) DeleteThread(threadID string) error    { return h.store.DeleteThread(threadID) }
func (h *testHost) RecoverCrashedTurns() error            { return nil }
func (h *testHost) RecoverOrphanedBackgroundTasks() error { return nil }
func (h *testHost) ClearUIState() error {
	if h.store == nil {
		return nil
	}
	return h.store.ClearUIState()
}
func (h *testHost) ResetSessionImporter() {}
func (h *testHost) DropReviewDiffImages() { h.droppedImages++ }
func (h *testHost) ResetRemoteJobs() error {
	if h.remoteJobs == nil {
		return nil
	}
	return h.remoteJobs.Reset(time.Second)
}

func (h *testHost) ResetForgeCaches() { h.forgeCachesReset++ }
func (h *testHost) AddForgeHosts(hosts map[string]string) {
	if h.forgeHosts == nil {
		h.forgeHosts = map[string]string{}
	}
	for k, v := range hosts {
		h.forgeHosts[k] = v
	}
	if h.onAddForgeHosts != nil {
		h.onAddForgeHosts(hosts)
	}
}
func (h *testHost) SetForgeHosts(hosts map[string]string) {
	if len(hosts) == 0 {
		h.forgeHosts = nil
	} else {
		h.forgeHosts = make(map[string]string, len(hosts))
		for k, v := range hosts {
			h.forgeHosts[k] = v
		}
	}
	if h.onSetForgeHosts != nil {
		h.onSetForgeHosts(hosts)
	}
}
func (h *testHost) AddForgeCloneOrigin(project, dir string) {
	if h.cloneOrigins == nil {
		h.cloneOrigins = map[string]string{}
	}
	h.cloneOrigins[project] = dir
}
func (h *testHost) ResetProviderUsage()             { h.usageReset++ }
func (h *testHost) ResetProviderConnections() error { return nil }

func (h *testHost) ResetTrackerConnections() error {
	h.trackerResets++
	return nil
}
func (h *testHost) CancelProviderLogins() { h.loginsCancelled++ }

func (h *testHost) RunBackgroundFetchPass(context.Context) { h.fetchPasses++ }

func (h *testHost) ForgetGitFetches() { h.gitFetchesForgotten++ }

// PauseMergedPRCleanup counts pauses and resumes and, through onPause and
// onResume, lets a test see what the reset had done by then.
func (h *testHost) PauseMergedPRCleanup() func() {
	h.mergedPRPauses++
	if h.onPause != nil {
		h.onPause()
	}
	return func() {
		h.mergedPRResumes++
		if h.onResume != nil {
			h.onResume()
		}
	}
}
func (h *testHost) MergedPRPolled() time.Time    { return h.mergedPRPolled }
func (h *testHost) DropRetainedEvents()          { h.droppedRetained++ }
func (h *testHost) HasWorkflowEngine() bool      { return false }
func (h *testHost) RequireWorkflowEngine() error { return fmt.Errorf("workflow engine unavailable") }
func (h *testHost) ResolveProjectWorkflow(string, string) error {
	return fmt.Errorf("workflow engine unavailable")
}
func (h *testHost) StartWorkflowRun(projectID, workflow, goal string, seeds json.RawMessage, stepMode bool) (store.WorkItem, error) {
	if h.startWorkflowRun != nil {
		return h.startWorkflowRun(projectID, workflow, goal, seeds, stepMode)
	}
	return store.WorkItem{}, fmt.Errorf("workflow engine unavailable")
}
func (h *testHost) SubscribeEvents() (*transport.Subscriber, error) {
	if h.eventBus != nil {
		sub := h.eventBus.Subscribe()
		if h.onSubscribe != nil {
			h.onSubscribe(sub)
		}
		return sub, nil
	}
	return nil, fmt.Errorf("event bus unavailable")
}
func (h *testHost) HoldWorkflowStarts() error                        { return nil }
func (h *testHost) ReleaseWorkflowStarts() error                     { return nil }
func (h *testHost) CancelWorkflowItem(context.Context, string) error { return nil }
func (h *testHost) SyncWorkflowEngine() error                        { return nil }
func (h *testHost) PublishStoreIdentity(identity store.Identity)     { h.published = &identity }
func (h *testHost) Send(_ context.Context, threadID, text string, _ bool) (HarnessSendResult, error) {
	h.sent = append(h.sent, threadID+":"+text)
	return HarnessSendResult{}, nil
}

func seedHarnessThread(t *testing.T, database *store.Store, threadID string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if _, err := database.CreateProject(store.Project{
		ID: "proj-" + threadID, Path: filepath.Join(t.TempDir(), "ws"), Name: "p",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := database.CreateThread(store.Thread{
		ID: threadID, ProjectID: "proj-" + threadID, Title: "t",
		Provider: "claude", Model: "claude-opus-4-7", Mode: "chat",
		WorkspacePath: "/tmp/work", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
}

var _ Host = (*testHost)(nil)
