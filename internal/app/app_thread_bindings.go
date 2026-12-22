package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadapp"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/triage"
)

// CreateThreadOptions carries the minimum a caller MUST specify plus an
// optional override bundle for any field that defaults from settings.
// Using a struct (not 10 positional args) means a future field doesn't
// break callers. ProjectID is required; every thread must belong to a
// project as of v13.
//
// Title / WorktreePath / Branch are direct overrides used by paths that
// inherit a sibling thread's workspace (notably "Implement plan in new
// thread"). Setting WorktreePath skips the WorktreeBranch git operation
// entirely — the new thread reuses the existing worktree and the supplied
// Branch verbatim, with no git lookups.
type CreateThreadOptions struct {
	ProjectID                  string `json:"projectId"`
	GroupID                    string `json:"groupId,omitempty"`
	Title                      string `json:"title,omitempty"`                      // empty = "New Thread"
	Provider                   string `json:"provider,omitempty"`                   // empty = latest chat profile provider
	Model                      string `json:"model,omitempty"`                      // empty = latest provider/model profile
	Mode                       string `json:"mode,omitempty"`                       // defaults to chat
	ReasoningEffort            string `json:"reasoningEffort,omitempty"`            // empty = latest model profile effort
	FastMode                   *bool  `json:"fastMode,omitempty"`                   // nil = latest model profile fast-mode
	ContextWindow              int    `json:"contextWindow,omitempty"`              // 0 = latest model profile context
	AutoCompactStandardPercent *int   `json:"autoCompactStandardPercent,omitempty"` // nil = no per-thread compact override
	AutoCompactExtendedPercent *int   `json:"autoCompactExtendedPercent,omitempty"` // nil = no per-thread compact override
	RuntimeMode                string `json:"runtimeMode,omitempty"`                // empty = latest model profile runtime mode
	WorktreeBranch             string `json:"worktreeBranch,omitempty"`             // empty = no worktree
	WorktreeBase               string `json:"worktreeBase,omitempty"`               // empty = the project's current branch; only with WorktreeBranch
	WorktreeBaseLocal          bool   `json:"worktreeBaseLocal,omitempty"`          // true = local head of WorktreeBase, no fetch
	WorkspaceOverride          string `json:"workspaceOverride,omitempty"`          // empty = project.path
	WorktreePath               string `json:"worktreePath,omitempty"`               // non-empty = inherit existing worktree, skip git ops
	Branch                     string `json:"branch,omitempty"`                     // non-empty = use directly, skip currentGitBranch lookup
	// home and helperOfAgentID place the thread outside every project
	// (threadapp.CreateOptions.Home, HelperOfAgentID): an assistant's
	// thread or helper. Never set from the wire.
	home            string
	helperOfAgentID string
	// spawnInstructions and spawnLevel are a thread_spawn's
	// (threadapp.CreateOptions). Never set from the wire.
	spawnInstructions string
	spawnLevel        int
}

// StartTerminalOptions selects where a new terminal thread is rooted.
// ProjectID empty roots a standalone "home" terminal at the user's home
// directory with a NULL project; otherwise the terminal roots at the
// project path and is listed under the project. Cwd overrides the
// resolved root when the caller already knows the working directory
// (e.g. the chat header's ctrl-click passes the source thread's
// workspace). Title empty defaults to "Terminal".
type StartTerminalOptions struct {
	ProjectID string `json:"projectId,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Title     string `json:"title,omitempty"`
}

// ThreadDefaults reports the seed values CreateThread would have used
// for a fresh thread in the given project. The frontend reads it when
// staging an in-memory draft placeholder so the toolbar (model, effort,
// runtime mode) and the workspace strip (current git branch) render
// the same values the materialized thread would carry. Returned model
// is already normalized; reasoning effort is already coerced to a
// supported value for (provider, model).
type ThreadDefaults struct {
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	ReasoningEffort  string `json:"reasoningEffort"`
	FastMode         bool   `json:"fastMode"`
	ContextWindow    int    `json:"contextWindow"`
	RuntimeMode      string `json:"runtimeMode"`
	Branch           string `json:"branch"`
	WorkspacePath    string `json:"workspacePath"`
	DefaultsRevision uint64 `json:"defaultsRevision,omitempty"`
}

// ThreadModeChangedEvent is emitted whenever a thread's mode is updated
// while a provider session is active. The frontend uses NeedsReconnect
// to show a toast that prompts the user to reconnect — the running
// session was started under the previous mode and will keep using it
// until a new session is spawned.
type ThreadModeChangedEvent struct {
	ThreadID       string `json:"threadId"`
	Mode           string `json:"mode"`
	NeedsReconnect bool   `json:"needsReconnect"`
}

// ThreadTitleGenerationEvent is the completion frame of one title
// generation run (auto, heal, or user-triggered regeneration).
// Error is redacted (textgen.RedactError) and empty on success —
// including the no-op outcomes (nothing to title, model returned
// nothing better, a rename won the CAS).
type ThreadTitleGenerationEvent struct {
	ThreadID string `json:"threadId"`
	Error    string `json:"error"`
}

// CreateThread persists a new thread rooted at a project. The options
// struct carries every knob. Empty chat-bar fields are resolved from the
// most recently used persisted chat model profile; if no profile exists yet,
// built-in provider defaults seed the first draft. Mode defaults to chat so
// every normal new thread starts as a chat thread. Workflow modes are
// rejected because those threads must come through their owning sagas,
// which wire phase run records.
//
// The created row is broadcast as `listed` so a second attached client puts
// it in its sidebar without a refresh, matching what the creating client does
// with the return value.
//
// The budget covers cutting a worktree, whose post-checkout hook runs
// inside its add (gitops.HookTimeout).
//
//ao:scope threads:operate
//ao:route selected
//ao:budget 12m
func (a *App) CreateThread(ctx context.Context, opts CreateThreadOptions) (store.Thread, error) {
	return a.createThread(ctx, opts, true)
}

// createThread is shared with agent requests and harness seeds. Only the
// user-facing binding above remembers the selection as composer defaults.
func (a *App) createThread(ctx context.Context, opts CreateThreadOptions, rememberDefaults bool) (store.Thread, error) {
	thread, _, err := a.createThreadWithWorktree(ctx, opts, rememberDefaults)
	return thread, err
}

// createThreadWithWorktree is createThread that also reports the worktree
// it cut, for a caller that undoes the thread and so owns what the cut made.
// opts.WorktreeBranch is resolved here, once (resolveWorktreeTarget).
func (a *App) createThreadWithWorktree(ctx context.Context, opts CreateThreadOptions, rememberDefaults bool) (store.Thread, threadapp.CutWorktree, error) {
	cut, err := a.wireWorktreeCut(opts)
	if err != nil {
		return store.Thread{}, threadapp.CutWorktree{}, err
	}
	return a.createThreadCutting(ctx, opts, cut, rememberDefaults)
}

// wireWorktreeCut is the fresh worktree opts names by WorktreeBranch,
// resolved; nil when it names none or inherits WorktreePath.
func (a *App) wireWorktreeCut(opts CreateThreadOptions) (*threadapp.WorktreeCut, error) {
	name := strings.TrimSpace(opts.WorktreeBranch)
	if name == "" || strings.TrimSpace(opts.WorktreePath) != "" {
		return nil, nil
	}
	projectID := strings.TrimSpace(opts.ProjectID)
	if projectID == "" {
		return nil, fmt.Errorf("create thread: projectId is required")
	}
	project, err := a.store.GetProject(projectID)
	if err != nil {
		return nil, fmt.Errorf("create thread: resolve project %s: %w", projectID, err)
	}
	target, err := a.resolveWorktreeTarget(a.lifeCtx(), project.Path, name)
	if err != nil {
		return nil, fmt.Errorf("create thread: worktree: %w", err)
	}
	return &threadapp.WorktreeCut{Target: target, Base: strings.TrimSpace(opts.WorktreeBase), BaseLocal: opts.WorktreeBaseLocal}, nil
}

// createThreadCutting creates the thread, cutting cut (nil for none). opts'
// WorktreeBranch, WorktreeBase and WorktreeBaseLocal are not read: cut is
// the worktree, already resolved.
func (a *App) createThreadCutting(
	ctx context.Context, opts CreateThreadOptions, cut *threadapp.WorktreeCut, rememberDefaults bool,
) (store.Thread, threadapp.CutWorktree, error) {
	endWork, admitErr := a.workAdmission.begin(ctx)
	if admitErr != nil {
		return store.Thread{}, threadapp.CutWorktree{}, admitErr
	}
	defer endWork()
	thread, made, err := a.createThreadRowCutting(ctx, opts, cut, rememberDefaults)
	// A new thread with nothing that makes it real (no worktree, no draft
	// text yet) is not listed, and other screens hear of it from the write
	// that lists it. The creating screen shows it in its own pane.
	if thread.ID != "" {
		if action := a.listedAction(thread.ID); action == triage.ThreadActionListed {
			a.announceThread(action, thread.ID)
		}
	}
	return thread, made, err
}

// createThreadRow is createThread without the broadcast or a worktree cut,
// for a caller that writes more of the row's derived state (an assistant's
// record) before the sidebar first sees it. The caller holds a work
// admission from before it until after that broadcast, so no host handoff
// starts between them.
func (a *App) createThreadRow(ctx context.Context, opts CreateThreadOptions, rememberDefaults bool) (store.Thread, error) {
	thread, _, err := a.createThreadRowCutting(ctx, opts, nil, rememberDefaults)
	return thread, err
}

// createThreadRowCutting is createThreadRow cutting cut (nil for none), and
// reports the worktree it cut.
func (a *App) createThreadRowCutting(
	ctx context.Context, opts CreateThreadOptions, cut *threadapp.WorktreeCut, rememberDefaults bool,
) (store.Thread, threadapp.CutWorktree, error) {
	thread, made, err := a.threadApplication().CreateWithWorktree(threadapp.CreateOptions{
		ProjectID:                  opts.ProjectID,
		GroupID:                    opts.GroupID,
		Title:                      opts.Title,
		Provider:                   opts.Provider,
		Model:                      opts.Model,
		Mode:                       opts.Mode,
		ReasoningEffort:            opts.ReasoningEffort,
		FastMode:                   opts.FastMode,
		ContextWindow:              opts.ContextWindow,
		AutoCompactStandardPercent: opts.AutoCompactStandardPercent,
		AutoCompactExtendedPercent: opts.AutoCompactExtendedPercent,
		RuntimeMode:                opts.RuntimeMode,
		Worktree:                   cut,
		WorkspaceOverride:          opts.WorkspaceOverride,
		WorktreePath:               opts.WorktreePath,
		Branch:                     opts.Branch,
		Home:                       opts.home,
		HelperOfAgentID:            opts.helperOfAgentID,
		SpawnInstructions:          opts.spawnInstructions,
		SpawnLevel:                 opts.spawnLevel,
		CreatedByDevice:            creatingDevice(ctx),
		// Judged on the RESOLVED mode, inside Create, where an omitted
		// argument has already become whatever the seed profile says.
		AuthorizeRuntimeMode: func(mode string) error {
			return a.requireAutonomy(ctx, mode)
		},
	})
	if err != nil {
		return store.Thread{}, threadapp.CutWorktree{}, err
	}
	var profileErr error
	if rememberDefaults {
		profileErr = a.rememberCreatedThreadProfile(thread, opts)
	}
	return thread, made, profileErr
}

// StartTerminal mints a terminal-mode thread and returns it.
// A terminal is a first-class sidebar entity that never runs a provider
// session: it carries a CHECK-valid sentinel provider/model/effort purely
// so the threads table's coupled (provider, reasoning_effort) constraint
// passes — no session is ever started from it, and seedChatModelProfile is
// read-only so the sentinel is NOT remembered as a user model choice.
//
// It does not spawn a PTY: the pane that shows the thread opens the first
// shell through OpenTerminal when it mounts. The thread lives as long as
// its shells; the exit of the last one, or a restart, deletes it
// (app_terminal_threads.go).
//
//ao:scope terminal:operate
//ao:route selected
func (a *App) StartTerminal(ctx context.Context, opts StartTerminalOptions) (store.Thread, error) {
	thread, err := a.threadApplication().StartTerminal(threadapp.TerminalOptions{
		ProjectID:       opts.ProjectID,
		Cwd:             opts.Cwd,
		Title:           opts.Title,
		CreatedByDevice: creatingDevice(ctx),
	})
	if err != nil {
		return store.Thread{}, err
	}
	a.announceThread(triage.ThreadActionListed, thread.ID)
	return thread, nil
}

// threadDefaultsTimeout bounds the store reads GetThreadDefaults performs
// (the project row and the remembered chat-model profile). The client paints
// its draft placeholder before this answers and keeps it usable when the
// answer never comes, so a read that cannot complete promptly is worth
// abandoning rather than holding the RPC open. Matches
// syncThreadWindowTimeout, markThreadReadTimeout and the store's
// busy_timeout.
const threadDefaultsTimeout = 5 * time.Second

// GetThreadDefaults returns the values CreateThread would have seeded
// for a fresh thread in the given project, or outside every project when
// ProjectID is empty (New Assistant's provider, model and effort). Used by
// the frontend's draft placeholder flow so "+ New" surfaces a populated
// toolbar (model name, effort) and a real branch label before the row
// exists. Mode is
// accepted only for symmetry with CreateThread — defaults don't vary by
// mode today, but accepting it keeps the wire shape stable if that
// changes.
//
//ao:scope threads:operate
//ao:route selected
func (a *App) GetThreadDefaults(opts CreateThreadOptions) (ThreadDefaults, error) {
	ctx, cancel := context.WithTimeout(a.lifeCtx(), threadDefaultsTimeout)
	defer cancel()

	// Capture the process's defaults revision BEFORE reading the profile so
	// it is a conservative lower bound: any write that already finished before
	// this read is <= defaultsRev (so historical per-project snapshots cannot
	// overwrite this freshly seeded draft), while a concurrent write that
	// lands during or after this read gets a strictly higher revision and
	// still converges the draft.
	defaultsRev := a.currentProjectDefaultsRev()

	defaults, err := a.threadApplication().Defaults(ctx, threadapp.CreateOptions{
		ProjectID: opts.ProjectID,
		Provider:  opts.Provider,
		Model:     opts.Model,
		Mode:      opts.Mode,
	})
	if err != nil {
		return ThreadDefaults{}, boundedStoreReadError(ctx, "thread defaults", threadDefaultsTimeout, err)
	}
	return ThreadDefaults{
		Provider:         defaults.Provider,
		Model:            defaults.Model,
		ReasoningEffort:  defaults.ReasoningEffort,
		FastMode:         defaults.FastMode,
		ContextWindow:    defaults.ContextWindow,
		RuntimeMode:      defaults.RuntimeMode,
		Branch:           defaults.Branch,
		WorkspacePath:    defaults.WorkspacePath,
		DefaultsRevision: defaultsRev,
	}, nil
}

// ListThreads backs the frontend sidebar. It lists a never-sent thread only
// once it is real (store.sidebarListedClause), and the write that makes it
// real announces the row as listed.
// Internal callers that need every thread (tests, fork inspection) go
// through a.store.ListThreads directly: an answer
// here is a client's catalog read, which releases heavy post-boot work.
//
//ao:scope threads:read
//ao:route all
func (a *App) ListThreads() (rows []store.Thread, err error) {
	defer a.firstReads.read(firstReadThreads)(&err)
	return a.threadApplication().List()
}

// ThreadsCatalogSyncRequest carries the client's optional order+row digest
// and per-row digests so SyncThreadsCatalog can answer with "fresh" (no rows),
// "delta" (changed/new rows + OrderedIDs), or "full".
type ThreadsCatalogSyncRequest struct {
	HaveDigest   string            `json:"haveDigest,omitempty"`
	KnownDigests map[string]string `json:"knownDigests,omitempty"`
}

// ThreadsCatalogSyncResult is the response of SyncThreadsCatalog.
// Status is:
//   - "fresh": unchanged in membership, row content, and sort order
//   - "delta": changed/new rows in Threads plus their RowDigests and exact
//     server OrderedIDs
//   - "full": complete catalog and per-row RowDigests
type ThreadsCatalogSyncResult struct {
	Status     string            `json:"status"`
	Threads    []store.Thread    `json:"threads,omitempty"`
	RowDigests map[string]string `json:"rowDigests,omitempty"`
	OrderedIDs []string          `json:"orderedIds,omitempty"`
}

const maxKnownThreadDigests = 5000

func catalogOrderDigest(ids []string, rowDigests map[string]string) string {
	orderHash := fnv.New64a()
	for _, id := range ids {
		_, _ = orderHash.Write([]byte(id))
		_, _ = orderHash.Write([]byte{':'})
		_, _ = orderHash.Write([]byte(rowDigests[id]))
		_, _ = orderHash.Write([]byte{'\n'})
	}
	return fmt.Sprintf("%016x", orderHash.Sum64())
}

func computeThreadCatalogDigests(rows []store.Thread) (string, map[string]string, error) {
	rowDigests := make(map[string]string, len(rows))
	ids := make([]string, len(rows))
	for i := range rows {
		raw, err := json.Marshal(rows[i])
		if err != nil {
			return "", nil, fmt.Errorf("marshal thread %s digest: %w", rows[i].ID, err)
		}
		sum := sha256.Sum256(raw)
		rowDigests[rows[i].ID] = hex.EncodeToString(sum[:8])
		ids[i] = rows[i].ID
	}
	return catalogOrderDigest(ids, rowDigests), rowDigests, nil
}

// SyncThreadsCatalog returns the sidebar thread list conditionally: "fresh"
// when the whole catalog (content + order) matches HaveDigest, "delta" with
// only changed/added rows and exact server OrderedIDs when KnownDigests
// matches at least one row, or "full".
//
//ao:scope threads:read
//ao:route all
func (a *App) SyncThreadsCatalog(_ context.Context, req ThreadsCatalogSyncRequest) (result ThreadsCatalogSyncResult, err error) {
	defer a.firstReads.read(firstReadThreads)(&err)
	rows, err := a.threadApplication().List()
	if err != nil {
		return ThreadsCatalogSyncResult{}, err
	}
	if rows == nil {
		rows = []store.Thread{}
	}
	fullDigest, rowDigests, err := computeThreadCatalogDigests(rows)
	if err != nil {
		return ThreadsCatalogSyncResult{}, err
	}
	if req.HaveDigest != "" && req.HaveDigest == fullDigest {
		return ThreadsCatalogSyncResult{Status: "fresh"}, nil
	}
	if len(req.KnownDigests) > 0 && len(req.KnownDigests) <= maxKnownThreadDigests {
		var changed []store.Thread
		changedDigests := make(map[string]string)
		orderedIDs := make([]string, len(rows))
		for i := range rows {
			id := rows[i].ID
			orderedIDs[i] = id
			rh := rowDigests[id]
			if known, ok := req.KnownDigests[id]; ok && known == rh {
				continue
			}
			changed = append(changed, rows[i])
			changedDigests[id] = rh
		}
		if len(changed) < len(rows) {
			return ThreadsCatalogSyncResult{
				Status:     "delta",
				Threads:    changed,
				RowDigests: changedDigests,
				OrderedIDs: orderedIDs,
			}, nil
		}
	}
	return ThreadsCatalogSyncResult{
		Status:     "full",
		Threads:    rows,
		RowDigests: rowDigests,
	}, nil
}

// ListArchivedThreads returns every archived thread for the settings panel.
//
//ao:scope threads:read
//ao:route all
func (a *App) ListArchivedThreads() ([]store.Thread, error) {
	return a.threadApplication().ListArchived()
}

// GetThread returns a single thread row.
//
//ao:scope threads:read
//ao:route thread
func (a *App) GetThread(id string) (store.Thread, error) { return a.threadApplication().Get(id) }

// ArchiveThread / UnarchiveThread live in app_thread_archive.go: archiving
// also releases the thread's host resources, which is more than a row flip.

// RenameThread updates the thread title and emits a thread:updated
// event so any other observer (chat header, multi-tab clients, future
// remote viewers) re-renders with the new title without a follow-up
// poll. Mirrors the emit shape used by applyThreadTitleIfCurrent.
//
//ao:scope threads:operate
//ao:route thread
func (a *App) RenameThread(id string, title string) error {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), id)
	if err != nil {
		return err
	}
	defer unlock()
	if err := a.threadApplication().Rename(id, title); err != nil {
		return refuseTakenAssistantName(err)
	}
	a.announceThreadPatch(id, triage.ThreadUpdateEvent{Title: &title})
	a.syncPeerSessionNameAsync(id)
	return nil
}

// MarkThreadRead stamps the thread's last_read_at to at least its latest
// completed turn so the sidebar stops showing a Completed pill. The timestamp
// is owned by the store so the App layer stays free of nowMillis() calls,
// matching ArchiveThread / UpdateTitle etc.
//
// The deadline is the App's to supply. Five seconds matches the store's
// busy_timeout: a wait past that is a wedged writer, and the frontend has
// already patched its own read state optimistically, so returning the error
// beats holding the RPC open.
//
// Broadcasts the stamped row so the other devices' sidebars stop showing the
// pill too. A read whose marker already covers the thread's newest turn
// changes nothing and says nothing, which keeps a settled thread's repeat
// reads off the wire.
//
//ao:scope threads:operate
//ao:route thread
func (a *App) MarkThreadRead(id string) error {
	_, refused, err := a.markThreadsRead([]string{id})
	if err == nil && len(refused) > 0 {
		err = fmt.Errorf("mark thread read %s: %w", id, store.ErrThreadReadRefused)
	}
	return err
}

// MarkThreadReadShown is the read a pane makes while the person can see
// the thread. shownAt is the newest completion, attention flag or error
// time the pane held, all times this computer produced, and the stamp
// never passes it (store.MarkThreadReadShown). When the write runs, news
// timed after shownAt stays unread and a flag raised after it keeps its
// notification. A computer without this method takes
// MarkThreadRead instead (frontend/src/lib/stores/bindings.ts).
//
//ao:scope threads:operate
func (a *App) MarkThreadReadShown(ctx context.Context, threadID string, shownAt int64) error {
	ctx, cancel := context.WithTimeout(ctx, markThreadReadTimeout)
	defer cancel()
	row, changed, flagRead, err := a.threadApplication().MarkReadShown(ctx, threadID, shownAt)
	if err != nil {
		return err
	}
	if changed {
		a.announceThreadIfChanged(triage.ThreadActionFull, row.ID, true)
	}
	if flagRead {
		a.withdrawAttention(threadID)
	}
	return nil
}

// MarkThreadsRead is MarkThreadRead for every thread named, in one call: an
// agent row's or a group's Mark All Read (docs/specs/standing-agents.md
// ruling 31). Repeated ids count once, and a call names at most
// store.MarkThreadsReadLimit threads. The stamps are one store transaction
// that takes no thread lock: each is a single conditional row write whose
// statement itself skips a thread this computer may not change, which is
// what MarkThreadRead's lock and CheckMutable guard. Each changed row is
// announced, and the call returns them; a thread that is gone or not
// changeable here is an error naming it, after the rest are marked.
//
//ao:scope threads:operate
//ao:route home
func (a *App) MarkThreadsRead(ids []string) ([]store.Thread, error) {
	rows, refused, err := a.markThreadsRead(ids)
	if err != nil {
		return nil, err
	}
	if len(refused) > 0 {
		return rows, fmt.Errorf("mark threads read: %d not found or not changeable on this computer: %s",
			len(refused), strings.Join(refused, ", "))
	}
	return rows, nil
}

// markThreadsRead is every read stamp a person asks for (MarkThreadRead,
// MarkThreadsRead), with the deadline MarkThreadRead gives it. It takes no
// thread lock: the stamp's statement itself refuses a thread this computer
// may not change (store.MarkThreadsReadNow), which it returns as refused.
// It announces each row that moved and withdraws the attention notification
// of each pending flag the stamp covered, whichever device read it. A
// presenter that cannot retract a delivered notification (a Windows toast)
// keeps it.
func (a *App) markThreadsRead(ids []string) ([]store.Thread, []string, error) {
	ctx, cancel := context.WithTimeout(a.lifeCtx(), markThreadReadTimeout)
	defer cancel()
	rows, flagsRead, refused, err := a.threadApplication().MarkReadMany(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		a.announceThreadIfChanged(triage.ThreadActionFull, row.ID, true)
	}
	a.withdrawAttention(flagsRead...)
	return rows, refused, nil
}

// MarkThreadUnread stamps last_read_at to zero. NULL is reserved for
// "never tracked" rows that should not flood the sidebar as unread after
// migration; explicit unread uses a concrete old timestamp.
//
//ao:scope threads:operate
//ao:route thread
func (a *App) MarkThreadUnread(id string) error {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), id)
	if err != nil {
		return err
	}
	defer unlock()
	row, changed, err := a.threadApplication().MarkUnread(id)
	if err != nil {
		return err
	}
	a.announceThreadIfChanged(triage.ThreadActionFull, row.ID, changed)
	return nil
}

// PinThread marks the thread as front-burner pinned. Pinned threads sort into
// two manual attention groups above needs-attention.
//
//ao:scope threads:operate
//ao:route thread
func (a *App) PinThread(id string) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), id)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	row, changed, err := a.threadApplication().Pin(id)
	if err != nil {
		return store.Thread{}, err
	}
	a.announceThreadIfChanged(triage.ThreadActionFull, row.ID, changed)
	return row, nil
}

// SetThreadPinGroup moves an already-pinned thread between the front and back
// burners and returns the refreshed row for frontend reconciliation.
//
//ao:scope threads:operate
//ao:route thread
func (a *App) SetThreadPinGroup(id string, group int) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), id)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	row, changed, err := a.threadApplication().SetPinGroup(id, group)
	if err != nil {
		return store.Thread{}, err
	}
	a.announceThreadIfChanged(triage.ThreadActionFull, row.ID, changed)
	return row, nil
}

// UnpinThread clears pinned_at and pin_group and returns the refreshed row.
//
//ao:scope threads:operate
//ao:route thread
func (a *App) UnpinThread(id string) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), id)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	row, changed, err := a.threadApplication().Unpin(id)
	if err != nil {
		return store.Thread{}, err
	}
	a.announceThreadIfChanged(triage.ThreadActionFull, row.ID, changed)
	return row, nil
}

// UpdateThreadModelSelection changes provider + model as one atomic model-menu
// selection. The selected provider/model's remembered profile is applied before
// the thread row is persisted, so SQLite never sees an invalid intermediate
// provider/effort pair such as codex + max. Reselecting after a fallback
// reasserts the requested model on the live session.
//
// The profile carries a runtime mode, so a selection can change the thread's
// access, and one that does is judged as choosing that access through
// UpdateThreadRuntimeMode: a mode that needs threads:autonomy needs it here.
// It holds the thread action lock, which every send and steer takes, from
// the write through the stop of an agy session the new access moves to a
// read-only process (stopAgySessionForReadOnly): nothing reaches the
// unrestricted session once the row says read-only.
//
//ao:scope threads:operate
func (a *App) UpdateThreadModelSelection(ctx context.Context, threadID string, providerName string, model string) (store.Thread, error) {
	unlockAction := a.threadLocks().Lock(threadID)
	defer unlockAction()
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), threadID)
	if err != nil {
		return store.Thread{}, err
	}
	update, err := a.threadApplication().UpdateModelSelection(threadID, providerName, model, func(from, to provider.RuntimeMode) error {
		if err := a.requireAutonomy(ctx, string(to)); err != nil {
			return err
		}
		return a.noteAccessNarrowing(threadID, from, to)
	})
	if err != nil {
		unlock()
		return store.Thread{}, err
	}
	if mode := provider.NormalizeRuntimeMode(update.Thread.RuntimeMode); a.agySessionMustStopForReadOnly(threadID, mode) {
		// The stop's teardown takes the mutation lock for the queue. Nothing
		// has reconciled the new selection yet, so no follow of it can land
		// before the lock is taken again.
		unlock()
		if err := a.stopAgySessionForReadOnly(threadID, mode); err != nil {
			// The session left the registry before its teardown failed, so
			// no send reaches it; the failed cleanup is the thread's to show.
			log.Printf("thread %s: model selection: %v", threadID, err)
			a.emitErrorToThread(threadID, "The model changed and this conversation is now read-only, but its previous agy session did not stop cleanly: "+err.Error())
		}
		if unlock, err = a.threadApplication().LockMutable(a.lifeCtx(), threadID); err != nil {
			return store.Thread{}, err
		}
	}
	// Under the mutation lock: a follow of a mode the session changes on its
	// own takes it too, so it lands after this switch's broadcast and
	// notices (applyClaudePermissionMode).
	defer unlock()
	return a.finishThreadModelUpdate(update)
}

// UpdateThreadReasoningEffort persists the effort tier and reconciles a
// live session (Codex applies it on the next turn without a restart;
// Claude applies it through /effort when available).
//
//ao:scope threads:operate
//ao:route thread
func (a *App) UpdateThreadReasoningEffort(id, effort string) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), id)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	_, changed, err := a.threadApplication().UpdateReasoningEffort(id, effort)
	if err != nil {
		return store.Thread{}, err
	}
	refreshed, err := a.restartSessionIfAffected(id, "effort")
	if err != nil {
		return store.Thread{}, err
	}
	profileErr := a.rememberChatModelProfileFields(refreshed, func(profile *store.ChatModelProfile) {
		profile.ReasoningEffort = refreshed.ReasoningEffort
	})
	// The row broadcast is the row returned, read after the session
	// reconcile: the initiator's optimistic apply and its own echo then
	// carry identical bytes.
	a.announceThreadIfChanged(triage.ThreadActionFull, refreshed.ID, changed)
	return refreshed, profileErr
}

// UpdateThreadFastMode persists the fast-mode boolean and reconciles a
// live session (Codex maps it to the per-turn serviceTier override;
// Claude applies /fast when the session supports it and has the SDK opt-in).
//
//ao:scope threads:operate
//ao:route thread
func (a *App) UpdateThreadFastMode(id string, on bool) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), id)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	_, changed, err := a.threadApplication().UpdateFastMode(id, on)
	if err != nil {
		return store.Thread{}, err
	}
	refreshed, err := a.restartSessionIfAffected(id, "fastMode")
	if err != nil {
		return store.Thread{}, err
	}
	profileErr := a.rememberChatModelProfileFields(refreshed, func(profile *store.ChatModelProfile) {
		profile.FastMode = refreshed.FastMode
	})
	a.announceThreadIfChanged(triage.ThreadActionFull, refreshed.ID, changed)
	return refreshed, profileErr
}

// UpdateThreadBranch persists a branch observed in workspacePath onto every
// thread row currently in that workspace. Does NOT perform the git checkout
// — that flow lives in GitCheckout. This is the narrow metadata binding the
// frontend's observed-branch reconciliation writes through.
//
// The branch is a property of the workspace, not of a thread: two threads on
// one worktree see the same checkout, so writing only the observing thread's
// row leaves the other claiming a branch the working tree left behind.
// Keying the write on the workspace is also what makes it safe to issue
// without a thread lock — a thread that moved since the observation is no
// longer matched. See store.UpdateBranchForWorkspace.
//
// Returns exactly the rows whose branch CHANGED, so the caller syncs only
// what moved. None is the ordinary answer: the frontend writes on every
// attach and the observed branch usually already matches what is cached.
//
// The write matches BOTH the spelling the caller observed and its
// symlink-resolved form, because thread rows carry whichever spelling was
// current when they were created (a worktree cut through a symlinked path
// stores that path) while the observing client knows only its own. Matching
// one of the two left half the rows in a workspace claiming a branch the
// working tree had left behind.
//
// A changed row is broadcast on `thread:updated`. The CALLER heals from the
// return value, but a second client's identical write matches zero rows —
// the first one already moved them — so without the broadcast its panes
// would keep the superseded branch until something else refreshed them. A
// write that changed nothing emits nothing.
//
//ao:scope threads:operate
//ao:route selected
func (a *App) UpdateThreadBranch(workspacePath, branch string) ([]store.Thread, error) {
	rows, err := a.threadApplication().UpdateBranch(workspacePath, branch)
	if err != nil {
		return nil, err
	}
	for index := range rows {
		a.announceThread(triage.ThreadActionFull, rows[index].ID)
	}
	return rows, nil
}

// UpdateThreadContextWindow persists the context window size and
// reconciles a live session (context window is spawn-time config on both
// providers, so this restarts — deferred until the thread is quiet).
//
//ao:scope threads:operate
//ao:route thread
func (a *App) UpdateThreadContextWindow(id string, tokens int) (store.Thread, error) {
	if a.store == nil {
		return store.Thread{}, fmt.Errorf("update context window: store unavailable")
	}
	thread, err := a.store.GetThread(id)
	if err != nil {
		return store.Thread{}, err
	}
	return a.updateThreadContextSettings(id, ContextSettingsUpdate{
		Provider:                   thread.Provider,
		Model:                      thread.Model,
		ContextWindow:              tokens,
		AutoCompactStandardPercent: thread.AutoCompactStandardPercent,
		AutoCompactExtendedPercent: thread.AutoCompactExtendedPercent,
	})
}

// UpdateThreadRuntimeMode persists the runtime mode and reconciles a live
// session (live on both providers, except escalating a Claude session to
// full access — that restarts, deferred until the thread is quiet).
//
//ao:scope threads:operate
//ao:route thread
func (a *App) UpdateThreadRuntimeMode(ctx context.Context, id, mode string) (store.Thread, error) {
	if a.store == nil {
		return store.Thread{}, fmt.Errorf("update runtime mode: store unavailable")
	}
	normalized, err := threadmode.ParseRuntime(mode)
	if err != nil {
		return store.Thread{}, fmt.Errorf("update runtime mode: %w", err)
	}
	if err := a.requireAutonomy(ctx, string(normalized)); err != nil {
		return store.Thread{}, err
	}
	if err := a.applyRuntimeMode(id, normalized); err != nil {
		return store.Thread{}, fmt.Errorf("update runtime mode: %w", err)
	}
	thread, err := a.store.GetThread(id)
	if err != nil {
		return store.Thread{}, err
	}
	return thread, a.rememberChatModelProfileFields(thread, func(profile *store.ChatModelProfile) {
		profile.RuntimeMode = thread.RuntimeMode
	})
}

// UpdateThreadWorkspace persists a new workspace path. Used by the
// EnvPicker to switch a thread between the project root and a worktree
// without creating the worktree itself. Restarts the session if one is
// live because the provider CWD is part of its launch config.
//
//ao:scope threads:operate
//ao:route thread
func (a *App) UpdateThreadWorkspace(id, path string) (store.Thread, error) {
	return a.switchThreadWorkspace(id, path)
}

// UpdateThreadMode updates the thread's mode and returns the refreshed
// row. Rejects unknown modes with a clear error message so the frontend
// can surface it verbatim.
//
// Active Claude sessions apply chat/plan changes immediately through
// set_permission_mode. Codex reads the persisted mode on the next turn/start.
// Modes that cannot be applied to the live session emit NeedsReconnect=true.
// The persisted row is always updated regardless.
//
//ao:scope threads:autonomy
func (a *App) UpdateThreadMode(threadID string, mode string) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), threadID)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	update, err := a.threadApplication().UpdateMode(threadID, mode)
	if err != nil {
		return store.Thread{}, err
	}
	needsReconnect := false
	sess, sessionActive := a.sessionManager().get(threadID)
	if sessionActive {
		needsReconnect = a.applyActiveModeChange(threadID, sess, provider.NormalizeInteractionMode(update.Mode))
	}
	a.emitEvent(threadModeChangedChannel.With(ThreadModeChangedEvent{
		ThreadID: threadID, Mode: update.Mode, NeedsReconnect: needsReconnect,
	}))
	return update.Thread, nil
}

// RegenerateThreadTitle starts a re-title of an existing thread from its
// conversation so far. It acknowledges as soon as the run is under way;
// the outcome arrives on `thread:title_generation`, and the new title
// itself on `thread:updated` when the swap lands.
//
// Asynchronous on purpose. A generation is up to two provider attempts
// of threadtitle.Timeout each, against a transport client timeout of
// 60s: the synchronous form was guaranteed to be abandoned by the caller
// while the backend kept running, and the abandoned caller re-enabled
// its button and stacked retries on top.
//
// An unknown thread is the only synchronous failure. Everything else —
// an empty thread, a model that produced nothing better, a rename that
// won the compare-and-swap, a provider failure — is reported on the
// completion event. A regeneration asked for while one is already
// running for this thread joins it: the running generation's completion
// event is the answer for both callers.
//
//ao:scope threads:operate
func (a *App) RegenerateThreadTitle(threadID string) error {
	return a.threadTitleApplication().Regenerate(threadID)
}

// finishThreadModelUpdate is the shared tail of the three model-selection
// bindings: reconcile the live session, then broadcast the row those bindings
// return. Re-selecting after a fallback reasserts the requested model through
// the same live path, even though the durable selection did not change.
func (a *App) finishThreadModelUpdate(update threadapp.ModelUpdate) (store.Thread, error) {
	reassertModel := !update.SelectionChanged() && a.hasModelFallback(update.Thread.ID)
	if !update.SelectionChanged() && !reassertModel {
		return update.Thread, a.rememberChatModelProfileFields(update.Thread, nil)
	}
	a.reconcileSessionConfig(update.Thread.ID, reassertModel)
	// The override that matches is chosen by model, so the prompt the next
	// start would use can move with it.
	a.reconcileStalePromptSession(update.Thread.ID)
	updated, err := a.threadApplication().Get(update.Thread.ID)
	if err != nil {
		return store.Thread{}, err
	}
	profileErr := a.rememberChatModelProfileFields(updated, nil)
	a.announceThreadIfChanged(triage.ThreadActionFull, updated.ID, update.SelectionChanged())
	a.noticeClaudeAutoRestored(update, updated)
	return updated, profileErr
}
