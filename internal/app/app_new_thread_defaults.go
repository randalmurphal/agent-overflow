package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/chatmodel"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/contextpolicy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadapp"
	"agent-overflow/internal/threadmode"
)

// NewThreadDefaultsUpdate persists chat-bar defaults for future threads without
// requiring a thread row. ProjectID is used only to return the same defaults
// projection the draft-placeholder flow already consumes.
type NewThreadDefaultsUpdate struct {
	ProjectID                  string `json:"projectId"`
	Provider                   string `json:"provider,omitempty"`
	Model                      string `json:"model,omitempty"`
	ReasoningEffort            string `json:"reasoningEffort,omitempty"`
	FastMode                   *bool  `json:"fastMode,omitempty"`
	ContextWindow              int    `json:"contextWindow,omitempty"`
	AutoCompactStandardPercent *int   `json:"autoCompactStandardPercent,omitempty"`
	AutoCompactExtendedPercent *int   `json:"autoCompactExtendedPercent,omitempty"`
	RuntimeMode                string `json:"runtimeMode,omitempty"`
}

// UpdateNewThreadDefaults updates the provider/model profile used to seed
// future draft placeholders and newly-created threads. It intentionally does
// not mutate any existing thread row.
// The project ID is inside the input object; the frontend's methodFamilies
// routes this home-parked signature to that project's execution computer.
//
//ao:scope threads:operate
//ao:route home
//ao:family project:projectId
func (a *App) UpdateNewThreadDefaults(ctx context.Context, update NewThreadDefaultsUpdate) (ThreadDefaults, error) {
	if a.store == nil {
		return ThreadDefaults{}, fmt.Errorf("update new thread defaults: store unavailable")
	}
	if err := a.requireAutonomy(ctx, update.RuntimeMode); err != nil {
		return ThreadDefaults{}, err
	}
	projectID := strings.TrimSpace(update.ProjectID)
	if projectID == "" {
		return ThreadDefaults{}, fmt.Errorf("update new thread defaults: projectId is required")
	}
	project, err := a.store.GetProject(projectID)
	if err != nil {
		return ThreadDefaults{}, fmt.Errorf("update new thread defaults: resolve project %s: %w", projectID, err)
	}

	a.chatModelProfileMu.Lock()
	profile, err := a.newThreadDefaultsProfile(ctx, update)
	if err != nil {
		a.chatModelProfileMu.Unlock()
		return ThreadDefaults{}, err
	}
	var choice *contextpolicy.Preference
	if update.ContextWindow > 0 {
		l := provider.ContextLimits(a.poolModels().contextWindowOptionsForModel(profile.Provider, profile.Model))
		if l.Max > 0 && provider.CapabilitiesForProvider(profile.Provider).ContextControl != provider.FixedWindow {
			p, err := provider.WindowChoice(profile.Provider, update.ContextWindow, l)
			if err != nil {
				a.chatModelProfileMu.Unlock()
				return ThreadDefaults{}, err
			}
			choice = &p
		}
	}
	profile.UpdatedAt = time.Now().UnixMilli()
	err = a.store.UpsertChatModelProfile(profile)
	if err != nil {
		a.chatModelProfileMu.Unlock()
		return ThreadDefaults{}, err
	}
	// Mint the revision under the same lock as the store write so overlapping
	// calls are ordered identically in SQLite, cached snapshots, and events.
	a.projectDefaultsRev++
	writeRev := a.projectDefaultsRev
	a.chatModelProfileMu.Unlock()

	// Build the defaults projection directly from the profile this write
	// actually committed rather than re-reading the shared provider/model row
	// from SQLite, so a concurrent write from another project can never bleed
	// its runtimeMode or effort into this project's revisioned event.
	branch := ""
	if project.Path != "" {
		branch = a.gitCore().CurrentBranch(project.Path)
	}
	defaults := ThreadDefaults{
		Provider:         profile.Provider,
		Model:            profile.Model,
		ReasoningEffort:  profile.ReasoningEffort,
		FastMode:         profile.FastMode,
		ContextWindow:    profile.ContextWindow,
		ContextOverride:  choice,
		RuntimeMode:      profile.RuntimeMode,
		Branch:           branch,
		WorkspacePath:    project.Path,
		DefaultsRevision: writeRev,
	}
	// Every open "+ New" composer on this project is about to create a thread
	// with the model, effort and runtime mode that just changed. Answering the
	// writer alone converged its own panes and left every other client's
	// placeholder toolbar showing the superseded seed until reload. The frame
	// carries the same pair the writer applies locally, so its echo repeats an
	// apply it already made.
	evt := NewThreadDefaultsChangedEvent{
		ProjectID: projectID,
		Defaults:  defaults,
		Revision:  writeRev,
	}
	a.chatModelProfileMu.Lock()
	if a.projectNewThreadDefaults == nil {
		a.projectNewThreadDefaults = make(map[string]NewThreadDefaultsChangedEvent)
	}
	if prev, exists := a.projectNewThreadDefaults[projectID]; !exists || writeRev > prev.Revision {
		a.projectNewThreadDefaults[projectID] = evt
	}
	a.chatModelProfileMu.Unlock()
	a.emit(chatBarNewThreadDefaultsChannel.With(evt))
	return defaults, nil
}

func (a *App) currentProjectDefaultsRev() uint64 {
	a.chatModelProfileMu.Lock()
	defer a.chatModelProfileMu.Unlock()
	return a.projectDefaultsRev
}

// GetProjectNewThreadDefaults returns the last chatbar:new-thread-defaults
// update emitted for projectID in this process, or nil when no update has been
// made for that project. Used by gap recovery so recovering project A's lost
// event never overwrites unrelated open drafts on project B.
//
//ao:scope threads:operate
//ao:route selected
func (a *App) GetProjectNewThreadDefaults(projectID string) (*NewThreadDefaultsChangedEvent, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, nil
	}
	a.chatModelProfileMu.Lock()
	evt, ok := a.projectNewThreadDefaults[projectID]
	a.chatModelProfileMu.Unlock()
	if !ok {
		return nil, nil
	}
	return &evt, nil
}

func (a *App) forgetProjectNewThreadDefaults(projectID string) {
	a.chatModelProfileMu.Lock()
	delete(a.projectNewThreadDefaults, projectID)
	a.chatModelProfileMu.Unlock()
}

// NewThreadDefaultsChangedEvent is the payload of `chatbar:new-thread-defaults`:
// the seed a future thread gets, and the project whose draft placeholders adopt
// it. Both halves are needed — the persisted profile row is app-wide, but the
// SET a write converges is the placeholders on the project it was made from,
// which is what UpdateNewThreadDefaults's caller already does with its answer.
type NewThreadDefaultsChangedEvent struct {
	ProjectID string         `json:"projectId"`
	Defaults  ThreadDefaults `json:"defaults"`
	Revision  uint64         `json:"revision,omitempty"`
}

func (a *App) newThreadDefaultsProfile(ctx context.Context, update NewThreadDefaultsUpdate) (store.ChatModelProfile, error) {
	providerName := strings.TrimSpace(update.Provider)
	if providerName != "" && !threadapp.ValidProvider(providerName) {
		return store.ChatModelProfile{}, fmt.Errorf("%w: %q", store.ErrInvalidProvider, providerName)
	}
	model := strings.TrimSpace(update.Model)
	profile := a.seedChatModelProfile(ctx, providerName, model)
	profile = chatmodel.SanitizeProfile(profile)
	if providerName != "" {
		profile.Provider = providerName
	}
	if model != "" {
		if err := a.poolModels().validateModelChoice(profile.Provider, model); err != nil {
			return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: %w", err)
		}
		profile.Model = provider.NormalizeModelSlug(profile.Provider, model)
	}
	profile = a.poolModels().sanitizeChatModelProfile(profile)
	if strings.TrimSpace(profile.Provider) == "" || strings.TrimSpace(profile.Model) == "" {
		return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: provider and model are required")
	}

	if effort := strings.TrimSpace(update.ReasoningEffort); effort != "" {
		if !a.poolModels().reasoningEffortSupportedForModel(profile.Provider, profile.Model, effort) {
			return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: unsupported reasoning effort %q for %s/%s", effort, profile.Provider, profile.Model)
		}
		profile.ReasoningEffort = effort
	} else {
		profile.ReasoningEffort = a.poolModels().coerceReasoningEffortForModel(profile.Provider, profile.Model, profile.ReasoningEffort)
	}

	if update.FastMode != nil {
		if *update.FastMode && !a.poolModels().supportsFastModeForModel(profile.Provider, profile.Model) {
			return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: fast mode unsupported for %s/%s", profile.Provider, profile.Model)
		}
		profile.FastMode = *update.FastMode
	} else if profile.FastMode && !a.poolModels().savedFastModeStands(profile.Provider, profile.Model) {
		profile.FastMode = false
	}

	options := a.poolModels().contextWindowOptionsForModel(profile.Provider, profile.Model)
	if update.ContextWindow != 0 {
		if len(options) > 0 && !chatmodel.ContextWindowSupported(options, update.ContextWindow) {
			return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: unsupported context window %d for %s/%s", update.ContextWindow, profile.Provider, profile.Model)
		}
		profile.ContextWindow = update.ContextWindow
	}
	if len(options) > 0 && !chatmodel.ContextWindowSupported(options, profile.ContextWindow) {
		profile.ContextWindow = a.poolModels().defaultContextWindowForModel(profile.Provider, profile.Model)
	}

	if update.AutoCompactStandardPercent != nil {
		if !provider.IsValidAutoCompactPercent(*update.AutoCompactStandardPercent) {
			return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: auto-compact standard percent must be between 0 and 90")
		}
		profile.AutoCompactStandardPercent = *update.AutoCompactStandardPercent
	}
	if update.AutoCompactExtendedPercent != nil {
		if !provider.IsValidAutoCompactPercent(*update.AutoCompactExtendedPercent) {
			return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: auto-compact extended percent must be between 0 and 90")
		}
		profile.AutoCompactExtendedPercent = *update.AutoCompactExtendedPercent
	}

	if runtimeMode := strings.TrimSpace(update.RuntimeMode); runtimeMode != "" {
		parsed, err := threadmode.ParseRuntime(runtimeMode)
		if err != nil {
			return store.ChatModelProfile{}, fmt.Errorf("update new thread defaults: %w", err)
		}
		profile.RuntimeMode = string(parsed)
	} else {
		profile.RuntimeMode = string(provider.NormalizeRuntimeMode(profile.RuntimeMode))
	}

	return profile, nil
}
