package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// threadToolsApp implements threadtools.App over this process's store,
// session manager and catalogs.
//
// It is an unexported adapter on purpose: an exported method on *App
// becomes a candidate RPC, and none of these belong on the wire. Every
// method here answers for THIS computer only; cross-computer reach is the
// Peer half, which this phase does not serve.
type threadToolsApp struct{ app *App }

func (a *App) threadToolsAdapter() threadtools.App { return a.threadTools() }

// threadTools is the same adapter as its concrete type, for the app's own
// code that calls what the threadtools.App contract does not name.
func (a *App) threadTools() threadToolsApp { return threadToolsApp{app: a} }

// localThread reads one thread this computer owns, refusing a thread it
// gave away with the same not-found code a missing row gets. The code is
// what threadtools turns into the model-facing refusal.
func (t threadToolsApp) localThread(threadID string) (store.Thread, error) {
	thread, err := t.app.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, threadToolsNotFound(threadID)
	}
	if thread.ForkPreparing {
		return store.Thread{}, errorsx.Public(threadtools.CodeInvalidRequest,
			"This fork is still being prepared. Try again once it appears in thread_search.", store.ErrForkPreparing)
	}
	if err := t.app.store.CheckThreadTransferAccess(threadID); err != nil {
		var moved *store.ThreadTransferError
		if errors.As(err, &moved) && moved.Moved {
			name, id := t.threadToolsBackendName(moved.BackendID)
			return store.Thread{}, errorsx.Public(threadtools.CodeNotFound,
				fmt.Sprintf("Thread %s moved to %s.", threadID, threadtools.NameOfComputer(threadtools.Computer{ID: id, Name: name})), nil)
		}
		if errors.As(err, &moved) {
			return store.Thread{}, threadToolsNotFound(threadID)
		}
		return store.Thread{}, err
	}
	return thread, nil
}

func threadToolsNotFound(threadID string) error {
	return errorsx.Public(threadtools.CodeNotFound, fmt.Sprintf("No thread %s on this computer.", threadID), nil)
}

func (t threadToolsApp) Thread(_ context.Context, threadID string) (threadtools.Thread, error) {
	thread, err := t.localThread(threadID)
	if err != nil {
		return threadtools.Thread{}, err
	}
	return t.projectThread(thread), nil
}

// projectThread turns one store row into the tools' DTO.
func (t threadToolsApp) projectThread(thread store.Thread) threadtools.Thread {
	return t.newThreadProjector().thread(thread)
}

// threadProjector renders store rows as the tools' DTO, resolving the two
// names the model reads beside their ids once per id rather than once per
// row: a search page is usually a handful of projects and groups over
// dozens of rows, and the `state` filter reads far more rows than it keeps.
//
// A name is decoration on a row whose id is already correct, so a lookup
// that fails is logged and leaves the name empty rather than failing the
// page. It is cached per page: a projector lives for one call.
type threadProjector struct {
	app      *App
	projects map[string]string
	groups   map[string]string
}

func (t threadToolsApp) newThreadProjector() *threadProjector {
	return &threadProjector{app: t.app, projects: map[string]string{}, groups: map[string]string{}}
}

func (p *threadProjector) projectName(projectID string) string {
	if name, ok := p.projects[projectID]; ok {
		return name
	}
	name := ""
	if project, err := p.app.store.GetProject(projectID); err != nil {
		log.Printf("thread tools: read project %s: %v", projectID, err)
	} else {
		name = project.Name
	}
	p.projects[projectID] = name
	return name
}

// assistant names the assistant whose current thread this is, with its
// role line read now. A record or role that cannot be read is logged and
// left out of the row rather than failing the read.
func (p *threadProjector) assistant(thread store.Thread) *threadtools.Assistant {
	if thread.AgentID == "" {
		return nil
	}
	out := &threadtools.Assistant{ID: thread.AgentID, Name: thread.Title}
	agent, found, err := p.app.store.GetAgent(thread.AgentID)
	if err != nil || !found {
		if err != nil {
			log.Printf("thread tools: read assistant %s: %v", thread.AgentID, err)
		}
		return out
	}
	role, err := p.app.assistantRoles().Role(agent.Home)
	if err != nil {
		log.Printf("thread tools: read the role line of assistant %s from %s: %v", agent.ID, agent.Home, err)
	}
	out.Role = role
	return out
}

func (p *threadProjector) groupName(groupID string) string {
	if name, ok := p.groups[groupID]; ok {
		return name
	}
	name := ""
	if group, err := p.app.store.GetThreadGroup(groupID); err != nil {
		log.Printf("thread tools: read thread group %s: %v", groupID, err)
	} else {
		name = group.Name
	}
	p.groups[groupID] = name
	return name
}

func (p *threadProjector) thread(thread store.Thread) threadtools.Thread {
	out := threadtools.Thread{
		ID:            thread.ID,
		Title:         thread.Title,
		ProjectID:     thread.ProjectID,
		Provider:      thread.Provider,
		Model:         thread.Model,
		Effort:        thread.ReasoningEffort,
		Mode:          thread.Mode,
		RuntimeMode:   thread.RuntimeMode,
		WorkspacePath: thread.WorkspacePath,
		Branch:        thread.Branch,
		GroupID:       thread.GroupID,
		Archived:      thread.Archived,
		Unread:        threadUnread(thread),
		LastActivity:  threadLastActivity(thread),
		Assistant:     p.assistant(thread),
		SpawnedBy:     thread.SpawnedByThreadID,

		HasOpenTurn:               thread.HasOpenTurn,
		HasIncompleteTurn:         thread.HasIncompleteTurn,
		HasFailedTurn:             thread.HasFailedTurn,
		HasActionableProposedPlan: thread.HasActionableProposedPlan,
		WorktreeSetupState:        thread.WorktreeSetupState,
	}
	if thread.WorktreePath != "" {
		out.WorkspacePath = thread.WorktreePath
	}
	if thread.ProjectID != "" {
		out.Project = p.projectName(thread.ProjectID)
	}
	if thread.GroupID != "" {
		out.Group = p.groupName(thread.GroupID)
	}
	out.Pin = threadPin(thread.PinnedAt, thread.PinGroup)
	return out
}

// threadPin names the pin tier the sidebar shows. A thread with no
// pinned_at is not pinned at all, whatever pin_group holds.
func threadPin(pinnedAt *int64, pinGroup *int) string {
	if pinnedAt == nil {
		return ""
	}
	if pinGroup != nil && *pinGroup == store.PinGroupBack {
		return threadtools.PinBack
	}
	return threadtools.PinFront
}

// threadUnread mirrors the frontend's hasUnread: the activity clock is the
// latest completed turn, and a row that was never read counts as read.
func threadUnread(thread store.Thread) bool {
	if thread.LatestTurnCompletedAt == nil || thread.LastReadAt == nil {
		return false
	}
	return *thread.LatestTurnCompletedAt > *thread.LastReadAt
}

func threadLastActivity(thread store.Thread) int64 {
	if thread.LatestTurnCompletedAt != nil && *thread.LatestTurnCompletedAt > 0 {
		return *thread.LatestTurnCompletedAt
	}
	return thread.UpdatedAt
}

// LiveState projects what the thread waits on (threadWaitingOn) onto the
// four facts the state derivation reads. A thread with no session and no
// open async question yields the zero value.
func (t threadToolsApp) LiveState(_ context.Context, threadID string) (threadtools.LiveState, error) {
	return t.app.threadWaitingOn(threadID).live, nil
}

// threadWaiting is what a thread waits on now, from what the app holds in
// memory, no store read: the triage snapshot, its live state, and what
// blocks it on someone, "approval" or "question", with its first line and
// the route its prompt took, nil when that is the person.
type threadWaiting struct {
	snapshot   triage.LiveStateSnapshot
	live       threadtools.LiveState
	on, detail string
	route      *provider.PromptRoute
}

// routedTo names the thread the prompt it waits on went to, empty when the
// person owns it.
func (w threadWaiting) routedTo() string { return promptRouteTitle(w.route) }

// promptRouteTitle names the thread a prompt is routed to, with the paired
// computer that holds it, empty for the person's.
func promptRouteTitle(route *provider.PromptRoute) string {
	switch {
	case route == nil:
		return ""
	case route.ComputerName != "":
		return route.Title + " on " + route.ComputerName
	}
	return route.Title
}

// threadWaitingOn is the one answer to what a thread waits on, which its
// Agents row, its worker liveness, thread_status and thread_search, and a
// paired computer's status answer all read. A session's prompts come first;
// a Codex async question, which outlives its session, counts as one
// question to its recipient only while no turn runs and nothing is queued:
// a turn or a queued message outranks a question asked in the background.
// A queued message is one anywhere in the queue's handoff chain
// (queueSnapshotForThread): a batch the dispatcher holds, waiting for the
// thread's action lock or a delete's decision, has left triage's queue.
func (a *App) threadWaitingOn(threadID string) threadWaiting {
	var waiting threadWaiting
	if a.triageRouter() != nil {
		waiting.snapshot = a.triageRouter().LiveStateSnapshotForThread(threadID)
	}
	waiting.live = threadToolsLiveState(waiting.snapshot)
	if !waiting.live.PendingSends && a.flushQueueHolds(threadID) {
		waiting.live.PendingSends = true
	}
	waiting.on, waiting.detail, waiting.route = threadAgentBlockedOn(waiting.snapshot)
	if waiting.on != "" || waiting.live.ActiveTurn || waiting.live.PendingSends {
		return waiting
	}
	if detail, route, asking := a.asyncQuestionBlocked(threadID); asking {
		waiting.live.PendingUserInputs = 1
		waiting.on, waiting.detail, waiting.route = "question", clipLine(detail), route
	}
	return waiting
}

// routedToAsker names the thread on the asking device's computer that the
// prompt threadID waits on went to: the thread's link (store.SpawnOwnerOf)
// names device, and the route names the link's source thread. It is ""
// for a route to a thread here, a prompt the person owns, and a link of
// another device. A row is routed to its own caller only when this is the
// row's caller thread; the row of another thread there names this one.
func (a *App) routedToAsker(threadID string, route *provider.PromptRoute, device string) (string, error) {
	if route == nil || device == "" {
		return "", nil
	}
	owner, found, err := a.store.SpawnOwnerOf(threadID)
	if err != nil {
		return "", fmt.Errorf("read the owner of thread %s: %w", threadID, err)
	}
	if !found || owner.ComputerID == "" || owner.DeviceID != device || owner.ThreadID != route.ThreadID {
		return "", nil
	}
	return owner.ThreadID, nil
}

// threadToolsLiveState projects one live snapshot, for a reader that also
// wants the snapshot's prompts.
func threadToolsLiveState(snapshot triage.LiveStateSnapshot) threadtools.LiveState {
	return threadtools.LiveState{
		ActiveTurn:        snapshot.ActiveTurn != nil,
		PendingSends:      len(snapshot.QueueItems)+len(snapshot.FlushedItems) > 0 || snapshot.TurnOwed,
		PendingApprovals:  len(snapshot.Interactive.Approvals),
		PendingUserInputs: len(snapshot.Interactive.UserInputs),
	}
}

// ResolveThreadRef matches a full id, an assistant's name or a prefix
// against this computer's threads, as the thread that called the tools may
// see them.
func (t threadToolsApp) ResolveThreadRef(ctx context.Context, ref string) (threadtools.Resolution, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return threadtools.Resolution{}, nil
	}
	caller, _ := threadtools.CallerFrom(ctx)
	// A thread this computer handed away is a move, not a miss, and the
	// transfer record is the only place that says so.
	if err := t.app.store.CheckThreadTransferAccess(ref); err != nil {
		var moved *store.ThreadTransferError
		if !errors.As(err, &moved) {
			return threadtools.Resolution{}, err
		}
		if moved.Moved {
			name, id := t.threadToolsBackendName(moved.BackendID)
			return threadtools.Resolution{MovedTo: id, MovedToName: name}, nil
		}
	}
	if thread, err := t.app.store.GetThread(ref); err == nil {
		visible, err := t.threadVisibleToTools(thread, caller.ThreadID)
		if err != nil {
			return threadtools.Resolution{}, err
		}
		if !visible {
			return threadtools.Resolution{}, nil
		}
		// A thread under an assistant is no address while assistants are
		// off: the caller is told why rather than that nothing matched.
		if paused, err := t.app.pausedAssistantThread(thread.ID); err != nil {
			return threadtools.Resolution{}, err
		} else if paused {
			return threadtools.Resolution{}, t.app.assistantsOffFor(ctx)
		}
		return threadtools.Resolution{Matches: []threadtools.Candidate{{ThreadID: thread.ID, Title: thread.Title}}}, nil
	}
	candidates, err := t.assistantCandidates(ref)
	if err != nil {
		return threadtools.Resolution{}, err
	}
	if len(candidates) > 0 && t.app.assistantsPaused() {
		return threadtools.Resolution{}, t.app.assistantsOffFor(ctx)
	}
	if len(ref) < threadtools.MinPrefixLen {
		return threadtools.Resolution{Matches: candidates}, nil
	}
	prefixed, err := t.prefixCandidates(ref, caller.ThreadID)
	if err != nil {
		return threadtools.Resolution{}, err
	}
	for _, candidate := range prefixed {
		if len(candidates) == threadtools.MaxResolutionCandidates {
			break
		}
		if !slices.ContainsFunc(candidates, func(named threadtools.Candidate) bool { return named.ThreadID == candidate.ThreadID }) {
			candidates = append(candidates, candidate)
		}
	}
	return threadtools.Resolution{Matches: candidates}, nil
}

// assistantCandidates are this computer's assistants whose name ref is,
// each as its current thread. Names are unique per computer, so there is
// at most one unless a rename raced the check.
func (t threadToolsApp) assistantCandidates(ref string) ([]threadtools.Candidate, error) {
	assistants, err := t.app.store.ListAssistants()
	if err != nil {
		return nil, err
	}
	var out []threadtools.Candidate
	for _, assistant := range assistants {
		if store.SameAssistantName(assistant.Name, ref) {
			out = append(out, threadtools.Candidate{ThreadID: assistant.Agent.ThreadID, Title: assistant.Name, Assistant: assistant.Name})
		}
	}
	return out, nil
}

// prefixCandidates asks the store for the threads whose id starts with
// ref, in id order, and keeps the ones this caller may see.
//
// The store answers every mode, so the scratch rule is applied here; it
// can drop rows, which is why the lookup asks for more ids than the
// answer holds. The over-fetch is what bounds the walk: a prefix matching
// more than that is ambiguous several times over, and the refusal the
// candidates render says so with the rows it has.
func (t threadToolsApp) prefixCandidates(ref, callerThreadID string) ([]threadtools.Candidate, error) {
	rows, err := t.app.store.ResolveThreadPrefix(ref, threadToolsPrefixScan)
	if err != nil {
		return nil, err
	}
	var matches []threadtools.Candidate
	for _, thread := range rows {
		visible, err := t.threadVisibleToTools(thread, callerThreadID)
		if err != nil {
			return nil, err
		}
		if !visible {
			continue
		}
		if paused, err := t.app.pausedAssistantThread(thread.ID); err != nil {
			return nil, err
		} else if paused {
			continue
		}
		matches = append(matches, threadtools.Candidate{ThreadID: thread.ID, Title: thread.Title})
		if len(matches) == threadtools.MaxResolutionCandidates {
			break
		}
	}
	return matches, nil
}

// threadToolsPrefixScan is how many id-ordered rows one prefix lookup
// reads to fill MaxResolutionCandidates visible ones.
const threadToolsPrefixScan = 4 * threadtools.MaxResolutionCandidates

// threadVisibleToTools answers what resolution asks of a row the id lookup
// returned: hidden workflow threads are reachable, a thread this computer
// gave away or is in the middle of giving away is gone, and a scratch
// thread belongs to the one thread whose `thread_ask` minted it.
//
// A fork answering someone else's ask is that agent's private context and
// is mid-turn besides, so another caller may neither read it nor send to
// it; a `/side-chat` fork is the person's and belongs to no caller at all.
//
// The search and the listing do not come through here: their rules are
// store filters, so a page never drops a row it read.
func (t threadToolsApp) threadVisibleToTools(thread store.Thread, callerThreadID string) (bool, error) {
	if thread.ForkPreparing {
		return false, nil
	}
	if err := t.app.store.CheckThreadTransferAccess(thread.ID); err != nil {
		var moved *store.ThreadTransferError
		if errors.As(err, &moved) {
			return false, nil
		}
		return false, err
	}
	if thread.Mode != threadmode.ModeScratch {
		return true, nil
	}
	owner, scratch, err := t.app.store.ScratchThreadCaller(thread.ID)
	if err != nil {
		return false, err
	}
	return scratch && owner != "" && owner == callerThreadID, nil
}

// threadToolsBackendName names the computer a moved thread went to. An
// unknown backend id is still worth reporting: the id is what a later
// pairing will match.
func (t threadToolsApp) threadToolsBackendName(backendID string) (name, id string) {
	row, paired := t.threadToolsPairing(backendID)
	if !paired {
		if backendID == "" {
			return "", ""
		}
		return "", backendID
	}
	return attachedLabel(row), row.ID
}

// attachedLabel is what a pairing calls its computer: the person's nickname,
// else the computer's own name.
func attachedLabel(row attachedbackends.Attached) string {
	if row.Nickname != "" {
		return row.Nickname
	}
	return row.Name
}

// requestComputerName names the computer a request went to as the person
// knows it: by its current name while a pairing with it is held, else by the
// name the request kept, its name at admission or, for a request from before
// names were kept, its last name, which the end of the pairing wrote.
func (t threadToolsApp) requestComputerName(row store.ThreadRequest) (name, id string) {
	held, paired := t.threadToolsPairing(row.TargetComputerID)
	if !paired {
		return row.TargetComputerName, row.TargetComputerID
	}
	return attachedLabel(held), held.ID
}

// threadToolsPairing finds the pairing for a computer id, the backend id
// that computer calls itself by, which is also the id this computer files
// it under. Its second result is the directional reach answer, so a caller
// can tell an unknown computer from one with no name.
func (t threadToolsApp) threadToolsPairing(backendID string) (attachedbackends.Attached, bool) {
	row, paired, err := t.pairing(backendID)
	if err != nil {
		log.Printf("thread tools: read pairing %s: %v", backendID, err)
		return attachedbackends.Attached{}, false
	}
	return row, paired
}

// remoteDestination reports whether a destination id names another
// computer.
//
// A resolved target stamps the owning computer onto every row in the paired
// shape, this computer included, so a thread on this computer reaches the
// adapter carrying this computer's own id. Forwarding that would ask the
// pairing set for a peer it never holds, because a computer is not paired
// with itself.
func (t threadToolsApp) remoteDestination(computerID string) bool {
	if computerID == "" {
		return false
	}
	self, _ := t.app.backendIdentity()
	return computerID != self
}

// threadToolsProviders are the providers a thread tool spawn can run on,
// in the order thread_options and the guide list them.
var threadToolsProviders = func() []string {
	kinds := provider.StandaloneProviders()
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, string(k))
	}
	return out
}()

// Catalog answers thread_options from the catalogs the app already keeps.
func (t threadToolsApp) Catalog(ctx context.Context, q threadtools.CatalogQuery) (threadtools.Catalog, error) {
	catalog := threadtools.Catalog{Reachable: true, OS: threadToolsOS()}
	for _, name := range threadToolsProviders {
		if q.What == threadtools.OptionsProjects || q.What == threadtools.OptionsGroups {
			break
		}
		if q.Provider != "" && q.Provider != name {
			continue
		}
		// A provider the person turned off, or whose binary is not on
		// this computer, is not offered: an agent is never told to spawn
		// on it, and no profile on it is listed here.
		if !t.app.providerOffered(name) {
			continue
		}
		option, err := t.providerOption(name)
		if err != nil {
			// A provider whose catalog probe failed is still installed;
			// dropping it would read as "this computer has no Codex".
			// The entry stands with an empty model list, which is what
			// the renderer reports, and the cause is logged here.
			log.Printf("thread tools: model catalog for %s: %v", name, err)
			option = threadtools.ProviderOption{ID: name, Name: threadToolsProviderName(name), Models: []threadtools.ModelOption{}}
		}
		catalog.Providers = append(catalog.Providers, option)
	}
	if q.What == threadtools.OptionsModels {
		return catalog, nil
	}
	projects, err := t.projectOptions(ctx, q.ProjectID, q.What != threadtools.OptionsGroups)
	if err != nil {
		return threadtools.Catalog{}, err
	}
	catalog.Projects = projects
	return catalog, nil
}

// providerOption answers thread_options for one provider: the models it
// offers a new thread, and apart from them (ProviderUnlisted) the ones it still runs
// for a thread already on them, which a spawn resolves against too.
func (t threadToolsApp) providerOption(name string) (threadtools.ProviderOption, error) {
	models, err := t.app.modelCatalog(name)
	if err != nil {
		return threadtools.ProviderOption{}, err
	}
	return providerOptionOf(name, models), nil
}

// providerOptionOf is one provider's model catalog as thread tools read it.
func providerOptionOf(name string, models provider.ModelCatalog) threadtools.ProviderOption {
	option := threadtools.ProviderOption{ID: name, Name: threadToolsProviderName(name), Models: []threadtools.ModelOption{}}
	for _, model := range models.Models {
		entry := threadtools.ModelOption{Slug: model.Slug, Name: model.Name, Source: string(models.Provenance)}
		for _, effort := range model.ReasoningEfforts {
			entry.Efforts = append(entry.Efforts, effort.Slug)
			if effort.Default {
				entry.DefaultEffort = effort.Slug
			}
		}
		for _, window := range model.ContextWindows {
			if window.Default || entry.ContextWindow == 0 {
				entry.ContextWindow = window.Tokens
			}
		}
		if model.ProviderUnlisted {
			option.Unlisted = append(option.Unlisted, entry)
			continue
		}
		option.Models = append(option.Models, entry)
	}
	for _, model := range models.Models {
		if model.IsDefault && !model.ProviderUnlisted {
			option.DefaultModel = model.Slug
			break
		}
	}
	if option.DefaultModel == "" && len(option.Models) > 0 {
		option.DefaultModel = option.Models[0].Slug
	}
	return option
}

func threadToolsProviderName(name string) string {
	switch name {
	case string(provider.Claude):
		return "Claude Code"
	case string(provider.Codex):
		return "Codex"
	case string(provider.Agy):
		return "Antigravity"
	}
	return name
}

// requireToolProject checks that the project a thread tool call names by id
// exists here. A miss is the refusal that lists this computer's projects
// beside the id the call passed, so a mistyped character shows; any other
// failure is the store's and is returned as it is. The tools layer has
// already turned a name or slug into an id (threadtools.ResolveProject).
func (t threadToolsApp) requireToolProject(ctx context.Context, projectID string) error {
	_, err := t.app.store.GetProjectContext(ctx, projectID)
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	projects, listErr := t.app.store.ListProjects()
	if listErr != nil {
		return errors.Join(err, listErr)
	}
	candidates := make([]threadtools.RefCandidate, 0, len(projects))
	for _, project := range projects {
		candidates = append(candidates, threadtools.RefCandidate{ID: project.ID, Name: project.Name, Slug: project.Slug})
	}
	where := "this computer"
	if threadtools.Forwarded(ctx) {
		// The model reads this on the computer that forwarded the call,
		// where "this computer" is another one.
		where = cmp.Or(t.app.backendDisplayName(), "the computer it was sent to")
	}
	return threadtools.ProjectNotFound(projectID, candidates, where, err)
}

// projectOptions lists this computer's projects with the workspaces and
// groups a spawn can name. Workspaces are each project's checkouts as git
// lists them, the list the sidebar's picker shows, so a worktree made
// outside the app is listed too. A project whose checkouts cannot be read
// keeps its root and says why.
//
// withWorkspaces false skips the worktree listing for an answer that names
// only groups.
func (t threadToolsApp) projectOptions(ctx context.Context, projectID string, withWorkspaces bool) ([]threadtools.ProjectOption, error) {
	projects, err := t.app.store.ListProjects()
	if err != nil {
		return nil, err
	}
	groups, err := t.app.store.ListThreadGroups()
	if err != nil {
		return nil, err
	}
	out := []threadtools.ProjectOption{}
	for _, project := range projects {
		if projectID != "" && project.ID != projectID {
			continue
		}
		if project.Archived {
			continue
		}
		option := threadtools.ProjectOption{ID: project.ID, Name: project.Name, Slug: project.Slug, Path: project.Path}
		option.Workspaces = []threadtools.WorkspaceOption{{Path: project.Path}}
		if withWorkspaces {
			worktrees, err := t.app.gitCore().ListWorktreesContext(ctx, project.Path)
			if err != nil {
				option.WorktreesError = err.Error()
			}
			for _, worktree := range worktrees {
				if gitops.SameFilesystemPath(worktree.Path, project.Path) {
					continue
				}
				option.Workspaces = append(option.Workspaces, threadtools.WorkspaceOption{Path: worktree.Path, Branch: worktree.Branch, Worktree: true})
			}
		}
		for _, group := range groups {
			if group.ProjectID != project.ID {
				continue
			}
			option.Groups = append(option.Groups, threadtools.GroupOption{ID: group.ID, Name: group.Name})
		}
		out = append(out, option)
	}
	return out, nil
}

// SearchThreads answers the ranked search and the plain listing.
//
// Every filter but one is a store filter: provider, project, archived,
// since, spawned-by, the hidden-mode rules and the transfer rule are SQL
// terms, so LIMIT and OFFSET count the rows this method returns and the
// cursor threadtools mints out of them continues the same page. The
// exception is `state`, which is derived from the live router and has no
// column at all.
func (t threadToolsApp) SearchThreads(ctx context.Context, q threadtools.SearchQuery) (threadtools.SearchPage, error) {
	indexing, err := t.app.store.SearchIndexing()
	if err != nil {
		return threadtools.SearchPage{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = threadtools.DefaultSearchLimit
	}
	page := threadtools.SearchPage{Indexing: indexing}
	search := t.searchIndex
	if strings.TrimSpace(q.Query) == "" {
		search = t.listThreads
	}
	rows, more, err := search(ctx, q, limit)
	if err != nil {
		return threadtools.SearchPage{}, err
	}
	if err := t.attachLastMessages(rows); err != nil {
		return threadtools.SearchPage{}, err
	}
	page.Rows, page.More = rows, more
	return page, nil
}

// attachLastMessages reads who spoke last in each thread of a page, in one
// statement whatever the page holds, after the page is settled: a `state`
// filter reads far more threads than it keeps.
func (t threadToolsApp) attachLastMessages(rows []threadtools.Hit) error {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if !slices.Contains(ids, row.Thread.ID) {
			ids = append(ids, row.Thread.ID)
		}
	}
	messages, err := t.app.store.ListThreadLastMessages(ids, "")
	if err != nil {
		return err
	}
	for index := range rows {
		message, ok := messages[rows[index].Thread.ID]
		if !ok {
			continue
		}
		role := "assistant"
		if message.Kind == "user_text" {
			role = "user"
			if message.Agent {
				role = "agent"
			}
		}
		rows[index].LastMessage = &threadtools.LastMessage{Role: role, At: message.At, Tail: message.Tail, Clipped: message.Clipped}
	}
	return nil
}

// threadGroupIDs resolves a group filter on this computer: an id, or every
// group whose name matches it case-insensitively, whichever project owns
// it. A filter that names no group here is refused, because answering "no
// threads" would read as an empty group.
func (t threadToolsApp) threadGroupIDs(ref string) ([]string, error) {
	groups, err := t.app.store.ListThreadGroups()
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, group := range groups {
		if group.ID == ref || strings.EqualFold(strings.TrimSpace(group.Name), ref) {
			ids = append(ids, group.ID)
		}
	}
	if len(ids) == 0 {
		return nil, errorsx.Public(threadtools.CodeInvalidRequest,
			fmt.Sprintf("There is no thread group %q on this computer. thread_options with what groups lists them.", ref), nil)
	}
	return ids, nil
}

// threadSearchScanCap and threadSearchScanPage bound the walk a `state`
// filter forces: the live state of a thread is not a stored column, so
// the rows it rejects can only be found by reading them. A page that
// stops at the cap reports More, which is how the model learns to narrow
// the query rather than page forever; More is therefore true both when
// rows remain and when the scan gave up looking for them.
//
// Without a `state` filter neither applies: the store's own offset is the
// page boundary and nothing is scanned past it.
const (
	threadSearchScanCap  = 4000
	threadSearchScanPage = 200
)

// threadToolsFilter renders the store filter both halves share. Kinds is
// a search-only field; the listing ignores it.
//
// The scratch set is the calling thread's own: Server.Call stamps the
// caller on the context, and a forwarded call carries the thread it came
// from, which is the same id the receipt on this computer records.
func (t threadToolsApp) threadToolsFilter(ctx context.Context, q threadtools.SearchQuery) (store.ThreadSearchFilter, error) {
	caller, _ := threadtools.CallerFrom(ctx)
	// Assistants turned off are listed to nobody, and asking for them is
	// refused (app_assistants_switch.go).
	paused := t.app.assistantsPaused()
	if paused && q.Agents {
		return store.ThreadSearchFilter{}, t.app.assistantsOffFor(ctx)
	}
	scratch, err := t.app.store.ListCallerScratchThreadIDs(caller.ThreadID)
	if err != nil {
		return store.ThreadSearchFilter{}, err
	}
	filter := store.ThreadSearchFilter{
		ProjectID:             q.ProjectID,
		Provider:              q.Provider,
		Archived:              q.Archived,
		SinceUnixMs:           q.SinceUnixMs,
		SpawnedBy:             q.SpawnedBy,
		Agents:                q.Agents,
		ExceptUnderAssistants: paused,
		ScratchThreadIDs:      scratch,
	}
	if q.ThreadID != "" {
		filter.ThreadIDs = []string{q.ThreadID}
	}
	if q.Kind != "" {
		filter.Kinds = []string{q.Kind}
	}
	if q.Group != "" {
		ids, err := t.threadGroupIDs(q.Group)
		if err != nil {
			return store.ThreadSearchFilter{}, err
		}
		filter.GroupIDs = ids
	}
	return filter, nil
}

// threadToolsPage assembles one page from a filtered store listing.
//
// The offset threadtools pages by counts the rows a caller RECEIVED, so
// every rule that can reject a row has to be in the store filter: a page
// that read a row and then dropped it would leave the next page's offset
// pointing one row short, which repeats the tail of the page before it.
// The single exception is `state`, and the walk below pays for it.
//
// With no `state` filter the store's LIMIT and OFFSET are the page, and
// one extra row answers More without reading a second page. The only row
// this half can still drop is a thread deleted between the index query and
// the read behind it, which is a row the next query no longer returns
// either, so the offset stays aligned.
//
// A `state` filter has no column to match, so the only way to find the
// rows it rejects is to read them. The walk then pages the store itself,
// skips the caller's offset over the rows that SURVIVED the filter, and
// gives up at threadSearchScanCap with More set. More is exact otherwise:
// it is reported once a surviving row past the page has been seen.
func threadToolsPage[Row any](
	ctx context.Context,
	q threadtools.SearchQuery,
	limit int,
	filter store.ThreadSearchFilter,
	fetch func(store.ThreadSearchFilter) ([]Row, error),
	project func(Row) (threadtools.Hit, bool, error),
) ([]threadtools.Hit, bool, error) {
	if q.State == "" {
		filter.Limit, filter.Offset = limit+1, q.Offset
		source, err := fetch(filter)
		if err != nil {
			return nil, false, err
		}
		more := len(source) > limit
		if more {
			source = source[:limit]
		}
		rows := make([]threadtools.Hit, 0, len(source))
		for _, row := range source {
			hit, keep, err := project(row)
			if err != nil {
				return nil, false, err
			}
			if keep {
				rows = append(rows, hit)
			}
		}
		return rows, more, nil
	}

	filter.Limit = threadSearchScanPage
	rows := make([]threadtools.Hit, 0, limit)
	skipped, scanned := 0, 0
	for offset := 0; scanned < threadSearchScanCap; offset += filter.Limit {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		filter.Offset = offset
		source, err := fetch(filter)
		if err != nil {
			return nil, false, err
		}
		if len(source) == 0 {
			return rows, false, nil
		}
		scanned += len(source)
		for _, row := range source {
			hit, keep, err := project(row)
			if err != nil {
				return nil, false, err
			}
			if !keep {
				continue
			}
			if skipped < q.Offset {
				skipped++
				continue
			}
			if len(rows) == limit {
				return rows, true, nil
			}
			rows = append(rows, hit)
		}
		if len(source) < filter.Limit {
			return rows, false, nil
		}
	}
	return rows, true, nil
}

func (t threadToolsApp) searchIndex(ctx context.Context, q threadtools.SearchQuery, limit int) ([]threadtools.Hit, bool, error) {
	filter, err := t.threadToolsFilter(ctx, q)
	if err != nil {
		return nil, false, err
	}
	rows := t.newSearchRows()
	return threadToolsPage(ctx, q, limit, filter,
		func(filter store.ThreadSearchFilter) ([]store.ThreadSearchHit, error) {
			hits, err := t.searchHits(q, filter)
			if err != nil {
				return nil, err
			}
			return hits, rows.load(hits)
		},
		func(hit store.ThreadSearchHit) (threadtools.Hit, bool, error) {
			row, keep, err := rows.hit(ctx, hit.ThreadID, q)
			if err != nil || !keep {
				return threadtools.Hit{}, false, err
			}
			out := *row
			out.ItemID, out.Snippet = hit.ItemID, hit.Snippet
			return out, true, nil
		})
}

// searchRows resolves the threads one ranked page names. The index answers
// in ITEM rows, so a thread arrives once per matching item: its row is read
// once per page in a single batched query, and its projection once per
// thread.
type searchRows struct {
	tools threadToolsApp
	names *threadProjector
	// threads holds every id this page has looked up. A nil value is a
	// thread that is no longer this computer's.
	threads map[string]*store.Thread
	hits    map[string]*threadtools.Hit
}

func (t threadToolsApp) newSearchRows() *searchRows {
	return &searchRows{
		tools:   t,
		names:   t.newThreadProjector(),
		threads: map[string]*store.Thread{},
		hits:    map[string]*threadtools.Hit{},
	}
}

// load reads the thread rows one batch of hits needs and have not been read
// yet, in one query.
func (r *searchRows) load(hits []store.ThreadSearchHit) error {
	var missing []string
	for _, hit := range hits {
		if _, known := r.threads[hit.ThreadID]; known {
			continue
		}
		r.threads[hit.ThreadID] = nil
		missing = append(missing, hit.ThreadID)
	}
	if len(missing) == 0 {
		return nil
	}
	rows, err := r.tools.app.store.ListOwnedThreadsByID(missing)
	if err != nil {
		return err
	}
	for index := range rows {
		r.threads[rows[index].ID] = &rows[index]
	}
	return nil
}

// hit projects one thread of the page, once however many of its items
// matched, and answers whether the `state` filter keeps it.
func (r *searchRows) hit(ctx context.Context, threadID string, q threadtools.SearchQuery) (*threadtools.Hit, bool, error) {
	if row, ok := r.hits[threadID]; ok {
		return row, row != nil, nil
	}
	thread := r.threads[threadID]
	if thread == nil {
		// Deleted between the index query and this read. The next page's
		// query will not return it either, so the offset stays aligned.
		r.hits[threadID] = nil
		return nil, false, nil
	}
	row, keep, err := r.tools.threadHit(ctx, r.names, *thread, q)
	if err != nil {
		return nil, false, err
	}
	if !keep {
		r.hits[threadID] = nil
		return nil, false, nil
	}
	r.hits[threadID] = &row
	return &row, true, nil
}

// searchHits runs one index page and turns a rejected query into the
// public refusal the model can act on.
func (t threadToolsApp) searchHits(q threadtools.SearchQuery, filter store.ThreadSearchFilter) ([]store.ThreadSearchHit, error) {
	hits, err := t.app.store.SearchThreads(q.Query, filter)
	if err != nil {
		return nil, errorsx.Public(threadtools.CodeInvalidRequest,
			"That search query is not valid. Check for an unclosed quote or parenthesis, or an AND, OR or NOT with nothing on one side.", err)
	}
	return hits, nil
}

// threadHit projects one thread row and applies the one rule the store
// filter cannot: the live state, which is derived from the router and has
// no column to match.
func (t threadToolsApp) threadHit(ctx context.Context, names *threadProjector, thread store.Thread, q threadtools.SearchQuery) (threadtools.Hit, bool, error) {
	projected := names.thread(thread)
	live, err := t.LiveState(ctx, thread.ID)
	if err != nil {
		return threadtools.Hit{}, false, err
	}
	if q.State != "" && threadtools.State(projected, live) != q.State {
		return threadtools.Hit{}, false, nil
	}
	return threadtools.Hit{Thread: projected, Live: live}, true, nil
}

// listThreads answers a query-less thread_search: this computer's threads
// by last activity, newest first.
func (t threadToolsApp) listThreads(ctx context.Context, q threadtools.SearchQuery, limit int) ([]threadtools.Hit, bool, error) {
	filter, err := t.threadToolsFilter(ctx, q)
	if err != nil {
		return nil, false, err
	}
	names := t.newThreadProjector()
	return threadToolsPage(ctx, q, limit, filter,
		t.app.store.ListThreadsByActivity,
		func(thread store.Thread) (threadtools.Hit, bool, error) { return t.threadHit(ctx, names, thread, q) })
}
