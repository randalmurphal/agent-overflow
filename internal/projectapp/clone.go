package projectapp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"agent-overflow/internal/atomicfile"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/repoidentity"
	"agent-overflow/internal/store"
)

// MaxCloneRepositories bounds one clone request.
const MaxCloneRepositories = 64

// maxCloneDirectoryName bounds a checkout directory name, in bytes, as most
// filesystems bound one path component.
const maxCloneDirectoryName = 255

// cloneStagePattern names the staging directory a clone is made in, beside
// its destination so the publish is a rename on one filesystem.
const cloneStagePattern = ".ao-clone-*"

// CloneRequest asks this computer to clone repositories another computer
// knows by their verified forge identity. It carries no URL: each
// repository is resolved through this computer's own forge login.
type CloneRequest struct {
	// Parent is the directory on this computer the checkouts are made in.
	Parent string `json:"parent"`
	// CreateParent makes Parent when it does not exist yet: its own folder
	// only, inside a folder that exists.
	CreateParent bool              `json:"createParent,omitempty"`
	Repositories []CloneRepository `json:"repositories"`
}

// CloneRepository is one repository of a CloneRequest.
type CloneRepository struct {
	// RepositoryID is the verified "forge:host:id" the source computer read.
	RepositoryID string `json:"repositoryID"`
	// Name is the source's display name, echoed in the result. The checkout
	// is named after the repository as this computer's forge answers it.
	Name string `json:"name"`
}

// CloneResult is what happened to one repository.
type CloneResult struct {
	RepositoryID string `json:"repositoryID"`
	Name         string `json:"name"`
	// Status is one of the CloneStatus constants.
	Status string `json:"status"`
	// Reason is a stable code for a repository that was skipped or failed,
	// for a client to word itself. The codes:
	//   - no_identity: the ID is not a verified forge:host:id.
	//   - unsupported_forge: not a GitHub or GitLab repository.
	//   - forge_not_signed_in: this computer's gh/glab or git has no usable
	//     sign-in for the host.
	//   - not_found: the forge did not show the repository to the account
	//     signed in here (private, deleted or no access).
	//   - forge_unavailable: the forge could not be reached or answered
	//     something unusable.
	//   - address_rewritten: this computer's git configuration would fetch
	//     from another address (a url.insteadOf rule).
	//   - clone_failed: git could not clone or the clone could not be
	//     published.
	//   - identity_mismatch: the clone is not the requested repository; it
	//     was removed, not published.
	//   - identity_unverified: the clone's identity could not be checked; it
	//     was removed, not published.
	//   - exists_unrelated: the folder exists and is not this repository's
	//     checkout (another repository, a plain folder, a file, or a folder
	//     inside a checkout); it was left alone.
	//   - exists_ambiguous: the folder exists and could not be checked.
	//   - archived_project: the repository is an archived project here.
	//   - invalid_directory: the name is no folder name here, or the folder
	//     is a link outside the parent.
	//   - register_failed: the checkout is in place but registering it
	//     failed; the same request registers it.
	//   - stopped: the request ended before this repository.
	//   - parent_changed: the chosen folder was moved or replaced while the
	//     repository was being resolved or cloned; nothing went into it.
	Reason string `json:"reason,omitempty"`
	// Message is a sentence for the person, with its remedy. It never names
	// a URL.
	Message string `json:"message,omitempty"`
	// Path is the checkout on this computer, when one is involved.
	Path    string         `json:"path,omitempty"`
	Project *store.Project `json:"project,omitempty"`
}

// Clone result statuses.
const (
	CloneStatusCloned            = "cloned"
	CloneStatusRegistered        = "registered"
	CloneStatusAlreadyRegistered = "already_registered"
	CloneStatusSkipped           = "skipped"
	CloneStatusFailed            = "failed"
)

// Clone reasons beside the resolution and transfer ones gitops reports.
const (
	CloneReasonExistsUnrelated  = "exists_unrelated"
	CloneReasonExistsAmbiguous  = "exists_ambiguous"
	CloneReasonArchivedProject  = "archived_project"
	CloneReasonInvalidDirectory = "invalid_directory"
	CloneReasonRegisterFailed   = "register_failed"
	CloneReasonStopped          = "stopped"
	CloneReasonIdentityMismatch = "identity_mismatch"
	CloneReasonIdentityUnknown  = "identity_unverified"
	CloneReasonParentChanged    = "parent_changed"
)

// Cloner resolves a verified repository ID through this computer's forge
// login and clones it (gitops.Core).
type Cloner interface {
	ResolveCloneSource(ctx context.Context, repositoryID string) (gitops.CloneSource, error)
	CloneRepository(ctx context.Context, src gitops.CloneSource, dir string) error
	// CheckoutRoot answers the top level of the working tree dir is in,
	// false when it is in none.
	CheckoutRoot(ctx context.Context, dir string) (string, bool, error)
}

// Clone clones each requested repository under req.Parent and registers it,
// or registers a matching checkout already there. Repositories are
// independent: one that fails is reported in its result and the rest go on.
// A request-level problem (no parent directory, too many or duplicate
// repositories, no store) is the error. publish is called with every project
// write as it happens. A repository is never cloned over, into or beside an
// existing directory: an existing one is adopted only when it is a checkout
// whose verified identity equals the requested one, and is otherwise left
// exactly as it was.
func (s *Service) Clone(ctx context.Context, req CloneRequest, publish func(Write)) ([]CloneResult, error) {
	database, err := s.database("clone projects")
	if err != nil {
		return nil, err
	}
	if s.deps.Cloner == nil || s.deps.Identity == nil {
		return nil, errors.New("clone projects: cloning is unavailable on this computer")
	}
	if len(req.Repositories) == 0 {
		return nil, errors.New("clone projects: choose at least one repository")
	}
	if len(req.Repositories) > MaxCloneRepositories {
		return nil, fmt.Errorf("clone projects: at most %d repositories at a time", MaxCloneRepositories)
	}
	seen := make(map[string]bool, len(req.Repositories))
	for _, repo := range req.Repositories {
		if seen[repo.RepositoryID] {
			return nil, errors.New("clone projects: a repository is listed twice")
		}
		seen[repo.RepositoryID] = true
	}
	parent, parentInfo, err := cloneParent(req.Parent, req.CreateParent)
	if err != nil {
		return nil, err
	}
	projects, err := database.ListAllProjects()
	if err != nil {
		return nil, err
	}
	results := make([]CloneResult, 0, len(req.Repositories))
	for _, repo := range req.Repositories {
		if ctx.Err() != nil {
			results = append(results, stopped(ctx, repo))
			continue
		}
		result := s.cloneOne(ctx, cloneDir{path: parent, info: parentInfo}, repo, projects, publish)
		if result.Project != nil {
			projects = append(projects, *result.Project)
		}
		results = append(results, result)
	}
	return results, nil
}

func stopped(ctx context.Context, repo CloneRepository) CloneResult {
	return CloneResult{RepositoryID: repo.RepositoryID, Name: repo.Name, Status: CloneStatusSkipped, Reason: CloneReasonStopped,
		Message: fmt.Sprintf("Stopped before this repository: %v.", context.Cause(ctx))}
}

// cloneParent validates the parent directory: an absolute path to an
// existing directory, answered with its symbolic links resolved so a
// checkout's path is checked against where it really is. With create, a
// parent that does not exist is made: only its own folder, named like a
// checkout folder, inside a directory that exists.
func cloneParent(raw string, create bool) (string, fs.FileInfo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return "", nil, errors.New("clone projects: choose a folder on this computer by its full path")
	}
	if create {
		if err := makeCloneParent(filepath.Clean(trimmed)); err != nil {
			return "", nil, err
		}
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(trimmed))
	if err != nil {
		return "", nil, fmt.Errorf("clone projects: %s: %w", trimmed, err)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("clone projects: %s: %w", trimmed, err)
	}
	if !info.IsDir() {
		return "", nil, fmt.Errorf("clone projects: %s is not a folder", trimmed)
	}
	return resolved, info, nil
}

// cloneDir is the parent folder a request chose, resolved, with the
// identity of the directory it resolved to.
type cloneDir struct {
	path string
	info fs.FileInfo
}

// unchanged refuses when the chosen folder was moved, replaced or turned
// into a link since it was resolved: the clone, its publication and its
// registration go into that directory or nowhere.
func (d cloneDir) unchanged() error {
	if resolved, err := filepath.EvalSymlinks(d.path); err == nil && resolved == d.path {
		if now, err := os.Lstat(d.path); err == nil && now.IsDir() && os.SameFile(d.info, now) {
			return nil
		}
	}
	return &gitops.CloneRefusal{Reason: CloneReasonParentChanged,
		Message: fmt.Sprintf("The folder %s was moved or replaced during the clone, so nothing was cloned into it. Choose the folder again.", d.path)}
}

// makeCloneParent makes the folder clean names when nothing is there yet.
// Its own directory must exist and be a folder; nothing above it is made.
func makeCloneParent(clean string) error {
	if _, err := os.Lstat(clean); !errors.Is(err, fs.ErrNotExist) {
		return nil // There already: validated as any parent is.
	}
	name := filepath.Base(clean)
	if !validCloneDirectory(name) {
		return fmt.Errorf("clone projects: %q is not a folder name", name)
	}
	above, err := filepath.EvalSymlinks(filepath.Dir(clean))
	if err != nil {
		return fmt.Errorf("clone projects: %s does not exist, so %s cannot be made in it", filepath.Dir(clean), name)
	}
	if info, err := os.Stat(above); err != nil || !info.IsDir() {
		return fmt.Errorf("clone projects: %s is not a folder", filepath.Dir(clean))
	}
	if err := os.Mkdir(filepath.Join(above, name), 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("clone projects: make %s: %w", clean, err)
	}
	return nil
}

// validCloneDirectory reports whether name is one plain path component: not
// empty, "." or "..", no separator, NUL or control character, no leading
// "-" or surrounding space, at most maxCloneDirectoryName bytes.
func validCloneDirectory(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > maxCloneDirectoryName ||
		strings.HasPrefix(name, "-") || name != strings.TrimSpace(name) || strings.ContainsAny(name, `/\`) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func (s *Service) cloneOne(ctx context.Context, dir cloneDir, repo CloneRepository, projects []store.Project, publish func(Write)) CloneResult {
	parent := dir.path
	result := CloneResult{RepositoryID: repo.RepositoryID, Name: repo.Name}
	fail := func(status, reason, message string) CloneResult {
		result.Status, result.Reason, result.Message = status, reason, message
		return result
	}
	if _, _, _, ok := gitops.ParseRepositoryID(repo.RepositoryID); !ok {
		return fail(CloneStatusFailed, gitops.CloneNoIdentity, "The repository has no verified identity to clone it by.")
	}
	var archived *store.Project
	for i := range projects {
		if !repoidentity.Matches(repo.RepositoryID, projects[i].RepositoryID) {
			continue
		}
		if !projects[i].Archived {
			row := projects[i]
			result.Status, result.Path, result.Project = CloneStatusAlreadyRegistered, row.Path, &row
			result.Message = fmt.Sprintf("Already a project on this computer at %s.", row.Path)
			return result
		}
		archived = &projects[i]
	}
	if archived != nil {
		result.Path = archived.Path
		return fail(CloneStatusSkipped, CloneReasonArchivedProject,
			fmt.Sprintf("This repository is an archived project on this computer at %s. Restore it from the archived projects instead.", archived.Path))
	}
	// The name the repository has on its forge now, as this computer's
	// login sees it.
	src, err := s.deps.Cloner.ResolveCloneSource(ctx, repo.RepositoryID)
	if err != nil {
		return s.cloneFailure(ctx, repo, result, err)
	}
	directory := src.Name
	if !validCloneDirectory(directory) {
		return fail(CloneStatusFailed, CloneReasonInvalidDirectory, fmt.Sprintf("The repository's name %q is not a folder name here. Clone it yourself and choose the existing checkout.", directory))
	}
	target := filepath.Join(parent, directory)
	result.Path = target
	if info, err := os.Lstat(target); err == nil {
		return s.adoptExisting(ctx, dir, target, info, repo, result, publish)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail(CloneStatusFailed, CloneReasonExistsAmbiguous, fmt.Sprintf("Could not check %s: %v.", target, err))
	}
	if err := s.cloneAndPublish(ctx, dir, target, src); err != nil {
		return s.cloneFailure(ctx, repo, result, err)
	}
	if err := dir.unchanged(); err != nil {
		return s.cloneFailure(ctx, repo, result, err)
	}
	write, err := s.CreateCheckout(ctx, target, store.ProjectIdentity{RepositoryID: repo.RepositoryID})
	if err != nil {
		reason := CloneReasonRegisterFailed
		detail := repoidentity.RedactText(err.Error())
		if ctx.Err() != nil {
			reason, detail = CloneReasonStopped, fmt.Sprint(context.Cause(ctx))
		}
		return fail(CloneStatusFailed, reason,
			fmt.Sprintf("Cloned to %s, but registering it failed: %s. Try again to register the checkout.", target, detail))
	}
	publish(write)
	row := write.Project
	result.Status, result.Project = CloneStatusCloned, &row
	return result
}

// cloneFailure is a failed resolution or clone as the repository's result.
func (s *Service) cloneFailure(ctx context.Context, repo CloneRepository, result CloneResult, err error) CloneResult {
	if ctx.Err() != nil {
		r := stopped(ctx, repo)
		r.Path = result.Path
		return r
	}
	result.Status = CloneStatusFailed
	if refusal, ok := errors.AsType[*gitops.CloneRefusal](err); ok {
		result.Reason, result.Message = refusal.Reason, refusal.Message
		return result
	}
	result.Reason, result.Message = gitops.CloneFailed, repoidentity.RedactText(err.Error())
	return result
}

// adoptExisting registers the directory already at target when it is a
// checkout of the requested repository, verified by a non-empty identity
// equal to the requested one. Anything else is reported and left alone: it
// is never pulled, overwritten or removed. A checkout with uncommitted
// changes is still the repository's checkout and is adopted as it is.
func (s *Service) adoptExisting(ctx context.Context, dir cloneDir, target string, info fs.FileInfo, repo CloneRepository, result CloneResult, publish func(Write)) CloneResult {
	parent := dir.path
	fail := func(status, reason, message string) CloneResult {
		result.Status, result.Reason, result.Message = status, reason, message
		return result
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(target)
		if err != nil || filepath.Dir(resolved) != parent {
			return fail(CloneStatusFailed, CloneReasonInvalidDirectory,
				fmt.Sprintf("%s is a link to somewhere outside %s. Nothing was changed; choose another folder.", target, parent))
		}
		if info, err = os.Stat(resolved); err != nil {
			return fail(CloneStatusFailed, CloneReasonExistsAmbiguous, fmt.Sprintf("Could not check %s: %v.", target, err))
		}
	}
	if !info.IsDir() {
		return fail(CloneStatusFailed, CloneReasonExistsUnrelated,
			fmt.Sprintf("%s already exists and is not a folder. Nothing was changed; choose another folder.", target))
	}
	// Only a checkout's own top level is adopted: a folder inside a checkout
	// of this repository identifies as the repository too.
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fail(CloneStatusFailed, CloneReasonExistsAmbiguous, fmt.Sprintf("Could not check %s: %v.", target, err))
	}
	root, inCheckout, err := s.deps.Cloner.CheckoutRoot(ctx, resolved)
	if err != nil {
		if ctx.Err() != nil {
			return s.cloneFailure(ctx, repo, result, err)
		}
		return fail(CloneStatusFailed, CloneReasonExistsAmbiguous,
			fmt.Sprintf("%s already exists and could not be checked: %s. Nothing was changed.", target, repoidentity.RedactText(err.Error())))
	}
	if inCheckout {
		if resolvedRoot, err := filepath.EvalSymlinks(root); err != nil || resolvedRoot != resolved {
			return fail(CloneStatusFailed, CloneReasonExistsUnrelated,
				fmt.Sprintf("%s is a folder inside the checkout at %s, not a checkout itself. Nothing was changed; choose another folder.", target, root))
		}
	}
	folder, err := s.InspectFolder(ctx, target)
	if err != nil {
		if ctx.Err() != nil {
			return s.cloneFailure(ctx, repo, result, err)
		}
		return fail(CloneStatusFailed, CloneReasonExistsAmbiguous,
			fmt.Sprintf("%s already exists and could not be checked: %s. Nothing was changed.", target, repoidentity.RedactText(err.Error())))
	}
	switch {
	case folder.Repository && folder.RepositoryID == "" && folder.IdentityError != "":
		return fail(CloneStatusFailed, CloneReasonExistsAmbiguous,
			fmt.Sprintf("%s already exists, and whether it is this repository could not be verified: %s Nothing was changed.", target, folder.IdentityError))
	case !folder.Repository || !repoidentity.Matches(repo.RepositoryID, folder.RepositoryID):
		return fail(CloneStatusFailed, CloneReasonExistsUnrelated,
			fmt.Sprintf("%s already exists and is not a checkout of this repository. Nothing was changed; choose another folder.", target))
	}
	if err := dir.unchanged(); err != nil {
		return s.cloneFailure(ctx, repo, result, err)
	}
	write, err := s.CreateCheckout(ctx, target, store.ProjectIdentity{RepositoryID: repo.RepositoryID})
	if err != nil {
		return fail(CloneStatusFailed, CloneReasonRegisterFailed,
			fmt.Sprintf("%s is a checkout of this repository, but registering it failed: %s.", target, repoidentity.RedactText(err.Error())))
	}
	publish(write)
	row := write.Project
	result.Status, result.Project = CloneStatusRegistered, &row
	result.Message = fmt.Sprintf("Registered the existing checkout at %s.", target)
	return result
}

// cloneAndPublish clones src into a staging directory beside target, then
// renames the checkout to target without replacing anything there. The
// staging directory is this call's own and is removed whatever happens; a
// removal that fails is logged and named in the error.
func (s *Service) cloneAndPublish(ctx context.Context, dir cloneDir, target string, src gitops.CloneSource) (err error) {
	parent := dir.path
	if err := dir.unchanged(); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, cloneStagePattern)
	if err != nil {
		return &gitops.CloneRefusal{Reason: gitops.CloneFailed, Message: fmt.Sprintf("Could not make a folder in %s to clone into: %v.", parent, err)}
	}
	defer func() {
		if removeErr := os.RemoveAll(stage); removeErr != nil {
			log.Printf("clone: remove staging folder %s: %v", stage, removeErr)
			if err == nil {
				return
			}
			if refusal, ok := errors.AsType[*gitops.CloneRefusal](err); ok {
				refusal.Message += fmt.Sprintf(" The staging folder %s could not be removed: %v.", stage, removeErr)
			}
		}
	}()
	staged := filepath.Join(stage, filepath.Base(target))
	if err := s.deps.Cloner.CloneRepository(ctx, src, staged); err != nil {
		return err
	}
	if err := dir.unchanged(); err != nil {
		return err
	}
	if err := s.verifyStaged(ctx, staged, src); err != nil {
		return err
	}
	if err := dir.unchanged(); err != nil {
		return err
	}
	before, err := os.Lstat(staged)
	if err != nil {
		return &gitops.CloneRefusal{Reason: gitops.CloneFailed, Message: fmt.Sprintf("The clone of %s disappeared before it could be moved to %s. Nothing was published.", src.Path, target)}
	}
	if _, err := atomicfile.RenameNoReplace(staged, target); err != nil {
		if after, statErr := os.Lstat(target); statErr == nil && os.SameFile(before, after) {
			// The rename happened; only syncing a directory after it failed.
			log.Printf("clone: published %s, but syncing its folder failed: %v", target, err)
			return nil
		}
		message := fmt.Sprintf("Could not move the clone to %s: %v. Nothing was replaced.", target, err)
		switch {
		case errors.Is(err, fs.ErrExist):
			message = fmt.Sprintf("Something appeared at %s while cloning. Nothing was replaced; try again to check it.", target)
		case errors.Is(err, atomicfile.ErrNoExclusiveMove):
			message = fmt.Sprintf("The filesystem of %s cannot move a folder without risking replacing another, so the clone was not published. Clone it yourself and pick the existing checkout.", parent)
		}
		return &gitops.CloneRefusal{Reason: gitops.CloneFailed, Message: message}
	}
	return nil
}

// verifyStaged checks, before anything is published, that the clone in the
// staging folder identifies as the requested repository by a non-empty
// verified ID. Its origin is the address this computer resolved, so the
// identity is read through the forge as any checkout's is.
func (s *Service) verifyStaged(ctx context.Context, staged string, src gitops.CloneSource) error {
	folder, err := s.InspectFolder(ctx, staged)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	switch {
	case err != nil:
		return &gitops.CloneRefusal{Reason: CloneReasonIdentityUnknown,
			Message: fmt.Sprintf("Cloned %s, but its identity could not be checked: %s. It was not kept.", src.Path, repoidentity.RedactText(err.Error()))}
	case folder.RepositoryID == "" && folder.IdentityError != "":
		return &gitops.CloneRefusal{Reason: CloneReasonIdentityUnknown,
			Message: fmt.Sprintf("Cloned %s, but its identity could not be checked: %s It was not kept; try again.", src.Path, folder.IdentityError)}
	case !folder.Repository || !repoidentity.Matches(src.RepositoryID, folder.RepositoryID):
		return &gitops.CloneRefusal{Reason: CloneReasonIdentityMismatch,
			Message: fmt.Sprintf("The clone of %s is not the requested repository, so it was not kept.", src.Path)}
	}
	return nil
}
