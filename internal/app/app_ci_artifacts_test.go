package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/harness/forgefake"
)

// A download that finds the artifacts gone clears the flag that offered
// it: the remembered capability is dropped and the pump polls, with no
// timer.
func TestCIArtifactsGoneClearsTheFlag(t *testing.T) {
	t.Parallel()
	app, engine := newCIActionsApp(t, ciActionsRepos())
	sub := subscribeCIPipeline(t, app, ciActionsGitHub, "400")
	if sub.Pipeline.Actions.Artifacts != gitops.CIActionAllowed {
		t.Fatalf("artifacts flag = %q", sub.Pipeline.Actions.Artifacts)
	}
	repos := ciActionsRepos()
	repos[0].Pipelines[0].Artifacts[0].Expired = true
	if _, err := engine.Seed(forgefake.Fixture{Repos: repos[:1]}); err != nil {
		t.Fatal(err)
	}
	frames := make(chan PipelineUpdatedEvent, 16)
	app.setTestEmitHook(func(name string, data any) {
		if name == "ci:pipeline_updated" {
			frames <- data.(PipelineUpdatedEvent)
		}
	})
	if _, err := app.SaveCIArtifacts(context.Background(), ciActionsGitHub, gitops.CIArtifactsRequest{RunIDs: []string{"400"}}, "CI"); err == nil {
		t.Fatal("a download of expired artifacts succeeded")
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame := <-frames:
			if frame.Key == sub.Key && frame.Pipeline != nil && frame.Pipeline.Actions.Artifacts == "" {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for the artifacts flag to clear after the download that found none")
		}
	}
}

// Artifacts download to files under the app data directory: a GitHub
// run's artifacts and a GitLab job's archive, the bytes the forge
// served; a job with none reads as its sentence.
func TestSaveCIArtifacts(t *testing.T) {
	t.Parallel()
	app, _ := newCIActionsApp(t, ciActionsRepos())
	for _, tc := range []struct {
		repo    gitops.RepoReference
		req     gitops.CIArtifactsRequest
		subject string
		name    string
		content string
	}{
		{ciActionsGitHub, gitops.CIArtifactsRequest{RunIDs: []string{"400"}}, "CI", "400-71-coverage.zip", "PK-gh-coverage"},
		{ciActionsGitLab, gitops.CIArtifactsRequest{JobID: "8101"}, "unit", "8101-unit.zip", "PK-gl-unit"},
	} {
		saved, err := app.SaveCIArtifacts(context.Background(), tc.repo, tc.req, tc.subject)
		dir := filepath.Join(app.configDir, "ci-artifacts", tc.repo.Forge, tc.repo.Host, tc.repo.Namespace, tc.repo.Repo)
		if err != nil || len(saved.Paths) != 1 || saved.Paths[0] != filepath.Join(dir, tc.name) || saved.Dir != dir {
			t.Fatalf("%s SaveCIArtifacts = %+v, %v", tc.repo.Forge, saved, err)
		}
		if body, err := os.ReadFile(saved.Paths[0]); err != nil || string(body) != tc.content {
			t.Fatalf("%s saved file = %q, %v", tc.repo.Forge, body, err)
		}
	}
	_, err := app.SaveCIArtifacts(context.Background(), ciActionsGitLab, gitops.CIArtifactsRequest{JobID: "8102"}, "lint")
	var sentence *gitops.ForgeActionError
	if !errors.As(err, &sentence) || sentence.Message != "Job lint of grp/acts has no artifacts to download on GitLab." {
		t.Fatalf("a job without artifacts = %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(app.configDir, "ci-artifacts", "gitlab", "gitlab.com", "grp", "acts"))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".save-") {
			t.Fatalf("a failed download left %s", entry.Name())
		}
	}
	if _, err := app.SaveCIArtifacts(context.Background(), ciActionsGitLab, gitops.CIArtifactsRequest{JobID: "../x"}, "x"); err == nil {
		t.Fatal("a job id that is not a number was accepted")
	}
}

// An artifact past the cap is named in its sentence, and a failure after
// some files were saved says where they are.
func TestCIArtifactFailureSentences(t *testing.T) {
	t.Parallel()
	app := &App{}
	artifact := gitops.CIArtifact{ID: "7", Name: "coverage", RunID: "400"}
	tooLarge := fmt.Errorf("artifact coverage: %w", forgeapi.ErrBodyTooLarge)
	var sentence *gitops.ForgeActionError
	err := app.explainArtifactFailure(ciActionsGitHub, "pipeline 400 of acme/acts", artifact, CIArtifactsSaved{}, tooLarge)
	if !errors.As(err, &sentence) || sentence.Kind != gitops.ForgeErrorRefused || sentence.Message != "The artifact coverage of pipeline 400 of acme/acts is larger than the 1024 MiB the app downloads. Download it from the forge." {
		t.Fatalf("too large = %v", err)
	}
	saved := CIArtifactsSaved{Dir: "/data/ci-artifacts", Paths: []string{"/data/ci-artifacts/a.zip"}}
	err = app.explainArtifactFailure(ciActionsGitHub, "pipeline 400 of acme/acts", artifact, saved, gitops.ErrCIArtifactExpired)
	if !errors.As(err, &sentence) || sentence.Kind != gitops.ForgeErrorNotFound || sentence.Message != "Saved 1 artifacts to /data/ci-artifacts before the download stopped. The artifacts of pipeline 400 of acme/acts have expired on GitHub." {
		t.Fatalf("after a saved file = %v", err)
	}
}
