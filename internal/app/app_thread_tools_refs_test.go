package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
)

// typoOf changes one hex digit of a UUID, the mistake a model makes when it
// copies one across a compaction.
func typoOf(t *testing.T, id string) string {
	t.Helper()
	index := strings.LastIndexByte(id, '-') + 1
	if index <= 0 || index >= len(id) {
		t.Fatalf("not a UUID: %q", id)
	}
	digit := byte('0')
	if id[index] == '0' {
		digit = '1'
	}
	return id[:index] + string(digit) + id[index+1:]
}

// TestSpawnProjectMissListsProjectsAndPassesOtherFailures: a spawn naming a
// project id this computer does not have is refused beside the projects it
// has, named for the computer that reads the refusal; a failure to read the
// project is the store's own error, never "there is no project".
func TestSpawnProjectMissListsProjectsAndPassesOtherFailures(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	docs := f.secondProject(t, "Docs")
	adapter := f.adapter()
	local, err := adapter.localOrigin(f.callerIdentity())
	if err != nil {
		t.Fatalf("localOrigin: %v", err)
	}
	typo := typoOf(t, docs.ID)

	_, err = adapter.spawnThreadOptions(t.Context(), local, threadtools.SpawnCall{Prompt: "go", ProjectID: typo})
	code, message, _ := errorsx.PublicDetails(err)
	if code != threadtools.CodeNotFound || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("miss = %q %q (%v)", code, message, err)
	}
	if !strings.Contains(message, fmt.Sprintf("project_id %q on this computer", typo)) || !strings.Contains(message, fmt.Sprintf("Docs [%s] (%s)", docs.Slug, docs.ID)) || !strings.Contains(message, "("+f.caller.ProjectID+")") {
		t.Errorf("miss does not list the projects beside the id: %s", message)
	}

	// A paired computer's spawn reads the refusal there, where "this
	// computer" is the one that asked.
	peer := local
	peer.caller = threadtools.Caller{ThreadID: "peer-caller", ComputerID: "peer", ComputerName: "Peer"}
	peer.foreign, peer.ownerDevice = true, "peer-device"
	_, err = adapter.spawnThreadOptions(threadtools.WithForwarded(t.Context()), peer, threadtools.SpawnCall{Prompt: "go", ProjectID: typo})
	code, message, _ = errorsx.PublicDetails(err)
	if code != threadtools.CodeNotFound || strings.Contains(message, "this computer") || !strings.Contains(message, docs.ID) {
		t.Errorf("forwarded miss = %q %q", code, message)
	}

	// A read that fails for another reason is that failure.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = adapter.spawnThreadOptions(cancelled, local, threadtools.SpawnCall{Prompt: "go", ProjectID: docs.ID})
	if code, _, _ := errorsx.PublicDetails(err); !errors.Is(err, context.Canceled) || errors.Is(err, store.ErrNotFound) || code == threadtools.CodeNotFound {
		t.Errorf("failed read = %q (%v), want the context's error unmasked", code, err)
	}

	if _, err := adapter.spawnThreadOptions(t.Context(), local, threadtools.SpawnCall{Prompt: "go", ProjectID: docs.ID}); err != nil {
		t.Errorf("spawn into an existing project: %v", err)
	}
}

// TestGroupProjectMissListsProjects: a named group in a project id this
// computer does not have is refused as that project's miss, beside the
// projects there are; in a project it has, the group's own miss stands.
func TestGroupProjectMissListsProjects(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	docs := f.secondProject(t, "Docs")
	adapter := f.adapter()
	typo := typoOf(t, docs.ID)

	_, err := adapter.UpdateGroup(t.Context(), f.callerIdentity(), threadtools.GroupCall{Group: "Release", ProjectID: typo, Delete: true})
	code, message, _ := errorsx.PublicDetails(err)
	if code != threadtools.CodeNotFound || !strings.Contains(message, typo) || !strings.Contains(message, "("+docs.ID+")") {
		t.Errorf("project miss = %q %q", code, message)
	}
	_, err = adapter.UpdateGroup(t.Context(), f.callerIdentity(), threadtools.GroupCall{Group: "Release", ProjectID: docs.ID, Delete: true})
	code, message, _ = errorsx.PublicDetails(err)
	if code != threadtools.CodeNotFound || !strings.Contains(message, `No group named "Release"`) {
		t.Errorf("group miss = %q %q", code, message)
	}
}

// TestThreadToolsNameAPairedComputerAndItsProjects: through a real pairing,
// a computer is named by its name and a project there by its slug, and a
// mistyped project id comes back from that computer beside its projects.
func TestThreadToolsNameAPairedComputerAndItsProjects(t *testing.T) {
	t.Parallel()
	p := newReachPair(t)
	computers, err := p.adapter().PairedComputers(t.Context())
	if err != nil || len(computers) != 1 || computers[0].Name == "" {
		t.Fatalf("paired computers = %+v (%v)", computers, err)
	}
	name := strings.ToUpper(computers[0].Name)
	project, err := p.dest.store.GetProject(p.project)
	if err != nil {
		t.Fatal(err)
	}

	result := p.call(t, "thread_options", fmt.Sprintf(`{"computer_id":%q,"project_id":%q,"what":"projects"}`, name, project.Slug))
	rows, _ := result["computers"].([]any)
	if len(rows) != 1 {
		t.Fatalf("thread_options = %v", result)
	}
	row, _ := rows[0].(map[string]any)
	projects, _ := row["projects"].([]any)
	if row["computer_id"] != p.computer || len(projects) != 1 {
		t.Fatalf("thread_options by name = %v", row)
	}
	listed, _ := projects[0].(map[string]any)
	if listed["project_id"] != p.project || listed["slug"] != project.Slug {
		t.Errorf("listed project = %v", listed)
	}

	typo := typoOf(t, p.project)
	_, err = p.callRaw(t, "thread_spawn", fmt.Sprintf(`{"prompt":"go","computer_id":%q,"project_id":%q}`, name, typo))
	code, message, _ := errorsx.PublicDetails(err)
	// The refusal comes back over the peer request path, which names the
	// destination: "this computer" would read as the caller's own.
	where := cmp.Or(p.dest.backendDisplayName(), "the computer it was sent to")
	if code != threadtools.CodeNotFound || !strings.Contains(message, typo) || !strings.Contains(message, "("+p.project+")") ||
		strings.Contains(message, "this computer") || !strings.Contains(message, "on "+where+".") {
		t.Errorf("remote miss = %q %q", code, message)
	}
}
