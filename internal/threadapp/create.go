package threadapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agent-overflow/internal/chatmodel"
	"agent-overflow/internal/entityid"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/contextpolicy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
)

type CreateOptions struct {
	ProjectID string
	// Home, in place of ProjectID, creates a thread outside every project
	// with this folder as its workspace: an assistant's thread or helper
	// (docs/specs/standing-agents.md, ruling 38). Groups, worktrees and
	// recent workspaces do not apply to it.
	Home string
	// HelperOfAgentID records the thread as a helper of this assistant. A
	// helper lives in the home, so it needs Home and no project.
	HelperOfAgentID string
	// SpawnInstructions and SpawnLevel are a thread_spawn's: the text
	// appended to the thread's system prompt for its life, and the
	// sub-thread level a paired computer's spawn carried (store.Thread).
	SpawnInstructions          string
	SpawnLevel                 int
	GroupID                    string
	Title                      string
	Provider                   string
	Model                      string
	Mode                       string
	ReasoningEffort            string
	FastMode                   *bool
	ContextOverride            *contextpolicy.Preference
	ContextWindow              int
	AutoCompactStandardPercent *int
	AutoCompactExtendedPercent *int
	RuntimeMode                string
	// Worktree, when set, is the fresh worktree to cut for the thread.
	// WorktreePath, when set, takes precedence.
	Worktree          *WorktreeCut
	WorkspaceOverride string
	WorktreePath      string
	// Branch is a branch name git or a thread row already holds (a
	// worktree's checkout, a sibling thread's branch), recorded verbatim:
	// tidying it would name a different branch. A name git would refuse is
	// an error.
	Branch string
	// CreatedByDevice names the screen this call came from, or "" when the
	// backend created the thread on its own behalf. Root reads it off the
	// connection; this package only records it.
	CreatedByDevice string
	// AuthorizeRuntimeMode, when set, is asked to approve the RESOLVED
	// runtime mode — the argument if one was given, otherwise whatever the
	// seed profile supplies — before the thread persists. Returning an
	// error aborts the create with that error unwrapped.
	//
	// A hook rather than a resolved mode passed in by the caller: the
	// resolution rules live here, and a caller that re-derived them to
	// authorize would be a second copy that silently disagrees the day
	// one of them changes. This package still knows nothing about scopes.
	AuthorizeRuntimeMode func(mode string) error
}

type TerminalOptions struct {
	ProjectID       string
	Cwd             string
	Title           string
	CreatedByDevice string
}

type Defaults struct {
	Provider        string
	Model           string
	ReasoningEffort string
	FastMode        bool
	ContextWindow   int
	RuntimeMode     string
	Branch          string
	WorkspacePath   string
}

// Create creates a thread, cutting its worktree when opts.Worktree
// describes one. A failure after the cut removes the worktree and a branch the
// cut made: the row is written and read back in one transaction, the last
// step that can fail, so a failed creation leaves no row either.
func (s *Service) Create(opts CreateOptions) (store.Thread, error) {
	return s.create(opts, nil)
}

// CreateWithWorktree is Create that also reports the worktree it cut (zero
// when it cut none), for a caller that undoes the thread later and owns
// removing what the cut made.
func (s *Service) CreateWithWorktree(opts CreateOptions) (store.Thread, CutWorktree, error) {
	var cut CutWorktree
	thread, err := s.create(opts, &cut)
	if err != nil {
		return store.Thread{}, CutWorktree{}, err
	}
	return thread, cut, nil
}

func (s *Service) create(opts CreateOptions, cutOut *CutWorktree) (store.Thread, error) {
	database, err := s.database("create thread")
	if err != nil {
		return store.Thread{}, err
	}
	models, err := s.modelPolicy("create thread")
	if err != nil {
		return store.Thread{}, err
	}
	life, err := s.lifeContext("create thread")
	if err != nil {
		return store.Thread{}, err
	}
	projectID := strings.TrimSpace(opts.ProjectID)
	home := strings.TrimSpace(opts.Home)
	var project store.Project
	switch {
	case strings.TrimSpace(opts.HelperOfAgentID) != "" && home == "":
		return store.Thread{}, fmt.Errorf("create thread: a helper lives in its assistant's home, outside every project")
	case home != "":
		if projectID != "" || strings.TrimSpace(opts.GroupID) != "" || opts.Worktree != nil ||
			strings.TrimSpace(opts.WorktreePath) != "" || strings.TrimSpace(opts.WorkspaceOverride) != "" || strings.TrimSpace(opts.Branch) != "" {
			return store.Thread{}, fmt.Errorf("create thread: a thread in a home has no project, group, worktree, branch or other workspace")
		}
		if !filepath.IsAbs(home) {
			return store.Thread{}, fmt.Errorf("create thread: home %q is not an absolute path", home)
		}
	case projectID == "":
		return store.Thread{}, fmt.Errorf("create thread: projectId is required")
	default:
		project, err = database.GetProject(projectID)
		if err != nil {
			return store.Thread{}, fmt.Errorf("create thread: resolve project %s: %w", projectID, err)
		}
	}

	groupID := strings.TrimSpace(opts.GroupID)
	if groupID != "" {
		group, err := database.GetThreadGroup(groupID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && group.ProjectID != project.ID) {
			return store.Thread{}, store.ErrThreadGroupGone
		}
		if err != nil {
			return store.Thread{}, fmt.Errorf("create thread: resolve group: %w", err)
		}
	}

	mode, err := threadmode.ValidateCreate(opts.Mode)
	if err != nil {
		return store.Thread{}, err
	}

	seed := models.Seed(life, opts.Provider, opts.Model)
	providerName := seed.Provider
	model := seed.Model
	effort := seed.ReasoningEffort
	fastMode := seed.FastMode
	contextWindow := seed.ContextWindow
	autoCompactStandardPercent := 0
	autoCompactExtendedPercent := 0
	runtimeMode := seed.RuntimeMode

	if trimmed := strings.TrimSpace(opts.Provider); trimmed != "" {
		providerName = trimmed
	}
	if trimmed := strings.TrimSpace(opts.Model); trimmed != "" {
		model = trimmed
	}
	if err := models.ValidateModel(providerName, model); err != nil {
		return store.Thread{}, fmt.Errorf("create thread: %w", err)
	}
	model = provider.NormalizeModelSlug(providerName, model)
	if trimmed := strings.TrimSpace(opts.ReasoningEffort); trimmed != "" {
		effort = trimmed
	}
	if opts.FastMode != nil {
		fastMode = *opts.FastMode
	}
	if opts.ContextWindow != 0 {
		contextWindow = opts.ContextWindow
	}
	if opts.AutoCompactStandardPercent != nil {
		autoCompactStandardPercent = *opts.AutoCompactStandardPercent
	}
	if opts.AutoCompactExtendedPercent != nil {
		autoCompactExtendedPercent = *opts.AutoCompactExtendedPercent
	}
	if trimmed := strings.TrimSpace(opts.RuntimeMode); trimmed != "" {
		parsedRuntimeMode, parseErr := threadmode.ParseRuntime(trimmed)
		if parseErr != nil {
			return store.Thread{}, fmt.Errorf("create thread: %w", parseErr)
		}
		runtimeMode = string(parsedRuntimeMode)
	}
	// The resolved mode is known here and the thread has not persisted, so
	// this is where an authority decided by the OUTCOME gets asked.
	if opts.AuthorizeRuntimeMode != nil {
		if err := opts.AuthorizeRuntimeMode(runtimeMode); err != nil {
			return store.Thread{}, err
		}
	}
	if trimmed := strings.TrimSpace(opts.ReasoningEffort); trimmed != "" {
		if !models.SupportsReasoningEffort(providerName, model, trimmed) {
			return store.Thread{}, fmt.Errorf("create thread: unsupported reasoning effort %q for %s/%s", trimmed, providerName, model)
		}
	} else {
		effort = models.CoerceReasoningEffort(providerName, model, effort)
	}
	if fastMode {
		if opts.FastMode != nil {
			if !models.SupportsFastMode(providerName, model) {
				return store.Thread{}, fmt.Errorf("create thread: fast mode unsupported for %s/%s", providerName, model)
			}
		} else if !models.SavedFastModeStands(providerName, model) {
			fastMode = false
		}
	}
	contextOptions := models.ContextWindowOptions(providerName, model)
	var contextOverride contextpolicy.Preference
	if opts.ContextOverride != nil {
		contextOverride = *opts.ContextOverride
		if err := contextOverride.Validate(providerName); err != nil {
			return store.Thread{}, err
		}
	} else if opts.ContextWindow != 0 && len(contextOptions) > 1 {
		choice, err := provider.WindowChoice(providerName, opts.ContextWindow, provider.ContextLimits(contextOptions))
		if err != nil {
			return store.Thread{}, fmt.Errorf("create thread: %w", err)
		}
		contextOverride = choice
	}
	if opts.ContextWindow != 0 && opts.ContextOverride == nil && len(contextOptions) > 0 && !chatmodel.ContextWindowSupported(contextOptions, contextWindow) {
		return store.Thread{}, fmt.Errorf("create thread: unsupported context window %d for %s/%s", contextWindow, providerName, model)
	}
	if len(contextOptions) > 0 && !chatmodel.ContextWindowSupported(contextOptions, contextWindow) {
		contextWindow = chatmodel.DefaultContextWindowFor(contextOptions, providerName, model)
	}
	if !provider.IsValidAutoCompactPercent(autoCompactStandardPercent) {
		return store.Thread{}, fmt.Errorf("create thread: auto-compact standard percent must be between 0 and 90")
	}
	if !provider.IsValidAutoCompactPercent(autoCompactExtendedPercent) {
		return store.Thread{}, fmt.Errorf("create thread: auto-compact extended percent must be between 0 and 90")
	}

	explicitBranch := strings.TrimSpace(opts.Branch)
	if explicitBranch != "" {
		if err := gitops.ValidateBranchName(explicitBranch); err != nil {
			return store.Thread{}, fmt.Errorf("create thread: branch: %w", err)
		}
	}
	workspace := strings.TrimSpace(opts.WorkspaceOverride)
	switch {
	case home != "":
		workspace = home
	case workspace == "":
		workspace = project.Path
	}
	var branch, worktreePath string
	var cut CutWorktree
	cutWorktree := false
	inheritWorktree := strings.TrimSpace(opts.WorktreePath)
	switch {
	case inheritWorktree != "":
		if s.deps.Workspace == nil {
			return store.Thread{}, fmt.Errorf("create thread: validate inherited worktree: workspace resolver unavailable")
		}
		path, worktreeBranch, found, findErr := s.deps.Workspace.FindWorktree(project.Path, inheritWorktree)
		if findErr != nil {
			return store.Thread{}, fmt.Errorf("create thread: validate inherited worktree: %w", findErr)
		}
		if !found {
			return store.Thread{}, fmt.Errorf("create thread: %q is not a worktree of project %s", inheritWorktree, project.Path)
		}
		workspace = path
		worktreePath = path
		branch = explicitBranch
		if branch == "" {
			branch = worktreeBranch
		}
	case opts.Worktree != nil:
		if s.deps.Workspace == nil {
			return store.Thread{}, fmt.Errorf("create thread: worktree: workspace resolver unavailable")
		}
		made, createErr := s.deps.Workspace.CreateWorktree(life, project.Path, *opts.Worktree)
		if createErr != nil {
			return store.Thread{}, fmt.Errorf("create thread: worktree: %w", createErr)
		}
		cut = made
		workspace = made.Path
		worktreePath = made.Path
		branch = made.Branch
		cutWorktree = true
	default:
		branch = explicitBranch
	}
	if branch == "" && s.deps.Workspace != nil && home == "" {
		branch = s.deps.Workspace.CurrentBranch(workspace)
	}

	// A home is not a checkout: it has no git coordinates to record.
	var origin store.ThreadOrigin
	if home == "" {
		origin = s.observeOrigin(workspace)
	}

	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "New Thread"
	}
	now := s.deps.Now().UnixMilli()
	thread := store.Thread{
		ID:                         s.newID(),
		ProjectID:                  project.ID,
		GroupID:                    groupID,
		ProjectPath:                project.Path,
		Title:                      title,
		Provider:                   providerName,
		WorkspacePath:              workspace,
		WorktreePath:               worktreePath,
		Branch:                     branch,
		Model:                      model,
		Mode:                       mode,
		ReasoningEffort:            effort,
		FastMode:                   fastMode,
		ContextWindow:              contextWindow,
		ContextOverride:            contextOverride,
		AutoCompactStandardPercent: autoCompactStandardPercent,
		AutoCompactExtendedPercent: autoCompactExtendedPercent,
		RuntimeMode:                runtimeMode,
		CreatedAt:                  now,
		UpdatedAt:                  now,
		CreatedByDevice:            opts.CreatedByDevice,
		HelperOfAgentID:            strings.TrimSpace(opts.HelperOfAgentID),
		SpawnInstructions:          opts.SpawnInstructions,
		SpawnLevel:                 opts.SpawnLevel,
		Origin:                     origin,
	}
	created, err := database.CreateThreadAndRead(thread)
	if err != nil {
		if cutWorktree {
			// No thread owns the cut, so this call takes back what it made.
			if undoErr := s.deps.Workspace.RemoveCutWorktree(project.Path, cut); undoErr != nil {
				err = errors.Join(err, fmt.Errorf("create thread: undo the worktree: %w", undoErr))
			}
		}
		return store.Thread{}, err
	}
	if cutOut != nil {
		*cutOut = cut
	}
	if cutWorktree && s.deps.WorktreeSetup != nil {
		s.deps.WorktreeSetup.Start(created)
	}
	return created, nil
}

func (s *Service) StartTerminal(opts TerminalOptions) (store.Thread, error) {
	database, err := s.database("start terminal")
	if err != nil {
		return store.Thread{}, err
	}
	models, err := s.modelPolicy("start terminal")
	if err != nil {
		return store.Thread{}, err
	}
	life, err := s.lifeContext("start terminal")
	if err != nil {
		return store.Thread{}, err
	}
	projectID := strings.TrimSpace(opts.ProjectID)
	var projectPath string
	if projectID != "" {
		project, getErr := database.GetProject(projectID)
		if getErr != nil {
			return store.Thread{}, fmt.Errorf("start terminal: resolve project %s: %w", projectID, getErr)
		}
		projectPath = project.Path
	}
	workspace := strings.TrimSpace(opts.Cwd)
	if workspace == "" {
		workspace = projectPath
	}
	if workspace == "" {
		homeDir := s.deps.HomeDir
		if homeDir == nil {
			homeDir = os.UserHomeDir
		}
		home, homeErr := homeDir()
		if homeErr != nil {
			return store.Thread{}, fmt.Errorf("start terminal: resolve home directory: %w", homeErr)
		}
		workspace = home
	}
	seed := models.Seed(life, "", "")
	providerName := seed.Provider
	model := provider.NormalizeModelSlug(providerName, seed.Model)
	effort := string(provider.CoerceReasoningEffortForModel(
		providerName, model, provider.NormalizeReasoningEffort(seed.ReasoningEffort),
	))
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "Terminal"
	}
	now := s.deps.Now().UnixMilli()
	thread := store.Thread{
		ID:              s.newID(),
		ProjectID:       projectID,
		ProjectPath:     projectPath,
		Title:           title,
		Provider:        providerName,
		Model:           model,
		WorkspacePath:   workspace,
		Mode:            "terminal",
		ReasoningEffort: effort,
		CreatedAt:       now,
		UpdatedAt:       now,
		CreatedByDevice: opts.CreatedByDevice,
		Origin:          s.observeOrigin(workspace),
	}
	created, err := database.CreateThreadAndRead(thread)
	if err != nil {
		return store.Thread{}, fmt.Errorf("start terminal: %w", err)
	}
	return created, nil
}

// Defaults resolves the values Create would have seeded, for a draft
// placeholder that has no row yet.
//
// Every store read it performs runs under ctx. A caller answering a user
// gesture supplies a deadline: the frontend paints the placeholder before
// this answers, so a read that cannot complete promptly is worth abandoning,
// and the caller maps the expiry to a retryable failure. The git branch
// lookup below is a subprocess and is NOT bounded by ctx.
func (s *Service) Defaults(ctx context.Context, opts CreateOptions) (Defaults, error) {
	database, err := s.database("get thread defaults")
	if err != nil {
		return Defaults{}, err
	}
	models, err := s.modelPolicy("get thread defaults")
	if err != nil {
		return Defaults{}, err
	}
	// No project is a thread outside every project, an assistant's: the
	// model settings alone, with no branch or workspace.
	var project store.Project
	if projectID := strings.TrimSpace(opts.ProjectID); projectID != "" {
		if project, err = database.GetProjectContext(ctx, projectID); err != nil {
			return Defaults{}, fmt.Errorf("get thread defaults: resolve project %s: %w", projectID, err)
		}
	}
	seed := models.Seed(ctx, opts.Provider, opts.Model)
	providerName := seed.Provider
	model := seed.Model
	if trimmed := strings.TrimSpace(opts.Provider); trimmed != "" {
		providerName = trimmed
	}
	if trimmed := strings.TrimSpace(opts.Model); trimmed != "" {
		model = trimmed
	}
	model = provider.NormalizeModelSlug(providerName, model)
	effort, fastMode := models.DraftDefaults(providerName, model, seed.ReasoningEffort, seed.FastMode)
	contextWindow := seed.ContextWindow
	contextOptions := models.ContextWindowOptions(providerName, model)
	if len(contextOptions) > 0 && !chatmodel.ContextWindowSupported(contextOptions, contextWindow) {
		contextWindow = chatmodel.DefaultContextWindowFor(contextOptions, providerName, model)
	}
	branch := ""
	if s.deps.Workspace != nil && project.Path != "" {
		branch = s.deps.Workspace.CurrentBranch(project.Path)
	}
	return Defaults{
		Provider:        providerName,
		Model:           model,
		ReasoningEffort: effort,
		FastMode:        fastMode,
		ContextWindow:   contextWindow,
		RuntimeMode:     seed.RuntimeMode,
		Branch:          branch,
		WorkspacePath:   project.Path,
	}, nil
}

// newID mints a thread id. Globally unique by construction — a client
// attached to more than one backend keys its stores, its replica and its
// deep links by this string, so see internal/entityid before minting one
// any other way. `deps.NewID` is a test seam; production has no override.
func (s *Service) newID() string {
	if s.deps.NewID != nil {
		return s.deps.NewID()
	}
	return entityid.New()
}
