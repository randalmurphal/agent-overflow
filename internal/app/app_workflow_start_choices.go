package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/workflow/def"
)

// A run start's two choices beyond the definition itself: the computer the
// run is placed on, and the agent profiles individual turns run with. Both
// are resolved here, before the run exists, so a reference that names
// nothing, a computer that is not paired, and a profile the target computer
// cannot run are refusals of the start rather than parks of the run.

// workflowStartChoices is what a start resolved its choices to. Computer is
// a paired computer's ID, empty for this computer. ModelOverrides is keyed by
// override target (def.OverrideTarget).
type workflowStartChoices struct {
	Computer       string
	ModelOverrides map[string]def.ModelOverride
}

// resolveWorkflowStartComputer resolves a run start's computer reference:
// empty or "local" (in any case) is this computer, and otherwise this
// computer's or a paired computer's exact ID or unique name, read by the rule
// thread_spawn reads computer_id by (threadtools.MatchRef, with this computer
// a candidate under "local"). A miss, an ambiguity and an unpaired ID are
// refusals that list the computers there are; nothing falls back to running
// here.
func (a *App) resolveWorkflowStartComputer(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.EqualFold(ref, "local") {
		return "", nil
	}
	if self, _ := a.backendIdentity(); self != "" && ref == self {
		return "", nil
	}
	paired, err := a.threadTools().PairedComputers(ctx)
	if err != nil {
		return "", fmt.Errorf("start workflow run: read paired computers: %w", err)
	}
	candidates := make([]threadtools.RefCandidate, 0, len(paired)+1)
	candidates = append(candidates, threadtools.RefCandidate{ID: "local", Name: a.backendDisplayName()})
	for _, computer := range paired {
		candidates = append(candidates, threadtools.RefCandidate{ID: computer.ID, Name: computer.Name})
	}
	match, tied, ok := threadtools.MatchRef(ref, candidates)
	switch {
	case ok && match.ID == "local":
		return "", nil
	case ok:
		return match.ID, nil
	case len(tied) > 0:
		return "", fmt.Errorf("start workflow run: computer %q matches %d computers: %s; pass one of those ids", ref, len(tied), threadtools.RefList(tied))
	default:
		return "", fmt.Errorf("start workflow run: no computer matches %q; the computers are %s; pass one of those ids or a unique name, or omit computer to run on this computer", ref, threadtools.RefList(candidates))
	}
}

// workflowProfileChoice is one run_start profiles entry as this computer
// reads it: the agent turn the target names and the roster profile named.
type workflowProfileChoice struct {
	target  string
	phase   def.Phase
	unit    *def.Unit
	profile threadtools.AgentProfile
}

// chooseWorkflowProfiles reads a run start's profiles against this
// computer's own state: each target must name an agent turn of workflow
// (def.OverrideTarget), and each name a roster profile, without regard to
// case. It reaches no other computer, so it can decide a start's identity
// before any catalog is read. Choices come back in target order.
func (a *App) chooseWorkflowProfiles(ctx context.Context, workflow def.Workflow, profiles map[string]string) ([]workflowProfileChoice, error) {
	if len(profiles) == 0 {
		return nil, nil
	}
	roster, err := a.threadTools().Roster(ctx)
	if err != nil {
		return nil, fmt.Errorf("start workflow run: read agent profiles: %w", err)
	}
	targets := make([]string, 0, len(profiles))
	for target := range profiles {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	choices := make([]workflowProfileChoice, 0, len(targets))
	for _, target := range targets {
		name := strings.TrimSpace(profiles[target])
		if name == "" {
			return nil, fmt.Errorf("start workflow run: profiles[%q] names no profile", target)
		}
		phase, unit, err := def.OverrideTarget(workflow, target)
		if err != nil {
			return nil, fmt.Errorf("start workflow run: profiles: %w", err)
		}
		profile, found := threadtools.FindProfile(roster, name)
		if !found {
			return nil, fmt.Errorf("start workflow run: profiles[%q]: there is no agent profile %q; the profiles are %s", target, name, rosterNames(roster))
		}
		choices = append(choices, workflowProfileChoice{target: target, phase: phase, unit: unit, profile: profile})
	}
	return choices, nil
}

// resolveWorkflowProfiles resolves each chosen profile to the provider,
// exact model and effort it runs on the computer its turn is placed on, by
// the resolution thread_spawn uses (threadtools.ResolveSpawn) with the turn's
// declared settings as what an empty profile setting inherits. A paired
// computer's catalog is read from that computer; one that cannot be reached
// refuses the start. Only provider, model and effort are taken from a
// profile: its runtime mode and instructions configure a thread, which a
// workflow turn is not, and nothing here can change a turn's access, grants
// or placement.
//
// callerThreadID is the thread run_start was called from, which a paired
// computer requires a forwarded read to name.
func (a *App) resolveWorkflowProfiles(ctx context.Context, callerThreadID, runComputer string, choices []workflowProfileChoice) (map[string]def.ModelOverride, error) {
	if len(choices) == 0 {
		return nil, nil
	}
	ctx = threadtools.WithCaller(ctx, a.threadAgentCaller(callerThreadID))
	tools := a.threadTools()
	self, _ := a.backendIdentity()
	type catalog struct {
		providers []threadtools.ProviderOption
		where     string
	}
	catalogs := map[string]catalog{}
	catalogOf := func(computer string) (catalog, error) {
		if known, ok := catalogs[computer]; ok {
			return known, nil
		}
		var read catalog
		if computer == "" {
			local, err := tools.Catalog(ctx, threadtools.CatalogQuery{What: threadtools.OptionsModels})
			if err != nil {
				return catalog{}, err
			}
			read = catalog{providers: local.Providers, where: "this computer"}
		} else {
			peer, err := tools.Peer(ctx, computer)
			if err != nil {
				return catalog{}, err
			}
			where := threadtools.NameOfComputer(peer.Computer())
			providers, err := threadtools.PeerModelCatalog(ctx, peer)
			if err != nil {
				return catalog{}, err
			}
			read = catalog{providers: providers, where: where}
		}
		catalogs[computer] = read
		return read, nil
	}
	overrides := make(map[string]def.ModelOverride, len(choices))
	for _, choice := range choices {
		computer := def.EffectiveComputer(choice.phase, choice.unit, runComputer)
		if computer == self {
			computer = ""
		}
		read, err := catalogOf(computer)
		if err != nil {
			return nil, prefixRefusal(fmt.Sprintf("start workflow run: profiles[%q]", choice.target), err)
		}
		declared := threadtools.SpawnDefaults{Provider: choice.phase.Provider, Model: choice.phase.Model, Effort: choice.phase.Effort}
		if choice.unit != nil {
			declared = threadtools.SpawnDefaults{Provider: choice.unit.Provider, Model: choice.unit.Model, Effort: choice.unit.Effort}
		}
		resolved, err := threadtools.ResolveSpawn(declared, threadtools.SpawnChoice{}.WithProfile(choice.profile), read.providers, read.where)
		if err != nil {
			return nil, fmt.Errorf("start workflow run: profiles[%q]: profile %s cannot run there: %w", choice.target, choice.profile.Name, err)
		}
		overrides[choice.target] = def.ModelOverride{Provider: resolved.Provider, Model: resolved.Model, Effort: resolved.Effort}
	}
	return overrides, nil
}

// prefixRefusal says where err happened while keeping it what it was: a
// public refusal stays public, with its code, so the caller reads both the
// context and the refusal's own words. Its Error() also carries the cause,
// for the log.
func prefixRefusal(prefix string, err error) error {
	if code, message, ok := errorsx.PublicDetails(err); ok {
		return errorsx.Public(code, prefix+": "+message, err)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func rosterNames(roster threadtools.Roster) string {
	if len(roster.Profiles) == 0 {
		return "none; the user has set up no agent profiles"
	}
	names := make([]string, 0, len(roster.Profiles))
	for _, profile := range roster.Profiles {
		names = append(names, profile.Name)
	}
	return strings.Join(names, ", ")
}

// encodeModelOverrides is the persisted form of a run's overrides: empty for
// none, so a run without them keeps the column's default.
func encodeModelOverrides(overrides map[string]def.ModelOverride) (json.RawMessage, error) {
	if len(overrides) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(overrides)
	if err != nil {
		return nil, fmt.Errorf("encode model overrides: %w", err)
	}
	return encoded, nil
}

// decodeModelOverrides reads a run's persisted overrides. An unreadable
// column is an error: running the run's declared models instead would
// silently drop what its starter chose.
func decodeModelOverrides(raw json.RawMessage) (map[string]def.ModelOverride, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var overrides map[string]def.ModelOverride
	if err := json.Unmarshal(raw, &overrides); err != nil {
		return nil, fmt.Errorf("read the run's model overrides: %w", err)
	}
	return overrides, nil
}
