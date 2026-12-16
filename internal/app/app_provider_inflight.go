package app

import (
	"log"

	"agent-overflow/internal/accountswitch"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// providerActiveWork lists the live threads of a usage family
// (provider.UsageProviderFamily) on the pool that currently have an open
// turn or running non-parked background subagents, along with the models
// running in each. A thread on a dedicated account is not the pool's demand.
// A Claude session's runtime turn counter never moves, so open turn is
// triage's open turn or round for every provider.
func (a *App) providerActiveWork(family string) []accountswitch.ThreadModel {
	if a.triageRouter() == nil {
		return nil
	}
	family = provider.UsageProviderFamily(family)
	var active []accountswitch.ThreadModel
	for threadID, entry := range a.sessionManager().snapshot() {
		if entry.DedicatedAccount || provider.UsageProviderFamily(entry.Provider) != family {
			continue
		}
		openTurn := a.triageRouter().HasInFlightTurnOrRound(threadID)
		hasCodex, codexModels := a.triageRouter().LiveCodexRunningAgents(threadID)
		var models []string
		if openTurn {
			models = append(models, a.sessionRunningModel(threadID, entry))
			if a.store != nil {
				if agentModels, err := a.store.RunningAgentModels(threadID); err != nil {
					log.Printf("running agent models of thread %s: %v", threadID, err)
				} else {
					models = append(models, agentModels...)
				}
			}
		} else {
			hasBg := false
			if a.store != nil {
				var (
					bgModels []string
					err      error
				)
				hasBg, bgModels, err = a.store.RunningBackgroundAgentStatus(threadID)
				if err != nil {
					log.Printf("running background agent status of thread %s: %v", threadID, err)
				} else {
					models = append(models, bgModels...)
					if hasBg {
						if nestedModels, nestedErr := a.store.RunningNestedForegroundAgentModels(threadID); nestedErr != nil {
							log.Printf("running nested foreground agent models of thread %s: %v", threadID, nestedErr)
						} else {
							models = append(models, nestedModels...)
						}
					}
				}
			}
			if !hasBg && !hasCodex {
				continue
			}
		}
		models = append(models, codexModels...)
		if len(models) == 0 {
			// An active subagent whose model has not been stamped yet demands
			// provider-wide limits only, without attributing the idle parent's
			// scoped model bucket.
			models = []string{""}
		}
		active = append(active, accountswitch.ThreadModel{ThreadID: threadID, Models: models})
	}
	return active
}

// providerHasActiveWork reports whether any live session of a usage family
// on the pool has an open turn or running non-parked background agent work.
// A session on a dedicated account counts only for its own account
// (dedicatedHasActiveWork).
func (a *App) providerHasActiveWork(family string) bool {
	family = provider.UsageProviderFamily(family)
	return a.sessionsHaveActiveWork(func(entry session) bool {
		return !entry.DedicatedAccount && provider.UsageProviderFamily(entry.Provider) == family
	})
}

// dedicatedHasActiveWork is providerHasActiveWork for the live sessions of
// a usage family on its dedicated account accountID.
func (a *App) dedicatedHasActiveWork(family, accountID string) bool {
	family = provider.UsageProviderFamily(family)
	return a.sessionsHaveActiveWork(func(entry session) bool {
		return entry.DedicatedAccount && entry.CredentialAccountID == accountID &&
			provider.UsageProviderFamily(entry.Provider) == family
	})
}

// sessionsHaveActiveWork reports whether any live session that counts has
// an open turn or running non-parked background agent work. Checks
// in-memory open turns and live Codex agents across those sessions first to
// avoid store reads while any turn is open.
func (a *App) sessionsHaveActiveWork(counts func(session) bool) bool {
	if a.triageRouter() == nil {
		return false
	}
	var idle []string
	for threadID, entry := range a.sessionManager().snapshot() {
		if !counts(entry) {
			continue
		}
		if a.triageRouter().HasInFlightTurnOrRound(threadID) || a.triageRouter().HasLiveCodexRunningAgent(threadID) {
			return true
		}
		idle = append(idle, threadID)
	}
	if a.store == nil {
		return false
	}
	for _, threadID := range idle {
		hasActive, _, err := a.store.RunningBackgroundAgentStatus(threadID)
		if err != nil {
			log.Printf("running background agent status of thread %s: %v", threadID, err)
			continue
		}
		if hasActive {
			return true
		}
	}
	return false
}

// threadRunningModel is the model thread runs on now, or would run on at its
// next send: the provider's rerouted or fallback model, else the live
// session's launch model, else the stored model.
func (a *App) threadRunningModel(thread store.Thread) string {
	launchModel := ""
	if entry, ok := a.sessionManager().get(thread.ID); ok {
		launchModel = entry.LaunchOptions.Model
	}
	return a.runningModel(thread.ID, thread.Provider, launchModel, func() string { return thread.Model })
}

// sessionRunningModel is threadRunningModel for a live session whose thread
// row is not at hand; the row is read only when the session names no model.
func (a *App) sessionRunningModel(threadID string, entry session) string {
	return a.runningModel(threadID, entry.Provider, entry.LaunchOptions.Model, func() string {
		thread, err := a.store.GetThread(threadID)
		if err != nil {
			log.Printf("running model of thread %s: %v", threadID, err)
			return ""
		}
		return thread.Model
	})
}

// runningModel applies the precedence; storedModel is read only when neither
// the effective nor the launch model is known. A launch or stored model can
// be an alias (`opus`, `default`). Usage limits are scoped to the model the
// Claude CLI says it names, so that model is returned when the CLI reported
// one.
func (a *App) runningModel(threadID, providerName, launchModel string, storedModel func() string) string {
	if a.triageRouter() != nil {
		if model, _ := a.triageRouter().EffectiveModelSnapshot(threadID); model != "" {
			return model
		}
	}
	model := launchModel
	if model == "" {
		model = storedModel()
	}
	if provider.UsageProviderFamily(providerName) != string(provider.Claude) {
		return model
	}
	alias := provider.NormalizeModelSlug(string(provider.Claude), model)
	if named := a.providerDiscoveryService().ClaudeModelAliases()[alias]; named != "" {
		return named
	}
	return model
}
