package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/remotejobs"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"github.com/google/uuid"
)

// TestRemoteToolsNameComputersAndProjects: over a real pairing, remote
// tools take a computer's name and a destination project's name where they
// take ids, resolved on this computer before anything is sent. A mistyped
// id, an unknown name and a name two projects share are refused beside the
// computers or projects there are, and a computer named by name meets the
// same opt-in as one named by id.
func TestRemoteToolsNameComputersAndProjects(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	destination := newPairedBackend(t)
	source := identityApp(t)
	profiles := t.TempDir()
	manager, err := newTestBackends(t, profiles, "source", "test")
	if err != nil {
		t.Fatal(err)
	}
	source.backends = manager
	t.Cleanup(func() { _ = source.remoteMCPServer().Close() })
	ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitBudget(t))
	defer cancel()
	// Two more pairings nothing answers on: one whose agent commands are
	// off, which no refusal may list, and one that is on.
	hidden := deviceclient.Session{BackendID: uuid.NewString(), BackendName: "Hidden box", SessionID: "test", Credential: "test", Endpoint: "https://127.0.0.1:1"}
	spare := deviceclient.Session{BackendID: uuid.NewString(), BackendName: "Spare box", SessionID: "test", Credential: "test", Endpoint: "https://127.0.0.1:1"}
	for _, session := range []deviceclient.Session{hidden, spare} {
		if err := deviceclient.SaveSession(profiles, session); err != nil {
			t.Fatal(err)
		}
	}
	setAgentAccess(t, source, spare.BackendID, true)
	invite, _ := destination.mintLink(t, "full")
	peer, err := manager.Add(ctx, invite.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := destination.app.ConfirmDevicePairing(context.Background(), invite.LinkID); err != nil {
		t.Fatal(err)
	}
	if err := manager.Await(ctx, peer.ID, peer.SessionID); err != nil {
		t.Fatal(err)
	}
	var name string
	rows, err := manager.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == peer.ID {
			name = remoteProfileName(row)
		}
	}
	if name == "" {
		t.Fatalf("the destination has no name in %+v", rows)
	}
	target, err := destination.app.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Target Repo", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := destination.app.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "Docs", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	docsTwo, err := destination.app.store.CreateProject(store.Project{ID: uuid.NewString(), Name: "docs", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	destination.app.remoteJobs, err = remotejobs.New(ctx, destination.app.store, func(_ context.Context, cwd string, _ []string, out io.Writer) (remotejobs.Outcome, error) {
		starts.Add(1)
		if cwd != target.Path {
			t.Errorf("ran in %s, want %s", cwd, target.Path)
		}
		_, _ = io.WriteString(out, "done")
		return remotejobs.Outcome{ExitCode: 0}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(destination.app.remoteJobs.Close)
	if err := source.SetAgentComputerEnabled(ctx, peer.ID, true); err != nil {
		t.Fatal(err)
	}
	thread, token := remoteMCPThread(t, source, string(provider.Codex))
	endpoint := remoteMCPEndpoint(t, source, thread, token)
	run := func(computer, project string, wantError bool) string {
		t.Helper()
		args := map[string]any{"computer_id": computer, "project_id": project, "request_id": uuid.NewString(), "argv": []string{"true"}, "wait_seconds": 5}
		return string(remoteMCPCall(t, endpoint, "remote_run", args, wantError))
	}

	// A name, matched under case folding, runs exactly as the ids do.
	var receipt remoteMCPResult
	if err := json.Unmarshal([]byte(run(strings.ToUpper(name), "target repo", false)), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.State != "succeeded" || starts.Load() != 1 {
		t.Fatalf("run by name: state %s, starts %d", receipt.State, starts.Load())
	}
	status := string(remoteMCPCall(t, endpoint, "remote_status", map[string]any{"computer_id": name, "request_id": receipt.ID}, false))
	if !strings.Contains(status, `"state":"succeeded"`) {
		t.Errorf("remote_status by name = %s", status)
	}

	// A mistyped project id reaches the destination, which answers beside
	// its projects.
	typo := typoOf(t, target.ID)
	refusal := run(peer.ID, typo, true)
	if !strings.HasPrefix(refusal, "[remote_project_not_found]") || !strings.Contains(refusal, fmt.Sprintf("%q", typo)) || !strings.Contains(refusal, "Target Repo ("+target.ID+")") {
		t.Errorf("mistyped project id = %s", refusal)
	}
	// An unknown name and a shared one are refused here.
	refusal = run(peer.ID, "target", true)
	if !strings.HasPrefix(refusal, "[remote_project_not_found]") || !strings.Contains(refusal, `"target"`) || !strings.Contains(refusal, "Target Repo ("+target.ID+")") {
		t.Errorf("unknown project name = %s", refusal)
	}
	refusal = run(peer.ID, "DOCS", true)
	if !strings.HasPrefix(refusal, "[remote_invalid_project]") || !strings.Contains(refusal, "Docs ("+docs.ID+")") || !strings.Contains(refusal, "docs ("+docsTwo.ID+")") || strings.Contains(refusal, target.ID) {
		t.Errorf("shared project name = %s", refusal)
	}
	// An unknown computer, by name or by a mistyped id, is refused beside
	// the paired computers.
	// the computers remote_computers lists, never one whose agent
	// commands are off.
	refusal = run("nowhere", target.ID, true)
	if !strings.HasPrefix(refusal, "[remote_invalid_computer]") || !strings.Contains(refusal, `"nowhere"`) || !strings.Contains(refusal, name+" ("+peer.ID+")") || !strings.Contains(refusal, "Spare box") {
		t.Errorf("unknown computer name = %s", refusal)
	}
	refusal = run(typoOf(t, peer.ID), target.ID, true)
	if !strings.HasPrefix(refusal, "[remote_not_paired]") || !strings.Contains(refusal, name+" ("+peer.ID+")") {
		t.Errorf("mistyped computer id = %s", refusal)
	}
	for _, text := range []string{run("nowhere", target.ID, true), run(typoOf(t, peer.ID), target.ID, true), run("SPARE BOX ", target.ID, true)} {
		if strings.Contains(text, "Hidden box") || strings.Contains(text, hidden.BackendID) {
			t.Errorf("a refusal named a computer whose agent commands are off: %s", text)
		}
	}
	// Named, that computer resolves and is refused for being off.
	if refusal := run("hidden BOX", target.ID, true); !strings.HasPrefix(refusal, "[remote_access_disabled]") {
		t.Errorf("a computer that is off, by name = %s", refusal)
	}
	if starts.Load() != 1 {
		t.Fatalf("a refused run started: %d starts", starts.Load())
	}

	// A request_id that may have run on one computer never starts on
	// another, as a name that now resolves elsewhere would ask after a lost
	// reply. One the first computer refused before accepting it may.
	retry := map[string]any{"computer_id": "Spare box", "project_id": "Target Repo", "request_id": receipt.ID, "argv": []string{"true"}, "wait_seconds": 5}
	refusal = string(remoteMCPCall(t, endpoint, "remote_run", retry, true))
	if !strings.HasPrefix(refusal, "[remote_request_conflict]") || !strings.Contains(refusal, "computer "+peer.ID) || !strings.Contains(refusal, receipt.ID) {
		t.Errorf("a request_id started elsewhere = %s", refusal)
	}
	refused := map[string]any{"computer_id": peer.ID, "project_id": typo, "request_id": uuid.NewString(), "argv": []string{"true"}, "wait_seconds": 5}
	remoteMCPCall(t, endpoint, "remote_run", refused, true)
	refused["computer_id"] = spare.BackendID
	if refusal := string(remoteMCPCall(t, endpoint, "remote_run", refused, true)); strings.Contains(refusal, "remote_request_conflict") {
		t.Errorf("a request_id refused elsewhere was held: %s", refusal)
	}

	// Named by name, a computer whose agent commands are off is refused as
	// it is by id, before its projects are listed or anything runs.
	if err := source.SetAgentComputerEnabled(ctx, peer.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"Target Repo", target.ID} {
		if refusal := run(name, project, true); !strings.HasPrefix(refusal, "[remote_access_disabled]") {
			t.Errorf("disabled computer by name, project %q = %s", project, refusal)
		}
	}
	// A retry of the run that may have run keeps its request_id and says
	// so, whether its project is named by id or by name.
	for _, project := range []string{"Target Repo", target.ID} {
		retry := map[string]any{"computer_id": name, "project_id": project, "request_id": receipt.ID, "argv": []string{"true"}, "wait_seconds": 5}
		refusal := string(remoteMCPCall(t, endpoint, "remote_run", retry, true))
		if !strings.HasPrefix(refusal, "[remote_access_disabled]") || !strings.Contains(refusal, "request "+receipt.ID) || !strings.Contains(refusal, "may already have run") {
			t.Errorf("retry on a disabled computer, project %q = %s", project, refusal)
		}
	}
	if starts.Load() != 1 {
		t.Fatalf("a disabled computer ran a command: %d starts", starts.Load())
	}
}

// TestRemoteComputerNamesNeedARemoteToolsCaller: a computer reference is
// resolved only for a caller remote tools admit, so a refusal lists no
// paired computer to anyone else.
func TestRemoteComputerNamesNeedARemoteToolsCaller(t *testing.T) {
	t.Parallel()
	a := identityApp(t)
	peer := remoteToolsPeer(t, a, t.TempDir())
	_, err := a.remoteComputerArg(context.Background(), "nowhere")
	if code, message, _ := errorsx.PublicDetails(err); code != "remote_session_required" || strings.Contains(message, peer) {
		t.Errorf("resolution without a caller = %q %q", code, message)
	}
}
