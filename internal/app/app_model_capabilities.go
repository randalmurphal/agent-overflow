package app

import (
	"errors"
	"log"
	"slices"
	"strings"

	"agent-overflow/internal/chatmodel"
	"agent-overflow/internal/claudemodels"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// modelScope is whose Claude model list a model check reads: the pool's
// selected account. Every other provider's lists do not depend on it.
type modelScope struct {
	app *App
}

// poolModels is the scope of the pool's selected account.
func (a *App) poolModels() modelScope { return modelScope{app: a} }

// claudeCatalog is the scope's Claude list and what backs it
// (claudemodels.Backing).
func (m modelScope) claudeCatalog(providerName string) (provider.ModelCatalog, claudemodels.Backing) {
	return m.app.providerDiscoveryService().ClaudeAccountCatalog(providerName)
}

func (m modelScope) claudeModels(providerName string) []provider.ModelInfo {
	catalog, _ := m.claudeCatalog(providerName)
	return catalog.Models
}

// claudeModelAliases is what each alias the scope's Claude CLI reported
// resolves to, nil until it has reported.
func (m modelScope) claudeModelAliases() map[string]string {
	return m.app.providerDiscoveryService().ClaudeModelAliases()
}

func (m modelScope) supportsFastModeForModel(providerName, model string) bool {
	candidate, found := m.modelInfoForProvider(providerName, model)
	supported := supportsFastModeFromModelInfo(providerName, model, candidate, found)
	if !supported && provider.CapabilitiesForProvider(providerName).ModelCatalog.IsLive() && m.app.store != nil {
		if profile, ok := m.rememberedModelProfile(providerName, model); ok {
			return profile.FastMode
		}
	}
	return supported
}

// supportsFastModeFromModelInfo judges fast mode by the catalog entry the
// caller resolved: the provider's own report merged over the shipped list.
// A model no catalog lists can run fast only on live-catalog providers, whose
// accepted choices outlive catalog availability.
func supportsFastModeFromModelInfo(
	providerName, model string,
	candidate provider.ModelInfo,
	found bool,
) bool {
	if found {
		return chatmodel.HasCapability(candidate, provider.ModelCapabilityFastMode)
	}
	return provider.CapabilitiesForProvider(providerName).ModelCatalog.IsLive() && strings.TrimSpace(model) != ""
}

// fastModeTierIDForModel resolves the wire service-tier id a fast-mode turn on
// this model must carry (Codex; Claude models never declare one). Empty means
// "no catalog opinion" — an unresolved slug, a catalog that could not be
// reached, or a provider without tiers — and the provider translator falls back
// to its legacy default rather than dropping fast mode.
func (m modelScope) fastModeTierIDForModel(providerName, model string) string {
	candidate, found := m.modelInfoForProvider(providerName, model)
	if !found || candidate.FastModeTier == nil {
		return ""
	}
	return candidate.FastModeTier.ID
}

func (m modelScope) reasoningEffortSupportedForModel(providerName, model, effort string) bool {
	candidate, found := m.modelInfoForProvider(providerName, model)
	if found {
		if provider.ModelInfoSupportsReasoningEffort(candidate, effort) {
			return true
		}
		if provider.CapabilitiesForProvider(providerName).ModelCatalog.IsLive() && m.app.store != nil && string(provider.NormalizeReasoningEffort(effort)) == effort {
			if profile, ok := m.rememberedModelProfile(providerName, model); ok {
				return profile.ReasoningEffort == effort
			}
		}
		return false
	}
	return provider.ReasoningEffortSupportedForModel(providerName, model, effort)
}

func (m modelScope) coerceReasoningEffortForModel(providerName, model, effort string) string {
	if provider.CapabilitiesForProvider(providerName).ModelCatalog.IsLive() && m.reasoningEffortSupportedForModel(providerName, model, effort) {
		return effort
	}
	candidate, found := m.modelInfoForProvider(providerName, model)
	return coerceReasoningEffortFromModelInfo(providerName, model, effort, candidate, found)
}

func coerceReasoningEffortFromModelInfo(
	providerName, model, effort string,
	candidate provider.ModelInfo,
	found bool,
) string {
	normalized := provider.NormalizeReasoningEffort(effort)
	if found {
		return string(provider.CoerceReasoningEffortForModelInfo(candidate, normalized))
	}
	return string(provider.CoerceReasoningEffortForModel(providerName, model, normalized))
}

// draftModelDefaults preserves remembered choices for live-catalog providers
// and uses the local catalog snapshot for static/probe-enriched providers.
func (m modelScope) draftModelDefaults(providerName, model, effort string, fastMode bool) (string, bool) {
	if provider.CapabilitiesForProvider(providerName).ModelCatalog.IsLive() {
		return string(provider.NormalizeReasoningEffort(effort)), fastMode
	}
	candidate, found := m.modelInfoForProvider(providerName, model)
	effort = coerceReasoningEffortFromModelInfo(providerName, model, effort, candidate, found)
	fastMode = fastMode && m.savedFastModeStands(providerName, model)
	return effort, fastMode
}

// sanitizeChatModelProfile normalizes stored values without revoking
// live-catalog selections when catalog availability changes.
func (m modelScope) sanitizeChatModelProfile(profile store.ChatModelProfile) store.ChatModelProfile {
	profile = chatmodel.SanitizeProfile(profile)
	if provider.CapabilitiesForProvider(profile.Provider).ModelCatalog.IsLive() {
		return profile
	}
	if profile.FastMode && !m.savedFastModeStands(profile.Provider, profile.Model) {
		profile.FastMode = false
	}
	candidate, found := m.modelInfoForProvider(profile.Provider, profile.Model)
	if !found {
		return profile
	}

	profile.ReasoningEffort = string(provider.CoerceReasoningEffortForModelInfo(
		candidate,
		provider.NormalizeReasoningEffort(profile.ReasoningEffort),
	))
	if !chatmodel.ContextWindowSupported(candidate.ContextWindows, profile.ContextWindow) {
		if tokens, ok := provider.DefaultContextWindowForOptions(candidate.ContextWindows); ok {
			profile.ContextWindow = tokens
		}
	}
	return profile
}

// sanitizeThreadModelSettings normalizes model-derived settings while
// preserving accepted Codex effort and fast-mode selections.
//
// It deliberately does not touch thread.RuntimeMode. Runtime mode is the
// access/approval axis, not a model capability: it is chosen by the user per
// thread or by a workflow phase's `access` declaration, and no model catalog
// entry can legitimately override that choice. Callers therefore do not need
// to re-stamp RuntimeMode after calling this.
func (m modelScope) sanitizeThreadModelSettings(thread store.Thread) store.Thread {
	profile := m.sanitizeChatModelProfile(store.ChatModelProfile{
		Provider:        thread.Provider,
		Model:           thread.Model,
		ReasoningEffort: thread.ReasoningEffort,
		FastMode:        thread.FastMode,
		ContextWindow:   thread.ContextWindow,
		RuntimeMode:     thread.RuntimeMode,
	})
	thread.Model = profile.Model
	thread.ReasoningEffort = profile.ReasoningEffort
	thread.FastMode = profile.FastMode
	thread.ContextWindow = profile.ContextWindow
	return thread
}

// contextWindowOptionsForModel reads local catalog evidence without launching a CLI.
func (m modelScope) contextWindowOptionsForModel(providerName, model string) []provider.ContextWindowOption {
	if provider.CapabilitiesForProvider(providerName).ContextControl == provider.ModelCapacity && m.app != nil {
		if options := m.app.codexWindowOptions(store.Thread{})[provider.NormalizeModelSlug(providerName, model)]; len(options) > 0 {
			return slices.Clone(options)
		}
	}
	candidate, found := m.modelInfoForProvider(providerName, model)
	if found && len(candidate.ContextWindows) > 0 {
		return candidate.ContextWindows
	}
	return chatmodel.ContextWindowOptions(providerName, model)
}

func (m modelScope) defaultContextWindowForModel(providerName, model string) int {
	return chatmodel.DefaultContextWindowFor(m.contextWindowOptionsForModel(providerName, model), providerName, model)
}

// fallbackChatModelProfile is the no-stored-opinion profile with its window
// resolved through the merged catalogs (see chatmodel.FallbackProfileWith).
// An empty model starts on the provider's default (defaultModelForProvider).
func (m modelScope) fallbackChatModelProfile(providerName, model string, availableProviders ...string) store.ChatModelProfile {
	providerName = strings.TrimSpace(providerName)
	if providerName == "" {
		providerName = chatmodel.FallbackProvider(availableProviders...)
	}
	if strings.TrimSpace(model) == "" {
		model = m.defaultModelForProvider(providerName)
	}
	return chatmodel.FallbackProfileWith(m.contextWindowOptionsForModel, providerName, model)
}

// validateModelChoice refuses a model input that is not a model ID, listing
// what the merged Claude catalog offers (provider.ValidateModelID).
func (m modelScope) validateModelChoice(providerName, model string) error {
	providerName = strings.TrimSpace(providerName)
	if provider.CapabilitiesForProvider(providerName).ModelCatalog != provider.ClaudeProbeEnrichedCatalog {
		return nil
	}
	return provider.ValidateModelID(providerName, model, m.claudeModels(providerName))
}

// savedFastModeStands reports whether a fast-mode choice made earlier is
// kept on the model. A new choice must pass supportsFastModeForModel. A saved
// one passes the same check, and also stands while the Claude CLI of the
// account in use has reported nothing: which Claude models run fast is known
// only from that account's reported model list, live or restored at boot,
// and not from the list another account on the binary reported.
func (m modelScope) savedFastModeStands(providerName, model string) bool {
	// The backing is read before the lookup, so a report that lands in
	// between is judged by a lookup at least as new.
	if provider.CapabilitiesForProvider(providerName).ModelCatalog == provider.ClaudeProbeEnrichedCatalog {
		if _, backing := m.claudeCatalog(providerName); backing != claudemodels.BackedByIdentity {
			return true
		}
	}
	return m.supportsFastModeForModel(providerName, model)
}

// modelInfoForProvider uses capability evidence already available locally.
// Catalog expiry, refresh failure and omission cannot revoke a known choice.
func (m modelScope) modelInfoForProvider(providerName, model string) (info provider.ModelInfo, found bool) {
	providerName = strings.TrimSpace(providerName)
	model = provider.NormalizeModelSlug(providerName, strings.TrimSpace(model))
	switch provider.CapabilitiesForProvider(providerName).ModelCatalog {
	case provider.CodexLiveModelCatalog:
		if candidate, ok := m.app.providerDiscoveryService().KnownCodexModel(m.app.providerBinaryPath(providerName), model); ok {
			return candidate, true
		}
	case provider.ACPLiveModelCatalog:
		if candidate, ok := m.app.providerDiscoveryService().KnownAgyModel(m.app.providerBinaryPath(providerName), model); ok {
			return candidate, true
		}
	case provider.StaticModelCatalog, provider.ClaudeProbeEnrichedCatalog:
	}
	return m.modelInfoWithoutLiveCodex(providerName, model)
}

func (m modelScope) modelInfoWithoutLiveCodex(providerName, model string) (info provider.ModelInfo, found bool) {
	if provider.CapabilitiesForProvider(providerName).ModelCatalog == provider.ClaudeProbeEnrichedCatalog {
		return findModelInCatalog(m.claudeModels(providerName), model)
	}
	info, found = provider.FindModel(providerName, model)
	return info, found
}

func findModelInCatalog(models []provider.ModelInfo, model string) (provider.ModelInfo, bool) {
	for _, candidate := range models {
		if candidate.Slug == model {
			return candidate, true
		}
	}
	return provider.ModelInfo{}, false
}

func (m modelScope) rememberedModelProfile(providerName, model string) (store.ChatModelProfile, bool) {
	profile, err := m.app.store.GetChatModelProfile(providerName, model)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		log.Printf("model capabilities: read remembered %s/%s profile: %v", providerName, model, err)
	}
	return profile, err == nil
}
