package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/harness/forgefake"
	"agent-overflow/internal/projectapp"
	"agent-overflow/internal/triage"
)

// CloneProjects end to end on an isolated boot: the repository is read by
// its id from the forge, cloned from the harness origin over the validated
// path, its checkout's identity is verified against the forge again, and the
// new project is broadcast. The same request again answers it as already
// registered, and a second repository the forge does not show fails alone.
func TestCloneProjectsClonesVerifiesAndBroadcasts(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	engine := forgefake.New(forgefake.Options{APIToken: mergeForgeToken})
	if _, err := engine.Seed(forgefake.Fixture{Repos: []forgefake.Repo{{Forge: "github", Project: "acme/widgets", ID: 77}}}); err != nil {
		t.Fatal(err)
	}
	useForgefake(t, app, engine, gitops.WithIsolatedForgeCLIs("", nil))
	_, bare := initGitRepoWithOrigin(t)
	app.gitCore().AddIsolatedCloneOrigin("acme/widgets", bare)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	broadcasts := captureProjectBroadcasts(t, app)

	results, err := app.CloneProjects(context.Background(), projectapp.CloneRequest{Parent: parent, Repositories: []projectapp.CloneRepository{
		{RepositoryID: "github:github.com:77", Name: "Widgets"},
		{RepositoryID: "github:github.com:78", Name: "Hidden"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "widgets")
	cloned := results[0]
	if cloned.Status != projectapp.CloneStatusCloned || cloned.Path != target || cloned.Project == nil || cloned.Project.RepositoryID != "github:github.com:77" {
		t.Fatalf("cloned: %+v", cloned)
	}
	if hidden := results[1]; hidden.Status != projectapp.CloneStatusFailed || hidden.Reason != gitops.CloneNotFound || strings.Contains(hidden.Message, "://") {
		t.Fatalf("hidden: %+v", hidden)
	}
	if row := broadcasts.expectRow(triage.ProjectActionListed, cloned.Project.ID); row.Path != target {
		t.Fatalf("broadcast %+v", row)
	}
	if origin := strings.TrimSpace(gitOutput(t, target, "remote", "get-url", "origin")); origin != "https://github.com/acme/widgets.git" {
		t.Fatalf("origin %q", origin)
	}

	broadcasts.reset()
	again, err := app.CloneProjects(context.Background(), projectapp.CloneRequest{Parent: parent, Repositories: []projectapp.CloneRepository{{RepositoryID: "github:github.com:77"}}})
	if err != nil || again[0].Status != projectapp.CloneStatusAlreadyRegistered || again[0].Project.ID != cloned.Project.ID {
		t.Fatalf("again: %+v %v", again, err)
	}
	broadcasts.expectSilence("an already registered repository")
}

// A user's ordinary HTTPS mirror rule (url.<mirror>.insteadOf=https://github.com/)
// does not make the verified clone fail its own identity check: the staged
// checkout is read by the origin it recorded. Serial: it sets the git
// configuration every git child reads.
func TestCloneProjectsKeepsAVerifiedCloneUnderAMirrorRule(t *testing.T) {
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[url \"https://mirror.invalid/\"]\n\tinsteadOf = https://github.com/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	app := newTestAppWithStore(t)
	engine := forgefake.New(forgefake.Options{APIToken: mergeForgeToken})
	if _, err := engine.Seed(forgefake.Fixture{Repos: []forgefake.Repo{{Forge: "github", Project: "acme/widgets", ID: 77}}}); err != nil {
		t.Fatal(err)
	}
	useForgefake(t, app, engine, gitops.WithIsolatedForgeCLIs("", nil))
	_, bare := initGitRepoWithOrigin(t)
	app.gitCore().AddIsolatedCloneOrigin("acme/widgets", bare)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	results, err := app.CloneProjects(context.Background(), projectapp.CloneRequest{Parent: parent, Repositories: []projectapp.CloneRepository{{RepositoryID: "github:github.com:77"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := results[0]; got.Status != projectapp.CloneStatusCloned {
		t.Fatalf("a clone under a mirror rule: %+v", got)
	}
}

// An isolated boot refuses a parent outside its workspace root before any
// lookup, as CreateProject does.
func TestCloneProjectsStaysInTheIsolatedWorkspaceRoot(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.isolatedWorkspaceRoot = t.TempDir()
	outside := t.TempDir()
	if _, err := app.CloneProjects(context.Background(), projectapp.CloneRequest{Parent: outside, Repositories: []projectapp.CloneRepository{{RepositoryID: "github:github.com:1"}}}); err == nil || !strings.Contains(err.Error(), "harness mode") {
		t.Fatalf("err %v", err)
	}
	// A parent to be made is judged where it would be, before it is made.
	if _, err := app.CloneProjects(context.Background(), projectapp.CloneRequest{Parent: filepath.Join(outside, "repos"), CreateParent: true, Repositories: []projectapp.CloneRepository{{RepositoryID: "github:github.com:1"}}}); err == nil || !strings.Contains(err.Error(), "harness mode") {
		t.Fatalf("created parent: err %v", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("outside touched: %v %v", entries, err)
	}
}
