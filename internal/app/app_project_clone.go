package app

import (
	"context"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/projectapp"
	"agent-overflow/internal/triage"
)

// CloneProjects clones repositories another computer knows by their verified
// forge identity into a folder on this computer and registers them as
// projects, or registers the matching checkout already there. Each
// repository is resolved through this computer's own forge login; no URL
// crosses between computers. The result has one entry per repository, so
// some can succeed while others are skipped or fail; the error is for a
// request that could not start (no such folder, too many repositories).
//
//ao:scope git:operate
//ao:route selected
//ao:budget 30m
func (a *App) CloneProjects(ctx context.Context, req projectapp.CloneRequest) ([]projectapp.CloneResult, error) {
	// Isolated boots admit only fixture workspaces (app_isolated_workspace.go).
	if err := a.requireIsolatedWorkspace(req.Parent); err != nil {
		return nil, err
	}
	ctx, cancel := withinMethodBudget(ctx, "CloneProjects", "Cloning the projects")
	defer cancel()
	results, err := a.projectApplication().Clone(ctx, req, func(write projectapp.Write) {
		a.broadcastProjectWrite(triage.ProjectActionListed, write)
	})
	return results, budgetError(ctx, err)
}

// appProjectCloner resolves and clones through the App's git Core, read at
// call time like repoIdentity, so the shared Core is the one used.
type appProjectCloner struct{ app *App }

func (c appProjectCloner) ResolveCloneSource(ctx context.Context, repositoryID string) (gitops.CloneSource, error) {
	return c.app.gitCore().ResolveCloneSource(ctx, repositoryID)
}

func (c appProjectCloner) CloneRepository(ctx context.Context, src gitops.CloneSource, dir string) error {
	return c.app.gitCore().CloneRepository(ctx, src, dir)
}

func (c appProjectCloner) CheckoutRoot(ctx context.Context, dir string) (string, bool, error) {
	return c.app.gitCore().CheckoutRoot(ctx, dir)
}
