package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"agent-overflow/internal/forgeapp"
	gitops "agent-overflow/internal/git"
)

// The stage summaries: bounded, names and statuses only, and one failed
// read is that row's error beside the others.
func TestPipelineStagesAreBoundedAndReportPerPipelineFailures(t *testing.T) {
	t.Parallel()
	app := NewApp()
	app.forgeService().SetFakes(forgeapp.Fakes{Pipeline: func(_ context.Context, _ gitops.RepoReference, id string, _ *gitops.CIPipeline, _ []string) (gitops.CIPipeline, error) {
		if id == "2" {
			return gitops.CIPipeline{}, errors.New("HTTP 404")
		}
		return pipelineWith(gitops.CIStatusFailed, gitops.CIJob{ID: "7", Name: "unit", Status: gitops.CIStatusFailed}), nil
	}})
	ids := make([]string, maxPipelineStageReads+1)
	for i := range ids {
		ids[i] = fmt.Sprint(i + 1)
	}
	if _, err := app.ReadPipelineStages(context.Background(), testPR.Repository(), ids, true); err == nil {
		t.Fatal("a read over the bound was accepted")
	}
	got, err := app.ReadPipelineStages(context.Background(), testPR.Repository(), []string{"1", "2"}, true)
	if err != nil {
		t.Fatal(err)
	}
	one := got["1"]
	if one.Error != "" || len(one.Stages) != 1 || one.Stages[0].Name != "test" || one.Stages[0].Status != gitops.CIStatusFailed || len(one.Stages[0].Jobs) != 0 {
		t.Fatalf("pipeline 1 = %+v", one)
	}
	if two := got["2"]; two.Error == "" || len(two.Stages) != 0 {
		t.Fatalf("pipeline 2 = %+v", two)
	}
}
