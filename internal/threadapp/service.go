package threadapp

import (
	"context"
	"fmt"
	"time"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/keyedlock"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// ModelPolicy is the model-catalog boundary used by creation and selection.
// Root supplies the live-catalog-aware implementation; the service owns how
// those answers are applied to thread rows.
type ModelPolicy interface {
	// Seed resolves the remembered profile a fresh thread starts from. It
	// takes a context because the lookup is a store read: the draft-defaults
	// path answers a user gesture under a deadline, while creation passes
	// the app lifetime context.
	Seed(ctx context.Context, providerName, model string) store.ChatModelProfile
	Sanitize(profile store.ChatModelProfile) store.ChatModelProfile
	SupportsReasoningEffort(providerName, model, effort string) bool
	CoerceReasoningEffort(providerName, model, effort string) string
	// SupportsFastMode judges a fast-mode choice the caller makes now;
	// SavedFastModeStands judges one inherited from a remembered profile,
	// which also stands while the provider has reported no capabilities.
	SupportsFastMode(providerName, model string) bool
	SavedFastModeStands(providerName, model string) bool
	// ContextWindowOptions resolves the selectable context windows against the
	// best catalog available (merged/live, not just the static registry), so a
	// wire-only model's windows validate and default correctly.
	ContextWindowOptions(providerName, model string) []provider.ContextWindowOption
	DraftDefaults(providerName, model, effort string, fastMode bool) (string, bool)
	// ValidateModel refuses a model input that is not a model ID
	// (provider.ValidateModelID against the merged catalog).
	ValidateModel(providerName, model string) error
	// DefaultModel is the model a provider's thread starts on with no
	// remembered choice: the provider's own default when it names one.
	DefaultModel(providerName string) string
}

// WorktreeCut describes one fresh worktree. Target is what the name typed
// for it resolved to (gitops.Core.ResolveWorktreeTarget), and the cut
// decides nothing about it again: an existing branch or tag is checked out
// as it is, a tag detached and with no branch, and takes no Base; a branch
// that does not exist is created, named exactly Target.Ref.Name, from
// Base, a branch name or tag wire ref, empty for the project's current
// branch. BaseLocal starts from Base's local head with no fetch; otherwise
// the cut starts from origin's head of a branch Base when origin can be
// reached and has it. A tag Base is cut locally.
type WorktreeCut struct {
	Target    gitops.WorktreeTarget
	Base      string
	BaseLocal bool
}

// CutWorktree is a worktree a cut made: where it is, the branch it checks
// out ("" for a tag), and Tip, the commit the cut made that branch at (a
// new one, or the local branch of one only origin had), "" when the branch
// was there before. Undoing the cut deletes the branch only while it still
// points at Tip.
type CutWorktree struct {
	Path   string
	Branch string
	Tip    string
}

// Workspace is the explicit git/worktree subprocess port. Thread policy asks
// for outcomes; root owns the real git implementation and app lifetime.
type Workspace interface {
	CurrentBranch(workspacePath string) string
	FindWorktree(projectPath, candidate string) (path, branch string, found bool, err error)
	// CreateWorktree cuts a fresh worktree for cut and reports what it made.
	CreateWorktree(ctx context.Context, projectPath string, cut WorktreeCut) (CutWorktree, error)
	// RemoveCutWorktree undoes a cut as far as it is still the cut's alone
	// (gitops.Core.UndoCut): what it kept is a *gitops.CutKept naming why.
	RemoveCutWorktree(projectPath string, cut CutWorktree) error
	// ObserveOrigin reads the workspace's git coordinates as they stand right
	// now. It has no error return because every failure, no repository, no
	// remote, an unborn branch, means the same thing to a caller recording
	// provenance: that coordinate is not known. Empty fields say so.
	ObserveOrigin(workspacePath string) store.ThreadOrigin
}

// WorktreeSetup owns asynchronous setup execution. Creation invokes it only
// after the thread row commits so setup can persist state against that row.
type WorktreeSetup interface {
	Start(thread store.Thread)
}

// RecentWorkspaces is the settings side effect of successful thread creation.
//
// The list is DEVICE tier (docs/specs/remote-access.md §6), so the write is
// attributed to a SCREEN: the bucket the calling connection's device-tier
// settings live in — empty when the backend created the thread on its own
// behalf — and the class of device behind it, which is what the settings
// service resolves device-class defaults from. Root reads both off the
// connection in one step; this package only carries them, and carries them
// TOGETHER, because a bucket paired with somebody else's class is a screen
// that does not exist.
type RecentWorkspaces interface {
	AddRecentWorkspace(bucket, class, path string)
}

type Deps struct {
	Store            *store.Store
	Models           ModelPolicy
	Workspace        Workspace
	WorktreeSetup    WorktreeSetup
	RecentWorkspaces RecentWorkspaces
	// LifeContext is required for creation: model seeding and worktree
	// creation run under the application lifetime, not a request's.
	LifeContext func() context.Context
	HomeDir     func() (string, error)
	Now         func() time.Time
	NewID       func() string
}

// Service owns thread persistence policy and action serialization. It does not
// own provider processes or provider session files.
type Service struct {
	deps      Deps
	locks     *keyedlock.Registry
	mutations *keyedlock.Registry
}

func New(deps Deps) *Service {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Service{deps: deps, locks: keyedlock.New(), mutations: keyedlock.New()}
}

func (s *Service) database(action string) (*store.Store, error) {
	if s == nil || s.deps.Store == nil {
		return nil, fmt.Errorf("%s: store unavailable", action)
	}
	return s.deps.Store, nil
}

// lifeContext is the application lifetime that model seeding and worktree
// creation run under.
func (s *Service) lifeContext(action string) (context.Context, error) {
	if s == nil || s.deps.LifeContext == nil {
		return nil, fmt.Errorf("%s: application lifetime unavailable", action)
	}
	return s.deps.LifeContext(), nil
}

func (s *Service) modelPolicy(action string) (ModelPolicy, error) {
	if s == nil || s.deps.Models == nil {
		return nil, fmt.Errorf("%s: model policy unavailable", action)
	}
	return s.deps.Models, nil
}

// observeOrigin reads a workspace's git coordinates for a thread about to be
// created, tolerating a service wired without a workspace port (tests, and the
// degraded startup path) by reporting nothing known.
func (s *Service) observeOrigin(workspacePath string) store.ThreadOrigin {
	if s == nil || s.deps.Workspace == nil || workspacePath == "" {
		return store.ThreadOrigin{}
	}
	return s.deps.Workspace.ObserveOrigin(workspacePath)
}

func (s *Service) Lock(threadID string) func() {
	return s.locks.Lock(threadID)
}

func (s *Service) LockCtx(ctx context.Context, threadID string) (func(), error) {
	return s.locks.LockCtx(ctx, threadID)
}

func (s *Service) Refs(threadID string) int {
	return s.locks.Refs(threadID)
}

// MutationRefs is Refs for the mutation lock (LockMutable).
func (s *Service) MutationRefs(threadID string) int {
	return s.mutations.Refs(threadID)
}
