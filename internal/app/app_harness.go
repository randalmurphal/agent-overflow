// app_harness.go wires the isolated harness RPC receiver to the live App.
// The receiver implementation lives in internal/harnessrpc; transport boot
// still registers it explicitly as main.Harness and LocalOnly.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"time"

	"agent-overflow/internal/attachment"
	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/harnessrpc"
	"agent-overflow/internal/keybindings"
	"agent-overflow/internal/notify"
	replaylog "agent-overflow/internal/observability/replay"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude/claudefake"
	"agent-overflow/internal/providerupdate/updatefake"
	"agent-overflow/internal/store"
	"agent-overflow/internal/trackerapp"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"

	"github.com/google/uuid"
)

type harnessHost struct {
	app     *App
	dataDir string
}

// HarnessPaths is the filesystem/configuration snapshot prepared by the
// executable's harness or soak boot path.
type HarnessPaths struct {
	DataRoot       string
	DataDir        string
	HomeDir        string
	CredentialHome string
	MockProvider   string
	MockForge      string
	// Trackers are the fake issue trackers whose Origin this App was
	// isolated with (IsolationConfig.TrackerOrigin).
	Trackers        *harnessrpc.TrackerFake
	BuildStamp      string
	AssetsFreshness string
	AssetsDigest    string
	ShutdownTimeout time.Duration
	TerminateSelf   func() error
	Window          harnessrpc.WindowController
}

func NewHarness(app *App, paths HarnessPaths) *harnessrpc.Harness {
	host := &harnessHost{app: app, dataDir: paths.DataDir}
	return harnessrpc.New(harnessrpc.Config{
		Host:            host,
		Window:          paths.Window,
		Version:         app.version,
		BuildStamp:      paths.BuildStamp,
		DataRoot:        paths.DataRoot,
		DataDir:         paths.DataDir,
		HomeDir:         paths.HomeDir,
		CredentialHome:  paths.CredentialHome,
		MockProvider:    paths.MockProvider,
		MockForge:       paths.MockForge,
		Trackers:        paths.Trackers,
		AssetsFreshness: paths.AssetsFreshness,
		AssetsDigest:    paths.AssetsDigest,
		ShutdownTimeout: paths.ShutdownTimeout,
		TerminateSelf:   paths.TerminateSelf,
	})
}

func (h *harnessHost) Store() *store.Store { return h.app.store }

// PushSent and ForgetPushSent expose the harness push recorder. Both are
// no-ops on a boot that never installed one (app_push_harness.go).
func (h *harnessHost) PushSent() []harnessrpc.PushMessage { return h.app.harnessPushMessages() }

func (h *harnessHost) ForgetPushSent() { h.app.harnessPushForget() }

func (h *harnessHost) UpdateWorkReason() (string, error) {
	wait, err := h.app.updateWork()
	return wait.reason, err
}

func (h *harnessHost) StallProviderEvents(threadID string) error {
	return h.app.providerEvents.stall(threadID)
}

func (h *harnessHost) ReleaseProviderEvents(threadID string) error {
	return h.app.providerEvents.releaseStall(threadID)
}

func (h *harnessHost) PendingProviderEvents(threadID string) int {
	return h.app.providerEvents.pending(threadID)
}

func (h *harnessHost) HighlightCacheStats() harnessrpc.HighlightCacheStats {
	stats := h.app.highlightService().CacheStats()
	return harnessrpc.HighlightCacheStats{Entries: stats.Entries, Bytes: stats.Bytes}
}

func (h *harnessHost) RequestWaits(tokens []string) map[string]bool {
	return h.app.requestsHeld(tokens)
}

// ThreadWork is threadWaitingOn as the harness reads it: the session's own
// prompts, not a Codex async question, which outlives its turn.
func (h *harnessHost) ThreadWork(threadID string) harnessrpc.ThreadWork {
	waiting := h.app.threadWaitingOn(threadID)
	on, _, _ := threadAgentBlockedOn(waiting.snapshot)
	return harnessrpc.ThreadWork{
		ActiveTurn:   waiting.live.ActiveTurn,
		PendingSends: waiting.live.PendingSends,
		WaitingOn:    on,
		Compacting:   waiting.snapshot.CompactingSinceUnixMs > 0,
	}
}

func (h *harnessHost) ClaudeUsageFake() *claudefake.Usage { return h.app.claudeUsageFake }

func (h *harnessHost) ReadClaudeUsage(ctx context.Context) error {
	if err := h.app.probeClaudeRateLimits(ctx); err != nil {
		return fmt.Errorf("read the selected Claude account's usage: %w", err)
	}
	return h.app.accountSwitch().Settle(ctx)
}

func (h *harnessHost) ProviderUpdateFeed() *updatefake.Feed { return h.app.providerUpdateFeed }

func (h *harnessHost) RecheckProviderUpdates() { h.app.providerUpdateService().Check() }

func (h *harnessHost) PauseMergedPRCleanup() (resume func()) { return h.app.pauseMergedPRCleanup() }

func (h *harnessHost) MergedPRPolled() time.Time { return h.app.mergedPRPolled() }

func (h *harnessHost) ReplayLog() *replaylog.Manager { return h.app.replay }

func (h *harnessHost) Shutdown(ctx context.Context) error { return h.app.Shutdown(ctx) }

func (h *harnessHost) ExpectedOrigin() string {
	if server := h.app.transportServer.Load(); server != nil {
		// Origin, not AppURL: this answers "which origin is ours" and
		// nothing here navigates, so minting a page ticket per check
		// would spend one for nothing.
		return server.Origin()
	}
	return ""
}

func (h *harnessHost) ConnectedClients() (int, bool) {
	bus := h.app.eventBus.Load()
	if bus == nil {
		return 0, false
	}
	return bus.SubscriberCount(), true
}

// ListVisibleThreads reads the sidebar's rows without the bound method, so
// a harness call is not taken for a client's first catalog read.
func (h *harnessHost) ListVisibleThreads() ([]store.Thread, error) {
	return h.app.threadApplication().List()
}

func (h *harnessHost) Emit(evt eventchan.Event) {
	h.app.emit(evt)
}

func (h *harnessHost) EmitRaw(channel eventchan.Channel, data any) {
	// Dynamic harness and replay channels deliberately flow through the same
	// transport-aware App helper as every production event.
	h.app.emitRaw(channel, data)
}

// Notify drives the send pipe and the activation pipe from one RPC, which is
// what lets the e2e rig observe both halves without a presenter.
//
// It sends through notifyOSUngated, the one bypass of the preference and
// attended-screen gates (app_notifications.go), because every one of those
// reads something the test cannot see or control. The kind toggle would need
// a preference the test never set, and the attended-screen rules read window
// focus — a Playwright page HAS focus, so the default `notifyQuietWhen`
// ("focused") would silence every harness notification the moment a spec
// opened the app.
// Riding KindWorkflowAttention because it had no toggle was the old version
// of this argument; it has one now, so the bypass is explicit instead.
//
// An allocated id rather than a stable one, for the same reason: this call
// names no moment to retract.
func (h *harnessHost) Notify(title, body string, target notify.Target) error {
	return errors.Join(
		h.app.notifyOSUngated(notify.Send{
			ID:     notify.NewID(h.app.notifications.harnessSeq.Add(1)),
			Kind:   notify.KindWorkflowAttention,
			Title:  title,
			Body:   body,
			Target: target,
		}),
		h.app.activateNotificationTarget(target),
	)
}

func (h *harnessHost) BrowserPressKey(threadID, pageID string, chord keybindings.Accelerator) error {
	if h.app.browser.manager == nil {
		return errors.New("browser manager unavailable")
	}
	access, err := h.app.bindBrowser(h.app.lifeCtx(), threadID)
	if err != nil {
		return err
	}
	return h.app.browser.manager.HarnessPressKey(h.app.lifeCtx(), access, appbrowser.PageID(pageID), chord)
}

func (h *harnessHost) BrowserScroll(threadID, pageID string, x, y float64) error {
	if h.app.browser.manager == nil {
		return errors.New("browser manager unavailable")
	}
	access, err := h.app.bindBrowser(h.app.lifeCtx(), threadID)
	if err != nil {
		return err
	}
	_, err = h.app.browser.manager.Scroll(h.app.lifeCtx(), access, appbrowser.PageID(pageID), "", x, y)
	return err
}

func (h *harnessHost) BrowserScreenshot(threadID, pageID string) (_ []byte, err error) {
	if h.app.browser.manager == nil {
		return nil, errors.New("browser manager unavailable")
	}
	access, err := h.app.bindBrowser(h.app.lifeCtx(), threadID)
	if err != nil {
		return nil, err
	}
	ctx := h.app.lifeCtx()
	// The restore puts the thread's pane back even when the capture was
	// cut short.
	restoreCtx := context.WithoutCancel(ctx)
	manager := h.app.browser.manager
	previous := manager.CompanionState(access.Caller())
	// Untied: the deferred restore below detaches it before this returns.
	mount, err := manager.AttachPane(access.Caller(), nil)
	if err != nil {
		return nil, err
	}
	// The thread's companion is put back as it was; a step of that which
	// fails is in the answer, beside the capture's own error.
	defer func() {
		var restoreErr error
		if previous.Visible != nil && *previous.Visible {
			visible := true
			_, restoreErr = manager.Visibility(restoreCtx, access, &visible, appbrowser.PageID(previous.ActivePageID))
		} else {
			if previous.ActivePageID != "" {
				restoreErr = manager.ActivateCompanionPage(restoreCtx, access, appbrowser.PageID(previous.ActivePageID))
			}
			visible := false
			_, hideErr := manager.Visibility(restoreCtx, access, &visible, "")
			restoreErr = errors.Join(restoreErr, hideErr)
		}
		manager.DetachPane(appbrowser.MountID(mount.ID))
		if restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore the thread's browser pane: %w", restoreErr))
		}
	}()
	// A native page with no mounted UI pane is deliberately parked at 1x1.
	// Give the diagnostic a deterministic CSS rect so its capture remains
	// meaningful even when a shell driver, rather than the frontend, invokes it.
	if err := manager.SetPaneRect(appbrowser.MountID(mount.ID), appbrowser.PaneRect{
		X: 20, Y: 80, Width: 900, Height: 600,
		ClipX: 20, ClipY: 80, ClipWidth: 900, ClipHeight: 600,
		ViewportWidth: 1280, ViewportHeight: 800,
		Visible: true, Background: "#ffffff",
	}); err != nil {
		return nil, err
	}
	visible := true
	if _, err := manager.Visibility(ctx, access, &visible, appbrowser.PageID(pageID)); err != nil {
		return nil, err
	}
	return manager.Screenshot(ctx, access, appbrowser.ScreenshotOptions{PageID: appbrowser.PageID(pageID)})
}

func (h *harnessHost) CreateProject(path string) (store.Project, error) {
	return h.app.CreateProject(path)
}

func (h *harnessHost) CreateThread(options harnessrpc.ThreadOptions) (store.Thread, error) {
	// The harness RPC is its own screenless caller, so the created thread
	// carries no device attribution — the same answer a script driving the
	// app locally should get.
	return h.app.createThread(h.app.lifeCtx(), CreateThreadOptions{
		ProjectID:   options.ProjectID,
		Title:       options.Title,
		Provider:    options.Provider,
		Model:       options.Model,
		Mode:        options.Mode,
		RuntimeMode: options.RuntimeMode,
	}, false)
}

// ArchiveThread archives a seeded thread; a seed whose archive left any
// part undone fails.
func (h *harnessHost) ArchiveThread(threadID string) error {
	result, err := h.app.ArchiveThread(threadID)
	if err != nil {
		return err
	}
	if len(result.WorkersNotArchived) > 0 || result.CleanupError != "" {
		return fmt.Errorf("archive %s left work undone: %+v", threadID, result)
	}
	return nil
}

func (h *harnessHost) MakeAssistant(threadID string) (store.StandingAgent, error) {
	thread, err := h.app.store.GetThread(threadID)
	if err != nil {
		return store.StandingAgent{}, err
	}
	// A name another assistant holds is refused before the thread moves.
	if err := h.app.store.CheckAssistantName(thread.Title); err != nil {
		return store.StandingAgent{}, err
	}
	// New Assistant creates its thread in the home. The harness moves an
	// existing thread there, out of its project, group and worktree, so a
	// mock scenario for its sessions is keyed on the home, and the
	// assistant serves the project the thread came from.
	var projects assistantProjects
	if thread.ProjectID != "" {
		projects.ids = []string{thread.ProjectID}
	}
	_, agent, err := h.app.recordNewAssistant(func(home string) (store.Thread, error) {
		if err := h.app.store.PlaceThreadInHome(thread.ID, home); err != nil {
			return store.Thread{}, err
		}
		return h.app.store.GetThread(thread.ID)
	}, func(moved store.Thread) {
		log.Printf("harness: thread %s stays in the home %s of an assistant that was not recorded", moved.ID, moved.WorkspacePath)
	}, projects, "")
	if err != nil {
		return store.StandingAgent{}, err
	}
	return agent, nil
}

func (h *harnessHost) BroadcastThreadRow(threadID string) {
	h.app.announceThread(h.app.listedAction(threadID), threadID)
}

func (h *harnessHost) StartSession(threadID string) error {
	return h.app.startSessionTakingLock(h.app.lifeCtx(), threadID)
}

func (h *harnessHost) StopSession(threadID string) error {
	return h.app.StopSession(threadID)
}

func (h *harnessHost) ImportSeedAttachment(threadID, filename string, data []byte, createdAt int64) (store.Attachment, error) {
	if h.app.attachments == nil {
		return store.Attachment{}, fmt.Errorf("attachment store not initialized")
	}
	mime, err := attachment.DetectDisplayImageMIME(data)
	if err != nil {
		return store.Attachment{}, fmt.Errorf("seed attachment %q: %w", filename, err)
	}
	return h.app.attachments.Upload(threadID, filename, mime, int64(len(data)), bytes.NewReader(data), createdAt)
}

func (h *harnessHost) ListItems(threadID string, inlinePreviews bool) ([]store.Item, error) {
	return h.app.listThreadItems(threadID, inlinePreviews)
}

func (h *harnessHost) AwaitSessionEndWork() []string {
	h.app.threadRequestSettling.Wait()
	h.app.agentNoticeWork.wg.Wait()
	return slices.Sorted(maps.Keys(h.app.sessionManager().snapshot()))
}

func (h *harnessHost) DeleteProject(projectID string) error {
	_, err := h.app.DeleteProject(projectID)
	return err
}

// DeleteThread deletes a seeded thread; a seed whose delete left a worker
// standing fails.
func (h *harnessHost) DeleteThread(threadID string) error {
	result, err := h.app.DeleteThread(threadID)
	if err != nil {
		return err
	}
	if len(result.WorkersNotDeleted) > 0 {
		return fmt.Errorf("delete %s left workers standing: %+v", threadID, result.WorkersNotDeleted)
	}
	return nil
}

func (h *harnessHost) RecoverCrashedTurns() error {
	if h.app.triageRouter() == nil {
		return nil
	}
	_, err := h.app.triageRouter().RecoverCrashedTurns()
	return err
}

func (h *harnessHost) RecoverOrphanedBackgroundTasks() error {
	if h.app.triageRouter() == nil {
		return nil
	}
	_, err := h.app.triageRouter().RecoverOrphanedBackgroundTasks()
	return err
}

func (h *harnessHost) ClearUIState() error {
	if h.app.store == nil {
		return fmt.Errorf("store unavailable")
	}
	if err := h.app.store.ClearUIState(); err != nil {
		return err
	}
	// The wipe took the user tier's rows with it (internal/settings/residency.go),
	// and the settings cache keys on the FILE — which this did not touch. Tell
	// it what happened, or the next read serves preferences whose rows are gone.
	if h.app.settings != nil {
		h.app.settings.InvalidateTierCache()
	}
	return nil
}

func (h *harnessHost) ResetForgeCaches() { h.app.gitCore().ResetForgeCaches() }
func (h *harnessHost) AddForgeHosts(hosts map[string]string) {
	h.app.gitCore().AddIsolatedForgeHosts(hosts)
}
func (h *harnessHost) SetForgeHosts(hosts map[string]string) {
	h.app.gitCore().SetIsolatedForgeHosts(hosts)
}
func (h *harnessHost) AddForgeCloneOrigin(project, dir string) {
	h.app.gitCore().AddIsolatedCloneOrigin(project, dir)
}

func (h *harnessHost) ResetProviderUsage() { h.app.providerLifecycleService().Reset() }

func (h *harnessHost) ResetProviderConnections() error {
	if h.app.sessionRuntime == nil {
		return nil
	}
	return h.app.sessionRuntime.Connections().Reset()
}

func (h *harnessHost) ResetTrackerConnections() error {
	if h.app.trackers == nil {
		return nil
	}
	list, err := h.app.trackers.Connections()
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range list {
		if err := h.app.trackers.Remove(c.ID); err != nil && !errors.Is(err, trackerapp.ErrNotFound) {
			errs = append(errs, fmt.Errorf("remove tracker connection %s: %w", c.ID, err))
		}
	}
	// With no Jira connection the recorder is off and has written what it
	// held; the activity it recorded goes too, so the next test reads none.
	if _, _, err := h.app.store.PruneActivity(math.MaxInt64, "9999-12-31"); err != nil {
		errs = append(errs, fmt.Errorf("clear the recorded activity: %w", err))
	}
	return errors.Join(errs...)
}

func (h *harnessHost) CancelProviderLogins() {
	if h.app.providerAccounts == nil {
		return
	}
	for _, kind := range provider.StandaloneProviders() {
		h.app.providerAccounts.CancelProviderLogin(string(kind))
	}
}

func (h *harnessHost) RunBackgroundFetchPass(ctx context.Context) {
	h.app.runBackgroundFetchPass(ctx)
}

func (h *harnessHost) ForgetGitFetches() { h.app.gitCore().ForgetFetches() }

func (h *harnessHost) ResetSessionImporter() {
	h.app.sessionImporter().Reset()
}

// ResetRemoteJobs forgets every command this computer ran for another, with
// its receipt and log, once each running one is canceled and settled: the
// terminate grace, then the kill and the pipe drain.
func (h *harnessHost) ResetRemoteJobs() error {
	if h.app.remoteJobs == nil {
		return nil
	}
	return h.app.remoteJobs.Reset(procutil.DefaultTerminateGrace + 5*time.Second)
}

func (h *harnessHost) DropReviewDiffImages() {
	h.app.reviewDiffService().Reset()
}

func (h *harnessHost) DropRetainedEvents() {
	if bus := h.app.eventBus.Load(); bus != nil {
		bus.DropRetained()
	}
}

func (h *harnessHost) HasWorkflowEngine() bool { return h.app.workflowApplication().HasEngine() }

func (h *harnessHost) RequireWorkflowEngine() error {
	_, err := h.app.requireWorkflowEngine()
	return err
}

func (h *harnessHost) ResolveProjectWorkflow(projectID, workflowID string) error {
	_, definitions := workflowSources(h.app.store, h.dataDir)
	_, err := definitions.Resolve(h.app.lifeCtx(), store.WorkItem{
		ProjectID:     projectID,
		WorkflowID:    workflowID,
		WorkflowScope: string(def.ScopeProject),
	})
	return err
}

func (h *harnessHost) StartWorkflowRun(projectID, workflowID, goal string, seeds json.RawMessage, stepMode bool) (store.WorkItem, error) {
	return h.app.WorkflowStartRun(projectID, workflowID, string(def.ScopeProject), goal, seeds, nil, "", stepMode)
}

func (h *harnessHost) SubscribeEvents() (*transport.Subscriber, error) {
	bus := h.app.eventBus.Load()
	if bus == nil {
		return nil, fmt.Errorf("event bus unavailable")
	}
	return bus.Subscribe(), nil
}

// HoldWorkflowStarts sets only the engine's pause flag. WorkflowSetGlobalPause
// would also persist it, and that settings write is an fsync, which waits for
// whatever else the filesystem is flushing: under another process's bulk
// writes it can hold a reset past its RPC deadline.
func (h *harnessHost) HoldWorkflowStarts() error {
	workflowEngine, err := h.app.requireWorkflowEngine()
	if err != nil {
		return err
	}
	return workflowEngine.PauseDetachedStarts(true)
}

// ReleaseWorkflowStarts leaves the engine unpaused and the persisted pause
// clear. A pause a spec set through WorkflowSetGlobalPause is cleared through
// it too, so the setting and the engine move together.
func (h *harnessHost) ReleaseWorkflowStarts() error {
	if h.app.currentSettings().WorkflowPaused {
		return h.app.WorkflowSetGlobalPause(false)
	}
	workflowEngine, err := h.app.requireWorkflowEngine()
	if err != nil {
		return err
	}
	return workflowEngine.PauseDetachedStarts(false)
}

func (h *harnessHost) CancelWorkflowItem(ctx context.Context, itemID string) error {
	return h.app.WorkflowCancelItem(ctx, itemID)
}

func (h *harnessHost) SyncWorkflowEngine() error {
	return h.app.workflowApplication().SyncEngine()
}

func (h *harnessHost) PublishStoreIdentity(identity store.Identity) {
	h.app.storeIdentity.Store(&identity)
}

// Send answers, for a send admitted only at rest, the completion floor.
//
// The floor is read under the thread action lock once placement admits the
// send and before the provider opens its turn, so that turn's completion is
// above it. A completion above it for the same index is an earlier turn's
// only if a revert cut that turn and freed the index; the revert's
// replacement settles through the thread's provider event queue, whose one
// worker finishes each event, emit included, before the next, so the cut
// turn's completion was published before admission could find the thread
// at rest. A send failure settled outside the queue is not ordered with it.
func (h *harnessHost) Send(ctx context.Context, threadID, text string, atRestOnly bool) (harnessrpc.HarnessSendResult, error) {
	admission := admitQueueing
	var completionsAfter uint64
	var onPlaced func()
	if atRestOnly {
		admission = admitAtRest
		onPlaced = func() { completionsAfter = h.app.eventSequence(eventchan.ProviderTurnCompleted) }
	}
	item, err := h.app.sendClientMessage(ctx, threadID, text, pageSendOptions(uuid.NewString()), admission, onPlaced)
	if err != nil {
		return harnessrpc.HarnessSendResult{}, err
	}
	if item.ID == "" {
		return harnessrpc.HarnessSendResult{Queued: true}, nil
	}
	return harnessrpc.HarnessSendResult{TurnIndex: item.TurnIndex, CompletionsAfter: completionsAfter}, nil
}

var _ harnessrpc.Host = (*harnessHost)(nil)
