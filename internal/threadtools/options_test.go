package threadtools

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
)

func catalogOf(name string) Catalog {
	return Catalog{
		Reachable: true,
		OS:        "darwin",
		Providers: []ProviderOption{{ID: "claude", Name: "Claude Code", DefaultModel: "opus-5", Models: []ModelOption{{Slug: "opus-5", Efforts: []string{"low", "high"}, DefaultEffort: "high"}}}},
		Projects:  []ProjectOption{{ID: "p1", Name: name + " repo", Path: "/src/" + name, WorktreeCount: new(1), Workspaces: []WorkspaceOption{{Path: "/src/" + name}, {Path: "/src/" + name + "-wt", Branch: "topic", Worktree: true}}}},
	}
}

// TestOptionsWithoutPairingIsOneInlineRow that says nothing about
// computers.
func TestOptionsWithoutPairingIsOneInlineRow(t *testing.T) {
	app := newFakeApp("Laptop")
	app.catalog = catalogOf("laptop")
	app.addThread(Thread{ID: "caller-thread", Provider: "codex", Model: "gpt-5", Effort: "high", Mode: "plan", RuntimeMode: string(provider.RuntimeApprovalRequired)})

	result := call(t, New(app), localCaller(), "thread_options", `{}`)
	if _, present := result["computers"]; present {
		t.Fatal("an unpaired result groups by computer")
	}
	if result["os"] != "darwin" || result["reachable"] != true {
		t.Fatalf("result = %v", result)
	}
	if len(rows(t, result["providers"])) != 1 || len(rows(t, result["projects"])) != 1 {
		t.Fatalf("catalogs did not come through: %v", result)
	}
	modes := rows(t, result["runtime_modes"])
	if len(modes) != len(provider.AllRuntimeModes) {
		t.Fatalf("runtime_modes = %v", result["runtime_modes"])
	}
	defaults := result["defaults"].(map[string]any)
	if defaults["provider"] != "codex" || defaults["model"] != "gpt-5" || defaults["effort"] != "high" || defaults["mode"] != "plan" || defaults["runtime_mode"] != string(provider.RuntimeApprovalRequired) {
		t.Fatalf("defaults are not the caller's own settings: %v", defaults)
	}
	if _, present := result["computer_id"]; present {
		t.Error("an unpaired row names a computer")
	}
}

// TestOptionsPutsTheCallersComputerFirstAndCarriesDefaultsOnlyThere.
func TestOptionsPutsTheCallersComputerFirstAndCarriesDefaultsOnlyThere(t *testing.T) {
	p := newPair(t)
	p.local.catalog, p.remote.catalog = catalogOf("laptop"), catalogOf("studio")
	p.local.addThread(Thread{ID: "caller-thread", Provider: "claude", Model: "opus-5"})
	p.remote.addThread(Thread{ID: "caller-thread", Provider: "codex", Model: "gpt-5"})

	result := call(t, p.server, localCaller(), "thread_options", `{}`)
	computers := rows(t, result["computers"])
	if len(computers) != 2 {
		t.Fatalf("computers = %v", result["computers"])
	}
	first, second := computers[0].(map[string]any), computers[1].(map[string]any)
	if first["computer_id"] != "laptop" || first["local"] != true {
		t.Fatalf("the caller's own computer is not first: %v", first)
	}
	if first["defaults"] == nil {
		t.Error("the caller's row does not state the defaults a spawn inherits")
	}
	if second["computer_id"] != "studio" || second["defaults"] != nil {
		t.Fatalf("a peer row carries the wrong identity or someone else's defaults: %v", second)
	}
	if projects := rows(t, second["projects"]); len(projects) != 1 || field(t, projects[0], "project") != "studio repo" {
		t.Fatalf("the peer's own projects did not come back: %v", second["projects"])
	}
}

// TestOptionsTurnsASilentComputerIntoAnErrorRow.
func TestOptionsTurnsASilentComputerIntoAnErrorRow(t *testing.T) {
	p := newPair(t)
	p.local.catalog = catalogOf("laptop")
	p.local.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	p.local.peers["studio"] = brokenPeer{computer: Computer{ID: "studio", Name: "Studio"}, err: publicf(CodeUnreachable, "Studio is offline.")}

	result := call(t, p.server, localCaller(), "thread_options", `{}`)
	if len(rows(t, result["computers"])) != 1 {
		t.Fatalf("computers = %v", result["computers"])
	}
	if len(rows(t, result["errors"])) != 1 {
		t.Fatalf("errors = %v", result["errors"])
	}
	if note, _ := result["note"].(string); !strings.Contains(note, "did not answer") {
		t.Errorf("note = %q", note)
	}
}

// TestOptionsForOneComputerAsksOnlyThatOne.
func TestOptionsForOneComputerAsksOnlyThatOne(t *testing.T) {
	p := newPair(t)
	p.remote.catalog = catalogOf("studio")
	p.remote.addThread(Thread{ID: "caller-thread", Provider: "codex"})

	result := call(t, p.server, localCaller(), "thread_options", `{"computer_id":"studio"}`)
	computers := rows(t, result["computers"])
	if len(computers) != 1 || field(t, computers[0], "computer_id") != "studio" {
		t.Fatalf("computers = %v", result["computers"])
	}
	callErr(t, p.server, localCaller(), "thread_options", `{"computer_id":"nowhere"}`, CodeInvalidRequest)
}

// TestRuntimeModeOptionsExplainEachMode, because a permission level the
// model cannot read is a permission level it will guess at.
func TestRuntimeModeOptionsExplainEachMode(t *testing.T) {
	options := RuntimeModeOptions()
	if len(options) != len(provider.AllRuntimeModes) {
		t.Fatalf("%d options for %d modes", len(options), len(provider.AllRuntimeModes))
	}
	for index, mode := range provider.AllRuntimeModes {
		option := options[index]
		if option["runtime_mode"] != string(mode) {
			t.Fatalf("option %d = %v, want %s", index, option, mode)
		}
		if text, _ := option["meaning"].(string); text == "" {
			t.Errorf("%s has no explanation", mode)
		}
	}
}

// TestOptionsWithoutPairingReturnsItsOwnFailure. The one computer a solo
// call describes is the computer the caller is running on, so answering
// {"reachable": false} for it would describe the caller as unreachable
// instead of saying the read failed.
func TestOptionsWithoutPairingReturnsItsOwnFailure(t *testing.T) {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: "caller-thread"})
	app.catalogErr = publicf(CodeInvalidRequest, "The project list could not be read.")

	message := callErr(t, New(app), localCaller(), "thread_options", `{}`, CodeInvalidRequest)
	if !strings.Contains(message, "project list could not be read") {
		t.Errorf("message = %q", message)
	}
}

// TestOptionsWhatNarrowsToOneSection: a model looking up a group gets the
// groups, not every worktree of every project, and the narrowing reaches the
// App so it can skip the reads the section does not need.
func TestOptionsWhatNarrowsToOneSection(t *testing.T) {
	app := newFakeApp("Laptop")
	app.catalog = catalogOf("laptop")
	app.catalog.Projects[0].Groups = []GroupOption{{ID: "g1", Name: "MR Reviews"}}
	app.catalog.Projects[0].WorktreesError = "git worktree list failed"
	app.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	server := New(app)

	groups := call(t, server, localCaller(), "thread_options", `{"what":"groups"}`)
	for _, absent := range []string{"providers", "runtime_modes"} {
		if _, present := groups[absent]; present {
			t.Errorf("what groups carries %s", absent)
		}
	}
	project := rows(t, groups["projects"])[0].(map[string]any)
	if _, present := project["workspaces"]; present || project["path"] != nil || project["worktree_count"] != nil || project["worktrees_error"] != nil {
		t.Errorf("what groups carries workspaces, a path, a worktree count or a worktree error: %v", project)
	}
	if len(rows(t, project["groups"])) != 1 || app.catalogs[0].What != OptionsGroups {
		t.Errorf("groups = %v, the App was asked for %q", project["groups"], app.catalogs[0].What)
	}

	models := call(t, server, localCaller(), "thread_options", `{"what":"models"}`)
	if _, present := models["projects"]; present || len(rows(t, models["providers"])) != 1 || models["runtime_modes"] == nil {
		t.Errorf("what models = %v", models)
	}
	projects := call(t, server, localCaller(), "thread_options", `{"what":"projects"}`)
	project = rows(t, projects["projects"])[0].(map[string]any)
	if _, present := project["groups"]; present || project["workspaces"] != nil || project["path"] != "/src/laptop" || project["worktrees_error"] != "git worktree list failed" {
		t.Errorf("what projects = %v", project)
	}
	// An empty section kept by what is still stated, as an answer.
	app.catalog.Projects = nil
	if empty := call(t, server, localCaller(), "thread_options", `{"what":"groups"}`); empty["projects"] == nil {
		t.Errorf("an empty projects section vanished: %v", empty)
	}
	callErr(t, server, localCaller(), "thread_options", `{"what":"everything"}`, CodeInvalidRequest)
}

// TestOptionsIsASummaryUntilAskedForMore: with no filter, each project states
// how many worktrees it has and each provider its default model, and neither
// lists them. project_id lists that project's checkouts, provider that
// provider's models, and the two combine.
func TestOptionsIsASummaryUntilAskedForMore(t *testing.T) {
	app := newFakeApp("Laptop")
	app.catalog = catalogOf("laptop")
	app.catalog.Projects[0].ID = projectOverflow
	app.catalog.Projects[0].Groups = []GroupOption{{ID: "g1", Name: "Sweep"}}
	app.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	server := New(app)

	for _, tc := range []struct {
		args               string
		workspaces, models bool
		projects, groups   bool
		providers          bool
	}{
		{args: `{}`, projects: true, groups: true, providers: true},
		{args: `{"project_id":"` + projectOverflow + `"}`, workspaces: true, projects: true, groups: true, providers: true},
		{args: `{"provider":"claude"}`, models: true, projects: true, groups: true, providers: true},
		{args: `{"provider":"claude","project_id":"` + projectOverflow + `"}`, workspaces: true, models: true, projects: true, groups: true, providers: true},
		{args: `{"what":"projects"}`, projects: true},
		{args: `{"what":"projects","project_id":"` + projectOverflow + `"}`, workspaces: true, projects: true},
		{args: `{"what":"models"}`, models: true, providers: true},
		{args: `{"what":"models","provider":"claude"}`, models: true, providers: true},
	} {
		result := call(t, server, localCaller(), "thread_options", tc.args)
		if _, present := result["projects"]; present != tc.projects {
			t.Errorf("%s: projects present = %v, want %v", tc.args, present, tc.projects)
		}
		if tc.projects {
			project := rows(t, result["projects"])[0].(map[string]any)
			if project["project_id"] != projectOverflow || project["path"] != "/src/laptop" || project["worktree_count"] != float64(1) {
				t.Errorf("%s: project summary = %v", tc.args, project)
			}
			if _, present := project["workspaces"]; present != tc.workspaces {
				t.Errorf("%s: workspaces present = %v, want %v", tc.args, present, tc.workspaces)
			}
			if tc.workspaces && len(rows(t, project["workspaces"])) != 2 {
				t.Errorf("%s: workspaces = %v, want the root and the worktree", tc.args, project["workspaces"])
			}
			if _, present := project["groups"]; present != tc.groups {
				t.Errorf("%s: groups present = %v, want %v", tc.args, present, tc.groups)
			}
		}
		_, present := result["providers"]
		if _, profiles := result["profiles"]; present != tc.providers || profiles != tc.providers || (result["runtime_modes"] != nil) != tc.providers {
			t.Errorf("%s: providers %v, profiles %v, runtime modes %v; want each %v", tc.args, present, profiles, result["runtime_modes"], tc.providers)
		}
		if tc.providers {
			option := rows(t, result["providers"])[0].(map[string]any)
			if option["provider"] != "claude" || option["name"] != "Claude Code" || option["default_model"] != "opus-5" {
				t.Errorf("%s: provider summary = %v", tc.args, option)
			}
			if _, present := option["models"]; present != tc.models {
				t.Errorf("%s: models present = %v, want %v", tc.args, present, tc.models)
			}
		}
		if result["defaults"] == nil {
			t.Errorf("%s: the caller's defaults are missing", tc.args)
		}
	}
	// The App may hand out a list it caches, which a summary leaves whole.
	if len(app.catalog.Providers[0].Models) != 1 || len(app.catalog.Projects[0].Workspaces) != 2 {
		t.Fatalf("a summary cut the App's own catalog: %+v", app.catalog)
	}
}

// TestOptionsStatesZeroAndUnknown: no worktrees is a count of 0, a count git
// could not give is absent beside its reason, and a provider with no models
// says so when its models are asked for.
func TestOptionsStatesZeroAndUnknown(t *testing.T) {
	app := newFakeApp("Laptop")
	app.catalog = Catalog{Reachable: true,
		Providers: []ProviderOption{{ID: "codex", Name: "Codex"}},
		Projects:  []ProjectOption{{ID: "p1", Name: "Empty", WorktreeCount: new(0)}, {ID: "p2", Name: "Broken", WorktreesError: "not a git repository"}},
	}
	app.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	server := New(app)

	projects := rows(t, call(t, server, localCaller(), "thread_options", `{}`)["projects"])
	if got := field(t, projects[0], "worktree_count"); got != float64(0) {
		t.Errorf("no worktrees reads %v, want 0", got)
	}
	broken := projects[1].(map[string]any)
	if _, present := broken["worktree_count"]; present || broken["worktrees_error"] != "not a git repository" {
		t.Errorf("an unreadable project = %v, want its error and no count", broken)
	}
	for _, args := range []string{`{"what":"models"}`, `{"provider":"codex"}`} {
		option := rows(t, call(t, server, localCaller(), "thread_options", args)["providers"])[0].(map[string]any)
		if models, ok := option["models"].([]any); !ok || len(models) != 0 {
			t.Errorf("%s: models = %v, want an empty list", args, option["models"])
		}
	}
}

// TestOptionsRefusesAFilterItsSectionLeavesOut before any computer is asked.
func TestOptionsRefusesAFilterItsSectionLeavesOut(t *testing.T) {
	p := newPair(t)
	p.local.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	for args, want := range map[string]string{
		`{"what":"models","project_id":"docs"}`:     "takes no project_id",
		`{"what":"groups","provider":"claude"}`:     "takes no provider",
		`{"what":" projects ","provider":"claude"}`: "takes no provider",
	} {
		if message := callErr(t, p.server, localCaller(), "thread_options", args, CodeInvalidRequest); !strings.Contains(message, want) {
			t.Errorf("%s: message = %q, want %q", args, message, want)
		}
	}
	if len(p.local.catalogs) != 0 || len(p.peer.queries) != 0 {
		t.Errorf("a refused call read %v here and %v there", p.local.catalogs, p.peer.queries)
	}
}

// TestASummaryResolvesProfilesAgainstEveryModel: the models a summary leaves
// out still decide which profiles each computer runs, those a paired computer
// runs without listing included. The agent reads neither list.
func TestASummaryResolvesProfilesAgainstEveryModel(t *testing.T) {
	p := newPair(t)
	p.local.catalog = Catalog{Reachable: true, Providers: []ProviderOption{claudeOption}}
	p.remote.catalog = Catalog{Reachable: true, Providers: []ProviderOption{liveClaude}}
	p.local.roster = Roster{Profiles: []AgentProfile{
		{Name: "Listed", UseFor: "x", Provider: "claude", Model: model("claude", "claude-opus-5-5")},
		{Name: "Unlisted", UseFor: "x", Provider: "claude", Model: model("claude", "claude-opus-4-8")},
	}}
	p.local.addThread(Thread{ID: "caller-thread", Provider: "claude", Model: "opus-5"})

	result := call(t, p.server, localCaller(), "thread_options", `{}`)
	there := rows(t, result["computers"])[1].(map[string]any)
	var names []string
	for _, row := range rows(t, there["profiles"]) {
		names = append(names, field(t, row, "name").(string))
	}
	if !slices.Equal(names, []string{"Listed", "Unlisted"}) {
		t.Errorf("the paired computer runs %v, want both profiles", names)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{`"models"`, "unlisted_models", "claude-sonnet-5"} {
		if strings.Contains(string(encoded), leaked) {
			t.Errorf("the summary carries %s: %s", leaked, encoded)
		}
	}
	// What crosses between the computers is whole.
	raw, err := New(p.remote).CallForwarded(t.Context(), localCaller(), "thread_options", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	row, err := peerOptions(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if len(row.Providers) != 1 || len(row.Providers[0].Models) != len(liveClaude.Models) || len(row.Providers[0].Unlisted) != len(liveClaude.Unlisted) {
		t.Errorf("the forwarded answer lost models: %+v", row.Providers)
	}
}

// TestOptionsSizes holds the answers to a large computer's catalog: 12
// projects of 48 worktrees each, and the model lists of roster_test.go. The
// summary stays small whatever the worktrees, and one project's checkouts
// fit in one tool result.
func TestOptionsSizes(t *testing.T) {
	app := newFakeApp("Laptop")
	app.roster = familyRoster()
	app.addThread(Thread{ID: "caller-thread", Provider: "claude", Model: "claude-opus-5-5"})
	app.catalog = Catalog{Reachable: true, OS: "linux", Providers: []ProviderOption{liveClaude, liveCodex}}
	projectID := func(n int) string { return fmt.Sprintf("4f1c2b9e-5d3a-4c7e-9b1a-%012d", n) }
	for n := range 12 {
		root := fmt.Sprintf("/home/dev/projects/service-%02d", n)
		project := ProjectOption{ID: projectID(n), Name: fmt.Sprintf("Service %02d", n), Slug: fmt.Sprintf("service-%02d", n), Path: root,
			WorktreeCount: new(48), Workspaces: []WorkspaceOption{{Path: root}}}
		for w := range 48 {
			branch := fmt.Sprintf("feature/rework-the-request-pipeline-%02d", w)
			project.Workspaces = append(project.Workspaces, WorkspaceOption{
				Path: fmt.Sprintf("/home/dev/.config/agent-overflow/worktrees/service-%02d/%s", n, strings.ReplaceAll(branch, "/", "-")), Branch: branch, Worktree: true})
		}
		for g := range 3 {
			project.Groups = append(project.Groups, GroupOption{ID: fmt.Sprintf("8a7d1c30-2b4e-4f6a-8c5d-%06d%06d", n, g), Name: fmt.Sprintf("Batch %d", g)})
		}
		app.catalog.Projects = append(app.catalog.Projects, project)
	}
	server := New(app)
	size := func(args string) int {
		t.Helper()
		encoded, err := json.Marshal(call(t, server, localCaller(), "thread_options", args))
		if err != nil {
			t.Fatal(err)
		}
		return len(encoded)
	}
	whole, err := json.Marshal(app.catalog)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("whole catalog: %d bytes", len(whole))
	for _, tc := range []struct {
		args string
		max  int
	}{
		{`{}`, 10 << 10},
		{`{"project_id":"` + projectID(0) + `"}`, 16 << 10},
		{`{"provider":"claude"}`, 10 << 10},
		{`{"what":"projects"}`, 4 << 10},
		{`{"what":"groups"}`, 6 << 10},
		{`{"what":"models"}`, 8 << 10},
	} {
		got := size(tc.args)
		t.Logf("%s: %d bytes", tc.args, got)
		if got > tc.max {
			t.Errorf("%s answers %d bytes, over %d", tc.args, got, tc.max)
		}
	}
}

// TestOptionsWhatReachesThePeer so a paired computer narrows its own row.
func TestOptionsWhatReachesThePeer(t *testing.T) {
	p := newPair(t)
	p.local.catalog, p.remote.catalog = catalogOf("laptop"), catalogOf("studio")
	p.local.addThread(Thread{ID: "caller-thread", Provider: "claude"})

	result := call(t, p.server, localCaller(), "thread_options", `{"what":"models"}`)
	peer := rows(t, result["computers"])[1].(map[string]any)
	if _, present := peer["projects"]; present || p.remote.catalogs[0].What != OptionsModels {
		t.Fatalf("the peer did not narrow its row: %v", peer)
	}
}
