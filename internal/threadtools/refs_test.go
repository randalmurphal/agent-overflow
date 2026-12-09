package threadtools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/entityid"
)

const (
	projectOverflow = "1c420897-42c8-4073-b384-5f0d2e6a9c11"
	projectDocs     = "2d531908-53d9-4184-a495-6a1e3f7b0d22"
	projectDocsTwo  = "3e64201a-64ea-4295-b5a6-7b2f408c1e33"
	computerStudio  = "8b7c6d5e-4f3a-4b2c-9d1e-0f1a2b3c4d5e"
	computerBuild   = "9c8d7e6f-5a4b-4c3d-8e2f-1a2b3c4d5e6f"
	computerBuild2  = "ad9e8f70-6b5c-4d4e-9f30-2b3c4d5e6f70"
)

// TestMatchRefRules: an exact id, then an exact slug, then an exact name,
// then a name or slug under case folding; the first rule that matches
// anything decides, and a tie under it resolves nothing.
func TestMatchRefRules(t *testing.T) {
	candidates := []RefCandidate{
		{ID: projectOverflow, Name: "Agent Overflow", Slug: "agent-overflow"},
		{ID: projectDocs, Name: "Docs", Slug: "docs"},
		{ID: projectDocsTwo, Name: "docs", Slug: "docs-2"},
	}
	for _, tc := range []struct {
		ref  string
		want string
		tied []string
	}{
		{ref: projectOverflow, want: projectOverflow},
		{ref: "  " + projectOverflow + " ", want: projectOverflow},
		{ref: "agent-overflow", want: projectOverflow},
		{ref: "AGENT OVERFLOW", want: projectOverflow},
		{ref: "Agent-Overflow", want: projectOverflow},
		// The exact slug "docs" wins over the case-folded name "docs".
		{ref: "docs", want: projectDocs},
		{ref: "docs-2", want: projectDocsTwo},
		// The exact name wins over the case-folded tie.
		{ref: "Docs", want: projectDocs},
		{ref: "DOCS", tied: []string{projectDocs, projectDocsTwo}},
		// One character off an id is a miss, never a guess.
		{ref: "1c420897-42c8-4073-8384-5f0d2e6a9c11"},
		{ref: "agent"},
		{ref: ""},
	} {
		match, tied, ok := MatchRef(tc.ref, candidates)
		if ok != (tc.want != "") || match.ID != tc.want {
			t.Errorf("MatchRef(%q) = %q, %v; want %q", tc.ref, match.ID, ok, tc.want)
		}
		var ids []string
		for _, candidate := range tied {
			ids = append(ids, candidate.ID)
		}
		if strings.Join(ids, ",") != strings.Join(tc.tied, ",") {
			t.Errorf("MatchRef(%q) tied = %v, want %v", tc.ref, ids, tc.tied)
		}
	}
	// Two computers of one exact name tie at that rule.
	twins := []RefCandidate{{ID: computerBuild, Name: "Build"}, {ID: computerBuild2, Name: "Build"}}
	if _, tied, ok := MatchRef("Build", twins); ok || len(tied) != 2 {
		t.Errorf("exact-name twins: ok=%v tied=%v", ok, tied)
	}
}

func manyProjects(n int) []RefCandidate {
	out := make([]RefCandidate, 0, n)
	for i := range n {
		out = append(out, RefCandidate{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Name: fmt.Sprintf("Project %02d", i), Slug: fmt.Sprintf("project-%02d", i)})
	}
	return out
}

// TestRefListIsCapped: a refusal lists at most MaxRefListed candidates and
// says how many it left out.
func TestRefListIsCapped(t *testing.T) {
	if got := RefList(nil); got != "none" {
		t.Errorf("empty list = %q", got)
	}
	exact := RefList(manyProjects(MaxRefListed))
	if strings.Contains(exact, "more") || strings.Count(exact, "(") != MaxRefListed {
		t.Errorf("a full list was clipped: %s", exact)
	}
	clipped := RefList(manyProjects(MaxRefListed + 2))
	if !strings.Contains(clipped, "Project 09 [project-09] (00000000-0000-4000-8000-000000000009)") || strings.Contains(clipped, "Project 10") ||
		!strings.HasSuffix(clipped, " and 2 more (12 in all)") {
		t.Errorf("clipped list = %s", clipped)
	}
	if got := RefList([]RefCandidate{{ID: "x", Name: "same", Slug: "same"}}); got != "same (x)" {
		t.Errorf("a slug equal to its name is shown twice: %s", got)
	}
}

// computersFixture is this computer paired with three others, two of them
// named alike under case folding, each answering through its own Server.
func computersFixture(t *testing.T) (*Server, *fakeApp, map[string]*fakeApp) {
	t.Helper()
	local := newFakeApp("Laptop")
	remotes := map[string]*fakeApp{}
	for _, computer := range []Computer{{ID: computerStudio, Name: "Studio"}, {ID: computerBuild, Name: "Build box"}, {ID: computerBuild2, Name: "build box"}} {
		app := newFakeApp(computer.Name)
		app.catalog = Catalog{Reachable: true}
		remotes[computer.ID] = app
		local.computers = append(local.computers, computer)
		local.peers[computer.ID] = &serverPeer{computer: computer, server: New(app), caller: localCaller()}
	}
	local.catalog = Catalog{Reachable: true}
	return New(local), local, remotes
}

func optionsComputerIDs(t *testing.T, result map[string]any) []string {
	t.Helper()
	var ids []string
	for _, row := range rows(t, result["computers"]) {
		id, _ := field(t, row, "computer_id").(string)
		ids = append(ids, id)
	}
	return ids
}

// TestComputerParametersTakeAUniqueName: every computer parameter takes a
// computer's name as thread_options shows it, read on this computer, and
// the call goes on exactly as it would with the id.
func TestComputerParametersTakeAUniqueName(t *testing.T) {
	server, local, remotes := computersFixture(t)

	for ref, want := range map[string]string{
		computerStudio: computerStudio,
		"studio":       computerStudio,
		"STUDIO":       computerStudio,
		"Build box":    computerBuild,
		"build box":    computerBuild2,
		"local":        "laptop",
		"laptop":       "laptop",
		"LAPTOP":       "laptop",
	} {
		result := call(t, server, localCaller(), "thread_options", fmt.Sprintf(`{"computer_id":%q,"what":"groups"}`, ref))
		if got := optionsComputerIDs(t, result); len(got) != 1 || got[0] != want {
			t.Errorf("thread_options computer_id %q answered for %v, want %s", ref, got, want)
		}
	}

	// A search filter names computers the same way.
	call(t, server, localCaller(), "thread_search", `{"computers":["STUDIO","Build box"]}`)
	if len(local.searches) != 0 || len(remotes[computerStudio].searches) != 1 || len(remotes[computerBuild].searches) != 1 || len(remotes[computerBuild2].searches) != 0 {
		t.Errorf("searches: local %d, studio %d, build %d, build2 %d", len(local.searches), len(remotes[computerStudio].searches), len(remotes[computerBuild].searches), len(remotes[computerBuild2].searches))
	}

	// A spawn by name goes to that computer by its id; the app forwards
	// it from the call this computer receives.
	call(t, server, localCaller(), "thread_spawn", fmt.Sprintf(`{"prompt":"go","computer_id":"studio","project_id":%q}`, projectOverflow))
	if len(local.spawns) != 1 || local.spawns[0].ComputerID != computerStudio {
		t.Fatalf("spawns = %+v", local.spawns)
	}

	// This computer, however it is named, is its own id on the wire, which
	// the app reads as local rather than forwarding "local".
	call(t, server, localCaller(), "thread_spawn", fmt.Sprintf(`{"prompt":"go","computer_id":"local","project_id":%q}`, projectOverflow))
	call(t, server, localCaller(), "thread_spawn", fmt.Sprintf(`{"prompt":"go","computer_id":"LAPTOP","project_id":%q}`, projectOverflow))
	if len(local.spawns) != 3 || local.spawns[1].ComputerID != "laptop" || local.spawns[2].ComputerID != "laptop" {
		t.Fatalf("spawns here = %+v", local.spawns)
	}

	// A read names its thread's computer by name.
	remotes[computerStudio].addThread(Thread{ID: remoteThreadID, Title: "There"})
	shown := call(t, server, localCaller(), "thread_show", fmt.Sprintf(`{"thread_id":%q,"computer_id":"Studio"}`, remoteThreadID))
	if shown["computer_id"] != computerStudio {
		t.Errorf("thread_show by name = %v", shown["computer_id"])
	}
}

// TestComputerReferenceRefusalsListTheComputers: a name two computers share
// and a reference nothing matches are refused next to the computers there
// are, before any computer is asked anything.
func TestComputerReferenceRefusalsListTheComputers(t *testing.T) {
	server, local, remotes := computersFixture(t)

	message := callErr(t, server, localCaller(), "thread_options", `{"computer_id":"BUILD BOX"}`, CodeAmbiguous)
	if !strings.Contains(message, `"BUILD BOX" matches 2 computers`) || !strings.Contains(message, "Build box ("+computerBuild+")") || !strings.Contains(message, "build box ("+computerBuild2+")") || strings.Contains(message, computerStudio) {
		t.Errorf("ambiguity = %s", message)
	}

	typo := strings.Replace(computerStudio, "4b2c", "4b3c", 1)
	for _, tool := range []string{"thread_options", "thread_spawn", "thread_search", "thread_show", "thread_send", "thread_ask", "thread_item", "thread_cancel", "thread_group"} {
		args := map[string]any{"computer_id": typo}
		switch tool {
		case "thread_spawn":
			args["prompt"], args["project_id"] = "go", projectOverflow
		case "thread_search":
			args = map[string]any{"computers": []string{typo}}
		case "thread_show", "thread_cancel":
			args["thread_id"] = remoteThreadID
		case "thread_send":
			args["thread_id"], args["message"] = remoteThreadID, "hi"
		case "thread_ask":
			args["thread_id"], args["question"] = remoteThreadID, "hi?"
		case "thread_item":
			args["thread_id"], args["item_id"] = remoteThreadID, "item"
		case "thread_group":
			args["group_id"], args["delete"] = "g1", true
		}
		message := callErr(t, server, localCaller(), tool, mustJSON(t, args), CodeInvalidRequest)
		if !strings.Contains(message, fmt.Sprintf("There is no computer %q", typo)) || !strings.Contains(message, "Laptop (local)") || !strings.Contains(message, "Studio ("+computerStudio+")") {
			t.Errorf("%s: unknown computer = %s", tool, message)
		}
	}
	for id, app := range remotes {
		if len(app.spawns)+len(app.searches)+len(app.sends)+len(app.asks)+len(app.gcalls)+len(app.cancels) != 0 {
			t.Errorf("computer %s was asked to act on a refused reference", id)
		}
	}
	if len(local.spawns)+len(local.searches) != 0 {
		t.Error("this computer acted on a refused reference")
	}

	// Past MaxRefListed computers the list is clipped and counted.
	many := newFakeApp("Laptop")
	for i := range 12 {
		many.computers = append(many.computers, Computer{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Name: fmt.Sprintf("Peer %02d", i)})
	}
	message = callErr(t, New(many), localCaller(), "thread_options", `{"computer_id":"nowhere"}`, CodeInvalidRequest)
	if !strings.Contains(message, "Peer 08") || strings.Contains(message, "Peer 09") || !strings.Contains(message, "and 3 more (13 in all)") {
		t.Errorf("clipped computers = %s", message)
	}
}

func projectsCatalog(projects ...ProjectOption) Catalog {
	return Catalog{Reachable: true, Projects: projects}
}

func overflowProjects() []ProjectOption {
	return []ProjectOption{
		{ID: projectOverflow, Name: "Agent Overflow", Slug: "agent-overflow"},
		{ID: projectDocs, Name: "Docs", Slug: "docs"},
		{ID: projectDocsTwo, Name: "docs", Slug: "docs-2"},
	}
}

// TestProjectIDTakesASlugOrUniqueName: a spawn here names its project by
// id, slug or unique name, and an id costs no project listing.
func TestProjectIDTakesASlugOrUniqueName(t *testing.T) {
	app := newFakeApp("Laptop")
	app.catalog = projectsCatalog(overflowProjects()...)
	server := New(app)

	call(t, server, localCaller(), "thread_spawn", fmt.Sprintf(`{"prompt":"go","project_id":%q}`, projectOverflow))
	if len(app.catalogs) != 0 {
		t.Errorf("a project id was looked up: %+v", app.catalogs)
	}
	for _, ref := range []string{"agent-overflow", "Agent Overflow", "agent overflow", "Docs", "docs-2"} {
		call(t, server, localCaller(), "thread_spawn", fmt.Sprintf(`{"prompt":"go","project_id":%q}`, ref))
	}
	var got []string
	for _, spawn := range app.spawns {
		got = append(got, spawn.ProjectID)
	}
	want := []string{projectOverflow, projectOverflow, projectOverflow, projectOverflow, projectDocs, projectDocsTwo}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("spawned in %v, want %v", got, want)
	}
	if len(app.catalogs) != 5 || app.catalogs[0].What != OptionsGroups {
		t.Errorf("project listings = %+v, want one groups-only read per name", app.catalogs)
	}
}

// TestProjectReferenceRefusalsListTheProjects: an ambiguous name and a
// reference nothing matches are refused next to the projects there are,
// and nothing is spawned.
func TestProjectReferenceRefusalsListTheProjects(t *testing.T) {
	app := newFakeApp("Laptop")
	app.catalog = projectsCatalog(overflowProjects()...)
	server := New(app)

	message := callErr(t, server, localCaller(), "thread_spawn", `{"prompt":"go","project_id":"DOCS"}`, CodeAmbiguous)
	if !strings.Contains(message, `"DOCS" matches 2 projects on this computer`) || !strings.Contains(message, "Docs [docs] ("+projectDocs+")") || !strings.Contains(message, "docs [docs-2] ("+projectDocsTwo+")") {
		t.Errorf("ambiguity = %s", message)
	}
	message = callErr(t, server, localCaller(), "thread_spawn", `{"prompt":"go","project_id":"overflow"}`, CodeNotFound)
	if !strings.Contains(message, `No project matches project_id "overflow" on this computer`) || !strings.Contains(message, "Agent Overflow [agent-overflow] ("+projectOverflow+")") {
		t.Errorf("miss = %s", message)
	}
	if len(app.spawns) != 0 {
		t.Errorf("a refused project spawned %d threads", len(app.spawns))
	}

	many := newFakeApp("Laptop")
	options := make([]ProjectOption, 0, 12)
	for _, project := range manyProjects(12) {
		options = append(options, ProjectOption{ID: project.ID, Name: project.Name, Slug: project.Slug})
	}
	many.catalog = projectsCatalog(options...)
	message = callErr(t, New(many), localCaller(), "thread_spawn", `{"prompt":"go","project_id":"project 99"}`, CodeNotFound)
	if !strings.Contains(message, "Project 09") || strings.Contains(message, "Project 10") || !strings.Contains(message, "and 2 more (12 in all)") {
		t.Errorf("clipped projects = %s", message)
	}
}

// TestOptionsRefusesAProjectIDItDoesNotList: thread_options narrowed to a
// project id the computer does not list says so beside its projects rather
// than answering an empty project list.
func TestOptionsRefusesAProjectIDItDoesNotList(t *testing.T) {
	app := newFakeApp("Laptop")
	server := New(app)
	typo := strings.Replace(projectOverflow, "b384", "8384", 1)
	message := callErr(t, server, localCaller(), "thread_options", fmt.Sprintf(`{"project_id":%q}`, typo), CodeNotFound)
	if !strings.Contains(message, typo) || !strings.Contains(message, "Its projects: none") {
		t.Errorf("miss with no projects = %s", message)
	}
	// The fake answers the narrowed read with the catalog it holds, which
	// is what an app that lists the project would answer.
	app.catalog = projectsCatalog(overflowProjects()[0])
	result := call(t, server, localCaller(), "thread_options", fmt.Sprintf(`{"project_id":%q,"what":"projects"}`, projectOverflow))
	if len(rows(t, result["projects"])) != 1 {
		t.Errorf("listed project = %v", result["projects"])
	}
}

// idOnlyPeer is a paired computer whose destination reads project_id as an
// id only, as every computer that predates names and slugs does: anything
// else is refused as a missing project.
type idOnlyPeer struct {
	*serverPeer
}

func (p idOnlyPeer) refuseName(args json.RawMessage) error {
	var fields struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(args, &fields); err != nil {
		return err
	}
	if fields.ProjectID != "" && !entityid.Valid(fields.ProjectID) {
		return publicf(CodeNotFound, "There is no project %s on this computer.", fields.ProjectID)
	}
	return nil
}

func (p idOnlyPeer) Query(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if err := p.refuseName(args); err != nil {
		return nil, err
	}
	return p.serverPeer.Query(ctx, name, args)
}

func (p idOnlyPeer) Invoke(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if err := p.refuseName(args); err != nil {
		return nil, err
	}
	return p.serverPeer.Invoke(ctx, name, args)
}

// TestAProjectNameIsResolvedOnTheCallersComputer: a project named on a
// paired computer is resolved against that computer's own projects before
// the call goes out, so the destination reads an id whatever its version
// (idOnlyPeer refuses anything else). One that lists no slugs still
// resolves a name.
func TestAProjectNameIsResolvedOnTheCallersComputer(t *testing.T) {
	p := newPair(t)
	p.local.peers["studio"] = idOnlyPeer{p.peer}
	p.remote.catalog = projectsCatalog(overflowProjects()...)
	p.local.catalog = projectsCatalog(ProjectOption{ID: projectDocs, Name: "Agent Overflow", Slug: "agent-overflow"})

	call(t, p.server, localCaller(), "thread_spawn", `{"prompt":"go","computer_id":"studio","project_id":"agent-overflow"}`)
	if len(p.local.spawns) != 1 || p.local.spawns[0].ComputerID != "studio" || p.local.spawns[0].ProjectID != projectOverflow {
		t.Fatalf("spawns = %+v", p.local.spawns)
	}

	call(t, p.server, localCaller(), "thread_group", `{"computer_id":"studio","group":"Release","project_id":"Agent Overflow","delete":true}`)
	if len(p.remote.gcalls) != 1 || p.remote.gcalls[0].ProjectID != projectOverflow {
		t.Errorf("remote group calls = %+v", p.remote.gcalls)
	}

	// Each computer reads a search's project name as its own project.
	call(t, p.server, localCaller(), "thread_search", `{"project_id":"agent-overflow"}`)
	if len(p.local.searches) != 1 || p.local.searches[0].ProjectID != projectDocs || len(p.remote.searches) != 1 || p.remote.searches[0].ProjectID != projectOverflow {
		t.Errorf("searches: local %+v, remote %+v", p.local.searches, p.remote.searches)
	}

	// A computer that lists no slugs still resolves a name.
	p.remote.catalog = projectsCatalog(ProjectOption{ID: projectOverflow, Name: "Agent Overflow"})
	call(t, p.server, localCaller(), "thread_spawn", `{"prompt":"go","computer_id":"studio","project_id":"agent overflow"}`)
	if len(p.local.spawns) != 2 || p.local.spawns[1].ProjectID != projectOverflow {
		t.Fatalf("spawns = %+v", p.local.spawns)
	}
	message := callErr(t, p.server, localCaller(), "thread_spawn", `{"prompt":"go","computer_id":"studio","project_id":"agent-overflow"}`, CodeNotFound)
	if !strings.Contains(message, `No project matches project_id "agent-overflow" on Studio`) || !strings.Contains(message, "Agent Overflow ("+projectOverflow+")") {
		t.Errorf("miss on the paired computer = %s", message)
	}
}

// TestASearchProjectMissIsRefusedOnlyWhereNoComputerHasIt: a project is
// one computer's, so a computer without the project a search names answers
// with no rows beside one that has it; when no computer searched has it,
// by name or by an id no thread matched, each computer's errors row lists
// its projects.
func TestASearchProjectMissIsRefusedOnlyWhereNoComputerHasIt(t *testing.T) {
	p := newPair(t)
	p.local.catalog = projectsCatalog(overflowProjects()...)
	result := call(t, p.server, localCaller(), "thread_search", `{"project_id":"agent-overflow"}`)
	if len(p.local.searches) != 1 || p.local.searches[0].ProjectID != projectOverflow || len(p.remote.searches) != 0 {
		t.Fatalf("searches: local %+v, remote %+v", p.local.searches, p.remote.searches)
	}
	groups := rows(t, result["computers"])
	if result["errors"] != nil || len(groups) != 2 || field(t, groups[1], "computer_id") != "studio" || len(rows(t, field(t, groups[1], "rows"))) != 0 {
		t.Errorf("a name only this computer has = %v", result)
	}

	// An id one computer has and no thread matched is no miss there, and
	// none on the computer that lacks it.
	p.local.searches, p.remote.searches = nil, nil
	result = call(t, p.server, localCaller(), "thread_search", fmt.Sprintf(`{"project_id":%q}`, projectOverflow))
	if result["errors"] != nil || len(rows(t, result["computers"])) != 2 || len(p.remote.searches) != 1 {
		t.Errorf("an id this computer has = %v", result)
	}

	// The 8384-for-b384 typo matches nothing anywhere: each computer says
	// so beside its own projects.
	typo := strings.Replace(projectOverflow, "b384", "8384", 1)
	result = call(t, p.server, localCaller(), "thread_search", fmt.Sprintf(`{"project_id":%q}`, typo))
	errs := rows(t, result["errors"])
	if len(errs) != 2 || len(rows(t, result["computers"])) != 0 {
		t.Fatalf("a mistyped id = %v", result)
	}
	for _, row := range errs {
		message, _ := field(t, row, "error").(string)
		if field(t, row, "error_code") != CodeNotFound || !strings.Contains(message, typo) {
			t.Errorf("errors row = %v", row)
		}
	}
	if message, _ := field(t, errs[0], "error").(string); !strings.Contains(message, "Agent Overflow [agent-overflow] ("+projectOverflow+")") {
		t.Errorf("this computer's row does not list its projects: %s", message)
	}
	if message, _ := field(t, errs[1], "error").(string); !strings.Contains(message, "on Studio") || !strings.Contains(message, "Its projects: none") {
		t.Errorf("the paired computer's row = %s", message)
	}

	// A name no computer has reads the same way.
	result = call(t, p.server, localCaller(), "thread_search", `{"project_id":"nowhere"}`)
	if errs := rows(t, result["errors"]); len(errs) != 2 {
		t.Errorf("a name no computer has = %v", result)
	}

	// Alone, the miss is the call's refusal; rows found cost no listing.
	solo := newFakeApp("Laptop")
	solo.catalog = projectsCatalog(overflowProjects()...)
	message := callErr(t, New(solo), localCaller(), "thread_search", fmt.Sprintf(`{"project_id":%q}`, typo), CodeNotFound)
	if !strings.Contains(message, typo) || !strings.Contains(message, projectOverflow) {
		t.Errorf("solo miss = %s", message)
	}
	solo.catalogs = nil
	solo.hits = []Hit{hit(localThreadID, "Found", LiveState{})}
	call(t, New(solo), localCaller(), "thread_search", fmt.Sprintf(`{"project_id":%q}`, projectOverflow))
	if len(solo.catalogs) != 0 {
		t.Errorf("a search with rows listed projects: %+v", solo.catalogs)
	}
}
