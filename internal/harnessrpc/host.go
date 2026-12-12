package harnessrpc

import (
	"context"
	"encoding/json"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/keybindings"
	"agent-overflow/internal/notify"
	replaylog "agent-overflow/internal/observability/replay"
	"agent-overflow/internal/provider/claude/claudefake"
	"agent-overflow/internal/providerupdate/updatefake"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// ThreadOptions is the harness-owned projection of the production thread
// creation input. The root adapter translates it explicitly so this package
// does not depend on package main.
type ThreadOptions struct {
	ProjectID   string
	Title       string
	Provider    string
	Model       string
	Mode        string
	RuntimeMode string
}

// Host is the narrow set of production application capabilities the harness
// must exercise. Persistence owned entirely by the harness is supplied through
// Config.Store; these methods are the operations whose production behavior
// must not be reimplemented here.
type Host interface {
	Store() *store.Store
	ReplayLog() *replaylog.Manager
	Shutdown(context.Context) error
	ExpectedOrigin() string
	ConnectedClients() (count int, available bool)
	ListVisibleThreads() ([]store.Thread, error)
	Emit(eventchan.Event)
	// EmitRaw forwards an untyped channel and JSON payload for harness frame
	// forging (HarnessEmit) and recorded event-log replay.
	EmitRaw(eventchan.Channel, any)
	Notify(title, body string, target notify.Target) error
	// BrowserPressKey delivers one key chord to a browser page's NATIVE view
	// through the window's own event path, as if the user had clicked into
	// the page and typed it. Refused on engines with no native view.
	BrowserPressKey(threadID, pageID string, chord keybindings.Accelerator) error
	// BrowserScroll and BrowserScreenshot drive the production browser page
	// directly so native-engine rendering can be checked without a provider
	// turn or OS-level input synthesis.
	BrowserScroll(threadID, pageID string, x, y float64) error
	BrowserScreenshot(threadID, pageID string) ([]byte, error)
	CreateProject(path string) (store.Project, error)
	CreateThread(ThreadOptions) (store.Thread, error)
	ArchiveThread(threadID string) error
	// MakeAssistant makes a thread an assistant's current thread, with its
	// record and home, as New Assistant does, without the opening message.
	// The thread moves into the home, out of its project, group and
	// worktree, and the assistant serves the project it came from. A name
	// another assistant holds is refused before the thread moves.
	MakeAssistant(threadID string) (store.StandingAgent, error)
	// BroadcastThreadRow re-reads one thread and emits it to connected
	// clients, as `listed` when the row now belongs in the sidebar. The
	// seeder writes history behind the store, which changes derived row
	// columns (IsDraft) and lists the thread, and no store write announces
	// either.
	BroadcastThreadRow(threadID string)
	// ImportSeedAttachment stores data as an image attachment of the
	// thread, as an upload does, for a seeded row's meta to name. The
	// image's type is read from its bytes; bytes that are not an image
	// are refused.
	ImportSeedAttachment(threadID, filename string, data []byte, createdAt int64) (store.Attachment, error)
	// StartSession brings the thread's provider session up without a
	// message, under the thread's action lock, as the workflow runner's
	// start does. A send starts one by itself.
	StartSession(threadID string) error
	StopSession(threadID string) error
	// ListItems is the thread's items in order: the newest rows that fit
	// the response budget, projected as the paged loads project them.
	ListItems(threadID string, inlinePreviews bool) ([]store.Item, error)
	// AwaitSessionEndWork waits for the work stopped sessions set off (a
	// request a stop settled, the wake that answer owes another thread, and
	// the session that wake starts) and returns the threads with a live
	// session afterwards.
	AwaitSessionEndWork() []string
	DeleteProject(projectID string) error
	// DeleteThread deletes a thread as the sidebar's Delete does: an
	// assistant's current thread takes the assistant, its past threads,
	// its helpers and its home with it.
	DeleteThread(threadID string) error
	RecoverCrashedTurns() error
	RecoverOrphanedBackgroundTasks() error
	ClearUIState() error
	ResetSessionImporter()
	// ResetForgeCaches forgets what the forge adapters remember of each
	// host and project, which the next fixture can contradict.
	ResetForgeCaches()
	// AddForgeHosts and SetForgeHosts update the isolated Core's configured
	// custom forge host catalog (AddForgeHosts merges for additive seeds;
	// SetForgeHosts replaces or clears on reset).
	AddForgeHosts(hosts map[string]string)
	SetForgeHosts(hosts map[string]string)
	// AddForgeCloneOrigin serves the isolated Core's clones of the forge
	// project from the origin repository dir (HarnessForgeOrigin).
	AddForgeCloneOrigin(project, dir string)
	// ResetProviderUsage forgets the cached usage readings, the turn
	// activity that paces their polling and the server holds.
	ResetProviderUsage()
	// ResetProviderConnections closes every pooled provider connection and
	// waits for its process to exit so no shared server survives into the
	// next test.
	ResetProviderConnections() error
	// ResetTrackerConnections removes every tracker connection, which
	// ends its subscriptions and drops its mirror.
	ResetTrackerConnections() error
	// CancelProviderLogins ends every provider sign-in and leaves each
	// provider idle.
	CancelProviderLogins()
	// RunBackgroundFetchPass runs one pass of the unattended fetch cadence,
	// which an isolated boot never starts.
	RunBackgroundFetchPass(context.Context)
	// ForgetGitFetches forgets each repository's fetch freshness and
	// failure backoff, which are keyed by a path the next fixture can reuse.
	ForgetGitFetches()
	// PauseMergedPRCleanup stops the merged pull request cleanup, joins it
	// and drops its in-memory state; resume starts it again from nothing.
	PauseMergedPRCleanup() (resume func())
	// MergedPRPolled is when the merged pull request poll's last pass
	// that ran to its end began; zero before one has.
	MergedPRPolled() time.Time
	// ResetRemoteJobs cancels and settles the commands this computer runs
	// for another, then forgets every receipt and log. The pairing that
	// sent them survives.
	ResetRemoteJobs() error
	// DropReviewDiffImages forgets the image bytes review diffs read and
	// what their opens pinned, so a spec's URLs and file handles do not
	// resolve in the next.
	DropReviewDiffImages()
	// DropRetainedEvents empties the event bus replay rings so nothing
	// emitted before a reset is replayable by the next test's page.
	DropRetainedEvents()
	HasWorkflowEngine() bool
	RequireWorkflowEngine() error
	ResolveProjectWorkflow(projectID, workflowID string) error
	StartWorkflowRun(projectID, workflowID, goal string, seeds json.RawMessage, stepMode bool) (store.WorkItem, error)
	SubscribeEvents() (*transport.Subscriber, error)
	// HoldWorkflowStarts pauses the workflow engine in memory only, for the
	// span of a reset. ReleaseWorkflowStarts unpauses it and clears a pause
	// a spec persisted; the settings file is written only in that case.
	HoldWorkflowStarts() error
	ReleaseWorkflowStarts() error
	CancelWorkflowItem(context.Context, string) error
	SyncWorkflowEngine() error
	PublishStoreIdentity(store.Identity)
	// Send sends text with the options the page's default send builds,
	// through the composer's send under a fresh send id, as the caller of
	// ctx. With atRestOnly a
	// thread that is working refuses it, recording nothing; without, the
	// message queues behind that work as the composer's does.
	Send(ctx context.Context, threadID, text string, atRestOnly bool) (HarnessSendResult, error)
	// PushSent answers what the harness push recorder has been handed, and
	// ForgetPushSent drops it. Both answer harmlessly on a boot with no
	// recorder, which is every shipping one.
	PushSent() []PushMessage
	ForgetPushSent()
	// UpdateWorkReason is the production update admission check: what a
	// service update or restart would wait for now, "" when nothing.
	UpdateWorkReason() (string, error)
	// StallProviderEvents queues a handler that holds the thread's
	// provider event worker until ReleaseProviderEvents, and
	// PendingProviderEvents counts the thread's queued events not handled
	// yet, the stall included.
	StallProviderEvents(threadID string) error
	ReleaseProviderEvents(threadID string) error
	PendingProviderEvents(threadID string) int
	// RequestWaits reads the thread tools' wait registry: for each request
	// token, whether a tool call holds it now.
	RequestWaits(tokens []string) map[string]bool
	// ThreadWork reads what threadID still runs or owes from the app's
	// own answer to what a thread waits on (ThreadWork).
	ThreadWork(threadID string) ThreadWork
	// ClaudeUsageFake is the isolated boot's Claude usage endpoint, nil on a
	// boot without one. ReadClaudeUsage reads the selected Claude account's
	// usage and returns once the reading is cached and auto-switch has
	// decided on it (accountswitch.Coordinator.Settle), or with the read's
	// error.
	ClaudeUsageFake() *claudefake.Usage
	ReadClaudeUsage(ctx context.Context) error
	// ProviderUpdateFeed is the isolated boot's provider release hosts, nil
	// on a boot without them. RecheckProviderUpdates checks every provider
	// again and returns once the result is applied.
	ProviderUpdateFeed() *updatefake.Feed
	RecheckProviderUpdates()
	// HighlightCacheStats reads the App's highlight result cache, for the
	// perf sampler.
	HighlightCacheStats() HighlightCacheStats
}

// HighlightCacheStats is the App's highlight result cache occupancy.
type HighlightCacheStats struct {
	Entries int   `json:"entries"`
	Bytes   int64 `json:"bytes"`
}
