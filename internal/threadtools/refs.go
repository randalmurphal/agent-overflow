package threadtools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
)

// Computer and project references. A tool parameter that names a computer
// or a project takes its id, and also the name a listing shows for it, so a
// model that mistyped one character of a UUID or never copied it is sent to
// the right row instead of a bare miss. Both tool servers, ao-thread-tools
// and ao-remote-tools, resolve through MatchRef and render a miss through
// RefList, so the two read a reference the same way.
//
// Rules, in order; the first rule that matches anything decides:
//
//   - An exact id.
//   - An exact slug (projects only; slugs are unique per computer).
//   - An exact name.
//   - A name or slug equal under Unicode case folding.
//
// A rule that matches more than one candidate is ambiguous and resolves
// nothing: the refusal lists the candidates so the next call passes an id.
// A reference no rule matches is refused next to the candidates there are,
// at most MaxRefListed of them, so a one-character typo shows beside the
// id it meant.

// RefCandidate is one computer or project a reference may name, as the
// listing the model reads shows it. Slug is empty for a computer.
type RefCandidate struct {
	ID   string
	Name string
	Slug string
}

// MatchRef resolves ref against candidates by the rules above. ok reports
// one match; otherwise tied holds every candidate the deciding rule matched,
// more than one for an ambiguous reference and none for a miss.
func MatchRef(ref string, candidates []RefCandidate) (match RefCandidate, tied []RefCandidate, ok bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return RefCandidate{}, nil, false
	}
	rules := []func(RefCandidate) bool{
		func(c RefCandidate) bool { return c.ID == ref },
		func(c RefCandidate) bool { return c.Slug != "" && c.Slug == ref },
		func(c RefCandidate) bool { return c.Name != "" && c.Name == ref },
		func(c RefCandidate) bool {
			return (c.Name != "" && strings.EqualFold(c.Name, ref)) || (c.Slug != "" && strings.EqualFold(c.Slug, ref))
		},
	}
	for _, rule := range rules {
		var matched []RefCandidate
		for _, candidate := range candidates {
			if rule(candidate) {
				matched = append(matched, candidate)
			}
		}
		switch len(matched) {
		case 0:
			continue
		case 1:
			return matched[0], nil, true
		default:
			return RefCandidate{}, matched, false
		}
	}
	return RefCandidate{}, nil, false
}

// RefList renders candidates as `name [slug] (id)` entries, at most
// MaxRefListed of them, saying how many more there are past that. An
// empty list renders as "none".
func RefList(candidates []RefCandidate) string {
	if len(candidates) == 0 {
		return "none"
	}
	shown := candidates[:min(len(candidates), MaxRefListed)]
	parts := make([]string, 0, len(shown))
	for _, candidate := range shown {
		parts = append(parts, refEntry(candidate))
	}
	out := strings.Join(parts, ", ")
	if rest := len(candidates) - len(shown); rest > 0 {
		out += fmt.Sprintf(" and %d more (%d in all)", rest, len(candidates))
	}
	return out
}

func refEntry(candidate RefCandidate) string {
	entry := candidate.Name
	if entry == "" {
		entry = "unnamed"
	}
	if candidate.Slug != "" && candidate.Slug != candidate.Name {
		entry += " [" + candidate.Slug + "]"
	}
	return entry + " (" + candidate.ID + ")"
}

// ProjectCandidates is a computer's project listing as references.
func ProjectCandidates(projects []ProjectOption) []RefCandidate {
	out := make([]RefCandidate, 0, len(projects))
	for _, project := range projects {
		out = append(out, RefCandidate{ID: project.ID, Name: project.Name, Slug: project.Slug})
	}
	return out
}

// ResolveProject resolves a project reference against the projects of the
// computer named by where ("this computer", or a paired computer's name)
// and returns the project id. A miss and an ambiguity are public refusals
// that list the candidates.
func ResolveProject(ref string, projects []RefCandidate, where string) (string, error) {
	match, tied, ok := MatchRef(ref, projects)
	if ok {
		return match.ID, nil
	}
	if len(tied) > 0 {
		return "", publicf(CodeAmbiguous, "project_id %q matches %d projects on %s: %s. Pass one of those ids as project_id.", ref, len(tied), where, RefList(tied))
	}
	return "", ProjectNotFound(ref, projects, where, nil)
}

// ProjectNotFound is the refusal for a project reference that names no
// project of the computer named by where. It echoes the reference beside
// that computer's projects, so a mistyped id reads next to the one meant.
// cause is the lookup's own error, kept for the host log; it may be nil.
func ProjectNotFound(ref string, projects []RefCandidate, where string, cause error) error {
	return errorsx.Public(CodeNotFound, fmt.Sprintf("No project matches project_id %q on %s. Its projects: %s. Pass one of those ids, or a unique project name or slug.", strings.TrimSpace(ref), where, RefList(projects)), cause)
}

// projectArg resolves a project_id parameter on the computer the call runs
// on. An id passes as given, with no extra call: the computer that holds
// the project checks it and refuses a miss beside its own list. Anything
// else is matched here against that computer's projects as thread_options
// lists them, and the call goes on with the id, so a paired computer that
// predates names and slugs reads the same call it always has.
func (c *session) projectArg(ctx context.Context, computer Computer, local bool, ref string) (string, error) {
	ref = trim(ref)
	if ref == "" || entityid.Valid(ref) {
		return ref, nil
	}
	projects, err := c.projectsOn(ctx, computer, local)
	if err != nil {
		return "", err
	}
	return ResolveProject(ref, projects, c.where(computer, local))
}

// projectsOn lists one computer's projects as references: the groups
// section of thread_options, which carries every project without listing
// its worktrees.
func (c *session) projectsOn(ctx context.Context, computer Computer, local bool) ([]RefCandidate, error) {
	if local {
		catalog, err := c.app.Catalog(ctx, CatalogQuery{What: OptionsGroups})
		if err != nil {
			return nil, err
		}
		return ProjectCandidates(catalog.Projects), nil
	}
	peer, err := c.app.Peer(ctx, computer.ID)
	if err != nil {
		return nil, err
	}
	raw, err := peer.Query(ctx, "thread_options", json.RawMessage(`{"what":"`+OptionsGroups+`"}`))
	if err != nil {
		return nil, err
	}
	row, err := peerOptions(raw)
	if err != nil {
		return nil, err
	}
	return ProjectCandidates(row.Projects), nil
}

// where names a computer in a refusal about its projects.
func (c *session) where(computer Computer, local bool) string {
	if local {
		return "this computer"
	}
	return NameOfComputer(computer)
}
