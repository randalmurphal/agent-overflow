package app

import (
	"errors"
	"fmt"
	"strings"

	"agent-overflow/internal/chatmodel"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

type ContextSettingsProfile struct {
	Provider                   string                         `json:"provider"`
	Model                      string                         `json:"model"`
	ContextWindows             []provider.ContextWindowOption `json:"contextWindows"`
	ContextWindow              int                            `json:"contextWindow"`
	AutoCompactStandardPercent int                            `json:"autoCompactStandardPercent"`
	AutoCompactExtendedPercent int                            `json:"autoCompactExtendedPercent"`
}

//ao:scope settings:read
//ao:route home
func (a *App) GetContextSettings(providerName, model string) (ContextSettingsProfile, error) {
	if a.store == nil {
		return ContextSettingsProfile{}, fmt.Errorf("context settings: store unavailable")
	}
	providerName = strings.TrimSpace(providerName)
	model = strings.TrimSpace(model)
	if providerName == "" || model == "" {
		return ContextSettingsProfile{}, fmt.Errorf("context settings: provider and model are required")
	}

	options := a.poolModels().contextWindowOptionsForModel(providerName, model)
	if len(options) == 0 {
		return ContextSettingsProfile{}, fmt.Errorf("context settings: unknown provider/model %s/%s", providerName, model)
	}

	profile, err := a.store.GetChatModelProfile(providerName, model)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return ContextSettingsProfile{}, fmt.Errorf("context settings: load profile: %w", err)
		}
		profile = a.poolModels().fallbackChatModelProfile(providerName, model)
	}
	if !chatmodel.ContextWindowSupported(options, profile.ContextWindow) {
		profile.ContextWindow = a.poolModels().defaultContextWindowForModel(providerName, model)
	}

	return ContextSettingsProfile{
		Provider:                   providerName,
		Model:                      model,
		ContextWindows:             options,
		ContextWindow:              profile.ContextWindow,
		AutoCompactStandardPercent: profile.AutoCompactStandardPercent,
		AutoCompactExtendedPercent: profile.AutoCompactExtendedPercent,
	}, nil
}

// updateWindowChoice is the composer shortcut. Preserve compaction independently.
func (a *App) updateWindowChoice(threadID string, tokens int) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(a.lifeCtx(), threadID)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	t, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	l := a.threadLimits(t)
	pref := a.contextLayers(a.settings.Get(), t, l).Thread
	choice, err := provider.WindowChoice(t.Provider, tokens, l)
	if err != nil {
		return store.Thread{}, err
	}
	pref.Window, pref.Size = choice.Window, choice.Size
	return a.setContextLocked(t, pref)
}
