package main

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/harness/forgefake"
)

// checkout is a repository on branch feature, one commit, pushed to origin.
func checkout(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "feature"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"remote", "add", "origin", origin},
		// Pushed: the open-PR lookup asks only for a branch origin has.
		{"update-ref", "refs/remotes/origin/feature", "HEAD"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

// An unconfigured custom host is not recognized: git status works, Forge is "",
// OriginRepository fails with ErrOriginNotForge, and zero forge calls are made.
// Built-in github.com and single-label *.ghe.com work without host config and
// make zero GET meta calls.
func TestUnconfiguredCustomHostCallsNoForgeAndGHEComWorksZeroConfig(t *testing.T) {
	r := newRig(t, forgefake.Fixture{Viewer: "alice", Repos: []forgefake.Repo{
		{Forge: "github", Host: "github.acme.corp", Project: "corp/widgets", Pulls: []forgefake.Pull{{Number: 1, Title: "Open", HeadRef: "feature"}}},
		{Forge: "github", Host: "acme.ghe.com", Project: "corp/cloud", Pulls: []forgefake.Pull{{Number: 3, Title: "Cloud", HeadRef: "feature"}}},
		{Forge: "github", Project: "acme/widgets", Pulls: []forgefake.Pull{{Number: 2, Title: "Open", HeadRef: "feature"}}},
	}})

	unconfigured := checkout(t, "git@github.acme.corp:corp/widgets.git")
	status, err := r.core.Status(t.Context(), unconfigured)
	if err != nil {
		t.Fatalf("unconfigured Status: %v", err)
	}
	if !status.IsRepo || status.Branch != "feature" || status.Forge != "" || status.OpenPRURL != "" || status.OpenPRLookupError != "" {
		t.Fatalf("unconfigured status = %+v", status)
	}
	if _, err = r.core.OriginRepository(t.Context(), unconfigured); !errors.Is(err, gitops.ErrOriginNotForge) {
		t.Fatalf("unconfigured OriginRepository = %v, want ErrOriginNotForge", err)
	}
	if _, err := r.core.ListOpenPRs(t.Context(), unconfigured, "feature"); err == nil {
		t.Fatal("unconfigured ListOpenPRs succeeded")
	}
	if calls := r.engine.Invocations(0).Invocations; len(calls) != 0 {
		t.Fatalf("an unconfigured host reached the forge: %+v", calls)
	}

	// Single-label *.ghe.com works with zero host configuration and zero GET meta calls.
	gheDir := checkout(t, "https://acme.ghe.com/corp/cloud.git")
	status, err = r.core.Status(t.Context(), gheDir)
	if err != nil || status.Forge != "github" || status.OpenPRURL != "https://acme.ghe.com/corp/cloud/pull/3" {
		t.Fatalf("acme.ghe.com status = %+v, %v", status, err)
	}
	for _, inv := range r.engine.Invocations(0).Invocations {
		if inv.Route == "gh api meta" {
			t.Fatalf("acme.ghe.com unexpectedly called GET meta: %+v", inv)
		}
	}

	status, err = r.core.Status(t.Context(), checkout(t, "git@github.com:acme/widgets.git"))
	if err != nil || status.Forge != "github" || !strings.HasSuffix(status.OpenPRURL, "/acme/widgets/pull/2") {
		t.Fatalf("github.com status = %+v, %v", status, err)
	}
}

// Configured GHES and self-hosted GitLab hosts work end-to-end through the fake
// forge, enforcing the GHES 3.20 floor and selecting PRTickWithoutCanAssign on
// GHES 3.20-3.22.
func TestConfiguredGHESAndSelfHostedGitLab(t *testing.T) {
	r := newRig(t, forgefake.Fixture{
		Viewer: "alice",
		Hosts: map[string]string{
			"ghes320.corp": "github",
			"ghes323.corp": "github",
			"ghes319.corp": "github",
			"gitlab.corp":  "gitlab",
		},
		Repos: []forgefake.Repo{
			{
				Forge: "github", Host: "ghes320.corp", Project: "corp/v320", ServerVersion: "3.20.4",
				Pulls: []forgefake.Pull{{Number: 10, Title: "GHES 3.20 PR", HeadRef: "feature"}},
			},
			{
				Forge: "github", Host: "ghes323.corp", Project: "corp/v323", ServerVersion: "3.23.0",
				Pulls: []forgefake.Pull{{Number: 11, Title: "GHES 3.23 PR", HeadRef: "feature"}},
			},
			{
				Forge: "github", Host: "ghes319.corp", Project: "corp/old", ServerVersion: "3.19.9",
				Pulls: []forgefake.Pull{{Number: 12, Title: "Too old", HeadRef: "feature"}},
			},
			{
				Forge: "gitlab", Host: "gitlab.corp", Project: "team/app",
				Pulls: []forgefake.Pull{{Number: 7, Title: "Self-hosted MR", HeadRef: "feature"}},
			},
		},
	})

	// GHES 3.20: works via GET meta + PRTickWithoutCanAssign (and answerChecked verifies schema!).
	ref320 := gitops.PRReference{Forge: "github", Host: "ghes320.corp", Namespace: "corp", Repo: "v320", Number: 10}
	read320, err := r.core.ReadPR(t.Context(), ref320, gitops.PRReadParts{Detail: true}, nil, nil)
	if err != nil {
		t.Fatalf("GHES 3.20 ReadPR: %v", err)
	}
	if read320.Detail.Title != "GHES 3.20 PR" || !read320.Detail.Manage.Can.Assignees {
		t.Fatalf("GHES 3.20 detail = %+v", read320.Detail)
	}

	// GHES 3.23: works via GET meta + PRTick (with viewerCanAssign).
	ref323 := gitops.PRReference{Forge: "github", Host: "ghes323.corp", Namespace: "corp", Repo: "v323", Number: 11}
	read323, err := r.core.ReadPR(t.Context(), ref323, gitops.PRReadParts{Detail: true}, nil, nil)
	if err != nil {
		t.Fatalf("GHES 3.23 ReadPR: %v", err)
	}
	if read323.Detail.Title != "GHES 3.23 PR" || !read323.Detail.Manage.Can.Assignees {
		t.Fatalf("GHES 3.23 detail = %+v", read323.Detail)
	}

	// Confirm the recorded GraphQL operation matches each server version.
	opsByHost := map[string][]string{}
	for _, inv := range r.engine.Invocations(0).Invocations {
		if inv.Operation != "" {
			opsByHost[inv.Host] = append(opsByHost[inv.Host], inv.Operation)
		}
	}
	if got := strings.Join(opsByHost["ghes320.corp"], ","); got != "PRTickWithoutCanAssign" {
		t.Fatalf("ghes320.corp GraphQL operations = %q, want PRTickWithoutCanAssign", got)
	}
	if got := strings.Join(opsByHost["ghes323.corp"], ","); got != "PRTick" {
		t.Fatalf("ghes323.corp GraphQL operations = %q, want PRTick", got)
	}

	// GHES 3.19: refused by floor gate.
	ref319 := gitops.PRReference{Forge: "github", Host: "ghes319.corp", Namespace: "corp", Repo: "old", Number: 12}
	_, err = r.core.ReadPR(t.Context(), ref319, gitops.PRReadParts{Detail: true}, nil, nil)
	var actionErr *gitops.ForgeActionError
	if !errors.As(err, &actionErr) || actionErr.Kind != gitops.ForgeErrorRefused || !strings.Contains(actionErr.Message, "3.20") {
		t.Fatalf("GHES 3.19 ReadPR = %v, want floor refusal", err)
	}

	// Self-hosted GitLab: detected from Hosts without any setting.
	glDir := checkout(t, "git@gitlab.corp:team/app.git")
	glStatus, err := r.core.Status(t.Context(), glDir)
	if err != nil || glStatus.Forge != "gitlab" || glStatus.OpenPRURL != "https://gitlab.corp/team/app/-/merge_requests/7" {
		t.Fatalf("gitlab.corp status = %+v, %v", glStatus, err)
	}
}
